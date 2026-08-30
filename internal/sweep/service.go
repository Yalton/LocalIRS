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

// LastReceivedAt reports when a sweep of the given name last landed, and
// whether one ever has. This package owns the Repository interface that
// declares the method, so it owns this pass-through too, rather than leaving
// callers to reach past the service into storage directly.
func (s *Service) LastReceivedAt(ctx context.Context, sweepName string) (time.Time, bool, error) {
	return s.repo.LastReceivedAt(ctx, sweepName)
}
