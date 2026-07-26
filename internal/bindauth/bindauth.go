// Package bindauth implements the shared-secret signing scheme that
// authenticates a project-bind request (POST /api/v1/project) between the
// Primary Backend and a sandbox's agent API.
//
// Why a signature and not a bearer token:
//
//   - The Sandbox Router is an unauthenticated public LoadBalancer proxy, and it
//     strips the Authorization header before forwarding to a sandbox, so a
//     bearer credential in that header would never arrive.
//   - Binding is the one operation that decides which project's S3 workspace a
//     sandbox rehydrates. An attacker who can guess a warm sandbox name must not
//     be able to point it at somebody else's project, so the sandbox has to
//     authenticate the caller rather than trust reachability.
//   - Signing the body (rather than replaying a secret) means the shared secret
//     never crosses the router, and binding the signature to a timestamp bounds
//     how long a captured request stays usable.
//
// Both sides must be configured with the same secret. A missing secret fails
// closed: signing refuses to produce a signature and verification rejects every
// request, so an unconfigured deployment cannot silently accept anonymous binds.
package bindauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"
)

const (
	// TimestampHeader carries the unix-second timestamp the signature covers.
	TimestampHeader = "X-Amiable-Bind-Timestamp"

	// SignatureHeader carries the hex-encoded HMAC-SHA256 signature.
	//
	// Deliberately not Authorization: the Sandbox Router deletes that header
	// before proxying to the sandbox.
	SignatureHeader = "X-Amiable-Bind-Signature"

	// MaxSkew is how far a request's timestamp may be from the verifier's clock.
	// It bounds the replay window for a captured bind request while tolerating
	// ordinary clock drift between the primary backend and a sandbox pod.
	MaxSkew = 5 * time.Minute
)

var (
	// ErrNoSecret means no shared secret is configured. Both signing and
	// verification treat this as fatal rather than degrading to "no auth".
	ErrNoSecret = errors.New("bind auth secret is not configured")

	// ErrMissingSignature means the request carried no signature headers at all.
	ErrMissingSignature = errors.New("bind request is not signed")

	// ErrBadTimestamp means the timestamp header was unparseable or outside MaxSkew.
	ErrBadTimestamp = errors.New("bind request timestamp is invalid or expired")

	// ErrBadSignature means the signature did not match the body.
	ErrBadSignature = errors.New("bind request signature does not match")
)

// Signer produces signatures for outgoing bind requests.
type Signer struct {
	secret []byte
}

// NewSigner returns a Signer for secret. An empty secret yields a Signer whose
// Sign always fails, so a misconfigured caller reports an error instead of
// sending an unauthenticated bind.
func NewSigner(secret string) *Signer {
	return &Signer{secret: []byte(secret)}
}

// Configured reports whether a secret is present.
func (s *Signer) Configured() bool { return s != nil && len(s.secret) > 0 }

// Sign returns the timestamp and signature headers for body, using now as the
// signing time.
func (s *Signer) Sign(body []byte, now time.Time) (timestamp, signature string, err error) {
	if !s.Configured() {
		return "", "", ErrNoSecret
	}
	timestamp = strconv.FormatInt(now.Unix(), 10)
	return timestamp, sign(s.secret, timestamp, body), nil
}

// Verifier authenticates incoming bind requests.
type Verifier struct {
	secret []byte
}

// NewVerifier returns a Verifier for secret. An empty secret yields a Verifier
// that rejects every request with ErrNoSecret — the fail-closed default, so a
// sandbox that was deployed without the secret cannot be bound by anyone.
func NewVerifier(secret string) *Verifier {
	return &Verifier{secret: []byte(secret)}
}

// Configured reports whether a secret is present.
func (v *Verifier) Configured() bool { return v != nil && len(v.secret) > 0 }

// Verify checks that signature covers body and that timestamp is within MaxSkew
// of now.
func (v *Verifier) Verify(timestamp, signature string, body []byte, now time.Time) error {
	if !v.Configured() {
		return ErrNoSecret
	}
	if timestamp == "" || signature == "" {
		return ErrMissingSignature
	}

	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: %q", ErrBadTimestamp, timestamp)
	}
	if skew := now.Sub(time.Unix(ts, 0)); skew > MaxSkew || skew < -MaxSkew {
		return fmt.Errorf("%w: %s off", ErrBadTimestamp, skew)
	}

	// Compare the raw bytes in constant time. Decoding first means a
	// differently-cased but equivalent hex string still verifies, and keeps the
	// comparison length-independent.
	want, err := hex.DecodeString(sign(v.secret, timestamp, body))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBadSignature, err)
	}
	got, err := hex.DecodeString(signature)
	if err != nil {
		return fmt.Errorf("%w: not hex", ErrBadSignature)
	}
	if !hmac.Equal(want, got) {
		return ErrBadSignature
	}
	return nil
}

// sign computes the signature over the canonical string
// "<timestamp>.<sha256(body)>". Hashing the body first keeps the MAC input a
// fixed size regardless of payload, and including the timestamp binds the
// signature to a moment in time so it cannot be replayed indefinitely.
func sign(secret []byte, timestamp string, body []byte) string {
	bodyHash := sha256.Sum256(body)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write([]byte(hex.EncodeToString(bodyHash[:])))
	return hex.EncodeToString(mac.Sum(nil))
}
