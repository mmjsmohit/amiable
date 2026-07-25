package s3

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

type Client struct {
	s3Client *s3.Client
	bucket   string
}

type Config struct {
	Bucket    string
	Region    string
	Endpoint  string
	AccessKey string
	SecretKey string
}

func NewClient(ctx context.Context, cfg Config) (*Client, error) {
	var opts []func(*config.LoadOptions) error

	if cfg.Region != "" {
		opts = append(opts, config.WithRegion(cfg.Region))
	}

	if cfg.AccessKey != "" && cfg.SecretKey != "" {
		credentialsProvider := credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")
		opts = append(opts, config.WithCredentialsProvider(credentialsProvider))
	}

	awsCfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	s3Client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = &cfg.Endpoint
			// Force path style for custom endpoints like R2/MinIO
			o.UsePathStyle = true
		}
	})

	return &Client{
		s3Client: s3Client,
		bucket:   cfg.Bucket,
	}, nil
}

// UploadWorkspace compresses srcDir and uploads it to s3://<bucket>/projects/<projectID>/workspace.tar.gz
func (c *Client) UploadWorkspace(ctx context.Context, projectID string, srcDir string) error {
	var buf bytes.Buffer
	if err := TarGz(srcDir, &buf); err != nil {
		return fmt.Errorf("failed to compress workspace: %w", err)
	}

	key := fmt.Sprintf("projects/%s/workspace.tar.gz", projectID)
	_, err := c.s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &c.bucket,
		Key:    &key,
		Body:   bytes.NewReader(buf.Bytes()),
	})
	if err != nil {
		return fmt.Errorf("failed to upload workspace tarball to S3: %w", err)
	}

	return nil
}

// DownloadWorkspace downloads workspace.tar.gz from S3 and extracts it to destDir
func (c *Client) DownloadWorkspace(ctx context.Context, projectID string, destDir string) error {
	key := fmt.Sprintf("projects/%s/workspace.tar.gz", projectID)
	output, err := c.s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &c.bucket,
		Key:    &key,
	})
	if err != nil {
		return fmt.Errorf("failed to download workspace tarball from S3: %w", err)
	}
	defer output.Body.Close()

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("failed to create destination directory: %w", err)
	}

	if err := UntarGz(destDir, output.Body); err != nil {
		return fmt.Errorf("failed to extract workspace tarball: %w", err)
	}

	return nil
}

// DeleteWorkspace removes the workspace tarball and all cached node_modules
// objects from S3 for the given projectID. Returns nil if any object does not exist.
func (c *Client) DeleteWorkspace(ctx context.Context, projectID string) error {
	// Delete the workspace tarball.
	key := fmt.Sprintf("projects/%s/workspace.tar.gz", projectID)
	if _, err := c.s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: &c.bucket,
		Key:    &key,
	}); err != nil && !isNotFoundError(err) {
		return fmt.Errorf("failed to delete workspace from S3: %w", err)
	}

	// Delete all cached node_modules tarballs under the project prefix.
	nodeModulesPrefix := fmt.Sprintf("projects/%s/node_modules/", projectID)
	if err := c.deleteObjectsByPrefix(ctx, nodeModulesPrefix); err != nil {
		return fmt.Errorf("failed to cleanup cached node_modules: %w", err)
	}

	return nil
}

// deleteObjectsByPrefix lists and deletes all objects under the given prefix
// in a single batch (up to 1000 keys per request).
func (c *Client) deleteObjectsByPrefix(ctx context.Context, prefix string) error {
	listOutput, err := c.s3Client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: &c.bucket,
		Prefix: &prefix,
	})
	if err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return fmt.Errorf("failed to list objects for prefix %q: %w", prefix, err)
	}

	if len(listOutput.Contents) == 0 {
		return nil
	}

	objectIDs := make([]types.ObjectIdentifier, len(listOutput.Contents))
	for i, obj := range listOutput.Contents {
		objectIDs[i] = types.ObjectIdentifier{Key: obj.Key}
	}

	_, err = c.s3Client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: &c.bucket,
		Delete: &types.Delete{Objects: objectIDs},
	})
	if err != nil {
		return fmt.Errorf("failed to delete %d objects under prefix %q: %w", len(objectIDs), prefix, err)
	}

	return nil
}

// isNotFoundError checks whether the S3 error indicates the object/key does
// not exist, using the AWS SDK's typed error interfaces.
func isNotFoundError(err error) bool {
	var nsk *types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	var nf *types.NotFound
	if errors.As(err, &nf) {
		return true
	}
	// HeadObject returns a 404 HTTP response error, not a typed S3 error.
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == 404 {
		return true
	}
	return false
}

// PackageLockHash computes a SHA-256 hex digest of package-lock.json in the
// given workspace directory. This is used as a cache key for pre-built
// node_modules tarballs.
func PackageLockHash(workspaceDir string) (string, error) {
	path := filepath.Join(workspaceDir, "package-lock.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read package-lock.json: %w", err)
	}
	h := sha256.Sum256(data)
	return fmt.Sprintf("%x", h), nil
}

// CacheNodeModules compresses node_modules and uploads it to S3 under a key
// derived from the package-lock.json hash. On restore, if the hash matches,
// the pre-built tarball is downloaded instead of running npm install.
func (c *Client) CacheNodeModules(ctx context.Context, projectID, workspaceDir, lockHash string) error {
	if lockHash == "" {
		return fmt.Errorf("lockHash is required")
	}

	nodeModulesDir := filepath.Join(workspaceDir, "node_modules")
	if _, err := os.Stat(nodeModulesDir); os.IsNotExist(err) {
		return nil // nothing to cache
	}

	var buf bytes.Buffer
	// Use tarGzAll to include nested node_modules directories that npm keeps
	// when version conflicts prevent hoisting. The workspace TarGz function
	// deliberately excludes node_modules — that's correct for workspace
	// backups but wrong here.
	if err := tarGzAll(nodeModulesDir, &buf); err != nil {
		return fmt.Errorf("failed to compress node_modules: %w", err)
	}

	key := fmt.Sprintf("projects/%s/node_modules/%s.tar.gz", projectID, lockHash)
	_, err := c.s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &c.bucket,
		Key:    &key,
		Body:   bytes.NewReader(buf.Bytes()),
	})
	if err != nil {
		return fmt.Errorf("failed to upload node_modules cache: %w", err)
	}

	return nil
}

// RestoreNodeModules downloads and extracts a cached node_modules tarball
// from S3 for the given lockfile hash. Returns (true, nil) on success,
// (false, nil) if the cache key doesn't exist, or (false, error) on failure.
func (c *Client) RestoreNodeModules(ctx context.Context, projectID, workspaceDir, lockHash string) (bool, error) {
	if lockHash == "" {
		return false, nil
	}

	key := fmt.Sprintf("projects/%s/node_modules/%s.tar.gz", projectID, lockHash)
	output, err := c.s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &c.bucket,
		Key:    &key,
	})
	if err != nil {
		if isNotFoundError(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to download node_modules cache: %w", err)
	}
	defer output.Body.Close()

	nodeModulesDir := filepath.Join(workspaceDir, "node_modules")
	// Remove existing node_modules if present (from partial extract, etc.)
	_ = os.RemoveAll(nodeModulesDir)

	if err := os.MkdirAll(nodeModulesDir, 0755); err != nil {
		return false, fmt.Errorf("failed to create node_modules dir: %w", err)
	}

	if err := UntarGz(nodeModulesDir, output.Body); err != nil {
		return false, fmt.Errorf("failed to extract node_modules cache: %w", err)
	}

	return true, nil
}

// WorkspaceExists checks if the workspace tarball exists in S3 for the given projectID
func (c *Client) WorkspaceExists(ctx context.Context, projectID string) (bool, error) {
	key := fmt.Sprintf("projects/%s/workspace.tar.gz", projectID)
	_, err := c.s3Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: &c.bucket,
		Key:    &key,
	})
	if err != nil {
		if isNotFoundError(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to head object: %w", err)
	}
	return true, nil
}

// TarGz compresses srcDir into writer
func TarGz(srcDir string, writer io.Writer) error {
	gw := gzip.NewWriter(writer)
	defer gw.Close()
	tw := tar.NewWriter(gw)
	defer tw.Close()

	// Clean srcDir path to ensure relative pathing works properly
	srcDir = filepath.Clean(srcDir)

	return filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}

		// Exclude node_modules and .git directories
		parts := strings.Split(rel, string(filepath.Separator))
		for _, part := range parts {
			if part == "node_modules" || part == ".git" {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}

		header, err := tar.FileInfoHeader(info, info.Name())
		if err != nil {
			return err
		}

		header.Name = filepath.ToSlash(rel)

		if err := tw.WriteHeader(header); err != nil {
			return err
		}

		if info.Mode().IsDir() {
			return nil
		}

		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()

		_, err = io.Copy(tw, file)
		return err
	})
}

// tarGzAll compresses srcDir into writer. Unlike TarGz, it does NOT exclude
// node_modules directories. This is used by CacheNodeModules so that nested
// node_modules (from npm version conflicts) are properly cached.
func tarGzAll(srcDir string, writer io.Writer) error {
	gw := gzip.NewWriter(writer)
	defer gw.Close()
	tw := tar.NewWriter(gw)
	defer tw.Close()

	srcDir = filepath.Clean(srcDir)

	return filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}

		// Exclude .git directories only (node_modules is excluded by TarGz but NOT here).
		parts := strings.Split(rel, string(filepath.Separator))
		for _, part := range parts {
			if part == ".git" {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}

		header, err := tar.FileInfoHeader(info, info.Name())
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)

		if err := tw.WriteHeader(header); err != nil {
			return err
		}

		if info.Mode().IsDir() {
			return nil
		}

		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()

		_, err = io.Copy(tw, file)
		return err
	})
}

// UntarGz extracts reader into destDir
func UntarGz(destDir string, reader io.Reader) error {
	gr, err := gzip.NewReader(reader)
	if err != nil {
		return err
	}
	defer gr.Close()

	tr := tar.NewReader(gr)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		// Clean path to prevent zip slip vulnerability
		cleanedPath := filepath.Clean(header.Name)
		if strings.HasPrefix(cleanedPath, "..") || strings.HasPrefix(cleanedPath, "/") {
			continue // skip insecure paths
		}

		target := filepath.Join(destDir, cleanedPath)

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			outFile, err := os.OpenFile(target, os.O_CREATE|os.O_RDWR|os.O_TRUNC, header.FileInfo().Mode())
			if err != nil {
				return err
			}
			if _, err := io.Copy(outFile, tr); err != nil {
				outFile.Close()
				return err
			}
			outFile.Close()
		}
	}
	return nil
}
