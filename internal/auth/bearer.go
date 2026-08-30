package auth

import (
	"crypto/subtle"
	"errors"
	"strings"
)

// Validator checks the Authorization header on every request.
type Validator struct {
	expected string
}

// New refuses an empty token rather than defaulting to one. A service that
// starts with no token would accept every request, and it would do so
// silently -- the failure mode this whole codebase is built to avoid.
func New(token string) (Validator, error) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return Validator{}, errors.New("auth token must not be empty")
	}
	return Validator{expected: trimmed}, nil
}

// ValidAuthorizationHeader compares in constant time, so a caller cannot
// recover the token one byte at a time from response timing. The scheme
// comparison is deliberately case-sensitive: "Bearer" is what a client sends,
// and accepting variants buys nothing.
func (v Validator) ValidAuthorizationHeader(header string) bool {
	value, found := strings.CutPrefix(header, "Bearer ")
	if !found {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(value), []byte(v.expected)) == 1
}
