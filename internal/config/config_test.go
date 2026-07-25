package config

import (
	"strings"
	"testing"
)

// setRequiredEnv sets the minimum env needed for Load() to succeed.
func setRequiredEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://amiable:amiable@localhost:5432/amiable?sslmode=disable")
	t.Setenv("JWT_SECRET", "test-jwt-secret")
}

func TestLoadRequiredEnvVars(t *testing.T) {
	tests := []struct {
		name    string
		unset   string
		wantMsg string
	}{
		{name: "missing database url", unset: "DATABASE_URL", wantMsg: "DATABASE_URL"},
		{name: "missing jwt secret", unset: "JWT_SECRET", wantMsg: "JWT_SECRET"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredEnv(t)
			t.Setenv(tc.unset, "")

			_, err := Load()
			if err == nil {
				t.Fatalf("expected error when %s is unset, got nil", tc.unset)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("error should mention %s, got: %v", tc.wantMsg, err)
			}
		})
	}
}

// TestLoadReturnsNoHardcodedCredentialDefaults guards against re-introducing
// baked-in R2/S3 credentials: with the env unset these must come back empty.
func TestLoadReturnsNoHardcodedCredentialDefaults(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("S3_ACCESS_KEY_ID", "")
	t.Setenv("S3_SECRET_ACCESS_KEY", "")
	t.Setenv("S3_ENDPOINT_URL", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}

	fields := map[string]string{
		"S3AccessKeyID":     cfg.S3AccessKeyID,
		"S3SecretAccessKey": cfg.S3SecretAccessKey,
		"S3EndpointURL":     cfg.S3EndpointURL,
	}
	for name, got := range fields {
		if got != "" {
			t.Errorf("%s should default to empty, got %q", name, got)
		}
	}
}

func TestLoadWarmPoolNameEnvPrecedence(t *testing.T) {
	tests := []struct {
		name         string
		warmPoolName string // WARM_POOL_NAME (preferred)
		warmpoolName string // WARMPOOL_NAME (deprecated alias)
		want         string
	}{
		{name: "default", want: "react-agent-warm-pool"},
		{name: "alias honoured", warmpoolName: "from-alias", want: "from-alias"},
		{name: "preferred wins over alias", warmPoolName: "wins", warmpoolName: "loses", want: "wins"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredEnv(t)
			t.Setenv("WARM_POOL_NAME", tc.warmPoolName)
			t.Setenv("WARMPOOL_NAME", tc.warmpoolName)

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() returned error: %v", err)
			}
			if cfg.WarmpoolName != tc.want {
				t.Errorf("WarmpoolName = %q, want %q", cfg.WarmpoolName, tc.want)
			}
		})
	}
}

// TestLoadS3EnvNamePrecedence covers the S3 variable-name standardization: the
// primary backend used to read S3_BUCKET_NAME / S3_REGION_NAME / S3_ENDPOINT_URL
// / S3_ACCESS_KEY_ID / S3_SECRET_ACCESS_KEY while the SandboxTemplate and the
// secondary backend supplied S3_BUCKET / S3_REGION / S3_ENDPOINT /
// S3_ACCESS_KEY / S3_SECRET_KEY, so the primary backend silently ran without S3.
// The SandboxTemplate names are now canonical, with the old names kept as
// fallbacks so existing deployments keep working.
func TestLoadS3EnvNamePrecedence(t *testing.T) {
	// clearS3Env blanks every S3 variable so a subtest only sets what it means to.
	clearS3Env := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"S3_BUCKET", "S3_BUCKET_NAME",
			"S3_REGION", "S3_REGION_NAME",
			"S3_ENDPOINT", "S3_ENDPOINT_URL",
			"S3_ACCESS_KEY", "S3_ACCESS_KEY_ID",
			"S3_SECRET_KEY", "S3_SECRET_ACCESS_KEY",
		} {
			t.Setenv(k, "")
		}
	}

	tests := []struct {
		name string
		env  map[string]string
		want map[string]func(*Config) string
		vals map[string]string
	}{
		{
			name: "canonical SandboxTemplate names are honoured",
			env: map[string]string{
				"S3_BUCKET":     "canonical-bucket",
				"S3_REGION":     "canonical-region",
				"S3_ENDPOINT":   "https://canonical.endpoint",
				"S3_ACCESS_KEY": "canonical-access",
				"S3_SECRET_KEY": "canonical-secret",
			},
			vals: map[string]string{
				"bucket": "canonical-bucket", "region": "canonical-region",
				"endpoint": "https://canonical.endpoint",
				"access":   "canonical-access", "secret": "canonical-secret",
			},
		},
		{
			name: "legacy names still work as fallbacks",
			env: map[string]string{
				"S3_BUCKET_NAME":       "legacy-bucket",
				"S3_REGION_NAME":       "legacy-region",
				"S3_ENDPOINT_URL":      "https://legacy.endpoint",
				"S3_ACCESS_KEY_ID":     "legacy-access",
				"S3_SECRET_ACCESS_KEY": "legacy-secret",
			},
			vals: map[string]string{
				"bucket": "legacy-bucket", "region": "legacy-region",
				"endpoint": "https://legacy.endpoint",
				"access":   "legacy-access", "secret": "legacy-secret",
			},
		},
		{
			name: "canonical wins when both are set",
			env: map[string]string{
				"S3_BUCKET": "canonical-bucket", "S3_BUCKET_NAME": "legacy-bucket",
				"S3_REGION": "canonical-region", "S3_REGION_NAME": "legacy-region",
				"S3_ENDPOINT": "https://canonical.endpoint", "S3_ENDPOINT_URL": "https://legacy.endpoint",
				"S3_ACCESS_KEY": "canonical-access", "S3_ACCESS_KEY_ID": "legacy-access",
				"S3_SECRET_KEY": "canonical-secret", "S3_SECRET_ACCESS_KEY": "legacy-secret",
			},
			vals: map[string]string{
				"bucket": "canonical-bucket", "region": "canonical-region",
				"endpoint": "https://canonical.endpoint",
				"access":   "canonical-access", "secret": "canonical-secret",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredEnv(t)
			clearS3Env(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() returned error: %v", err)
			}

			got := map[string]string{
				"bucket":   cfg.S3BucketName,
				"region":   cfg.S3RegionName,
				"endpoint": cfg.S3EndpointURL,
				"access":   cfg.S3AccessKeyID,
				"secret":   cfg.S3SecretAccessKey,
			}
			for field, want := range tc.vals {
				if got[field] != want {
					t.Errorf("%s = %q, want %q", field, got[field], want)
				}
			}
		})
	}
}

// TestLoadS3BucketDefault documents that the bucket keeps its "amiable" default
// when neither name is set (the other S3 fields default to empty).
func TestLoadS3BucketDefault(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("S3_BUCKET", "")
	t.Setenv("S3_BUCKET_NAME", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned error: %v", err)
	}
	if cfg.S3BucketName != "amiable" {
		t.Errorf("S3BucketName = %q, want %q", cfg.S3BucketName, "amiable")
	}
}

// TestLoadFrontendURL covers the CORS allow-list source: unset means the
// permissive development default, set means a restricted allow-list.
func TestLoadFrontendURL(t *testing.T) {
	tests := []struct {
		name        string
		frontendURL string
		want        string
	}{
		{name: "unset defaults to empty (permissive dev mode)", frontendURL: "", want: ""},
		{name: "single origin", frontendURL: "https://amiable.dev", want: "https://amiable.dev"},
		{
			name:        "multiple origins are passed through verbatim",
			frontendURL: "https://amiable.dev,https://preview.amiable.dev",
			want:        "https://amiable.dev,https://preview.amiable.dev",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredEnv(t)
			t.Setenv("FRONTEND_URL", tc.frontendURL)

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() returned error: %v", err)
			}
			if cfg.FrontendURL != tc.want {
				t.Errorf("FrontendURL = %q, want %q", cfg.FrontendURL, tc.want)
			}
		})
	}
}
