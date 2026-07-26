package bindauth

import (
	"errors"
	"testing"
	"time"
)

const testSecret = "test-bind-secret-0123456789"

// testRequest is the routing/endpoint context a real bind carries.
func testRequest() Request {
	return Request{
		Method:    "POST",
		Path:      "/api/v1/project",
		SandboxID: "sb-warm-1",
		Namespace: "default",
		Port:      "5000",
	}
}

func TestSignAndVerifyRoundTrip(t *testing.T) {
	signer := NewSigner(testSecret)
	verifier := NewVerifier(testSecret)
	req := testRequest()
	body := []byte(`{"project_id":"proj-1"}`)
	now := time.Unix(1_700_000_000, 0)

	ts, sig, err := signer.Sign(req, body, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}
	if ts == "" || sig == "" {
		t.Fatalf("Sign() returned empty headers: ts=%q sig=%q", ts, sig)
	}
	if err := verifier.Verify(req, ts, sig, body, now); err != nil {
		t.Fatalf("Verify() error = %v, want nil", err)
	}
}

// TestVerifyFailsClosedWithoutSecret is the load-bearing case: a sandbox
// deployed without the shared secret must reject every bind rather than
// accepting anonymous ones.
func TestVerifyFailsClosedWithoutSecret(t *testing.T) {
	req := testRequest()
	body := []byte(`{"project_id":"proj-1"}`)
	now := time.Unix(1_700_000_000, 0)

	// A correctly signed request still fails when the verifier has no secret.
	ts, sig, err := NewSigner(testSecret).Sign(req, body, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}
	if err := NewVerifier("").Verify(req, ts, sig, body, now); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("Verify() with no secret = %v, want ErrNoSecret", err)
	}
	// And an unsigned request certainly does.
	if err := NewVerifier("").Verify(req, "", "", body, now); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("Verify() unsigned with no secret = %v, want ErrNoSecret", err)
	}
}

func TestSignFailsClosedWithoutSecret(t *testing.T) {
	if _, _, err := NewSigner("").Sign(testRequest(), []byte("{}"), time.Now()); !errors.Is(err, ErrNoSecret) {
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
	req := testRequest()
	body := []byte(`{"project_id":"proj-1"}`)
	now := time.Unix(1_700_000_000, 0)
	signer := NewSigner(testSecret)
	verifier := NewVerifier(testSecret)

	goodTS, goodSig, err := signer.Sign(req, body, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}

	// A signature produced with a different secret must not verify.
	_, wrongSecretSig, err := NewSigner("some-other-secret").Sign(req, body, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}

	// A signature for a different project must not verify against this body:
	// this is the impersonation attempt the scheme exists to stop.
	otherBody := []byte(`{"project_id":"victim-project"}`)
	_, otherBodySig, err := signer.Sign(req, otherBody, now)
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
		{"expired timestamp", goodTS, goodSig, body, now.Add(MaxAge + time.Second), ErrBadTimestamp},
		{"future timestamp", goodTS, goodSig, body, now.Add(-MaxFutureSkew - time.Second), ErrBadTimestamp},
		{"signature from another secret", goodTS, wrongSecretSig, body, now, ErrBadSignature},
		{"signature for another body", goodTS, otherBodySig, body, now, ErrBadSignature},
		{"tampered body", goodTS, goodSig, otherBody, now, ErrBadSignature},
		{"signature not hex", goodTS, "zzzz", body, now, ErrBadSignature},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := verifier.Verify(req, tc.timestamp, tc.signature, tc.body, tc.at)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Verify() = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestVerifyRejectsReaimedRequests is the reason the routing triple is signed.
// Capturing one legitimate bind and replaying it with a different X-Sandbox-ID
// used to bind a second, unrelated warm sandbox to the same project — burning a
// pool member and handing out another copy of that project's workspace.
func TestVerifyRejectsReaimedRequests(t *testing.T) {
	signed := testRequest()
	body := []byte(`{"project_id":"proj-1"}`)
	now := time.Unix(1_700_000_000, 0)

	ts, sig, err := NewSigner(testSecret).Sign(signed, body, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}
	verifier := NewVerifier(testSecret)

	tests := []struct {
		name    string
		mutate  func(Request) Request
		wantErr error
	}{
		{"another sandbox", func(r Request) Request { r.SandboxID = "sb-warm-2"; return r }, ErrBadSignature},
		{"another namespace", func(r Request) Request { r.Namespace = "other-ns"; return r }, ErrBadSignature},
		{"another port", func(r Request) Request { r.Port = "3000"; return r }, ErrBadSignature},
		{"another path", func(r Request) Request { r.Path = "/api/v1/conversation"; return r }, ErrBadSignature},
		{"another method", func(r Request) Request { r.Method = "PUT"; return r }, ErrBadSignature},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := verifier.Verify(tc.mutate(signed), ts, sig, body, now); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Verify() re-aimed = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestCanonicalStringIsUnambiguous checks that field values cannot be shuffled
// across field boundaries to produce the same MAC input. Length-prefixing is
// what buys this; plain delimiters would not.
func TestCanonicalStringIsUnambiguous(t *testing.T) {
	body := []byte("{}")
	ts := "1700000000"

	a := Request{Method: "POST", Path: "/api/v1/project", SandboxID: "a", Namespace: "b.c", Port: "5000"}
	b := Request{Method: "POST", Path: "/api/v1/project", SandboxID: "a.b", Namespace: "c", Port: "5000"}

	if string(canonicalString(a, ts, body)) == string(canonicalString(b, ts, body)) {
		t.Fatal("canonicalString() collided for two different requests")
	}

	// The version prefix must be part of the input, so a future scheme cannot
	// collide with a v1 signature.
	if got := string(canonicalString(a, ts, body)); got[:len(SchemeVersion)+3] != "15:"+SchemeVersion {
		t.Fatalf("canonicalString() does not start with the length-prefixed version, got %q", got[:20])
	}
}

// TestVerifyAcceptsClockSkewWithinBounds keeps the window usable for real pods,
// whose clocks are never exactly the primary backend's.
func TestVerifyAcceptsClockSkewWithinBounds(t *testing.T) {
	req := testRequest()
	body := []byte(`{"project_id":"proj-1"}`)
	now := time.Unix(1_700_000_000, 0)
	ts, sig, err := NewSigner(testSecret).Sign(req, body, now)
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}
	verifier := NewVerifier(testSecret)

	// Negative skew = the verifier's clock is behind the signer's.
	for _, skew := range []time.Duration{
		-MaxFutureSkew + time.Second,
		-time.Second,
		0,
		time.Minute,
		MaxAge - time.Second,
	} {
		if err := verifier.Verify(req, ts, sig, body, now.Add(skew)); err != nil {
			t.Fatalf("Verify() at skew %s = %v, want nil", skew, err)
		}
	}
}

// TestFutureSkewIsTighterThanMaxAge is the property that keeps the replay window
// from nearly doubling: with a symmetric tolerance, a signer whose clock ran
// MaxAge fast produced requests valid for almost 2*MaxAge.
func TestFutureSkewIsTighterThanMaxAge(t *testing.T) {
	if MaxFutureSkew >= MaxAge {
		t.Fatalf("MaxFutureSkew (%s) must be much smaller than MaxAge (%s)", MaxFutureSkew, MaxAge)
	}

	req := testRequest()
	body := []byte("{}")
	now := time.Unix(1_700_000_000, 0)

	// A signer one minute ahead of the verifier is already outside the future
	// window, so it cannot buy itself an extra minute of validity.
	ts, sig, err := NewSigner(testSecret).Sign(req, body, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("Sign() error = %v", err)
	}
	if err := NewVerifier(testSecret).Verify(req, ts, sig, body, now); !errors.Is(err, ErrBadTimestamp) {
		t.Fatalf("Verify() of a request signed 1m ahead = %v, want ErrBadTimestamp", err)
	}
}
