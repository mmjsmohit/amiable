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
