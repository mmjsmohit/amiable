package auth

import (
	"context"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestHashPasswordCheckPasswordRoundTrip(t *testing.T) {
	password := "S3cur3P@ssw0rd!"
	hash, err := HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword returned error: %v", err)
	}
	if hash == "" {
		t.Fatal("HashPassword returned empty hash")
	}
	if hash == password {
		t.Fatal("hash must not equal plaintext password")
	}

	if err := CheckPassword(hash, password); err != nil {
		t.Fatalf("CheckPassword should succeed for correct password, got: %v", err)
	}
}

func TestCheckPasswordWrongPasswordFails(t *testing.T) {
	hash, err := HashPassword("correct-password")
	if err != nil {
		t.Fatalf("HashPassword returned error: %v", err)
	}

	err = CheckPassword(hash, "wrong-password")
	if err == nil {
		t.Fatal("expected error for mismatched password, got nil")
	}
	if err != bcrypt.ErrMismatchedHashAndPassword {
		t.Fatalf("expected bcrypt.ErrMismatchedHashAndPassword, got: %v", err)
	}
}

func TestGenerateTokenValidateTokenRoundTrip(t *testing.T) {
	secret := []byte("test-secret-key")
	userID := "user-123"
	username := "alice"
	expiry := 1 * time.Hour

	tokenStr, err := GenerateToken(userID, username, secret, expiry)
	if err != nil {
		t.Fatalf("GenerateToken returned error: %v", err)
	}
	if tokenStr == "" {
		t.Fatal("GenerateToken returned empty token")
	}

	claims, err := ValidateToken(tokenStr, secret)
	if err != nil {
		t.Fatalf("ValidateToken returned error: %v", err)
	}

	if claims.UserID != userID {
		t.Errorf("UserID = %q, want %q", claims.UserID, userID)
	}
	if claims.Username != username {
		t.Errorf("Username = %q, want %q", claims.Username, username)
	}
	if claims.Subject != userID {
		t.Errorf("Subject = %q, want %q", claims.Subject, userID)
	}
	if claims.ExpiresAt == nil {
		t.Fatal("ExpiresAt should not be nil")
	}
	wantExpiry := time.Now().Add(expiry)
	diff := claims.ExpiresAt.Time.Sub(wantExpiry)
	if diff < -5*time.Second || diff > 5*time.Second {
		t.Errorf("ExpiresAt = %v, want approximately %v (diff %v)", claims.ExpiresAt.Time, wantExpiry, diff)
	}
}

func TestValidateTokenExpired(t *testing.T) {
	secret := []byte("test-secret-key")
	tokenStr, err := GenerateToken("user-123", "alice", secret, -1*time.Hour)
	if err != nil {
		t.Fatalf("GenerateToken returned error: %v", err)
	}

	_, err = ValidateToken(tokenStr, secret)
	if err == nil {
		t.Fatal("expected error for expired token, got nil")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "expired") {
		t.Errorf("expected error to mention expiration, got: %v", err)
	}
}

func TestValidateTokenTampered(t *testing.T) {
	secret := []byte("test-secret-key")
	tokenStr, err := GenerateToken("user-123", "alice", secret, 1*time.Hour)
	if err != nil {
		t.Fatalf("GenerateToken returned error: %v", err)
	}

	parts := strings.Split(tokenStr, ".")
	if len(parts) != 3 {
		t.Fatalf("expected JWT with 3 parts, got %d", len(parts))
	}

	// Tamper with the signature part. Note: base64url-encodes a 32-byte
	// HMAC-SHA256 signature into 43 characters, and the final character only
	// carries the last 2 (padding) bits of the final byte — flipping it can
	// decode to the exact same byte sequence and not actually tamper
	// anything. Flip a character earlier in the signature instead, which
	// always changes the decoded bytes and reliably invalidates the token.
	tamperedSig := parts[2]
	if len(tamperedSig) > 1 {
		idx := len(tamperedSig) - 2
		orig := tamperedSig[idx]
		replacement := byte('A')
		if orig == 'A' {
			replacement = 'B'
		}
		tamperedSig = tamperedSig[:idx] + string(replacement) + tamperedSig[idx+1:]
	}
	tamperedToken := parts[0] + "." + parts[1] + "." + tamperedSig

	_, err = ValidateToken(tamperedToken, secret)
	if err == nil {
		t.Fatal("expected error for tampered token, got nil")
	}
}

func TestValidateTokenWrongSecret(t *testing.T) {
	tokenStr, err := GenerateToken("user-123", "alice", []byte("secret-a"), 1*time.Hour)
	if err != nil {
		t.Fatalf("GenerateToken returned error: %v", err)
	}

	_, err = ValidateToken(tokenStr, []byte("secret-b"))
	if err == nil {
		t.Fatal("expected error for wrong secret, got nil")
	}
}

func TestSetUserIDContextGetUserIDFromContext(t *testing.T) {
	ctx := context.Background()
	ctx = SetUserIDContext(ctx, "user-456")

	userID, err := GetUserIDFromContext(ctx)
	if err != nil {
		t.Fatalf("GetUserIDFromContext returned error: %v", err)
	}
	if userID != "user-456" {
		t.Errorf("userID = %q, want %q", userID, "user-456")
	}
}

func TestGetUserIDFromContextMissing(t *testing.T) {
	ctx := context.Background()
	_, err := GetUserIDFromContext(ctx)
	if err == nil {
		t.Fatal("expected error when user ID is missing from context, got nil")
	}
}
