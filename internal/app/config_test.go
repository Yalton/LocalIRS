package app

import (
	"strings"
	"testing"
)

func env(pairs map[string]string) func(string) string {
	return func(name string) string { return pairs[name] }
}

func minimalEnv() map[string]string {
	return map[string]string{
		"LOCALIRS_DATABASE_URL":       "postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable",
		"LOCALIRS_AUTH_TOKEN":         "local-token",
		"LOCALIRS_PAIMON_BASE_URL":    "http://127.0.0.1:8080",
		"LOCALIRS_PAIMON_TOKEN":       "paimon-token",
		"LOCALIRS_PAIMON_WEBHOOK_URL": "http://127.0.0.1:8090/webhooks/paimon",
	}
}

func TestLoadConfigAppliesDefaults(t *testing.T) {
	cfg, err := LoadConfigFrom(env(minimalEnv()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.HTTPAddr != DefaultHTTPAddr {
		t.Fatalf("HTTPAddr = %q, want %q", cfg.HTTPAddr, DefaultHTTPAddr)
	}
	if cfg.InventoryPath != DefaultInventoryPath {
		t.Fatalf("InventoryPath = %q, want %q", cfg.InventoryPath, DefaultInventoryPath)
	}
	if cfg.SweepStaleFactor != DefaultSweepStaleFactor {
		t.Fatalf("SweepStaleFactor = %d, want %d", cfg.SweepStaleFactor, DefaultSweepStaleFactor)
	}
}

func TestReadTokenMustDifferFromOperatorToken(t *testing.T) {
	pairs := minimalEnv()
	pairs["LOCALIRS_READ_TOKEN"] = pairs["LOCALIRS_AUTH_TOKEN"]
	if _, err := LoadConfigFrom(env(pairs)); err == nil {
		t.Fatal("same reader and operator token accepted")
	}
	pairs["LOCALIRS_READ_TOKEN"] = "reader-token"
	cfg, err := LoadConfigFrom(env(pairs))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ReadToken != "reader-token" {
		t.Fatalf("ReadToken = %q", cfg.ReadToken)
	}
}

func TestLoadConfigRequiresEveryMandatoryVariable(t *testing.T) {
	for _, missing := range []string{
		"LOCALIRS_DATABASE_URL",
		"LOCALIRS_AUTH_TOKEN",
		"LOCALIRS_PAIMON_BASE_URL",
		"LOCALIRS_PAIMON_TOKEN",
		"LOCALIRS_PAIMON_WEBHOOK_URL",
	} {
		pairs := minimalEnv()
		delete(pairs, missing)
		_, err := LoadConfigFrom(env(pairs))
		if err == nil {
			t.Fatalf("%s missing: expected an error", missing)
		}
		if !strings.Contains(err.Error(), missing) {
			t.Fatalf("%s missing: error must name the variable, got %q", missing, err)
		}
	}
}

func TestLoadConfigRejectsAHalfConfiguredWebhookSecret(t *testing.T) {
	// The value and the variable name are two halves of one setting: the
	// value is what LocalIRS checks on an inbound webhook, the name is what
	// Paimon is told to resolve on its side. Either alone means deliveries
	// are rejected or unauthenticated without anyone noticing.
	for name, extra := range map[string]map[string]string{
		"value without name": {"LOCALIRS_PAIMON_WEBHOOK_SECRET": "s3cret"},
		"name without value": {"LOCALIRS_PAIMON_WEBHOOK_SECRET_ENV": "LOCALIRS_WEBHOOK_SECRET"},
	} {
		pairs := minimalEnv()
		for key, value := range extra {
			pairs[key] = value
		}
		if _, err := LoadConfigFrom(env(pairs)); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

func TestLoadConfigAcceptsBothHalvesOfTheWebhookSecret(t *testing.T) {
	pairs := minimalEnv()
	pairs["LOCALIRS_PAIMON_WEBHOOK_SECRET"] = "s3cret"
	pairs["LOCALIRS_PAIMON_WEBHOOK_SECRET_ENV"] = "LOCALIRS_WEBHOOK_SECRET"

	cfg, err := LoadConfigFrom(env(pairs))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.PaimonWebhookSecret != "s3cret" || cfg.PaimonWebhookSecretEnv != "LOCALIRS_WEBHOOK_SECRET" {
		t.Fatalf("webhook secret pair did not round-trip: %#v", cfg)
	}
}

func TestLoadConfigRejectsANonPositiveStaleFactor(t *testing.T) {
	pairs := minimalEnv()
	pairs["LOCALIRS_SWEEP_STALE_FACTOR"] = "0"
	if _, err := LoadConfigFrom(env(pairs)); err == nil {
		t.Fatalf("expected an error for a zero stale factor")
	}
}

func TestLoadConfigRejectsASchemelessWebhookURL(t *testing.T) {
	// "localhost:8090" is the realistic typo -- Go's own url.Parse accepts
	// it without error, treating "localhost" as the scheme and "8090" as an
	// opaque part, so an operator writing what looks like a host:port would
	// otherwise sail through and register a subscription Paimon can never
	// deliver to.
	for name, value := range map[string]string{
		"no scheme at all":     "127.0.0.1:8090/webhooks/paimon",
		"looks like host:port": "localhost:8090",
		"scheme but no host":   "http:///webhooks/paimon",
		"unsupported scheme":   "ftp://127.0.0.1:8090/webhooks/paimon",
	} {
		pairs := minimalEnv()
		pairs["LOCALIRS_PAIMON_WEBHOOK_URL"] = value
		_, err := LoadConfigFrom(env(pairs))
		if err == nil {
			t.Fatalf("%s (%q): expected an error", name, value)
		}
		if !strings.Contains(err.Error(), "LOCALIRS_PAIMON_WEBHOOK_URL") {
			t.Fatalf("%s (%q): error must name the variable, got %q", name, value, err)
		}
	}
}

func TestLoadConfigAcceptsAValidWebhookURL(t *testing.T) {
	pairs := minimalEnv()
	pairs["LOCALIRS_PAIMON_WEBHOOK_URL"] = "https://ansiblebox.lan:8090/webhooks/paimon"

	cfg, err := LoadConfigFrom(env(pairs))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.PaimonWebhookURL != "https://ansiblebox.lan:8090/webhooks/paimon" {
		t.Fatalf("PaimonWebhookURL = %q, did not round-trip", cfg.PaimonWebhookURL)
	}
}
