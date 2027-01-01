package app

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// SweepConfig is one sweep's command and schedule.
type SweepConfig struct {
	// Command is run with `sh -c`; its stdout is the sweep document.
	Command  string
	Interval time.Duration
	Timeout  time.Duration
}

// Config is everything LocalIRS reads from its environment. Tokens live here
// in memory and are never written to the database, an API response, or a log
// line.
type Config struct {
	HTTPAddr      string
	DatabaseURL   string
	AuthToken     string
	ReadToken     string
	InventoryPath string
	// MaintenancePath is the declared maintenance windows file: recurring
	// periods during which host_unreachable findings are expected (the
	// scheduled Ansible reboot wave) and get recorded as suppressed instead
	// of paging. Empty or a path with no file behind it keeps the feature
	// off; a file that exists but does not parse stops startup.
	MaintenancePath string
	// AlertsPath is the alerts file: the important services and the waits
	// before a message goes to the phone. A path with no file behind it means
	// no important services; a file that does not parse stops startup.
	AlertsPath string
	// FastSweep and SlowSweep are the two sweeps LocalIRS runs itself.
	FastSweep SweepConfig
	SlowSweep SweepConfig
	// SweepMaxOutputBytes is the largest document a sweep command may print.
	SweepMaxOutputBytes int64
	// SweepStaleFactor multiplies a sweep's own interval to decide when its
	// absence is worth reporting. Two intervals means one missed sweep is
	// tolerated as a transient and two is not.
	SweepStaleFactor int
	// SweepRetention is how long sweeps, sweep_hosts and sweep_runs rows are
	// kept before the daily prune deletes them. Zero means pruning is off.
	SweepRetention time.Duration
	// Ntfy configures the severe-findings phone alert; see NtfyConfig.Enabled.
	Ntfy NtfyConfig
	// Mail configures the messages to an agent; see MailConfig.
	Mail MailConfig
}

// NtfyConfig is the optional ntfy notifier. It is off unless both URL and
// Topic are set. Token is a secret and is never logged.
type NtfyConfig struct {
	URL      string
	Topic    string
	Token    string
	Checks   []string
	Interval time.Duration
	Cooldown time.Duration
}

func (n NtfyConfig) Enabled() bool { return n.URL != "" && n.Topic != "" }

// Partial reports exactly one of URL and Topic set, which is almost surely a
// mistake the operator should hear about.
func (n NtfyConfig) Partial() bool { return (n.URL != "") != (n.Topic != "") }

// MailConfig is how the messages of services with "send_to: agent" or "both"
// reach an agent: through Vapula's mail service. Token is a secret and is
// never logged. It adds to Ntfy and does not work without it, because the phone
// gets what cannot be mailed.
type MailConfig struct {
	URL     string
	Mailbox string
	Token   string
}

func (m MailConfig) Enabled() bool { return m.URL != "" && m.Mailbox != "" && m.Token != "" }

// Partial reports that some settings are there and others are not.
func (m MailConfig) Partial() bool { return m != MailConfig{} && !m.Enabled() }

const DefaultNtfyInterval = 60 * time.Second

// DefaultNtfyCooldown is the least time between alerts for one host and check.
const DefaultNtfyCooldown = 6 * time.Hour

// DefaultNtfyChecks are the checks severe enough to wake a phone.
var DefaultNtfyChecks = []string{
	"host_unreachable", "disk_pressure", "oom_kill", "zpool_health",
}

const DefaultHTTPAddr = "127.0.0.1:8090"
const DefaultInventoryPath = "playbooks/inventory.yml"

// DefaultMaintenancePath is the maintenance window file the deploy ships
// beside the playbooks. A host without the file runs with the feature off
// and says so at startup.
const DefaultMaintenancePath = "playbooks/maintenance.yml"

// DefaultAlertsPath is the alerts file the deploy ships beside the playbooks.
const DefaultAlertsPath = "playbooks/alerts.yml"
const DefaultSweepStaleFactor = 2

// DefaultSweepRetention keeps 30 days of sweep history: about 8,640 fast
// sweeps and 30 slow ones.
const DefaultSweepRetention = 30 * 24 * time.Hour

// MinSweepRetention is the shortest retention accepted. Anything shorter is
// far more likely a typing mistake than a wish to keep under an hour.
const MinSweepRetention = time.Hour

// The sweep defaults are the values LocalIRS has always collected with:
// the wrapper at its deployed path, the fast sweep every five minutes with a
// 240-second limit, the slow sweep every 24 hours with an 1800-second limit.
const (
	DefaultFastSweepCommand  = "/opt/localirs/playbooks/bin/run-sweep.sh fast"
	DefaultSlowSweepCommand  = "/opt/localirs/playbooks/bin/run-sweep.sh slow"
	DefaultFastSweepInterval = 5 * time.Minute
	DefaultSlowSweepInterval = 24 * time.Hour
	DefaultFastSweepTimeout  = 240 * time.Second
	DefaultSlowSweepTimeout  = 1800 * time.Second
	// DefaultSweepMaxOutputBytes is far above a real document (the slow
	// sweep's is a few megabytes) and far below what would hurt the host.
	DefaultSweepMaxOutputBytes int64 = 64 << 20
)

// SweepIntervals maps each sweep name to its configured interval. It is what
// /healthz measures staleness against, so the schedule LocalIRS runs and the
// schedule it expects to see are the same values.
func (c Config) SweepIntervals() map[string]time.Duration {
	return map[string]time.Duration{
		"fast": c.FastSweep.Interval,
		"slow": c.SlowSweep.Interval,
	}
}

func LoadConfig() (Config, error) { return LoadConfigFrom(os.Getenv) }

func LoadConfigFrom(getenv func(string) string) (Config, error) {
	if getenv == nil {
		return Config{}, fmt.Errorf("environment reader is required")
	}

	required := func(name string) (string, error) {
		value := strings.TrimSpace(getenv(name))
		if value == "" {
			return "", fmt.Errorf("%s is required", name)
		}
		return value, nil
	}

	databaseURL, err := required("LOCALIRS_DATABASE_URL")
	if err != nil {
		return Config{}, err
	}
	authToken, err := required("LOCALIRS_AUTH_TOKEN")
	if err != nil {
		return Config{}, err
	}
	readToken := strings.TrimSpace(getenv("LOCALIRS_READ_TOKEN"))
	if readToken != "" && readToken == authToken {
		return Config{}, fmt.Errorf("LOCALIRS_READ_TOKEN must differ from LOCALIRS_AUTH_TOKEN")
	}

	httpAddr := strings.TrimSpace(getenv("LOCALIRS_HTTP_ADDR"))
	if httpAddr == "" {
		httpAddr = DefaultHTTPAddr
	}

	inventoryPath := strings.TrimSpace(getenv("LOCALIRS_INVENTORY_PATH"))
	if inventoryPath == "" {
		inventoryPath = DefaultInventoryPath
	}

	maintenancePath := strings.TrimSpace(getenv("LOCALIRS_MAINTENANCE_PATH"))
	if maintenancePath == "" {
		maintenancePath = DefaultMaintenancePath
	}

	alertsPath := strings.TrimSpace(getenv("LOCALIRS_ALERTS_PATH"))
	if alertsPath == "" {
		alertsPath = DefaultAlertsPath
	}

	fastSweep, err := loadSweepConfig(getenv, "FAST", SweepConfig{
		Command: DefaultFastSweepCommand, Interval: DefaultFastSweepInterval, Timeout: DefaultFastSweepTimeout,
	})
	if err != nil {
		return Config{}, err
	}
	slowSweep, err := loadSweepConfig(getenv, "SLOW", SweepConfig{
		Command: DefaultSlowSweepCommand, Interval: DefaultSlowSweepInterval, Timeout: DefaultSlowSweepTimeout,
	})
	if err != nil {
		return Config{}, err
	}

	maxOutputBytes := DefaultSweepMaxOutputBytes
	if raw := strings.TrimSpace(getenv("LOCALIRS_SWEEP_MAX_OUTPUT_BYTES")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 1 {
			return Config{}, fmt.Errorf("LOCALIRS_SWEEP_MAX_OUTPUT_BYTES must be an integer of at least 1")
		}
		maxOutputBytes = parsed
	}

	staleFactor := DefaultSweepStaleFactor
	if raw := strings.TrimSpace(getenv("LOCALIRS_SWEEP_STALE_FACTOR")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			return Config{}, fmt.Errorf("LOCALIRS_SWEEP_STALE_FACTOR must be an integer of at least 1")
		}
		staleFactor = parsed
	}

	retention, err := parseSweepRetention(getenv("LOCALIRS_SWEEP_RETENTION"))
	if err != nil {
		return Config{}, err
	}

	ntfy, err := loadNtfyConfig(getenv)
	if err != nil {
		return Config{}, err
	}
	mail, err := loadMailConfig(getenv)
	if err != nil {
		return Config{}, err
	}

	return Config{
		HTTPAddr:            httpAddr,
		DatabaseURL:         databaseURL,
		AuthToken:           authToken,
		ReadToken:           readToken,
		InventoryPath:       inventoryPath,
		MaintenancePath:     maintenancePath,
		AlertsPath:          alertsPath,
		FastSweep:           fastSweep,
		SlowSweep:           slowSweep,
		SweepMaxOutputBytes: maxOutputBytes,
		SweepStaleFactor:    staleFactor,
		SweepRetention:      retention,
		Ntfy:                ntfy,
		Mail:                mail,
	}, nil
}

func loadMailConfig(getenv func(string) string) (MailConfig, error) {
	cfg := MailConfig{
		URL:     strings.TrimSpace(getenv("LOCALIRS_MAIL_URL")),
		Mailbox: strings.TrimSpace(getenv("LOCALIRS_MAIL_MAILBOX")),
		Token:   strings.TrimSpace(getenv("LOCALIRS_MAIL_TOKEN")),
	}
	if cfg.URL != "" {
		u, err := url.Parse(cfg.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return MailConfig{}, fmt.Errorf("LOCALIRS_MAIL_URL must be an http or https URL")
		}
	}
	return cfg, nil
}

func loadNtfyConfig(getenv func(string) string) (NtfyConfig, error) {
	cfg := NtfyConfig{
		URL:      strings.TrimRight(strings.TrimSpace(getenv("LOCALIRS_NTFY_URL")), "/"),
		Topic:    strings.Trim(strings.TrimSpace(getenv("LOCALIRS_NTFY_TOPIC")), "/"),
		Token:    strings.TrimSpace(getenv("LOCALIRS_NTFY_TOKEN")),
		Checks:   DefaultNtfyChecks,
		Interval: DefaultNtfyInterval,
		Cooldown: DefaultNtfyCooldown,
	}
	if cfg.URL != "" {
		u, err := url.Parse(cfg.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return NtfyConfig{}, fmt.Errorf("LOCALIRS_NTFY_URL must be an http or https URL")
		}
	}
	if raw := strings.TrimSpace(getenv("LOCALIRS_NTFY_CHECKS")); raw != "" {
		var checks []string
		for _, part := range strings.Split(raw, ",") {
			if part = strings.TrimSpace(part); part != "" {
				checks = append(checks, part)
			}
		}
		if len(checks) == 0 {
			return NtfyConfig{}, fmt.Errorf("LOCALIRS_NTFY_CHECKS must name at least one check")
		}
		cfg.Checks = checks
	}
	if raw := strings.TrimSpace(getenv("LOCALIRS_NTFY_INTERVAL")); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed < time.Second {
			return NtfyConfig{}, fmt.Errorf("LOCALIRS_NTFY_INTERVAL must be a duration of at least 1s, such as 60s, got %q", raw)
		}
		cfg.Interval = parsed
	}
	if raw := strings.TrimSpace(getenv("LOCALIRS_NTFY_COOLDOWN")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return NtfyConfig{}, fmt.Errorf("LOCALIRS_NTFY_COOLDOWN must be a duration such as 6h, or 0 to send every finding, got %q", raw)
		}
		cfg.Cooldown = d
	}
	return cfg, nil
}

// parseSweepRetention reads LOCALIRS_SWEEP_RETENTION. Unset or empty is the
// default. "0" or "off" switches pruning off and is returned as zero.
// Otherwise the value is a whole number of days ("30d") or a Go duration
// ("720h", "36h30m") of at least MinSweepRetention. Anything else is an
// error: a retention that cannot be read must not be guessed, in either
// direction.
func parseSweepRetention(raw string) (time.Duration, error) {
	const name = "LOCALIRS_SWEEP_RETENTION"
	// maxDays keeps the multiplication below inside a time.Duration.
	const maxDays = 36500
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "":
		return DefaultSweepRetention, nil
	case "0", "off":
		return 0, nil
	}
	invalid := fmt.Errorf("%s must be a number of days such as 30d, a duration of at least %s such as 720h, or 0 or off to keep everything, got %q", name, MinSweepRetention, raw)
	if digits, ok := strings.CutSuffix(value, "d"); ok {
		days, err := strconv.Atoi(digits)
		if err != nil || days < 1 || days > maxDays || strings.TrimLeft(digits, "0123456789") != "" {
			return 0, invalid
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed < MinSweepRetention {
		return 0, invalid
	}
	return parsed, nil
}

// loadSweepConfig reads LOCALIRS_SWEEP_<NAME>_COMMAND, _INTERVAL and
// _TIMEOUT, each falling back to its default when unset. Interval and
// timeout are Go durations ("5m", "240s", "24h").
func loadSweepConfig(getenv func(string) string, name string, defaults SweepConfig) (SweepConfig, error) {
	prefix := "LOCALIRS_SWEEP_" + name + "_"
	cfg := defaults
	if raw := strings.TrimSpace(getenv(prefix + "COMMAND")); raw != "" {
		cfg.Command = raw
	}
	duration := func(suffix string, fallback time.Duration) (time.Duration, error) {
		raw := strings.TrimSpace(getenv(prefix + suffix))
		if raw == "" {
			return fallback, nil
		}
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed < time.Second {
			return 0, fmt.Errorf("%s%s must be a duration of at least 1s, such as 5m or 240s, got %q", prefix, suffix, raw)
		}
		return parsed, nil
	}
	var err error
	if cfg.Interval, err = duration("INTERVAL", defaults.Interval); err != nil {
		return SweepConfig{}, err
	}
	if cfg.Timeout, err = duration("TIMEOUT", defaults.Timeout); err != nil {
		return SweepConfig{}, err
	}
	// A run that may outlast its interval would still be going when the
	// sweep next comes due, and every start after it would slip.
	if cfg.Timeout >= cfg.Interval {
		return SweepConfig{}, fmt.Errorf("%sTIMEOUT (%s) must be less than %sINTERVAL (%s)", prefix, cfg.Timeout, prefix, cfg.Interval)
	}
	return cfg, nil
}
