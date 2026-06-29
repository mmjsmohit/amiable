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

func Load() (*Config, error) {
	cfg := &Config{
		Port:              getSafeEnvVal("PORT", "8000"),
		DatabaseURL:       getSafeEnvVal("DATABASE_URL", ""),
		JWTSecret:         []byte(getSafeEnvVal("JWT_SECRET", "8000")),
		JWTExpiry:         time.Now().Add(time.Hour * 24),
		GatewayURL:        getSafeEnvVal("GATEWAY_URL", ""),
		WarmpoolName:      getSafeEnvVal("WARMPOOL_NAME", "react-agent-warm-pool"),
		Namespace:         getSafeEnvVal("NAMESPACE", "default"),
		S3BucketName:      getSafeEnvVal("S3_BUCKET_NAME", "amiable"),
		S3RegionName:      getSafeEnvVal("S3_REGION_NAME", ""),
		S3AccessKeyID:     getSafeEnvVal("S3_ACCESS_KEY_ID", "0d8ea166e131bc73c6851774178a8766"),
		S3SecretAccessKey: getSafeEnvVal("S3_SECRET_ACCESS_KEY", "95b7ede7d86d867685292ba848e17ca05f0799bb3b9f5feb192c6fbd2808e13e"),
		S3EndpointURL:     getSafeEnvVal("S3_ENDPOINT_URL", "amiable-cdn.mohittiwari.dev"),
		LLMProvider:       getSafeEnvVal("LLM_PROVIDER", ""),
		LLMAPIKey:         getSafeEnvVal("LLM_API_KEY", ""),
		LLMModelName:      getSafeEnvVal("LLM_MODEL_NAME", ""),
	}

	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}

	if cfg.JWTSecret == nil {
		return nil, fmt.Errorf("JWT_SECRET is required")
	}

	return cfg, nil
}

func getSafeEnvVal(val, def string) string {
	// Try getting the value from the os.GetEnv method
	secretVal := os.Getenv(val)
	if secretVal == "" {
		return def
	}
	return secretVal
}
