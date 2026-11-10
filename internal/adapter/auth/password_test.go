package auth

import (
	"strings"
	"testing"
	"time"
)

func TestHashAndVerifyPassword(t *testing.T) {
	encoded, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !IsPasswordHash(encoded) {
		t.Fatalf("HashPassword produced something IsPasswordHash rejects: %s", encoded)
	}
	if strings.Contains(encoded, "correct horse") {
		t.Fatal("the hash contains the plaintext password")
	}

	ok, err := VerifyPassword(encoded, "correct horse battery staple")
	if err != nil || !ok {
		t.Fatalf("VerifyPassword(correct) = %v, %v", ok, err)
	}
	ok, err = VerifyPassword(encoded, "wrong")
	if err != nil {
		t.Fatalf("VerifyPassword(wrong) error: %v", err)
	}
	if ok {
		t.Fatal("a wrong password verified")
	}
}

func TestVerifyPasswordRejectsMalformedHash(t *testing.T) {
	for _, encoded := range []string{
		"",
		"plaintext",
		"pbkdf2-sha256$notanumber$c2FsdA$a2V5",
		"pbkdf2-sha256$600000$!!!$a2V5",
		"bcrypt$12$whatever",
	} {
		ok, err := VerifyPassword(encoded, "password")
		if err == nil {
			t.Errorf("%q: expected an error for a malformed hash", encoded)
		}
		if ok {
			t.Errorf("%q: a malformed hash verified", encoded)
		}
	}
}

func TestIsPasswordHashRejectsPlaintext(t *testing.T) {
	if IsPasswordHash("hunter2") {
		t.Fatal("a plaintext password looked like a hash")
	}
}

func TestSessionRoundTrip(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	signer, err := NewSessionSigner(secret, time.Hour)
	if err != nil {
		t.Fatalf("NewSessionSigner: %v", err)
	}

	value, err := signer.Issue("operator")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	session, ok := signer.Verify(value)
	if !ok {
		t.Fatal("a freshly issued session did not verify")
	}
	if session.Subject != "operator" {
		t.Errorf("subject = %q, want operator", session.Subject)
	}
	if d := time.Until(session.Expires); d > time.Hour+time.Minute || d < 59*time.Minute {
		t.Errorf("expiry = %v, want ~1h", d)
	}
}

func TestSessionRejectsTamperedAndExpired(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	signer, err := NewSessionSigner(secret, time.Hour)
	if err != nil {
		t.Fatalf("NewSessionSigner: %v", err)
	}
	value, err := signer.Issue("operator")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	// Flip a character in the payload: the MAC must not match.
	if _, ok := signer.Verify("A" + value[1:]); ok {
		t.Error("a tampered payload verified")
	}
	// Flip a character in the signature.
	if _, ok := signer.Verify(value[:len(value)-1] + "A"); ok {
		t.Error("a tampered signature verified")
	}
	for _, bad := range []string{"", ".", "abc", "abc.def", "a.b.c"} {
		if _, ok := signer.Verify(bad); ok {
			t.Errorf("%q verified", bad)
		}
	}

	// A different secret must not verify the cookie (rotation logs everyone out).
	other, err := NewSessionSigner([]byte("ffffffffffffffffffffffffffffffff"), time.Hour)
	if err != nil {
		t.Fatalf("NewSessionSigner(other): %v", err)
	}
	if _, ok := other.Verify(value); ok {
		t.Error("a session verified under a rotated secret")
	}

	// Expiry: move the signer's clock past the TTL.
	expired, err := NewSessionSigner(secret, time.Second)
	if err != nil {
		t.Fatalf("NewSessionSigner(expired): %v", err)
	}
	v, err := expired.Issue("operator")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	// Advance the clock past the one-second TTL.
	expired.now = func() time.Time { return time.Now().Add(2 * time.Second) }
	if _, ok := expired.Verify(v); ok {
		t.Error("an expired session verified")
	}
}

func TestNewSessionSignerRejectsShortSecret(t *testing.T) {
	if _, err := NewSessionSigner([]byte("short"), time.Hour); err == nil {
		t.Fatal("a short secret should be an error")
	}
}

func TestNewSessionSignerFromConfig(t *testing.T) {
	if _, err := NewSessionSignerFromConfig("", "", time.Hour); err == nil {
		t.Fatal("no secret at all should be an error")
	}
	if _, err := NewSessionSignerFromConfig("a", "b", time.Hour); err == nil {
		t.Fatal("both secret and secret_file should be an error")
	}
	if _, err := NewSessionSignerFromConfig(strings.Repeat("x", 32), "", time.Hour); err != nil {
		t.Fatalf("inline secret rejected: %v", err)
	}
}
