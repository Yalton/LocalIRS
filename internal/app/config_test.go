package app

import (
	"strings"
	"testing"
	"time"
)

func env(pairs map[string]string) func(string) string {
	return func(name string) string { return pairs[name] }
}

func minimalEnv() map[string]string {
	return map[string]string{
		"LOCALIRS_DATABASE_URL": "postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable",
		"LOCALIRS_AUTH_TOKEN":   "local-token",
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

func TestLoadConfigRejectsANonPositiveStaleFactor(t *testing.T) {
	pairs := minimalEnv()
	pairs["LOCALIRS_SWEEP_STALE_FACTOR"] = "0"
	if _, err := LoadConfigFrom(env(pairs)); err == nil {
		t.Fatalf("expected an error for a zero stale factor")
	}
}

// TestLoadConfigDefaultsToTheScheduleLocalIRSHasAlwaysRun pins the values
// the sweeps were collected with before LocalIRS ran them itself, so an
// environment that sets none of the sweep variables keeps the same commands,
// intervals and limits.
func TestLoadConfigDefaultsToTheScheduleLocalIRSHasAlwaysRun(t *testing.T) {
	cfg, err := LoadConfigFrom(env(minimalEnv()))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	wantFast := SweepConfig{Command: "/opt/localirs/playbooks/bin/run-sweep.sh fast", Interval: 300 * time.Second, Timeout: 240 * time.Second}
	wantSlow := SweepConfig{Command: "/opt/localirs/playbooks/bin/run-sweep.sh slow", Interval: 24 * time.Hour, Timeout: 1800 * time.Second}
	if cfg.FastSweep != wantFast {
		t.Fatalf("FastSweep = %#v, want %#v", cfg.FastSweep, wantFast)
	}
	if cfg.SlowSweep != wantSlow {
		t.Fatalf("SlowSweep = %#v, want %#v", cfg.SlowSweep, wantSlow)
	}
	if cfg.SweepMaxOutputBytes != 64<<20 {
		t.Fatalf("SweepMaxOutputBytes = %d, want %d", cfg.SweepMaxOutputBytes, 64<<20)
	}
	intervals := cfg.SweepIntervals()
	if len(intervals) != 2 || intervals["fast"] != 5*time.Minute || intervals["slow"] != 24*time.Hour {
		t.Fatalf("SweepIntervals = %v", intervals)
	}
}

func TestLoadConfigReadsTheSweepSettings(t *testing.T) {
	pairs := minimalEnv()
	pairs["LOCALIRS_SWEEP_FAST_COMMAND"] = "sudo -n -u ansible_admin /opt/localirs/playbooks/bin/run-sweep.sh fast"
	pairs["LOCALIRS_SWEEP_FAST_INTERVAL"] = "10m"
	pairs["LOCALIRS_SWEEP_FAST_TIMEOUT"] = "90s"
	pairs["LOCALIRS_SWEEP_SLOW_COMMAND"] = "/srv/sweeps/slow.sh"
	pairs["LOCALIRS_SWEEP_SLOW_INTERVAL"] = "12h"
	pairs["LOCALIRS_SWEEP_SLOW_TIMEOUT"] = "45m"
	pairs["LOCALIRS_SWEEP_MAX_OUTPUT_BYTES"] = "1048576"

	cfg, err := LoadConfigFrom(env(pairs))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	wantFast := SweepConfig{Command: "sudo -n -u ansible_admin /opt/localirs/playbooks/bin/run-sweep.sh fast", Interval: 10 * time.Minute, Timeout: 90 * time.Second}
	wantSlow := SweepConfig{Command: "/srv/sweeps/slow.sh", Interval: 12 * time.Hour, Timeout: 45 * time.Minute}
	if cfg.FastSweep != wantFast || cfg.SlowSweep != wantSlow || cfg.SweepMaxOutputBytes != 1048576 {
		t.Fatalf("cfg = %#v", cfg)
	}
	specs := SweepSpecs(cfg)
	if len(specs) != 2 || specs[0].Sweep != "fast" || specs[0].Command != wantFast.Command || specs[0].Interval != wantFast.Interval || specs[0].Timeout != wantFast.Timeout ||
		specs[1].Sweep != "slow" || specs[1].Command != wantSlow.Command || specs[1].Interval != wantSlow.Interval || specs[1].Timeout != wantSlow.Timeout {
		t.Fatalf("SweepSpecs = %#v", specs)
	}
}

func TestLoadConfigRejectsUnusableSweepSettings(t *testing.T) {
	for name, extra := range map[string]map[string]string{
		"interval is not a duration":      {"LOCALIRS_SWEEP_FAST_INTERVAL": "300"},
		"interval under a second":         {"LOCALIRS_SWEEP_FAST_INTERVAL": "10ms"},
		"timeout is not a duration":       {"LOCALIRS_SWEEP_SLOW_TIMEOUT": "half an hour"},
		"timeout equal to the interval":   {"LOCALIRS_SWEEP_FAST_TIMEOUT": "5m"},
		"timeout longer than an interval": {"LOCALIRS_SWEEP_SLOW_INTERVAL": "10m"},
		"output limit of zero":            {"LOCALIRS_SWEEP_MAX_OUTPUT_BYTES": "0"},
		"output limit is not a number":    {"LOCALIRS_SWEEP_MAX_OUTPUT_BYTES": "64MiB"},
	} {
		pairs := minimalEnv()
		var variable string
		for key, value := range extra {
			pairs[key] = value
			variable = key
		}
		_, err := LoadConfigFrom(env(pairs))
		if err == nil {
			t.Fatalf("%s: expected an error", name)
		}
		if !strings.Contains(err.Error(), variable) {
			t.Fatalf("%s: error must name %s, got %q", name, variable, err)
		}
	}
}

// TestLoadConfigIgnoresTheRetiredCollectorSettings covers an environment
// file that still carries the settings this build no longer reads: they
// must not be required and must not be an error, so the same file works
// before and after the upgrade.
func TestLoadConfigIgnoresTheRetiredCollectorSettings(t *testing.T) {
	pairs := minimalEnv()
	pairs["LOCALIRS_PAIMON_BASE_URL"] = "http://127.0.0.1:8080"
	pairs["LOCALIRS_PAIMON_WEBHOOK_SECRET"] = "only-half-of-the-old-pair"
	if _, err := LoadConfigFrom(env(pairs)); err != nil {
		t.Fatalf("load: %v", err)
	}
}
