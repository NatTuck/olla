package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Session cookie name. When the cookie is Secure the __Host- prefix is used:
// browsers then refuse a cookie that was not set over HTTPS with Path=/ and no
// Domain, which is exactly the hardening wanted for an operator session.
const (
	SessionCookieName       = "olla_ui_session"
	SecureSessionCookieName = "__Host-olla_ui_session"
	// SessionCookiePath must be "/" whenever the __Host- name is used: RFC
	// 6265bis requires Path=/ for a __Host- cookie, and browsers (and curl)
	// silently drop one that does not comply. A wider path costs nothing here -
	// the gate is server-side, and Cookie is stripped before any request reaches
	// an upstream backend - whereas a rejected cookie makes the documented
	// secure_cookie:true login impossible.
	SessionCookiePath = "/"
)

// SessionTTLDefault is how long a login lasts when config does not say.
const SessionTTLDefault = 12 * time.Hour

// Session is the payload of a signed session cookie.
type Session struct {
	Subject string
	Issued  time.Time
	Expires time.Time
}

// SessionSigner issues and verifies HMAC-SHA256 session cookies.
//
// The cookie is stateless: value = base64url(subject|iat|exp|v) + "." +
// base64url(hmac). There is no server-side session store, so "log everyone out"
// is done by rotating the secret. Expiry is absolute; a session is not extended
// by activity, so a stolen cookie has a bounded life.
type SessionSigner struct {
	secret []byte
	ttl    time.Duration
	now    func() time.Time
}

// NewSessionSigner builds a signer. The secret must be at least 32 bytes: a
// short secret is a forgeable session, so this is an error rather than a warning.
func NewSessionSigner(secret []byte, ttl time.Duration) (*SessionSigner, error) {
	if len(secret) < 32 {
		return nil, fmt.Errorf("auth: session secret must be at least 32 bytes, got %d", len(secret))
	}
	if ttl <= 0 {
		ttl = SessionTTLDefault
	}
	return &SessionSigner{secret: append([]byte(nil), secret...), ttl: ttl, now: time.Now}, nil
}

// NewSessionSignerFromConfig resolves the secret from inline config or a file.
func NewSessionSignerFromConfig(secret, secretFile string, ttl time.Duration) (*SessionSigner, error) {
	if secret == "" && secretFile == "" {
		return nil, errors.New("auth: dashboard.auth needs session_secret or session_secret_file")
	}
	if secret != "" && secretFile != "" {
		return nil, errors.New("auth: set only one of dashboard.auth.session_secret and session_secret_file")
	}
	if secretFile != "" {
		data, err := os.ReadFile(secretFile)
		if err != nil {
			return nil, fmt.Errorf("auth: read session secret file: %w", err)
		}
		secret = strings.TrimSpace(string(data))
	}
	return NewSessionSigner([]byte(secret), ttl)
}

// TTL reports the configured session lifetime.
func (s *SessionSigner) TTL() time.Duration { return s.ttl }

// Issue returns a fresh cookie value for subject.
func (s *SessionSigner) Issue(subject string) (string, error) {
	if subject == "" {
		return "", errors.New("auth: session subject must not be empty")
	}
	now := s.now().UTC()
	payload := fmt.Sprintf("%s|%d|%d|1", subject, now.Unix(), now.Add(s.ttl).Unix())
	encoded := base64.RawURLEncoding.EncodeToString([]byte(payload))
	return encoded + "." + base64.RawURLEncoding.EncodeToString(s.mac(encoded)), nil
}

// Verify checks a cookie value's signature and expiry.
func (s *SessionSigner) Verify(value string) (Session, bool) {
	encoded, sig, ok := strings.Cut(value, ".")
	if !ok || encoded == "" || sig == "" {
		return Session{}, false
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || subtle.ConstantTimeCompare(got, s.mac(encoded)) != 1 {
		return Session{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return Session{}, false
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 4 || parts[3] != "1" {
		return Session{}, false
	}
	issued, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return Session{}, false
	}
	expires, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return Session{}, false
	}
	session := Session{
		Subject: parts[0],
		Issued:  time.Unix(issued, 0).UTC(),
		Expires: time.Unix(expires, 0).UTC(),
	}
	if !s.now().Before(session.Expires) {
		return Session{}, false
	}
	return session, true
}

// mac computes the signature over the encoded payload.
func (s *SessionSigner) mac(encoded string) []byte {
	h := hmac.New(sha256.New, s.secret)
	h.Write([]byte(encoded))
	return h.Sum(nil)
}

// NewSessionSecret returns a random 32-byte secret, base64url-encoded, for an
// operator who needs to generate one.
func NewSessionSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
