package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Password hash parameters. 600k iterations of PBKDF2-SHA256 is the current
// OWASP recommendation; the cost is paid once per login, and the login handler
// rate-limits before calling Verify so a flood cannot turn it into a CPU DoS.
const (
	passwordScheme     = "pbkdf2-sha256"
	passwordIterations = 600_000
	passwordSaltLen    = 16
	passwordKeyLen     = 32
)

// HashPassword derives a storable password hash:
//
//	pbkdf2-sha256$<iterations>$<base64 salt>$<base64 key>
//
// Only the hash is stored, in config (dashboard.auth.password_hash). The
// iteration count travels with the hash so it can be raised later without
// invalidating existing entries.
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("auth: password must not be empty")
	}
	salt := make([]byte, passwordSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: read salt: %w", err)
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, passwordIterations, passwordKeyLen)
	if err != nil {
		return "", fmt.Errorf("auth: derive password key: %w", err)
	}
	return fmt.Sprintf("%s$%d$%s$%s", passwordScheme, passwordIterations,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// VerifyPassword reports whether password matches encoded.
//
// A malformed encoding is an error (a config mistake the operator must see); a
// wrong password is a plain false. The comparison is constant-time, and a
// malformed hash still costs one derivation so a caller cannot distinguish "no
// password configured" from "wrong password" by timing.
func VerifyPassword(encoded, password string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != passwordScheme {
		// Burn a derivation anyway: the login path treats an unconfigured
		// password and a wrong one identically from the outside.
		_, _ = pbkdf2.Key(sha256.New, password, make([]byte, passwordSaltLen), passwordIterations, passwordKeyLen)
		return false, fmt.Errorf("auth: password hash must be %s$<iterations>$<salt>$<key>", passwordScheme)
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations <= 0 {
		return false, fmt.Errorf("auth: invalid password hash iteration count %q", parts[1])
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return false, fmt.Errorf("auth: invalid password hash salt: %w", err)
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return false, fmt.Errorf("auth: invalid password hash key: %w", err)
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iterations, len(want))
	if err != nil {
		return false, fmt.Errorf("auth: derive password key: %w", err)
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// IsPasswordHash reports whether s looks like a HashPassword encoding, so
// Validate can refuse a plaintext password pasted into the hash field.
func IsPasswordHash(s string) bool {
	parts := strings.Split(s, "$")
	if len(parts) != 4 || parts[0] != passwordScheme {
		return false
	}
	if _, err := strconv.Atoi(parts[1]); err != nil {
		return false
	}
	if _, err := base64.RawStdEncoding.DecodeString(parts[2]); err != nil {
		return false
	}
	_, err := base64.RawStdEncoding.DecodeString(parts[3])
	return err == nil
}
