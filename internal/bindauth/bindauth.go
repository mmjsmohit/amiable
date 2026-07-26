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
//   - Signing the request (rather than replaying a secret) means the shared
//     secret never crosses the router, and binding the signature to a timestamp
//     bounds how long a captured request stays usable.
//
// What the signature covers, and why it is not just the body: the Sandbox Router
// picks its target from the X-Sandbox-ID / X-Sandbox-Namespace / X-Sandbox-Port
// headers, so signing only the body left those fields forgeable. A captured bind
// could be replayed with a different X-Sandbox-ID to point a second, unrelated
// warm sandbox at the same project — consuming pool members and handing out
// another copy of that project's workspace. The canonical input therefore
// includes the routing triple as well as the method and path, so the request is
// bound to exactly one sandbox and one endpoint.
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
	"net/http"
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

	// SandboxIDHeader, SandboxNamespaceHeader and SandboxPortHeader are the
	// Sandbox Router's routing triple, which the signature covers (see
	// Request). They are named here so the signing side and the verifying side
	// cannot drift on which headers they read.
	SandboxIDHeader        = "X-Sandbox-ID"
	SandboxNamespaceHeader = "X-Sandbox-Namespace"
	SandboxPortHeader      = "X-Sandbox-Port"

	// SchemeVersion is the first field of the canonical signing input, so the
	// scheme can be changed without a signature computed under the old rules
	// ever verifying under the new ones. A signer and verifier on different
	// versions simply fail to agree, which fails closed (401) rather than
	// ambiguously accepting a request whose fields were interpreted
	// differently on each side.
	SchemeVersion = "amiable-bind-v1"

	// MaxAge is how old a request's timestamp may be. It bounds how long a
	// captured bind request stays replayable.
	MaxAge = 5 * time.Minute

	// MaxFutureSkew is how far ahead of the verifier's clock a timestamp may
	// be. It is deliberately much tighter than MaxAge: the window is
	// [now-MaxAge, now+MaxFutureSkew], so a generous symmetric tolerance would
	// let a signer whose clock runs fast produce a request that stays valid for
	// MaxAge *plus* its lead, nearly doubling the intended replay bound. This
	// only has to absorb ordinary NTP drift between the primary backend and a
	// sandbox pod.
	MaxFutureSkew = 30 * time.Second
)

var (
	// ErrNoSecret means no shared secret is configured. Both signing and
	// verification treat this as fatal rather than degrading to "no auth".
	ErrNoSecret = errors.New("bind auth secret is not configured")

	// ErrMissingSignature means the request carried no signature headers at all.
	ErrMissingSignature = errors.New("bind request is not signed")

	// ErrBadTimestamp means the timestamp header was unparseable, too old, or
	// too far in the future.
	ErrBadTimestamp = errors.New("bind request timestamp is invalid or expired")

	// ErrBadSignature means the signature did not match the request.
	ErrBadSignature = errors.New("bind request signature does not match")
)

// Request is the part of a bind request, other than its body, that the
// signature covers. Every field is authenticated, so a captured signature
// cannot be re-aimed at another sandbox, port, or endpoint.
//
// SandboxID, Namespace and Port are the Sandbox Router's routing triple
// (X-Sandbox-ID / X-Sandbox-Namespace / X-Sandbox-Port). Because the router
// selects its target from exactly those headers, signing them means the sandbox
// the request is delivered to is the sandbox the signature was issued for:
// changing the header to re-aim the request also invalidates the signature.
type Request struct {
	Method    string
	Path      string
	SandboxID string
	Namespace string
	Port      string
}

// RequestFromHTTP extracts the signed fields from an HTTP request, so a signer
// and a verifier cannot disagree about which parts of the wire request the
// signature covers: both derive the Request from the same headers here rather
// than each assembling it by hand.
//
// The caller must set the routing headers before signing.
func RequestFromHTTP(r *http.Request) Request {
	return Request{
		Method:    r.Method,
		Path:      r.URL.Path,
		SandboxID: r.Header.Get(SandboxIDHeader),
		Namespace: r.Header.Get(SandboxNamespaceHeader),
		Port:      r.Header.Get(SandboxPortHeader),
	}
}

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

// Sign returns the timestamp and signature headers for req and body, using now
// as the signing time.
func (s *Signer) Sign(req Request, body []byte, now time.Time) (timestamp, signature string, err error) {
	if !s.Configured() {
		return "", "", ErrNoSecret
	}
	timestamp = strconv.FormatInt(now.Unix(), 10)
	return timestamp, sign(s.secret, req, timestamp, body), nil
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

// Verify checks that signature covers req and body and that timestamp is inside
// the accepted window ([now-MaxAge, now+MaxFutureSkew]).
func (v *Verifier) Verify(req Request, timestamp, signature string, body []byte, now time.Time) error {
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
	// age > 0 means the request was signed in the past.
	age := now.Sub(time.Unix(ts, 0))
	if age > MaxAge {
		return fmt.Errorf("%w: %s old, max age %s", ErrBadTimestamp, age, MaxAge)
	}
	if age < -MaxFutureSkew {
		return fmt.Errorf("%w: %s in the future, max skew %s", ErrBadTimestamp, -age, MaxFutureSkew)
	}

	// Compare the raw bytes in constant time. Decoding first means a
	// differently-cased but equivalent hex string still verifies, and keeps the
	// comparison length-independent.
	want, err := hex.DecodeString(sign(v.secret, req, timestamp, body))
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

// sign computes the signature over the canonical input built by canonicalString.
func sign(secret []byte, req Request, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(canonicalString(req, timestamp, body))
	return hex.EncodeToString(mac.Sum(nil))
}

// canonicalString builds the exact bytes that are MAC'd.
//
// Every field is length-prefixed ("<len>:<value>\n") rather than merely
// delimited, so no combination of field values can be re-partitioned into a
// different set of fields — a sandbox named "a" in namespace "b.c" cannot
// produce the same input as one named "a.b" in namespace "c". The body is
// hashed rather than included so the MAC input stays a fixed size, and the
// scheme version comes first so a version change can never collide with an
// older signature.
func canonicalString(req Request, timestamp string, body []byte) []byte {
	bodyHash := sha256.Sum256(body)
	fields := []string{
		SchemeVersion,
		req.Method,
		req.Path,
		req.SandboxID,
		req.Namespace,
		req.Port,
		timestamp,
		hex.EncodeToString(bodyHash[:]),
	}

	var out []byte
	for _, f := range fields {
		out = strconv.AppendInt(out, int64(len(f)), 10)
		out = append(out, ':')
		out = append(out, f...)
		out = append(out, '\n')
	}
	return out
}
