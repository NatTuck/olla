package main

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"strings"

	"github.com/thushan/olla/internal/adapter/auth"
)

// runGenerateKey prints a fresh bearer token and the keys.yaml line for it.
//
// The token is printed exactly once: only its sha256 is stored in the key file,
// so a lost token is re-minted, never recovered. Output is key=value lines so it
// can be captured by a script:
//
//	token=<base64url token>
//	key_sha256=<64 hex>
//
// A name, when given, is included so the snippet pastes straight into keys.yaml.
func runGenerateKey(w io.Writer, name string) int {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		fmt.Fprintf(w, "error: could not read random bytes: %v\n", err)
		return 1
	}
	token := base64.RawURLEncoding.EncodeToString(raw)

	fmt.Fprintf(w, "token=%s\n", token)
	fmt.Fprintf(w, "key_sha256=%s\n", auth.HashToken(token))
	if name = strings.TrimSpace(name); name != "" {
		fmt.Fprintf(w, "  - name: %s\n    key_sha256: %s\n", name, auth.HashToken(token))
	}
	fmt.Fprintln(w, "# the token is shown once; only its sha256 is stored in keys.yaml")
	return 0
}

// runHashPassword prints the dashboard.auth.password_hash for a password read
// from r. The password itself is never echoed.
func runHashPassword(w io.Writer, r io.Reader) int {
	data, err := io.ReadAll(io.LimitReader(r, 4096))
	if err != nil {
		fmt.Fprintf(w, "error: could not read password: %v\n", err)
		return 1
	}
	password := strings.TrimRight(string(data), "\r\n")
	if password == "" {
		fmt.Fprintln(w, "error: no password on stdin")
		return 2
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		fmt.Fprintf(w, "error: %v\n", err)
		return 1
	}
	fmt.Fprintf(w, "password_hash=%s\n", hash)
	fmt.Fprintln(w, "# paste into dashboard.auth.password_hash; the password itself is not stored")
	return 0
}

// runHashKey prints the keys.yaml hash for a token read from r. It is the
// recovery path for a token that already exists somewhere (a consumer's config,
// a secret store) and needs to be added to the key file.
func runHashKey(w io.Writer, r io.Reader) int {
	data, err := io.ReadAll(io.LimitReader(r, 4096))
	if err != nil {
		fmt.Fprintf(w, "error: could not read token: %v\n", err)
		return 1
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		fmt.Fprintln(w, "error: no token on stdin")
		return 2
	}
	fmt.Fprintf(w, "key_sha256=%s\n", auth.HashToken(token))
	return 0
}
