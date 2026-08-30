package auth

import "testing"

func TestValidatorAcceptsTheConfiguredToken(t *testing.T) {
	validator, err := New("s3cret")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if !validator.ValidAuthorizationHeader("Bearer s3cret") {
		t.Fatalf("expected the configured token to be accepted")
	}
}

func TestValidatorRejectsEverythingElse(t *testing.T) {
	validator, err := New("s3cret")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	for _, header := range []string{"", "s3cret", "Bearer", "Bearer ", "Bearer wrong", "Basic s3cret", "bearer s3cret"} {
		if validator.ValidAuthorizationHeader(header) {
			t.Fatalf("header %q must be rejected", header)
		}
	}
}

func TestNewRejectsAnEmptyToken(t *testing.T) {
	if _, err := New("  "); err == nil {
		t.Fatalf("an empty token must be refused rather than accepting every request")
	}
}
