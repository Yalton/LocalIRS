# LocalIRS Phase 1a: Sweep Collection Spine Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Stand up LocalIRS as a running Go service that registers a fast sweep with Paimon, receives a webhook when each sweep lands, fetches the raw payload, parses it against a versioned contract, and records per-host results — with no findings yet.

**Architecture:** A new Go service mirroring Paimon's layout and idioms, with its own PostgreSQL schema. An Ansible repository on ansibleBox emits one JSON document per sweep; a Paimon `shell` connector runs it on an interval and stores it; a Paimon subscription notifies LocalIRS, which fetches the raw bytes and records what each host reported. LocalIRS reads raw payloads and never depends on Paimon's structural discovery, so a discovery failure cannot blind the audit.

**Tech Stack:** Go 1.26, pgx/v5, gopkg.in/yaml.v3, PostgreSQL 17, `net/http` with Go 1.22+ method-and-pattern routing, standard library testing, Ansible (on ansibleBox only).

**Spec:** `docs/superpowers/specs/2026-08-29-localirs-fleet-audit-design.md`

This plan implements the spec's collection path only: the sweep contract, the host registry, Paimon integration, and ingestion. The rule engine, finding model, lifecycle, reporting, LLM boundary, and Kuma trigger are the three plans that follow. Where this plan mentions them, it is describing a seam, not building it.

## Global Constraints

- Go 1.26. Module path is `localirs`; internal imports are `localirs/internal/...`.
- **All configuration is `LOCALIRS_`-prefixed**, parsed in `internal/app/config.go`, defaulting to the safe value when unset, and rejected at startup with a message naming the variable when invalid. `internal/app/config.go` in the Paimon repo is the shape to copy.
- **Credentials are never persisted.** LocalIRS holds tokens in memory from its own environment and writes none of them to its database, an API response, or a log line. This mirrors Paimon's rule and is the reason the Paimon webhook secret is configured as a value plus a variable *name* (see Task 9).
- Doc comments explain WHY a decision was made and what alternative was rejected, not merely what the code does. This codebase is a sibling of Paimon and follows its voice: `internal/source/service.go` and `internal/storage/collection.go` in `/data/fast/Projects/Tech/ProgramsBots/Paimon` are the reference.
- **Nothing fails into silence.** Every failure path produces a durable, inspectable artifact — a recorded row, a health field, or a logged error with a stable `error_class`. A monitoring system that fails quietly is worse than none.
- `go vet ./...` passes and `gofmt -l .` prints nothing.
- Unit tests run with no database. Tests needing PostgreSQL carry `//go:build integration`.

## Environment facts (verified 2026-08-30)

- Go 1.26.5 and Docker are available on the development machine.
- **Ansible and `psql` are NOT installed locally.** Playbook syntax checking therefore happens on ansibleBox, and this plan's local gate on playbook correctness is a Go contract test against a committed fixture (Task 10). Do not write a test that shells out to `ansible-playbook` locally — it will not run.
- Paimon's development PostgreSQL runs on `127.0.0.1:55432`. LocalIRS gets its **own** instance on `127.0.0.1:55433` via its own `compose.yaml`, so the two test suites cannot interfere. In production they share one instance in separate schemas, per the spec; that is a deployment concern, not a test one.

## Verification commands

```sh
go test ./...
go vet ./...
gofmt -l .
go build -o bin/localirs ./cmd/localirs
```

Integration, with the database running (`docker compose up -d postgres`):

```sh
LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' \
  go test -tags=integration ./internal/storage ./tests/integration -v
```

## Spec clarifications this plan settles

Record these; they are places the spec is ambiguous or wrong, and the plan resolves them.

1. **`status` has two values, not three.** The spec's payload section says every check reports "one of `ok`, `data`, or `unavailable`", but its own example shows `{"status":"ok","data":[...]}` and `{"status":"unavailable","reason":"..."}`. `data` is a field, not a status. The contract is: `status` is `ok` or `unavailable`; `data` accompanies `ok`; `reason` accompanies `unavailable`.
2. **The host registry is seeded from the committed Ansible inventory, not the Proxmox API.** The spec says Proxmox. The fast sweep needs only host names, and those must agree with what Ansible actually targets — the inventory is that list by definition, while the Proxmox API is a second source that can disagree with it. Seeding from Proxmox would also mean LocalIRS cannot start when the Proxmox API is down, for data the fast sweep never uses. Proxmox enrichment (VMID, node placement) arrives with the slow-sweep checks that actually need it: `proxmox_backup_stale` and `proxmox_storage`.
3. **`sweep_stalled` is a health field in this plan, not a finding.** The spec makes it a finding; findings do not exist until the next plan. Task 8 computes staleness and exposes it on `GET /healthz`; the plan that introduces the finding model turns it into a finding.
4. **LocalIRS ingests a sweep regardless of Paimon's discovery status.** It reads the raw bytes and parses them itself, so it depends on Paimon for storage and notification but never for interpretation. A `"status": "failed"` notification is ingested exactly like a `"complete"` one.

## File Structure

**Created:**

| File | Responsibility |
|---|---|
| `go.mod`, `go.sum` | Module `localirs`, Go 1.26 |
| `compose.yaml` | PostgreSQL 17 on 127.0.0.1:55433 |
| `.env.example` | Every `LOCALIRS_` variable with a safe example value |
| `cmd/localirs/main.go` | Process entry: config, pool, migrations, bootstrap, server, shutdown |
| `internal/app/config.go` | `Config` and `LoadConfigFrom` |
| `internal/app/app.go` | Dependency wiring |
| `internal/auth/bearer.go` | Constant-time bearer token validation |
| `internal/storage/postgres.go` | Pool wrapper and host/sweep persistence |
| `internal/storage/migrations.go` | Embedded migration runner under an advisory lock |
| `internal/storage/migrations/001_initial_schema.sql` | `hosts`, `sweeps`, `sweep_hosts` |
| `internal/inventory/inventory.go` | Parse the Ansible inventory YAML into host entries |
| `internal/host/model.go` | `Host`, `Kind`, `Repository` |
| `internal/host/service.go` | Registry reconciliation |
| `internal/sweep/model.go` | The `localirs.sweep.v1` contract and its parser |
| `internal/sweep/service.go` | Ingestion: fetch, parse, reconcile, record |
| `internal/paimon/client.go` | Paimon HTTP client (sources, subscriptions, dataset raw) |
| `internal/httpapi/server.go` | `POST /webhooks/paimon`, `GET /healthz` |
| `internal/bootstrap/bootstrap.go` | Idempotent Paimon source and subscription registration |
| `playbooks/inventory.yml` | The fleet, grouped by kind — the registry's source of truth |
| `playbooks/fast_sweep.yml` | The fast sweep play and its aggregation step |
| `playbooks/roles/*/tasks/main.yml` | One role per fast check |
| `playbooks/bin/run-sweep.sh` | What Paimon's shell connector executes |
| `testdata/sweep-fast-fixture.json` | A captured aggregate payload, the contract test's input |
| `tests/integration/*.go` | End-to-end tests behind the `integration` build tag |
| `README.md` | What it is, how to run it, how to verify it |

---

### Task 1: Module scaffolding, configuration, and auth

**Files:**
- Create: `go.mod`, `compose.yaml`, `.env.example`, `internal/app/config.go`, `internal/app/config_test.go`, `internal/auth/bearer.go`, `internal/auth/bearer_test.go`

**Interfaces:**
- Produces: `app.Config`, `app.LoadConfigFrom(getenv func(string) string) (Config, error)`, `auth.New(token string) (Validator, error)` with `ValidAuthorizationHeader(header string) bool`.

- [ ] **Step 1: Initialize the module and the database service**

```sh
cd /data/fast/Projects/Tech/Homelab/LocalIRS
go mod init localirs
go get github.com/google/uuid github.com/jackc/pgx/v5 gopkg.in/yaml.v3
```

Create `compose.yaml`:

```yaml
services:
  postgres:
    image: postgres:17-alpine
    environment:
      POSTGRES_DB: localirs
      POSTGRES_USER: localirs
      POSTGRES_PASSWORD: localirs
    ports:
      - "127.0.0.1:55433:5432"
    volumes:
      - localirs-postgres-data:/var/lib/postgresql/data

volumes:
  localirs-postgres-data:
```

Port 55433 rather than Paimon's 55432 so the two development databases and their test suites cannot collide. In production both services share one instance in separate schemas, per the spec.

- [ ] **Step 2: Write the failing config test**

Create `internal/app/config_test.go`:

```go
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
		"LOCALIRS_DATABASE_URL":    "postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable",
		"LOCALIRS_AUTH_TOKEN":      "local-token",
		"LOCALIRS_PAIMON_BASE_URL": "http://127.0.0.1:8080",
		"LOCALIRS_PAIMON_TOKEN":    "paimon-token",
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

func TestLoadConfigRequiresEveryMandatoryVariable(t *testing.T) {
	for _, missing := range []string{
		"LOCALIRS_DATABASE_URL",
		"LOCALIRS_AUTH_TOKEN",
		"LOCALIRS_PAIMON_BASE_URL",
		"LOCALIRS_PAIMON_TOKEN",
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
```

- [ ] **Step 3: Run it and confirm it fails**

Run: `go test ./internal/app -v`
Expected: FAIL — the package does not exist yet.

- [ ] **Step 4: Write the config**

Create `internal/app/config.go`:

```go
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
```

- [ ] **Step 5: Write the auth test and implementation**

Create `internal/auth/bearer_test.go`:

```go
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
```

Create `internal/auth/bearer.go`:

```go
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
```

- [ ] **Step 6: Write `.env.example`**

```sh
# Where LocalIRS listens. Lab network only; never expose this.
LOCALIRS_HTTP_ADDR=127.0.0.1:8090

# LocalIRS's own database.
LOCALIRS_DATABASE_URL=postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable

# Bearer token every LocalIRS route requires.
LOCALIRS_AUTH_TOKEN=change-me

# Paimon, which LocalIRS registers sources and subscriptions with.
LOCALIRS_PAIMON_BASE_URL=http://127.0.0.1:8080
LOCALIRS_PAIMON_TOKEN=change-me

# Two halves of one setting, or both empty for unauthenticated delivery on a
# trusted network. The VALUE is what LocalIRS requires on an inbound webhook.
# The NAME is registered with Paimon, which resolves it from ITS OWN
# environment at delivery time -- so a variable of that name, holding this
# same value, must exist in Paimon's process environment.
LOCALIRS_PAIMON_WEBHOOK_SECRET=
LOCALIRS_PAIMON_WEBHOOK_SECRET_ENV=

# The Ansible inventory that defines which hosts are audited.
LOCALIRS_INVENTORY_PATH=playbooks/inventory.yml

# How many of a sweep's own intervals may pass before its absence is reported.
LOCALIRS_SWEEP_STALE_FACTOR=2
```

- [ ] **Step 7: Run the tests**

Run: `go test ./... && go vet ./... && gofmt -l .`
Expected: PASS, `gofmt -l` silent.

- [ ] **Step 8: Commit**

```bash
git add go.mod go.sum compose.yaml .env.example internal/app internal/auth
git commit -m "feat(localirs): add configuration and bearer auth"
```

---

### Task 2: Migration runner and initial schema

**Files:**
- Create: `internal/storage/migrations.go`, `internal/storage/migrations/001_initial_schema.sql`, `internal/storage/postgres.go`, `internal/storage/migrations_test.go`

**Interfaces:**
- Produces: `storage.ApplyMigrations(ctx context.Context, pool *pgxpool.Pool) error`; `storage.NewPostgres(pool *pgxpool.Pool) *Postgres`.

- [ ] **Step 1: Write the migration**

Create `internal/storage/migrations/001_initial_schema.sql`:

```sql
-- LocalIRS lives in its own schema so it can share a PostgreSQL instance with
-- Paimon without either service's migrations, table names, or backups
-- entangling the other. The search_path in LOCALIRS_DATABASE_URL selects it;
-- creating it here means a fresh database needs no manual preparation.
CREATE SCHEMA IF NOT EXISTS localirs;

-- A host is a thing that gets swept. It is seeded from the committed Ansible
-- inventory rather than the Proxmox API: the inventory IS the list of what
-- Ansible targets, so it cannot disagree with what actually gets swept, and
-- LocalIRS can start when Proxmox cannot be reached. Proxmox enrichment
-- arrives with the checks that need VMID and node placement.
CREATE TABLE hosts (
    id            UUID PRIMARY KEY,
    name          TEXT        NOT NULL UNIQUE,
    kind          TEXT        NOT NULL,
    enabled       BOOLEAN     NOT NULL DEFAULT TRUE,
    first_seen_at TIMESTAMPTZ NOT NULL,
    last_seen_at  TIMESTAMPTZ NOT NULL,
    CONSTRAINT hosts_kind_check CHECK (kind IN ('guest', 'node', 'standalone'))
);

-- One row per sweep payload LocalIRS ingested. dataset_id is unique because a
-- subscription delivers at least once: a redelivered notification must update
-- the existing row rather than record a second sweep that never happened.
CREATE TABLE sweeps (
    id          UUID PRIMARY KEY,
    sweep       TEXT        NOT NULL,
    dataset_id  UUID        NOT NULL UNIQUE,
    received_at TIMESTAMPTZ NOT NULL,
    host_count  INTEGER     NOT NULL,
    outcome     TEXT        NOT NULL,
    error       TEXT,
    CONSTRAINT sweeps_outcome_check CHECK (outcome IN ('ok', 'partial', 'invalid'))
);

CREATE INDEX sweeps_recent_idx ON sweeps (sweep, received_at DESC);

-- What one host reported in one sweep. Only a hash of the check block is
-- stored, not the block itself: Paimon already holds the payload byte-exactly
-- and every finding will cite its dataset_id, so duplicating the content here
-- would be a second copy free to drift from the one the audit trail points at.
-- The hash is enough for the per-host change detection the spec requires.
CREATE TABLE sweep_hosts (
    sweep_id      UUID    NOT NULL REFERENCES sweeps (id) ON DELETE CASCADE,
    host_id       UUID    NOT NULL REFERENCES hosts (id) ON DELETE CASCADE,
    reachable     BOOLEAN NOT NULL,
    checks_sha256 CHAR(64) NOT NULL,
    PRIMARY KEY (sweep_id, host_id)
);

CREATE INDEX sweep_hosts_host_idx ON sweep_hosts (host_id);
```

- [ ] **Step 2: Write the migration runner**

Create `internal/storage/migrations.go`:

```go
package storage

import (
	"context"
	"embed"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// migrationLockKey is an arbitrary but fixed advisory-lock key. Two LocalIRS
// processes starting at once must not apply the same migration twice, and a
// transaction-scoped advisory lock releases on commit or crash without any
// cleanup path of its own.
const migrationLockKey int64 = 0x10ca1125

// ApplyMigrations runs every embedded migration that has not run yet, in one
// transaction under an advisory lock.
//
// This is deliberately a sibling of Paimon's runner rather than a shared
// library: they are two small services, and a shared migration package would
// couple their release cycles to save perhaps eighty lines. If a third
// service appears, extract it then.
func ApplyMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	entries, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrationLockKey); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			name        TEXT PRIMARY KEY,
			applied_at  TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`); err != nil {
		return err
	}

	for _, name := range names {
		var applied bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE name = $1)`, name).Scan(&applied); err != nil {
			return err
		}
		if applied {
			continue
		}
		body, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(body)); err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (name) VALUES ($1)`, name); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
```

Create `internal/storage/postgres.go`:

```go
package storage

import "github.com/jackc/pgx/v5/pgxpool"

// Postgres is the persistence surface for every LocalIRS aggregate. Methods
// for each live in their own file beside this one.
type Postgres struct {
	pool *pgxpool.Pool
}

func NewPostgres(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }
```

- [ ] **Step 3: Write the failing integration test**

Create `internal/storage/migrations_test.go`:

```go
//go:build integration

package storage_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"localirs/internal/storage"
)

const defaultTestDatabase = "postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable"

// newTestPool opens a pool against an isolated schema and applies every
// migration to it, so tests never share tables and never truncate each other's
// rows.
func newTestPool(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	databaseURL := os.Getenv("LOCALIRS_TEST_DATABASE_URL")
	if databaseURL == "" {
		databaseURL = defaultTestDatabase
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)

	schema := "t" + uuid.NewString()[:8]
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("open admin pool: %v", err)
	}
	if _, err := admin.Exec(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), `DROP SCHEMA "`+schema+`" CASCADE`)
		admin.Close()
	})

	if err := storage.ApplyMigrations(ctx, pool); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	return ctx, pool
}

func TestMigrationsAreIdempotent(t *testing.T) {
	ctx, pool := newTestPool(t)

	// newTestPool already applied them; a second pass must be a no-op rather
	// than an error, because every process start runs this.
	if err := storage.ApplyMigrations(ctx, pool); err != nil {
		t.Fatalf("second apply: %v", err)
	}

	var tables int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = current_schema() AND table_name IN ('hosts', 'sweeps', 'sweep_hosts')
	`).Scan(&tables); err != nil {
		t.Fatalf("count tables: %v", err)
	}
	if tables != 3 {
		t.Fatalf("expected 3 tables, got %d", tables)
	}
}

func TestHostsKindIsConstrained(t *testing.T) {
	ctx, pool := newTestPool(t)

	_, err := pool.Exec(ctx, `
		INSERT INTO hosts (id, name, kind, first_seen_at, last_seen_at)
		VALUES ($1, 'nonsense', 'toaster', now(), now())
	`, uuid.New())
	if err == nil {
		t.Fatalf("an unknown host kind must be refused by the database, not just by Go")
	}
}
```

Note: the migration's `CREATE SCHEMA IF NOT EXISTS localirs` is harmless inside a test schema — it creates the unused `localirs` schema once in the test database and every table still lands in the isolated `search_path` schema.

- [ ] **Step 4: Run it**

```sh
docker compose up -d postgres
LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' \
  go test -tags=integration ./internal/storage -v
```

Expected: FAIL first if anything is missing, then PASS (2 tests).

- [ ] **Step 5: Commit**

```bash
git add internal/storage
git commit -m "feat(localirs): add the migration runner and initial schema"
```

---

### Task 3: Inventory parsing

**Files:**
- Create: `internal/inventory/inventory.go`, `internal/inventory/inventory_test.go`, `playbooks/inventory.yml`

**Interfaces:**
- Consumes: nothing.
- Produces: `inventory.Entry{Name string, Kind string}`, `inventory.Parse(data []byte) ([]Entry, error)`, `inventory.ErrInvalid`.

The inventory is the registry's source of truth (see spec clarification 2). Parsing the same file Ansible reads is the point: two files would drift, and the drift would be invisible.

- [ ] **Step 1: Write the inventory**

Create `playbooks/inventory.yml` with the fleet from the spec — 14 running guests, 4 Proxmox nodes, 2 standalone Pis. `debian-template` (300) is deliberately absent: a template does not run, so nothing sweeps it and its absence must never read as a failure.

```yaml
# The fleet LocalIRS audits. This file is the single source of truth for both
# what Ansible targets and what the LocalIRS host registry contains -- a second
# list would drift from this one, and the drift would be silent.
#
# debian-template (300) is deliberately absent: it is a template, not a running
# guest, so nothing sweeps it and its absence must never look like a failure.
all:
  children:
    guests:
      hosts:
        serviceStore: {}
        flowController: {}
        databox: {}
        mediabox: {}
        securityMonitoring: {}
        truenas: {}
        botbox: {}
        gameServers: {}
        webBox: {}
        mlbox: {}
        ansibleBox: {}
        kasm: {}
        devbox: {}
        LLCBox: {}
    nodes:
      hosts:
        godmachine: {}
        nexus: {}
        proxbox: {}
        proxlink: {}
    standalone:
      hosts:
        pi-one: {}
        pi-two: {}
```

**The two Raspberry Pi names are placeholders.** Replace `pi-one` and `pi-two` with their real inventory hostnames before this runs against the fleet; the spec records only that there are two. Note this in your report.

- [ ] **Step 2: Write the failing test**

Create `internal/inventory/inventory_test.go`:

```go
package inventory

import (
	"errors"
	"testing"
)

const sample = `
all:
  children:
    guests:
      hosts:
        serviceStore: {}
        botbox: {}
    nodes:
      hosts:
        nexus: {}
    standalone:
      hosts:
        pi-one: {}
`

func TestParseReadsEveryGroup(t *testing.T) {
	entries, err := Parse([]byte(sample))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries, got %d: %#v", len(entries), entries)
	}

	kinds := map[string]string{}
	for _, entry := range entries {
		kinds[entry.Name] = entry.Kind
	}
	for name, want := range map[string]string{
		"serviceStore": "guest",
		"botbox":       "guest",
		"nexus":        "node",
		"pi-one":       "standalone",
	} {
		if kinds[name] != want {
			t.Fatalf("%s kind = %q, want %q", name, kinds[name], want)
		}
	}
}

func TestParseIsDeterministicallyOrdered(t *testing.T) {
	first, err := Parse([]byte(sample))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	second, err := Parse([]byte(sample))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("entry %d differs between parses: %#v vs %#v", i, first[i], second[i])
		}
	}
}

func TestParseRejectsAnUnknownGroup(t *testing.T) {
	// An unrecognized group means the inventory grew a category the registry
	// has no kind for. Silently skipping it would drop hosts out of the audit
	// with nothing to show for it.
	const extra = `
all:
  children:
    printers:
      hosts:
        laserjet: {}
`
	if _, err := Parse([]byte(extra)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for an unknown group, got %v", err)
	}
}

func TestParseRejectsADuplicateHost(t *testing.T) {
	const duplicate = `
all:
  children:
    guests:
      hosts:
        botbox: {}
    nodes:
      hosts:
        botbox: {}
`
	if _, err := Parse([]byte(duplicate)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a host in two groups has an ambiguous kind and must be rejected, got %v", err)
	}
}

func TestParseRejectsAnEmptyInventory(t *testing.T) {
	if _, err := Parse([]byte("all:\n  children: {}\n")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an inventory with no hosts must be rejected rather than yielding an empty registry")
	}
}
```

- [ ] **Step 3: Run it and confirm it fails**

Run: `go test ./internal/inventory -v`
Expected: FAIL — package does not exist.

- [ ] **Step 4: Write the parser**

Create `internal/inventory/inventory.go`:

```go
package inventory

import (
	"errors"
	"fmt"
	"sort"

	"gopkg.in/yaml.v3"
)

var ErrInvalid = errors.New("invalid inventory")

// Entry is one host the inventory declares, with the kind implied by the group
// it sits in.
type Entry struct {
	Name string
	Kind string
}

// groupKinds maps an Ansible group to the host kind the registry stores. It is
// a closed set: a group outside it means the inventory grew a category nothing
// here knows how to classify, and quietly skipping those hosts would drop them
// out of the audit with no visible trace.
var groupKinds = map[string]string{
	"guests":     "guest",
	"nodes":      "node",
	"standalone": "standalone",
}

type inventoryFile struct {
	All struct {
		Children map[string]struct {
			Hosts map[string]any `yaml:"hosts"`
		} `yaml:"children"`
	} `yaml:"all"`
}

// Parse reads the Ansible inventory LocalIRS and Ansible share. Entries come
// back sorted by name so a reconcile diff is stable rather than depending on
// Go's map iteration order.
func Parse(data []byte) ([]Entry, error) {
	var file inventoryFile
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalid, err)
	}

	entries := make([]Entry, 0, 24)
	seen := make(map[string]string)
	for group, body := range file.All.Children {
		kind, known := groupKinds[group]
		if !known {
			return nil, fmt.Errorf("%w: unknown group %q; add it to groupKinds or move its hosts", ErrInvalid, group)
		}
		for name := range body.Hosts {
			if previous, duplicate := seen[name]; duplicate {
				return nil, fmt.Errorf("%w: host %q appears in both %q and %q, so its kind is ambiguous", ErrInvalid, name, previous, group)
			}
			seen[name] = group
			entries = append(entries, Entry{Name: name, Kind: kind})
		}
	}

	if len(entries) == 0 {
		return nil, fmt.Errorf("%w: no hosts found; an empty registry would make every sweep look complete", ErrInvalid)
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries, nil
}
```

- [ ] **Step 5: Run the tests**

Run: `go test ./internal/inventory -v`
Expected: PASS (5 tests).

- [ ] **Step 6: Add a test that the real inventory parses**

Append to `internal/inventory/inventory_test.go`:

```go
func TestTheCommittedInventoryParses(t *testing.T) {
	// The real file is what production loads. A syntax error or a new group
	// in it must break a test here rather than at startup on ansibleBox.
	data, err := os.ReadFile("../../playbooks/inventory.yml")
	if err != nil {
		t.Fatalf("read inventory: %v", err)
	}
	entries, err := Parse(data)
	if err != nil {
		t.Fatalf("parse committed inventory: %v", err)
	}
	if len(entries) != 20 {
		t.Fatalf("expected 20 swept hosts (14 guests, 4 nodes, 2 standalone), got %d", len(entries))
	}
}
```

Add `"os"` to that file's imports.

- [ ] **Step 7: Run and commit**

Run: `go test ./... && go vet ./... && gofmt -l .`

```bash
git add internal/inventory playbooks/inventory.yml
git commit -m "feat(localirs): parse the Ansible inventory into host entries"
```

---

### Task 4: Host registry

**Files:**
- Create: `internal/host/model.go`, `internal/host/service.go`, `internal/host/service_test.go`, `internal/storage/hosts.go`, `internal/storage/hosts_test.go`

**Interfaces:**
- Consumes: `inventory.Entry`, `inventory.Parse`.
- Produces: `host.Host`, `host.Repository` (`Reconcile`, `List`, `ByName`), `host.NewService(repo Repository, now func() time.Time, newID func() uuid.UUID) *Service` with `Reconcile(ctx, []inventory.Entry) (ReconcileResult, error)`, `List(ctx) ([]Host, error)`, `ByName(ctx, string) (Host, error)`; `(*storage.Postgres)` implementing `host.Repository`.

- [ ] **Step 1: Write the model**

Create `internal/host/model.go`:

```go
package host

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

var ErrNotFound = errors.New("host not found")

type Host struct {
	ID          uuid.UUID
	Name        string
	Kind        string
	Enabled     bool
	FirstSeenAt time.Time
	LastSeenAt  time.Time
}

// ReconcileResult reports what one reconcile changed. It exists so a caller
// can log or assert on drift instead of discovering it by diffing the table:
// a host disappearing from the inventory is a real event an operator should
// see, not a silent row update.
type ReconcileResult struct {
	Added   []string
	Seen    []string
	Removed []string
}

type Repository interface {
	// Reconcile makes the stored set match the given hosts: inserting the new,
	// touching last_seen_at on the existing, and DISABLING -- never deleting --
	// any stored host absent from the input.
	Reconcile(ctx context.Context, hosts []Host, at time.Time) (ReconcileResult, error)
	List(ctx context.Context) ([]Host, error)
	ByName(ctx context.Context, name string) (Host, error)
}
```

- [ ] **Step 2: Write the failing service test**

Create `internal/host/service_test.go`:

```go
package host

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/inventory"
)

type fakeRepository struct {
	reconciled []Host
	result     ReconcileResult
	err        error
}

func (f *fakeRepository) Reconcile(_ context.Context, hosts []Host, _ time.Time) (ReconcileResult, error) {
	f.reconciled = hosts
	return f.result, f.err
}

func (f *fakeRepository) List(context.Context) ([]Host, error) { return f.reconciled, nil }

func (f *fakeRepository) ByName(_ context.Context, name string) (Host, error) {
	for _, item := range f.reconciled {
		if item.Name == name {
			return item, nil
		}
	}
	return Host{}, ErrNotFound
}

func TestReconcileTranslatesInventoryEntries(t *testing.T) {
	repo := &fakeRepository{}
	fixed := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	service := NewService(repo, func() time.Time { return fixed }, uuid.New)

	if _, err := service.Reconcile(context.Background(), []inventory.Entry{
		{Name: "botbox", Kind: "guest"},
		{Name: "nexus", Kind: "node"},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if len(repo.reconciled) != 2 {
		t.Fatalf("expected 2 hosts handed to the repository, got %d", len(repo.reconciled))
	}
	for _, item := range repo.reconciled {
		if item.ID == uuid.Nil {
			t.Fatalf("every host needs an id assigned: %#v", item)
		}
		if !item.Enabled {
			t.Fatalf("an inventory host arrives enabled: %#v", item)
		}
		if !item.FirstSeenAt.Equal(fixed) || !item.LastSeenAt.Equal(fixed) {
			t.Fatalf("timestamps come from the injected clock: %#v", item)
		}
	}
}

func TestReconcileRejectsAnEmptyInventory(t *testing.T) {
	repo := &fakeRepository{}
	service := NewService(repo, time.Now, uuid.New)

	// Reconciling to nothing would disable every host in one step, which is
	// indistinguishable from "the whole fleet vanished" and would silence the
	// entire audit. A caller that means it must disable hosts explicitly.
	if _, err := service.Reconcile(context.Background(), nil); err == nil {
		t.Fatalf("expected an empty reconcile to be refused")
	}
	if repo.reconciled != nil {
		t.Fatalf("nothing may reach the repository when the input is refused")
	}
}
```

- [ ] **Step 3: Run it and confirm it fails**

Run: `go test ./internal/host -v`
Expected: FAIL — `NewService` undefined.

- [ ] **Step 4: Write the service**

Create `internal/host/service.go`:

```go
package host

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"localirs/internal/inventory"
)

type Service struct {
	repo  Repository
	now   func() time.Time
	newID func() uuid.UUID
}

func NewService(repo Repository, now func() time.Time, newID func() uuid.UUID) *Service {
	if now == nil {
		now = time.Now
	}
	if newID == nil {
		newID = uuid.New
	}
	return &Service{repo: repo, now: now, newID: newID}
}

// Reconcile makes the registry match the inventory.
//
// An empty input is refused rather than applied. Reconciling to nothing would
// disable every host at once, which reads identically to "the entire fleet
// vanished" and would silence the whole audit -- from an unreadable file, a
// bad deploy, or a typo. Removing a host is a deliberate edit to the
// inventory, one host at a time; it is never the result of reading nothing.
func (s *Service) Reconcile(ctx context.Context, entries []inventory.Entry) (ReconcileResult, error) {
	if len(entries) == 0 {
		return ReconcileResult{}, errors.New("refusing to reconcile an empty inventory: that would disable every host at once")
	}

	at := s.now().UTC()
	hosts := make([]Host, 0, len(entries))
	for _, entry := range entries {
		hosts = append(hosts, Host{
			ID:          s.newID(),
			Name:        entry.Name,
			Kind:        entry.Kind,
			Enabled:     true,
			FirstSeenAt: at,
			LastSeenAt:  at,
		})
	}
	return s.repo.Reconcile(ctx, hosts, at)
}

func (s *Service) List(ctx context.Context) ([]Host, error) { return s.repo.List(ctx) }

func (s *Service) ByName(ctx context.Context, name string) (Host, error) {
	return s.repo.ByName(ctx, name)
}
```

- [ ] **Step 5: Write the storage implementation**

Create `internal/storage/hosts.go`:

```go
package storage

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"localirs/internal/host"
)

const hostColumns = `id, name, kind, enabled, first_seen_at, last_seen_at`

// Reconcile inserts hosts the inventory has gained, advances last_seen_at on
// the ones it still lists, and DISABLES the ones it no longer does.
//
// Disabling rather than deleting is deliberate: a host's findings and sweep
// history reference its row, and deleting it would cascade that history away
// the moment someone edits a line in the inventory. A disabled host keeps its
// past while dropping out of future sweeps, which is what "removed from the
// fleet" actually means.
//
// The id on an incoming host is used only for a genuinely new row; an existing
// host keeps the id it already has, so nothing downstream that stored a host
// id ever finds it dangling.
func (p *Postgres) Reconcile(ctx context.Context, hosts []host.Host, at time.Time) (host.ReconcileResult, error) {
	var result host.ReconcileResult

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)

	names := make([]string, 0, len(hosts))
	for _, item := range hosts {
		names = append(names, item.Name)

		var inserted bool
		if err := tx.QueryRow(ctx, `
			INSERT INTO hosts (id, name, kind, enabled, first_seen_at, last_seen_at)
			VALUES ($1, $2, $3, TRUE, $4, $4)
			ON CONFLICT (name) DO UPDATE
			SET kind = EXCLUDED.kind, enabled = TRUE, last_seen_at = EXCLUDED.last_seen_at
			RETURNING (xmax = 0)
		`, item.ID, item.Name, item.Kind, at).Scan(&inserted); err != nil {
			return result, err
		}
		if inserted {
			result.Added = append(result.Added, item.Name)
		} else {
			result.Seen = append(result.Seen, item.Name)
		}
	}

	rows, err := tx.Query(ctx, `
		UPDATE hosts SET enabled = FALSE
		WHERE enabled AND name <> ALL($1)
		RETURNING name
	`, names)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return result, err
		}
		result.Removed = append(result.Removed, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return result, err
	}

	return result, tx.Commit(ctx)
}

func (p *Postgres) List(ctx context.Context) ([]host.Host, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+hostColumns+` FROM hosts ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]host.Host, 0)
	for rows.Next() {
		var item host.Host
		if err := rows.Scan(&item.ID, &item.Name, &item.Kind, &item.Enabled, &item.FirstSeenAt, &item.LastSeenAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (p *Postgres) ByName(ctx context.Context, name string) (host.Host, error) {
	var item host.Host
	err := p.pool.QueryRow(ctx, `SELECT `+hostColumns+` FROM hosts WHERE name = $1`, name).
		Scan(&item.ID, &item.Name, &item.Kind, &item.Enabled, &item.FirstSeenAt, &item.LastSeenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return host.Host{}, host.ErrNotFound
	}
	if err != nil {
		return host.Host{}, err
	}
	return item, nil
}

var _ host.Repository = (*Postgres)(nil)
```

Do not import `uuid` in this file — nothing here constructs one. If your editor adds it, remove it rather than adding a blank reference to satisfy the compiler.

- [ ] **Step 6: Write the failing storage test**

Create `internal/storage/hosts_test.go` with `//go:build integration` and `package storage_test`, using `newTestPool` from Task 2:

```go
func TestReconcileAddsSeesAndDisables(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	at := time.Now().UTC().Truncate(time.Second)

	first, err := store.Reconcile(ctx, []host.Host{
		{ID: uuid.New(), Name: "botbox", Kind: "guest"},
		{ID: uuid.New(), Name: "nexus", Kind: "node"},
	}, at)
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if len(first.Added) != 2 || len(first.Seen) != 0 || len(first.Removed) != 0 {
		t.Fatalf("first reconcile should add both: %#v", first)
	}

	botbox, err := store.ByName(ctx, "botbox")
	if err != nil {
		t.Fatalf("by name: %v", err)
	}

	// A second reconcile that drops nexus must disable it, not delete it, and
	// must leave botbox's identity untouched.
	second, err := store.Reconcile(ctx, []host.Host{
		{ID: uuid.New(), Name: "botbox", Kind: "guest"},
	}, at.Add(time.Minute))
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if len(second.Seen) != 1 || second.Seen[0] != "botbox" {
		t.Fatalf("botbox should be seen, not re-added: %#v", second)
	}
	if len(second.Removed) != 1 || second.Removed[0] != "nexus" {
		t.Fatalf("nexus should be reported removed: %#v", second)
	}

	again, err := store.ByName(ctx, "botbox")
	if err != nil {
		t.Fatalf("by name after reconcile: %v", err)
	}
	if again.ID != botbox.ID {
		t.Fatalf("an existing host must keep its id, was %v now %v", botbox.ID, again.ID)
	}
	if !again.LastSeenAt.After(botbox.LastSeenAt) {
		t.Fatalf("last_seen_at must advance for a host still in the inventory")
	}

	nexus, err := store.ByName(ctx, "nexus")
	if err != nil {
		t.Fatalf("a removed host must still exist: %v", err)
	}
	if nexus.Enabled {
		t.Fatalf("a host absent from the inventory must be disabled")
	}
}

func TestByNameReportsAnUnknownHost(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)

	if _, err := store.ByName(ctx, "nowhere"); !errors.Is(err, host.ErrNotFound) {
		t.Fatalf("expected host.ErrNotFound, got %v", err)
	}
}
```

- [ ] **Step 7: Run both suites**

```sh
go test ./... && go vet ./... && gofmt -l .
LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' \
  go test -tags=integration ./internal/storage -v
```

Expected: PASS.

- [ ] **Step 8: Commit**

```bash
git add internal/host internal/storage
git commit -m "feat(localirs): reconcile the host registry from the inventory"
```

---

### Task 5: The sweep payload contract

**Files:**
- Create: `internal/sweep/model.go`, `internal/sweep/model_test.go`

**Interfaces:**
- Produces: `sweep.SchemaV1`, `sweep.Payload`, `sweep.HostResult`, `sweep.CheckResult`, `sweep.CheckStatus` (`StatusOK`, `StatusUnavailable`), `sweep.Parse(raw []byte) (Payload, error)`, `sweep.ErrInvalidPayload`, `(HostResult).ChecksSHA256() string`.

This is the contract between the Ansible repository and the Go service. Everything downstream — the rule engine, the lifecycle, the report — reads what this produces, so it is worth being strict here.

- [ ] **Step 1: Write the failing test**

Create `internal/sweep/model_test.go`:

```go
package sweep

import (
	"errors"
	"testing"
)

const valid = `{
  "schema": "localirs.sweep.v1",
  "sweep": "fast",
  "hosts": {
    "serviceStore": {
      "reachable": true,
      "checks": {
        "disk_pressure": {"status": "ok", "data": [{"mount": "/", "pct": 41, "inode_pct": 3}]},
        "systemd_failed": {"status": "unavailable", "reason": "sudo denied"}
      }
    },
    "botbox": {"reachable": false, "checks": {}}
  }
}`

func TestParseAcceptsTheContract(t *testing.T) {
	payload, err := Parse([]byte(valid))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if payload.Sweep != "fast" {
		t.Fatalf("sweep = %q", payload.Sweep)
	}
	if len(payload.Hosts) != 2 {
		t.Fatalf("expected 2 hosts, got %d", len(payload.Hosts))
	}

	serviceStore := payload.Hosts["serviceStore"]
	if !serviceStore.Reachable {
		t.Fatalf("serviceStore should be reachable")
	}
	if got := serviceStore.Checks["disk_pressure"].Status; got != StatusOK {
		t.Fatalf("disk_pressure status = %q", got)
	}
	if got := serviceStore.Checks["systemd_failed"]; got.Status != StatusUnavailable || got.Reason != "sudo denied" {
		t.Fatalf("systemd_failed did not round-trip: %#v", got)
	}
}

func TestParseRejectsAnUnknownSchema(t *testing.T) {
	// A payload from a future or foreign producer must be refused loudly. A
	// parser that shrugged and read what it recognized would silently audit
	// a fraction of the fleet.
	const wrong = `{"schema": "localirs.sweep.v2", "sweep": "fast", "hosts": {"a": {"reachable": true, "checks": {}}}}`
	if _, err := Parse([]byte(wrong)); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestParseRejectsAnUnknownSweepName(t *testing.T) {
	const wrong = `{"schema": "localirs.sweep.v1", "sweep": "medium", "hosts": {"a": {"reachable": true, "checks": {}}}}`
	if _, err := Parse([]byte(wrong)); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestParseRejectsAnEmptyHostSet(t *testing.T) {
	// Zero hosts is not a quiet fleet, it is a broken sweep -- and treating it
	// as success would mark every host as simply "not reported" forever.
	const empty = `{"schema": "localirs.sweep.v1", "sweep": "fast", "hosts": {}}`
	if _, err := Parse([]byte(empty)); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestParseRejectsAnUnknownCheckStatus(t *testing.T) {
	const wrong = `{"schema": "localirs.sweep.v1", "sweep": "fast", "hosts": {"a": {"reachable": true, "checks": {"disk_pressure": {"status": "maybe"}}}}}`
	if _, err := Parse([]byte(wrong)); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestParseRequiresAReasonOnAnUnavailableCheck(t *testing.T) {
	// "unavailable" with no reason is a blind spot with no explanation, which
	// is exactly what the report's blind-spot section exists to prevent.
	const wrong = `{"schema": "localirs.sweep.v1", "sweep": "fast", "hosts": {"a": {"reachable": true, "checks": {"disk_pressure": {"status": "unavailable"}}}}}`
	if _, err := Parse([]byte(wrong)); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestParseRejectsMalformedJSON(t *testing.T) {
	if _, err := Parse([]byte("{not json")); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestChecksSHA256IsStableAndSensitive(t *testing.T) {
	payload, err := Parse([]byte(valid))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	first := payload.Hosts["serviceStore"].ChecksSHA256()

	again, err := Parse([]byte(valid))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if again.Hosts["serviceStore"].ChecksSHA256() != first {
		t.Fatalf("the same payload must hash identically across parses")
	}

	changed, err := Parse([]byte(`{
	  "schema": "localirs.sweep.v1",
	  "sweep": "fast",
	  "hosts": {
	    "serviceStore": {
	      "reachable": true,
	      "checks": {
	        "disk_pressure": {"status": "ok", "data": [{"mount": "/", "pct": 42, "inode_pct": 3}]},
	        "systemd_failed": {"status": "unavailable", "reason": "sudo denied"}
	      }
	    }
	  }
	}`))
	if err != nil {
		t.Fatalf("parse changed: %v", err)
	}
	if changed.Hosts["serviceStore"].ChecksSHA256() == first {
		t.Fatalf("a changed check value must change the hash, or per-host change detection is blind")
	}
}

func TestChecksSHA256IgnoresKeyOrder(t *testing.T) {
	// Ansible does not guarantee key order, and a hash that changed with it
	// would report every host as changed on every sweep.
	a, err := Parse([]byte(`{"schema":"localirs.sweep.v1","sweep":"fast","hosts":{"h":{"reachable":true,"checks":{"x":{"status":"ok"},"y":{"status":"ok"}}}}}`))
	if err != nil {
		t.Fatalf("parse a: %v", err)
	}
	b, err := Parse([]byte(`{"schema":"localirs.sweep.v1","sweep":"fast","hosts":{"h":{"reachable":true,"checks":{"y":{"status":"ok"},"x":{"status":"ok"}}}}}`))
	if err != nil {
		t.Fatalf("parse b: %v", err)
	}
	if a.Hosts["h"].ChecksSHA256() != b.Hosts["h"].ChecksSHA256() {
		t.Fatalf("check key order must not affect the hash")
	}
}
```

- [ ] **Step 2: Run it and confirm it fails**

Run: `go test ./internal/sweep -v`
Expected: FAIL — package does not exist.

- [ ] **Step 3: Write the model**

Create `internal/sweep/model.go`:

```go
package sweep

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

var ErrInvalidPayload = errors.New("invalid sweep payload")

// SchemaV1 is the only payload version this build understands. The field is
// checked rather than ignored so a producer that changes shape is refused
// loudly: a parser that read whatever it recognized from an unknown version
// would audit a fraction of the fleet and report success.
const SchemaV1 = "localirs.sweep.v1"

// CheckStatus is what a check reports about itself. There are exactly two
// values. `data` is a FIELD, not a status -- the spec's prose says "ok, data,
// or unavailable", but its own example shows data accompanying an ok status,
// and that is the shape implemented here.
type CheckStatus string

const (
	StatusOK          CheckStatus = "ok"
	StatusUnavailable CheckStatus = "unavailable"
)

// sweepNames is closed for the same reason SchemaV1 is checked: a sweep name
// nothing recognizes has no interval, no schedule, and no meaning downstream.
var sweepNames = map[string]bool{"fast": true, "slow": true}

type Payload struct {
	Schema string                `json:"schema"`
	Sweep  string                `json:"sweep"`
	Hosts  map[string]HostResult `json:"hosts"`
}

type HostResult struct {
	Reachable bool                   `json:"reachable"`
	Checks    map[string]CheckResult `json:"checks"`
}

// CheckResult is one check's outcome on one host. An unavailable check always
// carries a reason: a blind spot with no explanation is precisely what the
// report's blind-spot section exists to surface, and one with no reason cannot
// be acted on.
type CheckResult struct {
	Status CheckStatus     `json:"status"`
	Data   json.RawMessage `json:"data,omitempty"`
	Reason string          `json:"reason,omitempty"`
}

// Parse validates a raw sweep payload into the contract. Every rejection wraps
// ErrInvalidPayload so the ingestion path can record one visible `invalid`
// sweep rather than distinguishing a dozen failure types it would treat alike.
func Parse(raw []byte) (Payload, error) {
	var payload Payload
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return Payload{}, fmt.Errorf("%w: %s", ErrInvalidPayload, err)
	}

	if payload.Schema != SchemaV1 {
		return Payload{}, fmt.Errorf("%w: schema is %q, this build understands only %q", ErrInvalidPayload, payload.Schema, SchemaV1)
	}
	if !sweepNames[payload.Sweep] {
		return Payload{}, fmt.Errorf("%w: unknown sweep name %q", ErrInvalidPayload, payload.Sweep)
	}
	if len(payload.Hosts) == 0 {
		return Payload{}, fmt.Errorf("%w: no hosts reported; an empty sweep is a broken sweep, not a quiet fleet", ErrInvalidPayload)
	}

	for name, result := range payload.Hosts {
		for check, outcome := range result.Checks {
			switch outcome.Status {
			case StatusOK:
			case StatusUnavailable:
				if outcome.Reason == "" {
					return Payload{}, fmt.Errorf("%w: %s/%s is unavailable with no reason", ErrInvalidPayload, name, check)
				}
			default:
				return Payload{}, fmt.Errorf("%w: %s/%s has unknown status %q", ErrInvalidPayload, name, check, outcome.Status)
			}
		}
	}
	return payload, nil
}

// ChecksSHA256 fingerprints one host's check block for per-host change
// detection. Keys are sorted before hashing because Ansible does not guarantee
// map order, and a hash sensitive to it would mark every host changed on every
// sweep -- which is the same as detecting nothing.
func (h HostResult) ChecksSHA256() string {
	names := make([]string, 0, len(h.Checks))
	for name := range h.Checks {
		names = append(names, name)
	}
	sort.Strings(names)

	digest := sha256.New()
	fmt.Fprintf(digest, "reachable=%t\n", h.Reachable)
	for _, name := range names {
		outcome := h.Checks[name]
		fmt.Fprintf(digest, "%s\x00%s\x00%s\x00%s\n", name, outcome.Status, outcome.Reason, canonicalJSON(outcome.Data))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// canonicalJSON re-marshals a raw value through Go's encoder so that
// insignificant formatting differences -- whitespace, key order within a
// nested object -- do not change the fingerprint.
func canonicalJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return string(raw)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return string(raw)
	}
	return string(encoded)
}
```

- [ ] **Step 4: Run the tests**

Run: `go test ./internal/sweep -v`
Expected: PASS (9 tests).

- [ ] **Step 5: Commit**

```bash
git add internal/sweep
git commit -m "feat(localirs): define and validate the sweep payload contract"
```

---

### Task 6: Paimon client

**Files:**
- Create: `internal/paimon/client.go`, `internal/paimon/client_test.go`

**Interfaces:**
- Produces: `paimon.NewClient(baseURL, token string, httpClient *http.Client) *Client` with `CreateSource(ctx, CreateSourceInput) (Source, error)`, `ListSources(ctx, labels map[string]string) ([]Source, error)`, `CreateSubscription(ctx, CreateSubscriptionInput) (Subscription, error)`, `ListSubscriptions(ctx) ([]Subscription, error)`, `DatasetRaw(ctx, id uuid.UUID) ([]byte, error)`; `paimon.ErrUnexpectedStatus`.

Paimon's shipped API shapes, verified against its README at merge:

- `POST /api/v1/sources` takes `{name, connector_type, configuration, interval_seconds, labels}` and returns a source object whose `labels` is always present.
- `GET /api/v1/sources?label=k=v` is a **bare JSON array**, repeatable, ANDed by containment.
- `POST /api/v1/subscriptions` takes `{url, events, source_id, secret_env}`; `GET /api/v1/subscriptions` is a **bare JSON array**.
- `GET /api/v1/datasets/<id>/raw` returns the original bytes.
- Every route requires `Authorization: Bearer <token>`.

- [ ] **Step 1: Write the failing test**

Create `internal/paimon/client_test.go`. Drive a real `httptest.Server` so the request shape — path, method, query, headers, body — is asserted, not assumed:

```go
package paimon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

func TestCreateSourceSendsTheDocumentedShape(t *testing.T) {
	var gotPath, gotAuth, gotMethod string
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotMethod = r.URL.Path, r.Header.Get("Authorization"), r.Method
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"6f1b0c62-0f1f-4a5d-9a4a-3f0a1c2b3d4e","name":"localirs-fast","connector_type":"shell","labels":{"localirs":"sweep"}}`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "paimon-token", server.Client())
	source, err := client.CreateSource(context.Background(), CreateSourceInput{
		Name:            "localirs-fast",
		ConnectorType:   "shell",
		Configuration:   json.RawMessage(`{"command":"sh","args":["-c","true"],"timeout_seconds":60}`),
		IntervalSeconds: 300,
		Labels:          map[string]string{"localirs": "sweep"},
	})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}

	if gotMethod != http.MethodPost || gotPath != "/api/v1/sources" {
		t.Fatalf("request was %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer paimon-token" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotBody["connector_type"] != "shell" {
		t.Fatalf("body did not carry connector_type: %#v", gotBody)
	}
	if source.Name != "localirs-fast" {
		t.Fatalf("decoded source = %#v", source)
	}
}

func TestListSourcesSendsRepeatableLabelFilters(t *testing.T) {
	var gotQuery []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()["label"]
		// Paimon returns a BARE array, not an envelope.
		_, _ = w.Write([]byte(`[{"id":"6f1b0c62-0f1f-4a5d-9a4a-3f0a1c2b3d4e","name":"localirs-fast","connector_type":"shell","labels":{"localirs":"sweep","sweep":"fast"}}]`))
	}))
	defer server.Close()

	client := NewClient(server.URL, "paimon-token", server.Client())
	sources, err := client.ListSources(context.Background(), map[string]string{"localirs": "sweep", "sweep": "fast"})
	if err != nil {
		t.Fatalf("list sources: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("expected 1 source, got %d", len(sources))
	}
	if len(gotQuery) != 2 {
		t.Fatalf("expected two repeated label parameters, got %#v", gotQuery)
	}
	for _, value := range gotQuery {
		if value != "localirs=sweep" && value != "sweep=fast" {
			t.Fatalf("unexpected label filter %q", value)
		}
	}
}

func TestDatasetRawReturnsTheBytesUnchanged(t *testing.T) {
	const payload = `{"schema":"localirs.sweep.v1"}`
	id := uuid.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/datasets/"+id.String()+"/raw" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()

	client := NewClient(server.URL, "paimon-token", server.Client())
	raw, err := client.DatasetRaw(context.Background(), id)
	if err != nil {
		t.Fatalf("dataset raw: %v", err)
	}
	if string(raw) != payload {
		t.Fatalf("bytes were altered in transit: %q", raw)
	}
}

func TestAnUnexpectedStatusIsReportedWithItsCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("nope"))
	}))
	defer server.Close()

	client := NewClient(server.URL, "paimon-token", server.Client())
	_, err := client.ListSources(context.Background(), nil)
	if err == nil {
		t.Fatalf("expected an error")
	}
	if !errors.Is(err, ErrUnexpectedStatus) {
		t.Fatalf("expected ErrUnexpectedStatus, got %v", err)
	}
	if !strings.Contains(err.Error(), "403") {
		t.Fatalf("the status code must appear in the error: %v", err)
	}
}

func TestTheTokenNeverAppearsInAnError(t *testing.T) {
	// Errors from this client are logged and, later, persisted. A token that
	// leaked into one would end up in exactly the places the whole
	// credentials-are-named rule exists to keep it out of.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client := NewClient(server.URL, "super-secret-token", server.Client())
	_, err := client.ListSources(context.Background(), nil)
	if err == nil {
		t.Fatalf("expected an error")
	}
	if strings.Contains(err.Error(), "super-secret-token") {
		t.Fatalf("the token must never reach an error string: %v", err)
	}
}
```

Add `"errors"` and `"strings"` to the imports.

- [ ] **Step 2: Run it and confirm it fails**

Run: `go test ./internal/paimon -v`
Expected: FAIL — package does not exist.

- [ ] **Step 3: Write the client**

Create `internal/paimon/client.go`. Key points to implement:

- `ErrUnexpectedStatus = errors.New("unexpected Paimon status")`, wrapped with the code and a bounded excerpt of the body (cap the excerpt at 512 bytes — a Paimon error body is short, and an unbounded one would flow into logs).
- The token goes only into the `Authorization` header. It is never formatted into an error, a URL, or a log field.
- `Source` and `Subscription` decode only the fields LocalIRS uses (`id`, `name`, `connector_type`, `labels`; and `id`, `url`, `events`, `source_id`), so a Paimon response gaining a field does not break the client.
- Every request carries a context; the caller supplies the `*http.Client` and its timeout.

```go
package paimon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

var ErrUnexpectedStatus = errors.New("unexpected Paimon status")

const errorBodyExcerptBytes = 512

type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

func NewClient(baseURL, token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), token: token, http: httpClient}
}

type Source struct {
	ID            uuid.UUID         `json:"id"`
	Name          string            `json:"name"`
	ConnectorType string            `json:"connector_type"`
	Labels        map[string]string `json:"labels"`
}

type CreateSourceInput struct {
	Name            string            `json:"name"`
	ConnectorType   string            `json:"connector_type"`
	Configuration   json.RawMessage   `json:"configuration"`
	IntervalSeconds int               `json:"interval_seconds,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
}

type Subscription struct {
	ID       uuid.UUID  `json:"id"`
	URL      string     `json:"url"`
	Events   []string   `json:"events"`
	SourceID *uuid.UUID `json:"source_id"`
}

type CreateSubscriptionInput struct {
	URL       string   `json:"url"`
	Events    []string `json:"events"`
	SourceID  *string  `json:"source_id,omitempty"`
	SecretEnv string   `json:"secret_env,omitempty"`
}

// do issues one request and decodes a JSON response into out, or returns a
// wrapped ErrUnexpectedStatus. The token is set as a header here and appears
// nowhere else -- not in the URL, not in an error, not in a log field.
func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode > 299 {
		excerpt, _ := io.ReadAll(io.LimitReader(response.Body, errorBodyExcerptBytes))
		return fmt.Errorf("%w: %s %s returned %d: %s", ErrUnexpectedStatus, method, path, response.StatusCode, strings.TrimSpace(string(excerpt)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(response.Body).Decode(out)
}

func (c *Client) CreateSource(ctx context.Context, input CreateSourceInput) (Source, error) {
	var source Source
	err := c.do(ctx, http.MethodPost, "/api/v1/sources", input, &source)
	return source, err
}

// ListSources filters by label. Paimon returns a bare JSON array here, not an
// envelope -- matching its sources and corrections routes.
func (c *Client) ListSources(ctx context.Context, labels map[string]string) ([]Source, error) {
	query := url.Values{}
	for key, value := range labels {
		query.Add("label", key+"="+value)
	}
	path := "/api/v1/sources"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	sources := make([]Source, 0)
	err := c.do(ctx, http.MethodGet, path, nil, &sources)
	return sources, err
}

func (c *Client) CreateSubscription(ctx context.Context, input CreateSubscriptionInput) (Subscription, error) {
	var subscription Subscription
	err := c.do(ctx, http.MethodPost, "/api/v1/subscriptions", input, &subscription)
	return subscription, err
}

func (c *Client) ListSubscriptions(ctx context.Context) ([]Subscription, error) {
	subscriptions := make([]Subscription, 0)
	err := c.do(ctx, http.MethodGet, "/api/v1/subscriptions", nil, &subscriptions)
	return subscriptions, err
}

// DatasetRaw fetches a dataset's original bytes. LocalIRS parses these itself
// and never reads Paimon's discovered structure, so a discovery failure on a
// sweep payload cannot blind the audit.
func (c *Client) DatasetRaw(ctx context.Context, id uuid.UUID) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/datasets/"+id.String()+"/raw", nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)

	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode > 299 {
		excerpt, _ := io.ReadAll(io.LimitReader(response.Body, errorBodyExcerptBytes))
		return nil, fmt.Errorf("%w: dataset raw returned %d: %s", ErrUnexpectedStatus, response.StatusCode, strings.TrimSpace(string(excerpt)))
	}
	return io.ReadAll(response.Body)
}
```

- [ ] **Step 4: Run the tests**

Run: `go test ./internal/paimon -v`
Expected: PASS (5 tests).

- [ ] **Step 5: Commit**

```bash
git add internal/paimon
git commit -m "feat(localirs): add the Paimon client"
```

---

### Task 7: Sweep ingestion

**Files:**
- Create: `internal/sweep/service.go`, `internal/sweep/service_test.go`, `internal/storage/sweeps.go`, `internal/storage/sweeps_test.go`

**Interfaces:**
- Consumes: `sweep.Parse`, `host.Repository`, `paimon.Client.DatasetRaw`.
- Produces: `sweep.Record`, `sweep.HostRecord`, `sweep.Repository` (`Record(ctx, Record) error`, `LastReceivedAt(ctx, sweepName string) (time.Time, bool, error)`), `sweep.NewService(fetcher DatasetFetcher, hosts host.Repository, repo Repository, now func() time.Time, newID func() uuid.UUID) *Service` with `Ingest(ctx, datasetID uuid.UUID) (Record, error)`.

Ingestion is the join point: a dataset id arrives, the payload is fetched and parsed, its hosts are matched against the registry, and what each host reported is recorded.

- [ ] **Step 1: Write the failing service test**

Create `internal/sweep/service_test.go`:

```go
package sweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/host"
)

type fakeFetcher struct {
	raw []byte
	err error
}

func (f fakeFetcher) DatasetRaw(context.Context, uuid.UUID) ([]byte, error) {
	return f.raw, f.err
}

type fakeHosts struct {
	byName map[string]host.Host
}

func (f fakeHosts) Reconcile(context.Context, []host.Host, time.Time) (host.ReconcileResult, error) {
	return host.ReconcileResult{}, nil
}

func (f fakeHosts) List(context.Context) ([]host.Host, error) { return nil, nil }

func (f fakeHosts) ByName(_ context.Context, name string) (host.Host, error) {
	item, ok := f.byName[name]
	if !ok {
		return host.Host{}, host.ErrNotFound
	}
	return item, nil
}

type fakeSweeps struct {
	records []Record
	err     error
}

func (f *fakeSweeps) Record(_ context.Context, record Record) error {
	if f.err != nil {
		return f.err
	}
	f.records = append(f.records, record)
	return nil
}

func (f *fakeSweeps) LastReceivedAt(context.Context, string) (time.Time, bool, error) {
	return time.Time{}, false, nil
}

func registry(names ...string) fakeHosts {
	byName := make(map[string]host.Host, len(names))
	for _, name := range names {
		byName[name] = host.Host{ID: uuid.New(), Name: name, Kind: "guest", Enabled: true}
	}
	return fakeHosts{byName: byName}
}

const fastPayload = `{
  "schema": "localirs.sweep.v1",
  "sweep": "fast",
  "hosts": {
    "serviceStore": {"reachable": true, "checks": {"systemd_failed": {"status": "ok"}}},
    "botbox": {"reachable": false, "checks": {}}
  }
}`

func newTestService(raw string, fetchErr error, hosts fakeHosts, repo *fakeSweeps) *Service {
	fixed := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	return NewService(
		fakeFetcher{raw: []byte(raw), err: fetchErr},
		hosts,
		repo,
		func() time.Time { return fixed },
		uuid.New,
	)
}

func TestIngestRecordsEveryKnownHost(t *testing.T) {
	repo := &fakeSweeps{}
	service := newTestService(fastPayload, nil, registry("serviceStore", "botbox"), repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.Outcome != OutcomeOK {
		t.Fatalf("outcome = %q, want %q (error=%q)", record.Outcome, OutcomeOK, record.Error)
	}
	if record.HostCount != 2 || len(record.Hosts) != 2 {
		t.Fatalf("expected 2 hosts, got count=%d records=%d", record.HostCount, len(record.Hosts))
	}
	if len(repo.records) != 1 {
		t.Fatalf("expected exactly one persisted sweep, got %d", len(repo.records))
	}
	for _, item := range record.Hosts {
		if item.ChecksSHA256 == "" {
			t.Fatalf("every host record needs a fingerprint: %#v", item)
		}
		if item.Name == "botbox" && item.Reachable {
			t.Fatalf("botbox reported unreachable and must be recorded as such")
		}
	}
}

func TestIngestReportsInventoryDriftWithoutDiscardingTheSweep(t *testing.T) {
	repo := &fakeSweeps{}
	// serviceStore is known; botbox is in the payload but not the registry.
	service := newTestService(fastPayload, nil, registry("serviceStore"), repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if record.Outcome != OutcomePartial {
		t.Fatalf("outcome = %q, want %q", record.Outcome, OutcomePartial)
	}
	if !strings.Contains(record.Error, "botbox") {
		t.Fatalf("the unknown host must be named in the error: %q", record.Error)
	}
	if len(record.Hosts) != 1 || record.Hosts[0].Name != "serviceStore" {
		t.Fatalf("the known host's data must still be recorded: %#v", record.Hosts)
	}
}

func TestIngestRecordsAnUnparseablePayloadAsInvalid(t *testing.T) {
	repo := &fakeSweeps{}
	service := newTestService("{not json", nil, registry("serviceStore"), repo)

	record, err := service.Ingest(context.Background(), uuid.New())
	if !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
	if record.Outcome != OutcomeInvalid {
		t.Fatalf("outcome = %q, want %q", record.Outcome, OutcomeInvalid)
	}
	if record.Error == "" {
		t.Fatalf("an invalid sweep must carry the parse error, or the failure is untraceable")
	}
	if len(record.Hosts) != 0 {
		t.Fatalf("nothing is known about any host, so no host rows: %#v", record.Hosts)
	}
	// The record is still persisted: a broken producer must leave a durable
	// trace rather than only a log line that scrolls away.
	if len(repo.records) != 1 {
		t.Fatalf("an invalid sweep must still be recorded, got %d rows", len(repo.records))
	}
}

func TestIngestRecordsNothingWhenTheFetchFails(t *testing.T) {
	repo := &fakeSweeps{}
	service := newTestService("", errors.New("paimon unreachable"), registry("serviceStore"), repo)

	if _, err := service.Ingest(context.Background(), uuid.New()); err == nil {
		t.Fatalf("expected the fetch error to surface")
	}
	// Nothing is known -- not even that the sweep was malformed -- so nothing
	// may be asserted about it in the database.
	if len(repo.records) != 0 {
		t.Fatalf("a failed fetch must record no sweep, got %d", len(repo.records))
	}
}

func TestIngestSurfacesAPersistenceFailure(t *testing.T) {
	repo := &fakeSweeps{err: errors.New("database down")}
	service := newTestService(fastPayload, nil, registry("serviceStore", "botbox"), repo)

	if _, err := service.Ingest(context.Background(), uuid.New()); err == nil {
		t.Fatalf("a failed write must surface, or the caller reports success for a sweep it did not store")
	}
}
```

Add `"strings"` to the imports.

- [ ] **Step 2: Run and confirm failure**

Run: `go test ./internal/sweep -run TestIngest -v`
Expected: FAIL — `NewService` undefined.

- [ ] **Step 3: Write the service**

Create `internal/sweep/service.go`:

```go
package sweep

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"localirs/internal/host"
)

const (
	OutcomeOK      = "ok"
	OutcomePartial = "partial"
	OutcomeInvalid = "invalid"
)

// Record is one ingested sweep as it will be persisted.
type Record struct {
	ID         uuid.UUID
	Sweep      string
	DatasetID  uuid.UUID
	ReceivedAt time.Time
	HostCount  int
	Outcome    string
	Error      string
	Hosts      []HostRecord
}

// HostRecord is what one registry host reported in one sweep.
type HostRecord struct {
	HostID       uuid.UUID
	Name         string
	Reachable    bool
	ChecksSHA256 string
}

// DatasetFetcher is the slice of the Paimon client this service needs.
// *paimon.Client satisfies it directly.
type DatasetFetcher interface {
	DatasetRaw(ctx context.Context, id uuid.UUID) ([]byte, error)
}

type Repository interface {
	// Record persists one sweep and its host rows. A dataset id already
	// recorded is a no-op, not an error: Paimon's delivery is at-least-once,
	// so the same notification legitimately arrives twice.
	Record(ctx context.Context, record Record) error
	LastReceivedAt(ctx context.Context, sweepName string) (time.Time, bool, error)
}

type Service struct {
	fetcher DatasetFetcher
	hosts   host.Repository
	repo    Repository
	now     func() time.Time
	newID   func() uuid.UUID
}

func NewService(fetcher DatasetFetcher, hosts host.Repository, repo Repository, now func() time.Time, newID func() uuid.UUID) *Service {
	if now == nil {
		now = time.Now
	}
	if newID == nil {
		newID = uuid.New
	}
	return &Service{fetcher: fetcher, hosts: hosts, repo: repo, now: now, newID: newID}
}

// Ingest fetches one dataset's raw bytes, parses them against the sweep
// contract, resolves the hosts it names against the registry, and records what
// each reported.
//
// The three outcomes are deliberately distinct rather than collapsed into
// success and failure. `invalid` means the producer is broken and NOTHING is
// known about any host. `partial` means the payload is good but names a host
// the registry does not, which is inventory drift: the other hosts' data is
// real and discarding it would punish the whole fleet for one edit, while
// dropping the unknown host silently would hide the drift that caused it.
// `ok` means every named host resolved.
//
// A fetch failure records nothing at all, because unlike a parse failure it
// leaves nothing that can be truthfully asserted -- not even that the sweep
// was malformed.
func (s *Service) Ingest(ctx context.Context, datasetID uuid.UUID) (Record, error) {
	raw, err := s.fetcher.DatasetRaw(ctx, datasetID)
	if err != nil {
		return Record{}, fmt.Errorf("fetch dataset %s: %w", datasetID, err)
	}

	record := Record{
		ID:         s.newID(),
		DatasetID:  datasetID,
		ReceivedAt: s.now().UTC(),
	}

	payload, parseErr := Parse(raw)
	if parseErr != nil {
		record.Sweep = "unknown"
		record.Outcome = OutcomeInvalid
		record.Error = parseErr.Error()
		if err := s.repo.Record(ctx, record); err != nil {
			return record, err
		}
		return record, parseErr
	}

	record.Sweep = payload.Sweep
	record.HostCount = len(payload.Hosts)

	// Sorted so a drift message and the persisted host order are stable
	// between runs rather than following Go's map iteration.
	names := make([]string, 0, len(payload.Hosts))
	for name := range payload.Hosts {
		names = append(names, name)
	}
	sort.Strings(names)

	var unknown []string
	for _, name := range names {
		result := payload.Hosts[name]
		known, err := s.hosts.ByName(ctx, name)
		if errors.Is(err, host.ErrNotFound) {
			unknown = append(unknown, name)
			continue
		}
		if err != nil {
			return record, fmt.Errorf("resolve host %q: %w", name, err)
		}
		record.Hosts = append(record.Hosts, HostRecord{
			HostID:       known.ID,
			Name:         known.Name,
			Reachable:    result.Reachable,
			ChecksSHA256: result.ChecksSHA256(),
		})
	}

	record.Outcome = OutcomeOK
	if len(unknown) > 0 {
		record.Outcome = OutcomePartial
		record.Error = "hosts not in the registry: " + strings.Join(unknown, ", ")
	}

	if err := s.repo.Record(ctx, record); err != nil {
		return record, err
	}
	return record, nil
}
```

- [ ] **Step 4: Write the storage implementation**

Create `internal/storage/sweeps.go`:

```go
package storage

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"localirs/internal/sweep"
)

// Record persists one sweep and its host rows in a single transaction.
//
// ON CONFLICT (dataset_id) DO NOTHING is the whole redelivery story: Paimon's
// subscription delivery is at-least-once by design, so the same notification
// legitimately arrives twice, and a second insert must be a no-op rather than
// a second sweep that never happened. The host rows are skipped along with it,
// since they belong to the sweep row that was not created.
func (p *Postgres) Record(ctx context.Context, record sweep.Record) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var storedID string
	err = tx.QueryRow(ctx, `
		INSERT INTO sweeps (id, sweep, dataset_id, received_at, host_count, outcome, error)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''))
		ON CONFLICT (dataset_id) DO NOTHING
		RETURNING id
	`, record.ID, record.Sweep, record.DatasetID, record.ReceivedAt, record.HostCount, record.Outcome, record.Error).Scan(&storedID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Already recorded. Committing an empty transaction keeps the caller's
		// path identical for a first delivery and a redelivery.
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}

	for _, item := range record.Hosts {
		if _, err := tx.Exec(ctx, `
			INSERT INTO sweep_hosts (sweep_id, host_id, reachable, checks_sha256)
			VALUES ($1, $2, $3, $4)
		`, record.ID, item.HostID, item.Reachable, item.ChecksSHA256); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// LastReceivedAt reports when a sweep last landed, and whether it ever has.
// The boolean matters: a sweep that has never run is the most important
// staleness there is, and returning a zero time indistinguishable from
// "1970" would let a caller report it as merely old.
func (p *Postgres) LastReceivedAt(ctx context.Context, sweepName string) (time.Time, bool, error) {
	var receivedAt time.Time
	err := p.pool.QueryRow(ctx, `
		SELECT received_at FROM sweeps
		WHERE sweep = $1
		ORDER BY received_at DESC
		LIMIT 1
	`, sweepName).Scan(&receivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return receivedAt, true, nil
}

var _ sweep.Repository = (*Postgres)(nil)
```

- [ ] **Step 5: Write the failing storage test**

Add `internal/storage/sweeps_test.go` with `//go:build integration` and `package storage_test`, using `newTestPool` from Task 2:

```go
func seedHost(t *testing.T, ctx context.Context, store *storage.Postgres, name string) host.Host {
	t.Helper()
	if _, err := store.Reconcile(ctx, []host.Host{{ID: uuid.New(), Name: name, Kind: "guest"}}, time.Now().UTC()); err != nil {
		t.Fatalf("seed host: %v", err)
	}
	item, err := store.ByName(ctx, name)
	if err != nil {
		t.Fatalf("read seeded host: %v", err)
	}
	return item
}

func TestRecordPersistsASweepAndItsHosts(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")

	record := sweep.Record{
		ID:         uuid.New(),
		Sweep:      "fast",
		DatasetID:  uuid.New(),
		ReceivedAt: time.Now().UTC().Truncate(time.Second),
		HostCount:  1,
		Outcome:    sweep.OutcomeOK,
		Hosts: []sweep.HostRecord{{
			HostID:       seeded.ID,
			Name:         seeded.Name,
			Reachable:    true,
			ChecksSHA256: "0000000000000000000000000000000000000000000000000000000000000000",
		}},
	}
	if err := store.Record(ctx, record); err != nil {
		t.Fatalf("record: %v", err)
	}

	var sweeps, hosts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweeps`).Scan(&sweeps); err != nil {
		t.Fatalf("count sweeps: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweep_hosts`).Scan(&hosts); err != nil {
		t.Fatalf("count sweep_hosts: %v", err)
	}
	if sweeps != 1 || hosts != 1 {
		t.Fatalf("expected 1 sweep and 1 host row, got %d and %d", sweeps, hosts)
	}
}

func TestRecordingTheSameDatasetTwiceIsANoOp(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")

	datasetID := uuid.New()
	build := func() sweep.Record {
		return sweep.Record{
			ID:         uuid.New(), // a redelivery is a fresh Record with a new id
			Sweep:      "fast",
			DatasetID:  datasetID,
			ReceivedAt: time.Now().UTC(),
			HostCount:  1,
			Outcome:    sweep.OutcomeOK,
			Hosts: []sweep.HostRecord{{
				HostID:       seeded.ID,
				Name:         seeded.Name,
				Reachable:    true,
				ChecksSHA256: "1111111111111111111111111111111111111111111111111111111111111111",
			}},
		}
	}

	if err := store.Record(ctx, build()); err != nil {
		t.Fatalf("first record: %v", err)
	}
	if err := store.Record(ctx, build()); err != nil {
		t.Fatalf("redelivery must not error: %v", err)
	}

	var sweeps, hosts int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweeps`).Scan(&sweeps); err != nil {
		t.Fatalf("count sweeps: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sweep_hosts`).Scan(&hosts); err != nil {
		t.Fatalf("count sweep_hosts: %v", err)
	}
	if sweeps != 1 || hosts != 1 {
		t.Fatalf("at-least-once delivery must yield exactly one sweep, got %d sweeps and %d host rows", sweeps, hosts)
	}
}

func TestLastReceivedAtDistinguishesNeverRunFromOld(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)

	if _, ever, err := store.LastReceivedAt(ctx, "slow"); err != nil || ever {
		t.Fatalf("a sweep that never ran must report ever=false, got ever=%v err=%v", ever, err)
	}

	seeded := seedHost(t, ctx, store, "serviceStore")
	at := time.Now().UTC().Truncate(time.Second)
	if err := store.Record(ctx, sweep.Record{
		ID: uuid.New(), Sweep: "fast", DatasetID: uuid.New(), ReceivedAt: at,
		HostCount: 1, Outcome: sweep.OutcomeOK,
		Hosts: []sweep.HostRecord{{HostID: seeded.ID, Name: seeded.Name, Reachable: true, ChecksSHA256: "2222222222222222222222222222222222222222222222222222222222222222"}},
	}); err != nil {
		t.Fatalf("record: %v", err)
	}

	got, ever, err := store.LastReceivedAt(ctx, "fast")
	if err != nil || !ever {
		t.Fatalf("expected a recorded sweep, got ever=%v err=%v", ever, err)
	}
	if !got.Equal(at) {
		t.Fatalf("last received = %v, want %v", got, at)
	}
}
```

- [ ] **Step 6: Run both suites**

```sh
go test ./... && go vet ./... && gofmt -l .
LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' \
  go test -tags=integration ./internal/storage -v
```

Expected: PASS.

- [ ] **Step 7: Commit**

```bash
git add internal/sweep internal/storage
git commit -m "feat(localirs): ingest sweep payloads into per-host records"
```

---

### Task 8: HTTP surface and process wiring

**Files:**
- Create: `internal/httpapi/server.go`, `internal/httpapi/server_test.go`, `internal/app/app.go`, `cmd/localirs/main.go`

**Interfaces:**
- Consumes: everything above.
- Produces: `POST /webhooks/paimon`, `GET /healthz`; `app.NewHandlerAndServices(cfg Config, pool *pgxpool.Pool, logger *slog.Logger) (http.Handler, Services, error)`.

- [ ] **Step 1: Write the failing handler test**

`POST /webhooks/paimon` accepts Paimon's delivery body:

```json
{"event":"dataset.discovered","dataset_id":"5c9e...","status":"complete"}
```

Required behavior, each with a test:

- A well-formed delivery triggers ingestion and returns `204`.
- **A `"status":"failed"` delivery is ingested exactly like `"complete"`** — LocalIRS parses raw bytes and never consults Paimon's discovery, so a discovery failure must not skip the sweep.
- An unknown event name returns `202` and ingests nothing. Paimon's vocabulary may grow; an unrecognized event is not an error, but it must not be silently treated as a known one either — log it with a stable `error_class`.
- A malformed body returns `400`.
- An ingestion failure returns `500` **after** the sweep has been recorded as `invalid` where possible, so the failure leaves a durable trace rather than only a status code.
- The route requires the webhook secret when one is configured, and rejects a wrong one with `401`. When none is configured, the route accepts unauthenticated deliveries — Paimon supports that on a trusted network.

`GET /healthz` returns `200` with per-sweep staleness:

```json
{
  "status": "ok",
  "sweeps": [
    {"sweep": "fast", "last_received_at": "2026-08-30T09:00:00Z", "stale": false},
    {"sweep": "slow", "last_received_at": null, "stale": true}
  ]
}
```

A sweep with no recorded dataset is `stale: true` — never having run is the most important staleness there is, and reporting it as healthy would be the exact silent failure this service exists to prevent. `status` is `"degraded"` when any sweep is stale.

**`GET /healthz` requires no bearer token.** It is the endpoint an operator or a process supervisor hits when something is already wrong, and gating it behind the token that may itself be misconfigured makes it useless precisely when it is needed.

- [ ] **Step 2: Implement the handler**

Create `internal/httpapi/server.go`:

```go
package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"localirs/internal/auth"
	"localirs/internal/sweep"
)

const maxWebhookBytes int64 = 64 * 1024

type Dependencies struct {
	Auth   auth.Validator
	Sweeps *sweep.Service
	// WebhookSecret is what an inbound Paimon delivery must present. Empty
	// means unauthenticated delivery is accepted, which Paimon supports on a
	// trusted network and which config validation already forced the operator
	// to choose deliberately rather than fall into.
	WebhookSecret string
	// SweepIntervals maps a sweep name to how often it should land. It drives
	// the staleness calculation, and its keys are the sweeps /healthz reports
	// on -- including ones that have never run.
	SweepIntervals map[string]time.Duration
	StaleFactor    int
	Now            func() time.Time
	Logger         *slog.Logger
}

type handler struct {
	deps   Dependencies
	logger *slog.Logger
	mux    *http.ServeMux
	// webhookAuth is built once at construction rather than per request.
	// present is false when no secret is configured, which is the supported
	// unauthenticated mode rather than an unset field to test for.
	webhookAuth    auth.Validator
	webhookAuthSet bool
}

func NewHandler(deps Dependencies) http.Handler {
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}

	h := &handler{deps: deps, logger: logger, mux: http.NewServeMux()}
	if deps.WebhookSecret != "" {
		// A configured secret that cannot build a validator is a startup
		// problem, not a per-request one; config validation already rejected
		// a blank secret, so this cannot fail in practice.
		validator, err := auth.New(deps.WebhookSecret)
		if err == nil {
			h.webhookAuth, h.webhookAuthSet = validator, true
		}
	}
	h.mux.HandleFunc("POST /webhooks/paimon", h.handlePaimonWebhook)
	h.mux.HandleFunc("GET /healthz", h.handleHealthz)
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

type paimonDelivery struct {
	Event     string `json:"event"`
	DatasetID string `json:"dataset_id"`
	Status    string `json:"status"`
}

// handlePaimonWebhook receives a subscription delivery and ingests the dataset
// it names.
//
// It is authenticated by the webhook secret rather than the service's own
// bearer token: Paimon holds only the secret, and the two credentials answer
// different questions -- one is "is this Paimon", the other is "is this the
// operator".
func (h *handler) handlePaimonWebhook(w http.ResponseWriter, r *http.Request) {
	if h.webhookAuthSet && !h.webhookAuth.ValidAuthorizationHeader(r.Header.Get("Authorization")) {
		h.logger.Warn("webhook rejected", "error_class", "unauthorized")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	var delivery paimonDelivery
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWebhookBytes)).Decode(&delivery); err != nil {
		h.logger.Warn("webhook rejected", "error_class", "malformed_body", "error", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// Paimon's event vocabulary is closed today but may grow. An unrecognized
	// event is not an error -- refusing it would make a future Paimon look
	// broken -- but it must not be silently treated as one we understand
	// either, so it is logged and acknowledged without ingesting.
	if delivery.Event != "dataset.discovered" {
		h.logger.Info("webhook ignored", "error_class", "unknown_event", "event", delivery.Event)
		w.WriteHeader(http.StatusAccepted)
		return
	}

	datasetID, err := uuid.Parse(delivery.DatasetID)
	if err != nil {
		h.logger.Warn("webhook rejected", "error_class", "malformed_dataset_id")
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// A "failed" status is ingested exactly like "complete". LocalIRS parses
	// the raw bytes itself and never reads Paimon's discovered structure, so a
	// discovery failure says nothing about whether the sweep document is
	// readable -- skipping it would blind the audit for no reason.
	record, err := h.deps.Sweeps.Ingest(r.Context(), datasetID)
	switch {
	case err == nil:
		h.logger.Info("sweep ingested", "sweep", record.Sweep, "outcome", record.Outcome, "hosts", len(record.Hosts))
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, sweep.ErrInvalidPayload):
		// The sweep was recorded as invalid, so the failure is durable. 204
		// rather than 500: Paimon did its job, and retrying the delivery would
		// not make an unparseable payload parse.
		h.logger.Error("sweep invalid", "error_class", "invalid_payload", "dataset_id", datasetID, "error", err)
		w.WriteHeader(http.StatusNoContent)
	default:
		h.logger.Error("sweep ingestion failed", "error_class", "ingestion", "dataset_id", datasetID, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
	}
}

type sweepHealth struct {
	Sweep          string     `json:"sweep"`
	LastReceivedAt *time.Time `json:"last_received_at"`
	Stale          bool       `json:"stale"`
}

type healthResponse struct {
	Status string        `json:"status"`
	Sweeps []sweepHealth `json:"sweeps"`
}

// handleHealthz reports per-sweep staleness.
//
// It requires no bearer token on purpose. This is the endpoint an operator or
// a process supervisor reaches for when something is already wrong, and gating
// it behind a credential that may itself be the thing misconfigured would make
// it useless exactly when it is needed. It exposes no fleet data -- only
// whether sweeps are arriving.
func (h *handler) handleHealthz(w http.ResponseWriter, r *http.Request) {
	now := h.deps.Now().UTC()
	response := healthResponse{Status: "ok", Sweeps: make([]sweepHealth, 0, len(h.deps.SweepIntervals))}

	names := make([]string, 0, len(h.deps.SweepIntervals))
	for name := range h.deps.SweepIntervals {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		item := sweepHealth{Sweep: name}
		receivedAt, ever, err := h.deps.Sweeps.LastReceivedAt(r.Context(), name)
		if err != nil {
			h.logger.Error("health check failed", "error_class", "persistence", "sweep", name, "error", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if ever {
			stamp := receivedAt
			item.LastReceivedAt = &stamp
			deadline := receivedAt.Add(h.deps.SweepIntervals[name] * time.Duration(h.deps.StaleFactor))
			item.Stale = now.After(deadline)
		} else {
			// Never having run is the most important staleness there is.
			// Reporting it as healthy would be precisely the silent failure
			// this service exists to prevent.
			item.Stale = true
		}
		if item.Stale {
			response.Status = "degraded"
		}
		response.Sweeps = append(response.Sweeps, item)
	}

	// 200 even when degraded: the body carries the verdict, and a non-200
	// would make a supervisor restart a service whose only problem is that
	// something upstream stopped feeding it.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(response)
}
```

Add `"sort"` to the imports. `sweep.Service` needs a `LastReceivedAt(ctx, name) (time.Time, bool, error)` pass-through to its repository — add it in this task.

- [ ] **Step 3: Write the handler tests**

Create `internal/httpapi/server_test.go` proving each behavior above. Build the handler over a `sweep.Service` wired to the fakes from Task 7, and assert:

```go
func TestWebhookIngestsACompleteDelivery(t *testing.T)              // 204, one ingest
func TestWebhookIngestsAFailedDeliveryToo(t *testing.T)             // 204, one ingest
func TestWebhookAcknowledgesAnUnknownEventWithoutIngesting(t *testing.T) // 202, zero ingests
func TestWebhookRejectsAMalformedBody(t *testing.T)                 // 400
func TestWebhookRejectsAMalformedDatasetID(t *testing.T)            // 400
func TestWebhookRejectsAWrongSecret(t *testing.T)                   // 401
func TestWebhookAcceptsAnyCallerWhenNoSecretIsConfigured(t *testing.T)
func TestHealthzReportsANeverRunSweepAsStale(t *testing.T)          // slow: stale, status degraded
func TestHealthzReportsARecentSweepAsFresh(t *testing.T)            // fast: not stale
func TestHealthzNeedsNoBearerToken(t *testing.T)                    // 200 with no Authorization header
```

For the staleness tests inject a fixed `Now` and a short interval so the boundary is exact rather than time-dependent.

- [ ] **Step 4: Wire the process**

`internal/app/app.go` assembles: pool → `storage.NewPostgres` → `paimon.NewClient` → `host.NewService` → `sweep.NewService` → `httpapi.NewHandler`. Expose `Services{Hosts *host.Service, Sweeps *sweep.Service, Paimon *paimon.Client}` so `main` can run bootstrap and the reconcile against the same instances the handler uses.

Sweep intervals live here, one place, as `map[string]time.Duration{"fast": 5 * time.Minute, "slow": 24 * time.Hour}` — the same numbers Task 9 registers with Paimon. Define them as exported constants in `internal/app` and use them in both, so the schedule and the staleness threshold cannot drift apart.

`cmd/localirs/main.go` in order: load config; open pool; `storage.ApplyMigrations`; read and parse the inventory file; `hosts.Reconcile` and **log its result — added, seen, and removed host names**, because inventory drift is an event an operator should see once, at the moment it takes effect; `bootstrap.Ensure`; start the HTTP server; wait for SIGINT/SIGTERM; shut down with a bounded drain.

A bootstrap failure is fatal. A service that started having failed to register its own collection would sit there looking healthy while receiving nothing forever.

- [ ] **Step 5: Run everything and commit**

```sh
go test ./... && go vet ./... && gofmt -l . && go build -o bin/localirs ./cmd/localirs
```

```bash
git add internal/httpapi internal/app internal/sweep cmd
git commit -m "feat(localirs): serve the Paimon webhook and a health endpoint"
```

---

### Task 9: Idempotent Paimon bootstrap

**Files:**
- Create: `internal/bootstrap/bootstrap.go`, `internal/bootstrap/bootstrap_test.go`

**Interfaces:**
- Consumes: `paimon.Client`.
- Produces: `bootstrap.Ensure(ctx context.Context, client SourceAndSubscriptionAPI, opts Options) (Result, error)`.

On every start, LocalIRS must guarantee that Paimon has exactly one fast-sweep source and one subscription pointing back at it — without creating duplicates on the second start.

- [ ] **Step 1: Write the failing test**

Cover:

- **First start** creates the source and the subscription.
- **Second start creates nothing.** This is the whole point: the source is found by label (`localirs=sweep`, `sweep=fast`), and the subscription by its URL and event.
- The created source carries `connector_type: "shell"`, the sweep's interval, and both labels.
- The subscription is filtered to the created source's id, so LocalIRS is not notified about every unrelated dataset in Paimon.
- `secret_env` is sent when configured and omitted when not.
- A Paimon failure is returned, not swallowed — a service that starts having failed to register its own collection would run forever, healthy-looking, receiving nothing.

Use a fake client recording calls, not an `httptest` server; the wire shape is Task 6's concern.

- [ ] **Step 2: Implement**

```go
// Ensure makes Paimon's configuration match what LocalIRS needs, and is safe
// to run on every start.
//
// Matching is by label for the source and by URL plus event for the
// subscription, rather than by a stored id: LocalIRS's database can be rebuilt
// from scratch while Paimon keeps its rows, and an id remembered locally would
// be wrong exactly then. Labels are what Paimon offers for this, and it is
// what they are for.
```

The shell source's configuration is the wrapper script from Task 10:

```json
{
  "command": "sh",
  "args": ["-c", "/opt/localirs/playbooks/bin/run-sweep.sh fast"],
  "timeout_seconds": 240
}
```

`timeout_seconds` must be less than `interval_seconds` — Paimon rejects the source otherwise. The fast sweep's interval is 300 seconds, so 240 leaves headroom while satisfying the guard.

**Creating this source requires `PAIMON_ENABLE_EXEC_CONNECTORS=true` on Paimon.** Without it Paimon refuses a `shell` source at creation with a 400. Detect that specific failure and return an error naming the variable, so an operator sees the cause rather than a bare status code.

- [ ] **Step 3: Run and commit**

```bash
git add internal/bootstrap
git commit -m "feat(localirs): register the sweep source and subscription idempotently"
```

---

### Task 10: The fast sweep playbooks

**Files:**
- Create: `playbooks/fast_sweep.yml`, `playbooks/roles/{disk_pressure,container_state,systemd_failed,oom_kill}/tasks/main.yml`, `playbooks/bin/run-sweep.sh`, `testdata/sweep-fast-fixture.json`, `internal/sweep/contract_test.go`

**Interfaces:**
- Produces: a `localirs.sweep.v1` document on stdout; the committed fixture that the Go contract test reads.

**Ansible is not installed on the development machine.** The local gate is the Go contract test below. Syntax checking happens on ansibleBox with `ansible-playbook --syntax-check fast_sweep.yml`; put that command in the README and note in your report that you could not run it locally.

- [ ] **Step 1: Write the roles**

Four roles, one per fast check. Every role sets a fact rather than printing, and every one emits JSON — never human-formatted tables. Paimon's table detection breaks on multi-word headers (`df -h`'s `Mounted on`, `docker ps`'s `CONTAINER ID`), so human output is unparseable by design.

**The rule every role follows:** a command that fails produces `{"status": "unavailable", "reason": ...}` and the play continues. One host's broken check must never cost the sweep its other twenty hosts, and a check that could not run is never conflated with one that passed.

`playbooks/roles/disk_pressure/tasks/main.yml`:

```yaml
---
# Block usage and inode usage are separate exhaustion modes with the same
# consequence, and a filesystem can hit either one alone -- so both are
# collected per mountpoint rather than block usage standing in for both.
- name: Collect block usage
  ansible.builtin.command:
    argv: [findmnt, -J, -o, TARGET,PCENT]
  register: localirs_findmnt
  changed_when: false
  failed_when: false

- name: Collect inode usage
  ansible.builtin.command:
    argv: [df, -i, --output=target,ipcent]
  register: localirs_df_inodes
  changed_when: false
  failed_when: false

- name: Report disk_pressure as unavailable
  ansible.builtin.set_fact:
    localirs_check_disk_pressure:
      status: unavailable
      reason: "{{ (localirs_findmnt.stderr or localirs_df_inodes.stderr or 'findmnt or df failed') | trim }}"
  when: localirs_findmnt.rc != 0 or localirs_df_inodes.rc != 0

- name: Report disk_pressure
  ansible.builtin.set_fact:
    localirs_check_disk_pressure:
      status: ok
      data: >-
        {{
          (localirs_findmnt.stdout | from_json).filesystems
          | map('combine', {'inode_pct': 0})
          | list
        }}
  when: localirs_findmnt.rc == 0 and localirs_df_inodes.rc == 0
```

The inode merge above is a placeholder shape: implement the join between `findmnt`'s `target`/`pcent` and `df -i`'s `target`/`ipcent` so each entry comes out as `{"mount": "/", "pct": 41, "inode_pct": 3}` with both percentages as integers. Percent strings from both tools carry a trailing `%` that must be stripped — a string here would make every numeric threshold comparison in the next plan silently false.

`playbooks/roles/container_state/tasks/main.yml`:

```yaml
---
# Docker being absent is a fact about the host, not a failure of the sweep:
# most guests do not run containers, and treating "no Docker" as an error
# would make the blind-spot section useless by filling it with noise.
- name: Look for Docker
  ansible.builtin.command:
    argv: [docker, version, --format, '{{ "{{" }}.Server.Version{{ "}}" }}']
  register: localirs_docker_version
  changed_when: false
  failed_when: false

- name: Report container_state as unavailable
  ansible.builtin.set_fact:
    localirs_check_container_state:
      status: unavailable
      reason: "{{ 'docker not installed or not running' if localirs_docker_version.rc != 0 else 'docker ps failed' }}"
  when: localirs_docker_version.rc != 0

- name: Collect containers
  ansible.builtin.shell:
    cmd: docker ps -a --format '{{ "{{" }}json .{{ "}}" }}' | jq -s '.'
  register: localirs_containers
  changed_when: false
  failed_when: false
  when: localirs_docker_version.rc == 0

- name: Collect restart counts
  ansible.builtin.shell:
    cmd: >-
      docker ps -aq | xargs -r docker inspect
      --format '{{ "{{" }}.Name{{ "}}" }} {{ "{{" }}.RestartCount{{ "}}" }} {{ "{{" }}.State.Health.Status{{ "}}" }}'
  register: localirs_restarts
  changed_when: false
  failed_when: false
  when: localirs_docker_version.rc == 0
```

Assemble `data` as a list of `{"name":..., "state":..., "exit_code":..., "health":..., "restart_count":...}`. `jq` is required on each host for the `-s` slurp; if it is not present everywhere, do the array assembly in Jinja from the newline-delimited output instead and note which you chose.

`playbooks/roles/systemd_failed/tasks/main.yml`:

```yaml
---
- name: Collect failed units
  ansible.builtin.command:
    argv: [systemctl, list-units, --state=failed, --output=json, --no-pager]
  register: localirs_failed_units
  changed_when: false
  failed_when: false

- name: Report systemd_failed as unavailable
  ansible.builtin.set_fact:
    localirs_check_systemd_failed:
      status: unavailable
      reason: "{{ localirs_failed_units.stderr | default('systemctl failed') | trim }}"
  when: localirs_failed_units.rc != 0

- name: Report systemd_failed
  ansible.builtin.set_fact:
    localirs_check_systemd_failed:
      status: ok
      data: "{{ localirs_failed_units.stdout | from_json }}"
  when: localirs_failed_units.rc == 0
```

`playbooks/roles/oom_kill/tasks/main.yml` reads the kernel ring buffer for OOM kills. Prefer `journalctl -k --since` over `dmesg`, because `dmesg` needs root on many kernels and its ring buffer wraps, losing kills the sweep should have seen. Emit `data` as a list of `{"process": ..., "at": ...}`. **An empty list is `status: ok` with `data: []`** — no OOM kills is a real, healthy answer, not an absence of information.

- [ ] **Step 2: Write the aggregation play**

`playbooks/fast_sweep.yml`:

```yaml
---
# Every host runs its checks; a final localhost play assembles one document.
#
# gather_facts is off: nothing here needs Ansible's fact set, and gathering it
# on twenty hosts costs more than every check in this sweep combined.
- name: Collect fast checks
  hosts: all
  gather_facts: false
  become: true
  # One unreachable or failing host must not end the sweep for the other
  # twenty. Unreachable hosts are recorded as such in the document, which is
  # what lets the audit distinguish "down" from "not asked".
  ignore_unreachable: true
  any_errors_fatal: false
  roles:
    - disk_pressure
    - container_state
    - systemd_failed
    - oom_kill

- name: Assemble the sweep document
  hosts: localhost
  gather_facts: false
  connection: local
  tasks:
    # No timestamp anywhere in this document. Paimon's ingestion time is
    # authoritative, and a timestamp here would change on every sweep and
    # defeat any content comparison downstream.
    - name: Build the payload
      ansible.builtin.set_fact:
        localirs_payload:
          schema: localirs.sweep.v1
          sweep: "{{ localirs_sweep }}"
          hosts: >-
            {{
              dict(
                ansible_play_hosts_all
                | difference(['localhost'])
                | map('extract', hostvars)
                | list
                | zip(ansible_play_hosts_all | difference(['localhost']))
                | map('reverse')
                | list
              )
            }}

    - name: Write the payload
      ansible.builtin.copy:
        content: "{{ localirs_payload | to_json }}"
        dest: "{{ localirs_output }}"
        mode: "0600"
      delegate_to: localhost
```

The `hosts` construction above is a sketch, not working Jinja. Build it explicitly instead: for each host in `ansible_play_hosts_all` minus `localhost`, emit

```json
{"reachable": <true unless the host was unreachable>,
 "checks": {"disk_pressure": <fact>, "container_state": <fact>, "systemd_failed": <fact>, "oom_kill": <fact>}}
```

taking each fact from `hostvars[host]['localirs_check_<name>']` and omitting any check whose fact is undefined. A host that was unreachable has no facts at all: emit `{"reachable": false, "checks": {}}` for it. That asymmetry is the point — `reachable: false` with an empty check map is what the next plan turns into `host_unreachable`.

Validate your assembled document against the contract by running the Go contract test over it (Step 4), not by eye.

- [ ] **Step 3: Write the wrapper**

`playbooks/bin/run-sweep.sh`:

```sh
#!/bin/sh
# What Paimon's shell connector executes. Paimon stores this script's stdout
# byte-for-byte as the dataset, so stdout must be the sweep document and
# nothing else -- ansible-playbook's own progress output goes to stderr or is
# discarded, never mixed into the payload.
#
# Exiting non-zero when the document was not produced is deliberate: Paimon
# records a failed run with the error, and LocalIRS's staleness check sees no
# new dataset. A wrapper that emitted an empty or partial document instead
# would report a broken sweep as a healthy one.
set -eu

sweep="${1:?usage: run-sweep.sh <fast|slow>}"
playbook_dir="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
output="$(mktemp)"
trap 'rm -f "$output"' EXIT

if ! ansible-playbook \
      -i "$playbook_dir/inventory.yml" \
      -e "localirs_sweep=$sweep" \
      -e "localirs_output=$output" \
      "$playbook_dir/${sweep}_sweep.yml" >&2; then
    echo "ansible-playbook failed for the $sweep sweep" >&2
    exit 1
fi

if [ ! -s "$output" ]; then
    echo "the $sweep sweep produced no document" >&2
    exit 1
fi

cat "$output"
```

Make it executable (`chmod +x`) and commit the mode bit.

- [ ] **Step 4: Capture the fixture and write the contract test**

`testdata/sweep-fast-fixture.json` is a realistic aggregate document covering: a healthy host, a host with an `unavailable` check carrying a reason, and an unreachable host. Hand-write it now against the contract; replace it with a real captured sweep once the playbooks have run on ansibleBox, and say in the README that it should be refreshed from a real run.

`internal/sweep/contract_test.go`:

```go
func TestTheCommittedFixtureSatisfiesTheContract(t *testing.T) {
	// This is the gate the playbooks are held to on a machine with no Ansible.
	// If a role's output shape drifts, refreshing this fixture from a real run
	// breaks this test rather than silently producing a sweep with no findings.
	raw, err := os.ReadFile("../../testdata/sweep-fast-fixture.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	payload, err := Parse(raw)
	if err != nil {
		t.Fatalf("the committed fixture must satisfy the contract: %v", err)
	}
	if payload.Sweep != "fast" {
		t.Fatalf("fixture sweep = %q", payload.Sweep)
	}
	var unreachable, unavailable int
	for _, result := range payload.Hosts {
		if !result.Reachable {
			unreachable++
		}
		for _, check := range result.Checks {
			if check.Status == StatusUnavailable {
				unavailable++
			}
		}
	}
	if unreachable == 0 || unavailable == 0 {
		t.Fatalf("the fixture must exercise both an unreachable host and an unavailable check, got %d and %d", unreachable, unavailable)
	}
}
```

- [ ] **Step 5: Run and commit**

```bash
git add playbooks testdata internal/sweep/contract_test.go
git commit -m "feat(localirs): add the fast sweep playbooks and its contract fixture"
```

---

### Task 11: End-to-end integration and documentation

**Files:**
- Create: `tests/integration/phase1_collection_test.go`, `README.md`

- [ ] **Step 1: Write the end-to-end test**

This step is specified by its assertions rather than by transcribable code, deliberately: every type it needs — `paimon.Client`, `sweep.Service`, `host.Service`, `storage.Postgres`, `httpapi.NewHandler`, `bootstrap.Ensure`, and the `newTestPool` helper — is defined earlier in this plan, so write it from those signatures rather than inventing helpers.

With `//go:build integration`, standing up a fake Paimon as an `httptest.Server` and the real LocalIRS handler against an isolated schema:

- Bootstrap registers a source and a subscription on first run and nothing on the second.
- A webhook delivery for a dataset whose raw bytes are the committed fixture produces one sweep row with the expected outcome and one `sweep_hosts` row per known host.
- **The same delivery twice produces exactly one sweep row.** This is the at-least-once contract Paimon documents, exercised rather than assumed.
- A delivery whose payload fails to parse produces a sweep row with `outcome = "invalid"` and a non-empty `error` — the failure is durable and inspectable, not just a 500.
- `GET /healthz` reports the `fast` sweep as not stale after ingestion, and the `slow` sweep as stale because it has never run.

- [ ] **Step 2: Write the README**

Cover: what LocalIRS is and what phase 1a does; prerequisites; `docker compose up -d postgres`; configuration, with the webhook-secret pair explained as two halves of one setting; how to run it; **that Paimon needs `PAIMON_ENABLE_EXEC_CONNECTORS=true` for the sweep source to be creatable**; how to verify, including the integration command; the sweep contract with an example document; that the fixture should be refreshed from a real sweep; and `ansible-playbook --syntax-check` as the check to run on ansibleBox.

State plainly what phase 1a does NOT do: no findings, no report, no Kuma trigger. A reader must not mistake a running collection spine for a working audit.

- [ ] **Step 3: Full verification**

```sh
go test ./... && go vet ./... && gofmt -l . && go build -o bin/localirs ./cmd/localirs
LOCALIRS_TEST_DATABASE_URL='postgres://localirs:localirs@127.0.0.1:55433/localirs?sslmode=disable' \
  go test -tags=integration ./internal/storage ./tests/integration -v
```

- [ ] **Step 4: Commit**

```bash
git add tests README.md
git commit -m "docs(localirs): document the collection spine and prove it end to end"
```

---

## Notes for the implementer

**Why LocalIRS parses raw bytes instead of reading Paimon's discovered structure.** Paimon discovers every payload's shape and infers field meanings, and none of that is used here. LocalIRS owns a versioned contract with its own playbooks; running that through a general-purpose inference layer would mean the audit's correctness depended on a heuristic getting the right answer about a document LocalIRS itself produced. It also means a discovery failure — Paimon's table detection is documented to break on some shapes — cannot blind the audit.

**Why an unknown host makes a sweep `partial` rather than failing it.** The other twenty hosts reported real data. Discarding it punishes the fleet for one inventory edit. Silently dropping the unknown host hides the drift that caused it. `partial` plus the name in `error` keeps the data and surfaces the cause.

**The seam for the next plan.** `sweep.Service.Ingest` returns a `Record` and holds the parsed `Payload` in memory at the moment it has both. That is where the rule engine attaches: it consumes the parsed payload and the resolved host ids, and emits findings. Do not add a re-fetch path for it — the parse already happened, and re-reading from Paimon would cost a round trip to recover something in hand.
