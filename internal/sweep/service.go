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
	"localirs/internal/paimon"
)

const (
	OutcomeOK      = "ok"
	OutcomePartial = "partial"
	OutcomeInvalid = "invalid"
)

// Record is one ingested sweep as it will be persisted.
type Record struct {
	ID         uuid.UUID
	SourceID   uuid.UUID
	Sweep      string
	DatasetID  uuid.UUID
	ReceivedAt time.Time
	// CollectedAt is Paimon's own record of when it collected the dataset
	// (its DatasetMetadata's ReceivedAt), not when LocalIRS ingested the
	// webhook delivery -- those two can differ by however long a delivery
	// spent retrying. Nil when the metadata fetch failed; callers must fall
	// back to ReceivedAt in that case, which is exactly what
	// Postgres.LastReceivedAt's COALESCE does.
	CollectedAt *time.Time
	HostCount   int
	Outcome     string
	Error       string
	Hosts       []HostRecord
	Evaluation  finding.Batch
}

// Checkpoint identifies the newest dataset durably processed for a Paimon
// source. It lives in the sweep package because both storage and the recovery
// service use the same collection-time tuple to reason about ordering.
type Checkpoint struct {
	SourceID   uuid.UUID
	DatasetID  uuid.UUID
	ReceivedAt time.Time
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
	// DatasetMetadata fetches a dataset's own metadata, notably its
	// ReceivedAt -- see Record.CollectedAt for why Ingest needs it
	// alongside the raw bytes.
	DatasetMetadata(ctx context.Context, id uuid.UUID) (paimon.DatasetMetadata, error)
}

type Repository interface {
	// Record persists one sweep and its host rows. A dataset id already
	// recorded is a no-op, not an error: Paimon's delivery is at-least-once,
	// so the same notification legitimately arrives twice.
	Record(ctx context.Context, record Record) error
	LastReceivedAt(ctx context.Context, sweepName string) (time.Time, bool, error)
}

type Service struct {
	fetcher   DatasetFetcher
	hosts     host.Repository
	repo      Repository
	now       func() time.Time
	newID     func() uuid.UUID
	logger    *slog.Logger
	evaluator finding.Evaluator
	sourceMu  stdsync.RWMutex
	sourceID  uuid.UUID
}

func NewService(fetcher DatasetFetcher, hosts host.Repository, repo Repository, now func() time.Time, newID func() uuid.UUID, logger *slog.Logger) *Service {
	if now == nil {
		now = time.Now
	}
	if newID == nil {
		newID = uuid.New
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Service{fetcher: fetcher, hosts: hosts, repo: repo, now: now, newID: newID, logger: logger}
}

// WithEvaluator attaches the rule pack without changing the constructor
// signature used by the Phase 1a collection tests and callers. A nil
// evaluator preserves collection-only behavior.
func (s *Service) WithEvaluator(evaluator finding.Evaluator) *Service {
	s.evaluator = evaluator
	return s
}

// SetSourceID binds source identity to ingests made through this service. The
// metadata endpoint normally supplies it, but the synchronizer's source is
// the authoritative fallback when that endpoint is temporarily unavailable;
// without it a successful payload could be persisted without a checkpoint.
func (s *Service) SetSourceID(sourceID uuid.UUID) {
	s.sourceMu.Lock()
	s.sourceID = sourceID
	s.sourceMu.Unlock()
}

func (s *Service) configuredSourceID() uuid.UUID {
	s.sourceMu.RLock()
	defer s.sourceMu.RUnlock()
	return s.sourceID
}

// Ingest fetches one dataset's raw bytes, parses them against the sweep
// contract, resolves the hosts it names against the registry, and records what
// each reported.
//
// Ingestion produces one of four outcomes:
//
//   - A fetch failure (DatasetRaw itself errors) records nothing at all,
//     because unlike a parse failure it leaves nothing that can be
//     truthfully asserted -- not even that the sweep was malformed.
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
// A fifth case is not an outcome at all: a non-ErrNotFound error from
// host.ByName while resolving a host (a database failure mid-resolution,
// not "this host isn't registered") returns immediately and persists
// nothing, the same as a fetch failure and for the same reason -- a partial
// resolution is not something that can be truthfully recorded as any of the
// three outcomes above.
func (s *Service) Ingest(ctx context.Context, datasetID uuid.UUID) (Record, error) {
	return s.ingest(ctx, datasetID, uuid.Nil, nil)
}

// IngestWithReceivedAt is the recovery-aware form of Ingest. Paimon's list
// response already carries the dataset collection timestamp; using it as the
// metadata-failure fallback preserves checkpoint ordering when the individual
// metadata endpoint is temporarily unavailable.
func (s *Service) IngestWithReceivedAt(ctx context.Context, datasetID uuid.UUID, receivedAt time.Time) (Record, error) {
	return s.IngestWithSource(ctx, datasetID, uuid.Nil, receivedAt)
}

// IngestWithSource is the recovery-aware form of Ingest that accepts both the
// source identity and collection timestamp already present in Paimon's list
// response. Metadata remains authoritative when available; these hints exist
// only for the metadata-failure recovery path.
func (s *Service) IngestWithSource(ctx context.Context, datasetID uuid.UUID, sourceID uuid.UUID, receivedAt time.Time) (Record, error) {
	return s.ingest(ctx, datasetID, sourceID, &receivedAt)
}

func (s *Service) ingest(ctx context.Context, datasetID uuid.UUID, sourceHint uuid.UUID, receivedAtHint *time.Time) (Record, error) {
	raw, err := s.fetcher.DatasetRaw(ctx, datasetID)
	if err != nil {
		return Record{}, fmt.Errorf("fetch dataset %s: %w", datasetID, err)
	}

	record := Record{
		ID:         s.newID(),
		DatasetID:  datasetID,
		ReceivedAt: s.now().UTC(),
	}

	// The dataset's own collection time is fetched alongside its bytes so
	// /healthz can report staleness from when the fleet was actually swept,
	// not from whenever this delivery happened to reach LocalIRS -- see
	// Record.CollectedAt. A metadata fetch failure does not fail the whole
	// ingestion: the payload itself was fetched successfully and is real
	// data, so falling back to the best available collected_at value and
	// logging the fallback with a stable error_class is what keeps the
	// failure visible without discarding a sweep that is otherwise perfectly
	// good.
	metadata, metaErr := s.fetcher.DatasetMetadata(ctx, datasetID)
	if metaErr != nil {
		record.SourceID = sourceHint
		if record.SourceID == uuid.Nil {
			record.SourceID = s.configuredSourceID()
		}
		fallback := record.ReceivedAt
		fallbackSource := "ingest time"
		if receivedAtHint != nil && !receivedAtHint.IsZero() {
			fallback = receivedAtHint.UTC()
			fallbackSource = "supplied listing timestamp"
		}
		s.logger.Error("dataset metadata fetch failed; falling back to alternate collected_at source",
			"error_class", "dataset_metadata_fetch_failed", "dataset_id", datasetID, "fallback_source", fallbackSource, "error", metaErr)
		record.CollectedAt = &fallback
	} else {
		record.SourceID = metadata.SourceID
		collectedAt := metadata.ReceivedAt.UTC()
		record.CollectedAt = &collectedAt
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
		input := finding.Input{Sweep: payload.Sweep, DatasetID: datasetID, CollectedAt: record.ReceivedAt, Hosts: make([]finding.HostInput, 0, len(registryHosts))}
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
