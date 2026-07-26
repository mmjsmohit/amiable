package bindauth

import (
	"errors"
	"testing"
	"time"
)

const testSecret = "test-bind-secret-0123456789"

func TestSignAndVerifyRoundTrip(t *testing.T) {
	signer := NewSigner(testSecret)
	verifier := NewVerifier(testSecret)
	body := []byte(`{"project_id":"proj-1"}`)
	now := time.Unix(1_700_000_000, 0)

	ts, sig, err := signer.Sign(body, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}
	if ts == "" || sig == "" {
		t.Fatalf("Sign() returned empty headers: ts=%q sig=%q", ts, sig)
	}
	if err := verifier.Verify(ts, sig, body, now); err != nil {
		t.Fatalf("Verify() error = %v, want nil", err)
	}
}

// TestVerifyFailsClosedWithoutSecret is the load-bearing case: a sandbox
// deployed without the shared secret must reject every bind rather than
// accepting anonymous ones.
func TestVerifyFailsClosedWithoutSecret(t *testing.T) {
	body := []byte(`{"project_id":"proj-1"}`)
	now := time.Unix(1_700_000_000, 0)

	// A correctly signed request still fails when the verifier has no secret.
	ts, sig, err := NewSigner(testSecret).Sign(body, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}
	if err := NewVerifier("").Verify(ts, sig, body, now); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("Verify() with no secret = %v, want ErrNoSecret", err)
	}
	// And an unsigned request certainly does.
	if err := NewVerifier("").Verify("", "", body, now); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("Verify() unsigned with no secret = %v, want ErrNoSecret", err)
	}
}

func TestSignFailsClosedWithoutSecret(t *testing.T) {
	if _, _, err := NewSigner("").Sign([]byte("{}"), time.Now()); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("Sign() with no secret = %v, want ErrNoSecret", err)
	}
	if NewSigner("").Configured() {
		t.Fatal("Configured() = true for an empty secret")
	}
	if !NewSigner(testSecret).Configured() {
		t.Fatal("Configured() = false for a non-empty secret")
	}
}

func TestVerifyRejectsBadRequests(t *testing.T) {
	body := []byte(`{"project_id":"proj-1"}`)
	now := time.Unix(1_700_000_000, 0)
	signer := NewSigner(testSecret)
	verifier := NewVerifier(testSecret)

	goodTS, goodSig, err := signer.Sign(body, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}

	// A signature produced with a different secret must not verify.
	_, wrongSecretSig, err := NewSigner("some-other-secret").Sign(body, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}

	// A signature for a different project must not verify against this body:
	// this is the impersonation attempt the scheme exists to stop.
	otherBody := []byte(`{"project_id":"victim-project"}`)
	_, otherBodySig, err := signer.Sign(otherBody, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}

	tests := []struct {
		name      string
		timestamp string
		signature string
		body      []byte
		at        time.Time
		want      error
	}{
		{"unsigned", "", "", body, now, ErrMissingSignature},
		{"missing signature header", goodTS, "", body, now, ErrMissingSignature},
		{"missing timestamp header", "", goodSig, body, now, ErrMissingSignature},
		{"non numeric timestamp", "not-a-number", goodSig, body, now, ErrBadTimestamp},
		{"expired timestamp", goodTS, goodSig, body, now.Add(MaxSkew + time.Second), ErrBadTimestamp},
		{"future timestamp", goodTS, goodSig, body, now.Add(-MaxSkew - time.Second), ErrBadTimestamp},
		{"signature from another secret", goodTS, wrongSecretSig, body, now, ErrBadSignature},
		{"signature for another body", goodTS, otherBodySig, body, now, ErrBadSignature},
		{"tampered body", goodTS, goodSig, otherBody, now, ErrBadSignature},
		{"signature not hex", goodTS, "zzzz", body, now, ErrBadSignature},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := verifier.Verify(tc.timestamp, tc.signature, tc.body, tc.at)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Verify() = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestVerifyAcceptsClockSkewWithinBounds keeps the window usable for real pods,
// whose clocks are never exactly the primary backend's.
func TestVerifyAcceptsClockSkewWithinBounds(t *testing.T) {
	body := []byte(`{"project_id":"proj-1"}`)
	now := time.Unix(1_700_000_000, 0)
	ts, sig, err := NewSigner(testSecret).Sign(body, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}
	verifier := NewVerifier(testSecret)

	for _, skew := range []time.Duration{-MaxSkew + time.Second, -time.Minute, 0, time.Minute, MaxSkew - time.Second} {
		if err := verifier.Verify(ts, sig, body, now.Add(skew)); err != nil {
			t.Fatalf("Verify() at skew %s = %v, want nil", skew, err)
		}
	}
}
