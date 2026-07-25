package s3

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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

// DeleteWorkspace removes the workspace tarball (and any related objects)
// from S3 for the given projectID. Returns nil if the object does not exist.
func (c *Client) DeleteWorkspace(ctx context.Context, projectID string) error {
	key := fmt.Sprintf("projects/%s/workspace.tar.gz", projectID)
	_, err := c.s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: &c.bucket,
		Key:    &key,
	})
	if err != nil {
		// Don't treat "not found" as an error — the object is already absent.
		if strings.Contains(err.Error(), "NotFound") || strings.Contains(err.Error(), "NoSuchKey") || strings.Contains(err.Error(), "404") {
			return nil
		}
		return fmt.Errorf("failed to delete workspace from S3: %w", err)
	}
	return nil
}

// WorkspaceExists checks if the workspace tarball exists in S3 for the given projectID
func (c *Client) WorkspaceExists(ctx context.Context, projectID string) (bool, error) {
	key := fmt.Sprintf("projects/%s/workspace.tar.gz", projectID)
	_, err := c.s3Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: &c.bucket,
		Key:    &key,
	})
	if err != nil {
		// A common check for not found errors is checking the HTTP status or the error type
		// If error contains "NotFound" or "404" or "NoSuchKey", it doesn't exist
		if strings.Contains(err.Error(), "NotFound") || strings.Contains(err.Error(), "NoSuchKey") || strings.Contains(err.Error(), "404") {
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
