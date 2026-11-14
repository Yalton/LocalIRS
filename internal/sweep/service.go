package sweep

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	stdsync "sync"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
	"localirs/internal/host"
)

const (
	OutcomeOK      = "ok"
	OutcomePartial = "partial"
	OutcomeInvalid = "invalid"
)

// Record is one ingested sweep as it will be persisted.
type Record struct {
	ID uuid.UUID
	// RunID is the id of the local sweep run that produced this document. It
	// is what findings, events and the container list cite as their origin.
	RunID      uuid.UUID
	Sweep      string
	ReceivedAt time.Time
	// CollectedAt is when the sweep command finished producing the document,
	// as opposed to ReceivedAt, when it was ingested. Nil when the caller
	// did not say; readers then fall back to ReceivedAt, which is what
	// Postgres.LastReceivedAt's COALESCE does.
	CollectedAt *time.Time
	HostCount   int
	Outcome     string
	Error       string
	Hosts       []HostRecord
	Evaluation  finding.Batch
}

// HostRecord is what one registry host reported in one sweep.
type HostRecord struct {
	HostID       uuid.UUID
	Name         string
	Reachable    bool
	ChecksSHA256 string
}

// Run is one sweep command's output, handed to Ingest by the scheduler.
type Run struct {
	// ID identifies the run. Ingesting the same ID twice records it once.
	ID uuid.UUID
	// CollectedAt is when the command finished. Zero means "now".
	CollectedAt time.Time
	// Raw is the command's stdout: the sweep document.
	Raw []byte
	// ExpectSweep, when set, is the sweep the command was scheduled as. A
	// document naming another sweep is recorded as invalid: it would
	// otherwise refresh the wrong sweep's findings and staleness clock.
	ExpectSweep string
}

type Repository interface {
	// Record persists one sweep and its host rows. A run id already recorded
	// is a no-op, not an error.
	Record(ctx context.Context, record Record) error
	LastReceivedAt(ctx context.Context, sweepName string) (time.Time, bool, error)
}

type Service struct {
	hosts     host.Repository
	repo      Repository
	now       func() time.Time
	newID     func() uuid.UUID
	logger    *slog.Logger
	evaluator finding.Evaluator

	// mu serializes ingests. The fast and the slow sweep run on their own
	// schedules and can finish at the same moment; letting their ingests
	// interleave would apply finding lifecycle transitions in an order that
	// depends on timing rather than on which document was collected first.
	mu stdsync.Mutex
}

func NewService(hosts host.Repository, repo Repository, now func() time.Time, newID func() uuid.UUID, logger *slog.Logger) *Service {
	if now == nil {
		now = time.Now
	}
	if newID == nil {
		newID = uuid.New
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Service{hosts: hosts, repo: repo, now: now, newID: newID, logger: logger}
}

// WithEvaluator attaches the rule pack without changing the constructor
// signature used by the Phase 1a collection tests and callers. A nil
// evaluator preserves collection-only behavior.
func (s *Service) WithEvaluator(evaluator finding.Evaluator) *Service {
	s.evaluator = evaluator
	return s
}

// Ingest parses one sweep run's document against the sweep contract, resolves
// the hosts it names against the registry, and records what each reported.
//
// Ingestion produces one of three outcomes:
//
//   - `invalid` means the producer is broken and NOTHING is known about any
//     host.
//   - `partial` means the payload is well-formed but the payload and the
//     registry disagree about which hosts exist, in either direction: the
//     payload names a host the registry does not (inventory drift the
//     registry hasn't caught up to yet), or the registry has an enabled
//     host the payload never mentions (the fleet did not report on
//     something it was expected to). Either way the other hosts' data is
//     real and discarding the whole sweep over one mismatch would punish
//     the fleet for it, while staying silent about the mismatch would hide
//     exactly the drift or blind spot this check exists to surface.
//   - `ok` means every payload host resolved and every enabled registry
//     host is accounted for.
//
// A fourth case is not an outcome at all: a non-ErrNotFound error from
// host.ByName while resolving a host (a database failure mid-resolution,
// not "this host isn't registered") returns immediately and persists
// nothing -- a partial resolution is not something that can be truthfully
// recorded as any of the three outcomes above.
func (s *Service) Ingest(ctx context.Context, run Run) (Record, error) {
	if run.ID == uuid.Nil {
		return Record{}, errors.New("sweep run ID must not be nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	record := Record{
		ID:         s.newID(),
		RunID:      run.ID,
		ReceivedAt: s.now().UTC(),
	}
	collectedAt := record.ReceivedAt
	if !run.CollectedAt.IsZero() {
		collectedAt = run.CollectedAt.UTC()
	}
	record.CollectedAt = &collectedAt

	payload, parseErr := Parse(run.Raw)
	if parseErr == nil && run.ExpectSweep != "" && payload.Sweep != run.ExpectSweep {
		parseErr = fmt.Errorf("%w: the %s sweep command produced a %q document", ErrInvalidPayload, run.ExpectSweep, payload.Sweep)
	}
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

	present := make(map[string]bool, len(names))
	for _, name := range names {
		present[name] = true
	}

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

	// The payload naming every host it knows about is only half the "ok"
	// bar. A payload naming 12 of the registry's 20 enabled hosts used to
	// record `ok` with host_count=12, and the eight absentees went
	// unremarked -- exactly the kind of silent gap this codebase exists to
	// close. Any enabled registry host the payload never mentions makes the
	// outcome `partial` too, distinct from (and additional to) an unknown
	// payload host.
	registryHosts, err := s.hosts.List(ctx)
	if err != nil {
		return record, fmt.Errorf("list registry hosts: %w", err)
	}
	var missing []string
	for _, item := range registryHosts {
		if item.Enabled && !present[item.Name] {
			missing = append(missing, item.Name)
		}
	}
	sort.Strings(missing)

	record.Outcome = OutcomeOK
	var reasons []string
	if len(unknown) > 0 {
		record.Outcome = OutcomePartial
		reasons = append(reasons, "hosts not in the registry: "+strings.Join(unknown, ", "))
	}
	if len(missing) > 0 {
		record.Outcome = OutcomePartial
		reasons = append(reasons, "registry hosts absent from the sweep: "+strings.Join(missing, ", "))
	}
	record.Error = strings.Join(reasons, "; ")

	if s.evaluator != nil {
		input := finding.Input{Sweep: payload.Sweep, RunID: run.ID, CollectedAt: record.ReceivedAt, Hosts: make([]finding.HostInput, 0, len(registryHosts))}
		if record.CollectedAt != nil {
			input.CollectedAt = *record.CollectedAt
		}
		for _, item := range registryHosts {
			result, present := payload.Hosts[item.Name]
			hostInput := finding.HostInput{Host: item, Present: present}
			if present {
				hostInput.Reachable = result.Reachable
				hostInput.Checks = make(map[string]finding.CheckInput, len(result.Checks))
				for checkName, check := range result.Checks {
					hostInput.Checks[checkName] = finding.CheckInput{
						Status: string(check.Status), Reason: check.Reason, Data: check.Data,
					}
				}
			}
			input.Hosts = append(input.Hosts, hostInput)
		}
		batch, err := s.evaluator.Evaluate(ctx, input)
		if err != nil {
			return record, fmt.Errorf("evaluate sweep findings: %w", err)
		}
		record.Evaluation = batch
	}

	if err := s.repo.Record(ctx, record); err != nil {
		return record, err
	}
	return record, nil
}

// LastReceivedAt reports when a sweep of the given name last landed, and
// whether one ever has. This package owns the Repository interface that
// declares the method, so it owns this pass-through too, rather than leaving
// callers to reach past the service into storage directly.
func (s *Service) LastReceivedAt(ctx context.Context, sweepName string) (time.Time, bool, error) {
	return s.repo.LastReceivedAt(ctx, sweepName)
}
