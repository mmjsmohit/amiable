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

	// R2 Config
	S3BucketName      string
	S3RegionName      string
	S3EndpointURL     string
	S3AccessKeyID     string
	S3SecretAccessKey string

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
//   - S3/R2 credentials are read from the environment only and default to empty
//     (S3_BUCKET_NAME is the exception, defaulting to "amiable"). They are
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
		S3BucketName:      getSafeEnvVal("S3_BUCKET_NAME", "amiable"),
		S3RegionName:      getSafeEnvVal("S3_REGION_NAME", ""),
		S3AccessKeyID:     getSafeEnvVal("S3_ACCESS_KEY_ID", ""),
		S3SecretAccessKey: getSafeEnvVal("S3_SECRET_ACCESS_KEY", ""),
		S3EndpointURL:     getSafeEnvVal("S3_ENDPOINT_URL", ""),
		LLMProvider:       getSafeEnvVal("LLM_PROVIDER", ""),
		LLMAPIKey:         getSafeEnvVal("LLM_API_KEY", ""),
		LLMModelName:      getSafeEnvVal("LLM_MODEL_NAME", ""),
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
