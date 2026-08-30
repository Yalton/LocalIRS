package app

import (
	"fmt"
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
	PaimonBaseURL string
	PaimonToken   string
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
	paimonBaseURL, err := required("LOCALIRS_PAIMON_BASE_URL")
	if err != nil {
		return Config{}, err
	}
	paimonToken, err := required("LOCALIRS_PAIMON_TOKEN")
	if err != nil {
		return Config{}, err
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
		PaimonBaseURL:          strings.TrimRight(paimonBaseURL, "/"),
		PaimonToken:            paimonToken,
		PaimonWebhookSecret:    webhookSecret,
		PaimonWebhookSecretEnv: webhookSecretEnv,
		InventoryPath:          inventoryPath,
		SweepStaleFactor:       staleFactor,
	}, nil
}
