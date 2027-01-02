package app

import (
	"os"
	"path/filepath"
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
	if cfg.MaintenancePath != DefaultMaintenancePath {
		t.Fatalf("MaintenancePath = %q, want %q", cfg.MaintenancePath, DefaultMaintenancePath)
	}
	if cfg.SweepStaleFactor != DefaultSweepStaleFactor {
		t.Fatalf("SweepStaleFactor = %d, want %d", cfg.SweepStaleFactor, DefaultSweepStaleFactor)
	}
}

func TestMaintenancePathOverridesTheDefault(t *testing.T) {
	pairs := minimalEnv()
	pairs["LOCALIRS_MAINTENANCE_PATH"] = "/etc/localirs/maintenance.yml"
	cfg, err := LoadConfigFrom(env(pairs))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaintenancePath != "/etc/localirs/maintenance.yml" {
		t.Fatalf("MaintenancePath = %q", cfg.MaintenancePath)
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
	specs := SweepSpecs(cfg, nil)
	if len(specs) != 2 || specs[0].Sweep != "fast" || specs[0].Command != wantFast.Command || specs[0].Interval != wantFast.Interval || specs[0].Timeout != wantFast.Timeout ||
		specs[1].Sweep != "slow" || specs[1].Command != wantSlow.Command || specs[1].Interval != wantSlow.Interval || specs[1].Timeout != wantSlow.Timeout {
		t.Fatalf("SweepSpecs = %#v", specs)
	}
	if len(specs[0].Env) != 0 {
		t.Fatalf("no units are watched, yet the sweep gets %q", specs[0].Env)
	}
	specs = SweepSpecs(cfg, map[string][]string{"node00": {"wg-quick@wg0.service"}})
	if want := `LOCALIRS_WATCHED_UNITS={"node00":["wg-quick@wg0.service"]}`; len(specs[0].Env) != 1 || specs[0].Env[0] != want || len(specs[1].Env) != 0 {
		t.Fatalf("sweep settings = %q and %q, want %q for the fast sweep only", specs[0].Env, specs[1].Env, want)
	}
}

func TestAlertsPath(t *testing.T) {
	pairs := minimalEnv()
	cfg, err := LoadConfigFrom(env(pairs))
	if err != nil || cfg.AlertsPath != DefaultAlertsPath {
		t.Fatalf("default path = %q, %v", cfg.AlertsPath, err)
	}
	pairs["LOCALIRS_ALERTS_PATH"] = filepath.Join(t.TempDir(), "alerts.yml")
	if err := os.WriteFile(pairs["LOCALIRS_ALERTS_PATH"], []byte("servces: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = LoadConfigFrom(env(pairs)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewHandlerAndServices(cfg, nil, nil); err == nil || !strings.Contains(err.Error(), "servces") {
		t.Fatalf("a typing mistake in the alerts file must stop the start and be named, got %v", err)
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

func TestLoadConfigReadsTheSweepRetention(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"":        30 * 24 * time.Hour,
		"  ":      30 * 24 * time.Hour,
		"30d":     30 * 24 * time.Hour,
		"1d":      24 * time.Hour,
		" 7D ":    7 * 24 * time.Hour,
		"720h":    720 * time.Hour,
		"36h30m":  36*time.Hour + 30*time.Minute,
		"1h":      time.Hour,
		"0":       0,
		"off":     0,
		"OFF":     0,
		"36500d":  36500 * 24 * time.Hour,
		"90m":     90 * time.Minute,
		"3600s":   time.Hour,
		"0001d":   24 * time.Hour,
		"168h0m":  168 * time.Hour,
		"1h0m0s":  time.Hour,
		"8760h":   8760 * time.Hour,
		"2d":      48 * time.Hour,
		"\t14d\n": 14 * 24 * time.Hour,
	} {
		pairs := minimalEnv()
		pairs["LOCALIRS_SWEEP_RETENTION"] = raw
		cfg, err := LoadConfigFrom(env(pairs))
		if err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		if cfg.SweepRetention != want {
			t.Fatalf("%q: SweepRetention = %s, want %s", raw, cfg.SweepRetention, want)
		}
	}
}

// TestLoadConfigRejectsAnUnreadableSweepRetention: a retention that cannot
// be read stops the start. Guessing would either delete history the
// operator meant to keep or keep it for good without saying so.
func TestLoadConfigRejectsAnUnreadableSweepRetention(t *testing.T) {
	for _, raw := range []string{
		"30", "30 days", "1w", "-30d", "-720h", "0d", "0s", "0h", "59m", "1.5d", "+30d", "d", "36501d",
		"99999999999999999999d", "false", "no", "none", "never", "30d12h", "thirty days",
	} {
		pairs := minimalEnv()
		pairs["LOCALIRS_SWEEP_RETENTION"] = raw
		_, err := LoadConfigFrom(env(pairs))
		if err == nil {
			t.Fatalf("%q: expected an error", raw)
		}
		if !strings.Contains(err.Error(), "LOCALIRS_SWEEP_RETENTION") || !strings.Contains(err.Error(), raw) {
			t.Fatalf("%q: the error must name the setting and the value, got %q", raw, err)
		}
	}
}

func TestNtfyDisabledByDefault(t *testing.T) {
	cfg, err := LoadConfigFrom(env(minimalEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Ntfy.Enabled() || cfg.Ntfy.Partial() {
		t.Fatalf("ntfy should be off: %+v", cfg.Ntfy)
	}
	if cfg.Ntfy.Interval != DefaultNtfyInterval || cfg.Ntfy.Cooldown != 6*time.Hour || strings.Join(cfg.Ntfy.Checks, ",") != "host_unreachable,disk_pressure,oom_kill,zpool_health" {
		t.Fatalf("defaults wrong: %+v", cfg.Ntfy)
	}
	pairs := minimalEnv()
	pairs["LOCALIRS_NTFY_URL"] = "http://ntfy.example.com"
	cfg, err = LoadConfigFrom(env(pairs))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Ntfy.Enabled() || !cfg.Ntfy.Partial() {
		t.Fatalf("URL alone must leave ntfy off and flagged partial: %+v", cfg.Ntfy)
	}
}

func TestNtfyConfigParsing(t *testing.T) {
	pairs := minimalEnv()
	pairs["LOCALIRS_NTFY_URL"] = "https://ntfy.example.com/"
	pairs["LOCALIRS_NTFY_TOPIC"] = "homelab"
	pairs["LOCALIRS_NTFY_TOKEN"] = "tk_abc"
	pairs["LOCALIRS_NTFY_CHECKS"] = " oom_kill, , host_unreachable "
	pairs["LOCALIRS_NTFY_INTERVAL"] = "30s"
	pairs["LOCALIRS_NTFY_COOLDOWN"] = "2h"
	cfg, err := LoadConfigFrom(env(pairs))
	if err != nil {
		t.Fatal(err)
	}
	n := cfg.Ntfy
	if !n.Enabled() || n.URL != "https://ntfy.example.com" || n.Topic != "homelab" || n.Token != "tk_abc" ||
		strings.Join(n.Checks, ",") != "oom_kill,host_unreachable" || n.Interval != 30*time.Second || n.Cooldown != 2*time.Hour {
		t.Fatalf("parsed wrong: %+v", n)
	}
	for name, bad := range map[string]string{"LOCALIRS_NTFY_INTERVAL": "soon", "LOCALIRS_NTFY_URL": "ntfy.example.com", "LOCALIRS_NTFY_COOLDOWN": "-1h"} {
		p := map[string]string{}
		for k, v := range pairs {
			p[k] = v
		}
		p[name] = bad
		if _, err := LoadConfigFrom(env(p)); err == nil {
			t.Fatalf("%s=%q accepted", name, bad)
		}
	}
}

func TestMailConfig(t *testing.T) {
	pairs := minimalEnv()
	load := func() (MailConfig, error) {
		cfg, err := LoadConfigFrom(env(pairs))
		return cfg.Mail, err
	}
	if m, err := load(); err != nil || m.Enabled() || m.Partial() {
		t.Fatalf("mail should be off: %v", err)
	}
	pairs["LOCALIRS_MAIL_URL"] = "http://mail.example.com:8800/mail-mcp"
	pairs["LOCALIRS_MAIL_MAILBOX"] = "desk"
	if m, err := load(); err != nil || m.Enabled() || !m.Partial() {
		t.Fatalf("mail without a token must be off and flagged partial: %v", err)
	}
	pairs["LOCALIRS_MAIL_TOKEN"] = "t0k"
	if m, err := load(); err != nil || !m.Enabled() || m.Partial() {
		t.Fatalf("mail should be on: %v", err)
	}
	pairs["LOCALIRS_MAIL_URL"] = "mail.example.com"
	if _, err := load(); err == nil {
		t.Fatal("a URL without http was accepted")
	}
}
