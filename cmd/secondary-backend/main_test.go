package main

import "testing"

// TestFirstEnv covers the S3 variable-name fallback: sandbox-template.yaml
// injects the canonical S3_BUCKET-style names, but the primary backend's older
// S3_BUCKET_NAME-style names are accepted too so one env file serves both.
func TestFirstEnv(t *testing.T) {
	t.Run("prefers the first key", func(t *testing.T) {
		t.Setenv("S3_BUCKET", "canonical")
		t.Setenv("S3_BUCKET_NAME", "legacy")
		if got := firstEnv("S3_BUCKET", "S3_BUCKET_NAME"); got != "canonical" {
			t.Fatalf("firstEnv = %q, want %q", got, "canonical")
		}
	})

	t.Run("falls back to the legacy key", func(t *testing.T) {
		t.Setenv("S3_BUCKET", "")
		t.Setenv("S3_BUCKET_NAME", "legacy")
		if got := firstEnv("S3_BUCKET", "S3_BUCKET_NAME"); got != "legacy" {
			t.Fatalf("firstEnv = %q, want %q", got, "legacy")
		}
	})

	t.Run("empty when nothing is set", func(t *testing.T) {
		t.Setenv("S3_BUCKET", "")
		t.Setenv("S3_BUCKET_NAME", "")
		if got := firstEnv("S3_BUCKET", "S3_BUCKET_NAME"); got != "" {
			t.Fatalf("firstEnv = %q, want empty", got)
		}
	})
}
