package app

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Config is everything LocalIRS reads from its environment. Tokens live here
// in memory and are never written to the database, an API response, or a log
// line -- the same rule Paimon applies to a connector's resolved credential.
type Config struct {
	HTTPAddr      string
	DatabaseURL   string
	AuthToken     string
	ReadToken     string
	PaimonBaseURL string
	PaimonToken   string
	// PaimonWebhookURL is where Paimon should POST dataset.discovered
	// deliveries -- LocalIRS's own /webhooks/paimon endpoint, from Paimon's
	// own network vantage point. It is deliberately not derived from
	// HTTPAddr: the address LocalIRS binds to locally and the address
	// Paimon can reach it at are not guaranteed to be the same host, or
	// even the same network path.
	PaimonWebhookURL string
	// PaimonWebhookSecret is the value LocalIRS requires on an inbound
	// subscription delivery. PaimonWebhookSecretEnv is the NAME LocalIRS
	// registers with Paimon, which Paimon resolves from its OWN environment
	// at delivery time. They are two halves of one setting because the
	// secret has to exist in two processes and Paimon deliberately stores
	// only the name; both empty means unauthenticated delivery, which Paimon
	// supports on a trusted network.
	PaimonWebhookSecret    string
	PaimonWebhookSecretEnv string
	InventoryPath          string
	// SweepStaleFactor multiplies a sweep's own interval to decide when its
	// absence is worth reporting. Two intervals means one missed sweep is
	// tolerated as a transient and two is not.
	SweepStaleFactor int
}

const DefaultHTTPAddr = "127.0.0.1:8090"
const DefaultInventoryPath = "playbooks/inventory.yml"
const DefaultSweepStaleFactor = 2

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
	paimonBaseURL, err := required("LOCALIRS_PAIMON_BASE_URL")
	if err != nil {
		return Config{}, err
	}
	paimonToken, err := required("LOCALIRS_PAIMON_TOKEN")
	if err != nil {
		return Config{}, err
	}
	paimonWebhookURL, err := required("LOCALIRS_PAIMON_WEBHOOK_URL")
	if err != nil {
		return Config{}, err
	}
	// A bare host:port or a typo'd scheme is the realistic mistake here --
	// bootstrap.Ensure would still register a subscription with it, and
	// Paimon would then have nowhere reachable to deliver to. Rejecting a
	// value with no scheme or no host at startup is what keeps that failure
	// from being silent: LocalIRS would otherwise start, look healthy, and
	// never receive a single sweep.
	parsedWebhookURL, urlErr := url.Parse(paimonWebhookURL)
	if urlErr != nil || (parsedWebhookURL.Scheme != "http" && parsedWebhookURL.Scheme != "https") || parsedWebhookURL.Host == "" {
		return Config{}, fmt.Errorf("LOCALIRS_PAIMON_WEBHOOK_URL must be an absolute http or https URL with a host, got %q", paimonWebhookURL)
	}

	httpAddr := strings.TrimSpace(getenv("LOCALIRS_HTTP_ADDR"))
	if httpAddr == "" {
		httpAddr = DefaultHTTPAddr
	}

	inventoryPath := strings.TrimSpace(getenv("LOCALIRS_INVENTORY_PATH"))
	if inventoryPath == "" {
		inventoryPath = DefaultInventoryPath
	}

	webhookSecret := strings.TrimSpace(getenv("LOCALIRS_PAIMON_WEBHOOK_SECRET"))
	webhookSecretEnv := strings.TrimSpace(getenv("LOCALIRS_PAIMON_WEBHOOK_SECRET_ENV"))
	// Half-configured is worse than unconfigured: with only the value, every
	// delivery Paimon sends is rejected; with only the name, deliveries
	// arrive unauthenticated while the operator believes otherwise. Both
	// failures are quiet, so the shape is refused at startup instead.
	if (webhookSecret == "") != (webhookSecretEnv == "") {
		return Config{}, fmt.Errorf("LOCALIRS_PAIMON_WEBHOOK_SECRET and LOCALIRS_PAIMON_WEBHOOK_SECRET_ENV must be set together or both left empty")
	}

	staleFactor := DefaultSweepStaleFactor
	if raw := strings.TrimSpace(getenv("LOCALIRS_SWEEP_STALE_FACTOR")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			return Config{}, fmt.Errorf("LOCALIRS_SWEEP_STALE_FACTOR must be an integer of at least 1")
		}
		staleFactor = parsed
	}

	return Config{
		HTTPAddr:               httpAddr,
		DatabaseURL:            databaseURL,
		AuthToken:              authToken,
		ReadToken:              readToken,
		PaimonBaseURL:          strings.TrimRight(paimonBaseURL, "/"),
		PaimonToken:            paimonToken,
		PaimonWebhookURL:       paimonWebhookURL,
		PaimonWebhookSecret:    webhookSecret,
		PaimonWebhookSecretEnv: webhookSecretEnv,
		InventoryPath:          inventoryPath,
		SweepStaleFactor:       staleFactor,
	}, nil
}
