package config

import (
	"fmt"
	"os"
	"time"
)

type Config struct {
	Port        string
	DatabaseURL string

	// JWT Related Config
	JWTSecret []byte
	JWTExpiry time.Time

	// K8S Config
	GatewayURL   string
	WarmpoolName string
	Namespace    string

	// SandboxBindSecret is the shared secret used to sign project-bind requests
	// (POST /api/v1/project) sent to a claimed sandbox. The sandbox verifies the
	// signature with the same secret, which is what stops anyone who can reach
	// the unauthenticated Sandbox Router from binding a warm sandbox to somebody
	// else's project. Empty means bind requests cannot be signed, so
	// provisioning fails closed rather than sending anonymous binds.
	SandboxBindSecret string

	// S3 / R2 Config
	S3BucketName      string
	S3RegionName      string
	S3EndpointURL     string
	S3AccessKeyID     string
	S3SecretAccessKey string

	// FrontendURL is the browser origin(s) allowed to call this API
	// cross-origin, comma-separated. Empty means "allow any origin", the
	// development default.
	FrontendURL string

	// LLM Stuff
	LLMProvider  string
	LLMAPIKey    string
	LLMModelName string
}

// Load builds the Config from the process environment.
//
// Notes:
//   - WARM_POOL_NAME is the documented variable name; WARMPOOL_NAME is kept as a
//     deprecated alias.
//   - S3/R2 settings use the same names as the SandboxTemplate and the secondary
//     backend (S3_BUCKET, S3_REGION, S3_ENDPOINT, S3_ACCESS_KEY,
//     S3_SECRET_KEY). The primary backend originally read a different set
//     (S3_BUCKET_NAME, S3_REGION_NAME, S3_ENDPOINT_URL, S3_ACCESS_KEY_ID,
//     S3_SECRET_ACCESS_KEY), so those are still honoured as deprecated
//     fallbacks and existing deployments keep working; the canonical name wins
//     when both are set.
//   - SANDBOX_BIND_SECRET is not required here, because sandbox provisioning is
//     optional at runtime (local mode runs without a sandbox client at all).
//     It is enforced where it matters instead: binding a project to a sandbox
//     fails closed when the secret is unset, so an unconfigured deployment
//     cannot fall back to sending unauthenticated bind requests.
//   - S3/R2 credentials are read from the environment only and default to empty
//     (the bucket is the exception, defaulting to "amiable"). They are
//     intentionally not required here, because S3 is optional at runtime — the
//     S3 client is only built when a bucket is configured.
func Load() (*Config, error) {
	cfg := &Config{
		Port:              getSafeEnvVal("PORT", "8000"),
		DatabaseURL:       getSafeEnvVal("DATABASE_URL", ""),
		JWTSecret:         []byte(getSafeEnvVal("JWT_SECRET", "")),
		JWTExpiry:         time.Now().Add(time.Hour * 24),
		GatewayURL:        getSafeEnvVal("GATEWAY_URL", ""),
		WarmpoolName:      firstSafeEnvVal("react-agent-warm-pool", "WARM_POOL_NAME", "WARMPOOL_NAME"),
		Namespace:         getSafeEnvVal("NAMESPACE", "default"),
		SandboxBindSecret: getSafeEnvVal("SANDBOX_BIND_SECRET", ""),
		S3BucketName:      firstSafeEnvVal("amiable", "S3_BUCKET", "S3_BUCKET_NAME"),
		S3RegionName:      firstSafeEnvVal("", "S3_REGION", "S3_REGION_NAME"),
		S3AccessKeyID:     firstSafeEnvVal("", "S3_ACCESS_KEY", "S3_ACCESS_KEY_ID"),
		S3SecretAccessKey: firstSafeEnvVal("", "S3_SECRET_KEY", "S3_SECRET_ACCESS_KEY"),
		S3EndpointURL:     firstSafeEnvVal("", "S3_ENDPOINT", "S3_ENDPOINT_URL"),
		LLMProvider:       getSafeEnvVal("LLM_PROVIDER", ""),
		LLMAPIKey:         getSafeEnvVal("LLM_API_KEY", ""),
		LLMModelName:      getSafeEnvVal("LLM_MODEL_NAME", ""),
		FrontendURL:       getSafeEnvVal("FRONTEND_URL", ""),
	}

	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}

	if len(cfg.JWTSecret) == 0 {
		return nil, fmt.Errorf("JWT_SECRET is required")
	}

	return cfg, nil
}

func getSafeEnvVal(key, def string) string {
	secretVal := os.Getenv(key)
	if secretVal == "" {
		return def
	}
	return secretVal
}

// firstSafeEnvVal returns the value of the first non-empty variable in keys,
// which are listed in order of preference, or def if none is set.
func firstSafeEnvVal(def string, keys ...string) string {
	for _, key := range keys {
		if val := os.Getenv(key); val != "" {
			return val
		}
	}
	return def
}
