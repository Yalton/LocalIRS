package sync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	stdsync "sync"
	"time"

	"github.com/google/uuid"

	"localirs/internal/paimon"
	"localirs/internal/sweep"
)

const (
	datasetPageSize = 100
)

var (
	ErrSourceIDsNotConfigured             = errors.New("Paimon source IDs are not configured")
	ErrDatasetNotFoundInConfiguredSources = errors.New("dataset not found in configured sources")
)

// DatasetLister is the part of the Paimon client needed to discover datasets
// that arrived while LocalIRS was down.
type DatasetLister interface {
	ListDatasets(context.Context, uuid.UUID, string, int) (paimon.DatasetPage, error)
}

// Ingestor is deliberately the existing sweep service rather than a second
// raw-payload path. Startup recovery and webhook deliveries must parse and
// persist data with exactly the same rules.
type Ingestor interface {
	IngestWithSource(context.Context, uuid.UUID, uuid.UUID, time.Time) (sweep.Record, error)
}

type ProcessedRepository interface {
	IsDatasetProcessed(context.Context, uuid.UUID) (bool, error)
	LastProcessed(context.Context, uuid.UUID) (sweep.Checkpoint, bool, error)
}

// Service serializes all synchronization calls. A webhook can arrive while a
// startup catch-up or another webhook is still running; allowing those paths
// to interleave would apply lifecycle transitions in delivery order rather
// than collection order and make a temporary outage look like a resolution.
type Service struct {
	lister   DatasetLister
	ingestor Ingestor
	repo     ProcessedRepository
	logger   *slog.Logger

	mu          stdsync.Mutex
	sourceIDsMu stdsync.RWMutex
	sourceIDs   map[string]uuid.UUID
}

func NewService(lister DatasetLister, ingestor Ingestor, repo ProcessedRepository, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Service{lister: lister, ingestor: ingestor, repo: repo, logger: logger}
}

// SetSourceIDs binds recovery to the sources returned by bootstrap. It is a
// setter rather than a constructor argument because app wiring builds the
// HTTP handler before bootstrap has the authoritative Paimon source IDs; the
// listener is not started until these values are set and catch-up completes.
func (s *Service) SetSourceIDs(sourceIDs map[string]uuid.UUID) {
	s.sourceIDsMu.Lock()
	defer s.sourceIDsMu.Unlock()
	if len(sourceIDs) == 0 {
		s.sourceIDs = nil
		return
	}
	copied := make(map[string]uuid.UUID, len(sourceIDs))
	for name, sourceID := range sourceIDs {
		copied[name] = sourceID
	}
	s.sourceIDs = copied
}

// SourceID returns the Paimon source bound to a sweep name by SetSourceIDs.
func (s *Service) SourceID(sweepName string) (uuid.UUID, bool) {
	s.sourceIDsMu.RLock()
	defer s.sourceIDsMu.RUnlock()
	id, ok := s.sourceIDs[sweepName]
	return id, ok
}

// CatchUp processes every dataset newer than the durable checkpoint. The
// Paimon API returns newest first, so the collected page is sorted oldest
// first before ingestion. A missing checkpoint deliberately means "all
// datasets": this is what repairs a LocalIRS database rebuilt while Paimon
// retained its immutable rows.
func (s *Service) CatchUp(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validate(); err != nil {
		return err
	}
	sources, err := s.configuredSources()
	if err != nil {
		return err
	}
	for _, source := range sources {
		items, _, err := s.pending(ctx, source.id, nil)
		if err != nil {
			return fmt.Errorf("collect source %q datasets: %w", source.name, err)
		}
		if _, err := s.ingestPending(ctx, source.id, items); err != nil {
			return fmt.Errorf("ingest source %q datasets: %w", source.name, err)
		}
	}
	return nil
}

// Deliver routes a webhook through the same ordered path as startup recovery.
// The target is required while listing so a delivery older than the current
// checkpoint is still found and replayed if an earlier process stopped after
// the sweep write but before its marker commit.
func (s *Service) Deliver(ctx context.Context, datasetID uuid.UUID) (sweep.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if datasetID == uuid.Nil {
		return sweep.Record{}, errors.New("dataset ID must not be nil")
	}
	if s.repo == nil {
		return sweep.Record{}, errors.New("synchronizer dependencies are required")
	}
	processed, err := s.repo.IsDatasetProcessed(ctx, datasetID)
	if err != nil {
		return sweep.Record{}, fmt.Errorf("check dataset %s processing marker: %w", datasetID, err)
	}
	if processed {
		return sweep.Record{}, nil
	}
	if s.lister == nil || s.ingestor == nil {
		return sweep.Record{}, errors.New("synchronizer dependencies are required")
	}
	sources, err := s.configuredSources()
	if err != nil {
		return sweep.Record{}, err
	}
	for _, source := range sources {
		items, found, err := s.pending(ctx, source.id, &datasetID)
		if err != nil {
			return sweep.Record{}, fmt.Errorf("collect source %q datasets: %w", source.name, err)
		}
		if !found {
			continue
		}
		records, err := s.ingestPending(ctx, source.id, items)
		if record, ok := records[datasetID]; ok {
			return record, err
		}
		if err != nil {
			return sweep.Record{}, fmt.Errorf("ingest source %q datasets: %w", source.name, err)
		}
		processed, checkErr := s.repo.IsDatasetProcessed(ctx, datasetID)
		if checkErr != nil {
			return sweep.Record{}, fmt.Errorf("check dataset %s processing marker: %w", datasetID, checkErr)
		}
		if processed {
			return sweep.Record{}, nil
		}
	}
	return sweep.Record{}, fmt.Errorf("%w: dataset %s", ErrDatasetNotFoundInConfiguredSources, datasetID)
}

func (s *Service) validate() error {
	if s.lister == nil || s.ingestor == nil || s.repo == nil {
		return errors.New("synchronizer dependencies are required")
	}
	return nil
}

type configuredSource struct {
	name string
	id   uuid.UUID
}

func (s *Service) configuredSources() ([]configuredSource, error) {
	s.sourceIDsMu.RLock()
	defer s.sourceIDsMu.RUnlock()
	if len(s.sourceIDs) == 0 {
		return nil, ErrSourceIDsNotConfigured
	}

	names := make([]string, 0, len(s.sourceIDs))
	for name := range s.sourceIDs {
		names = append(names, name)
	}
	sort.Strings(names)

	sources := make([]configuredSource, 0, len(names))
	for _, name := range names {
		sources = append(sources, configuredSource{name: name, id: s.sourceIDs[name]})
	}
	return sources, nil
}

func (s *Service) pending(ctx context.Context, sourceID uuid.UUID, target *uuid.UUID) ([]paimon.DatasetMetadata, bool, error) {
	checkpoint, hasCheckpoint, err := s.repo.LastProcessed(ctx, sourceID)
	if err != nil {
		return nil, false, fmt.Errorf("read dataset processing checkpoint: %w", err)
	}

	items := make([]paimon.DatasetMetadata, 0)
	seen := make(map[uuid.UUID]bool)
	cursor := ""
	targetFound := false
	boundaryFound := false
	for {
		page, err := s.lister.ListDatasets(ctx, sourceID, cursor, datasetPageSize)
		if err != nil {
			return nil, false, fmt.Errorf("list Paimon datasets: %w", err)
		}
		for _, item := range page.Items {
			if item.ID == uuid.Nil {
				return nil, false, errors.New("Paimon returned a dataset with a nil ID")
			}
			if item.SourceID != uuid.Nil && item.SourceID != sourceID {
				return nil, false, fmt.Errorf("Paimon returned dataset %s for source %s while listing source %s", item.ID, item.SourceID, sourceID)
			}
			if target != nil && item.ID == *target {
				targetFound = true
			}

			newer := !hasCheckpoint || after(item, checkpoint)
			if newer || (target != nil && item.ID == *target) {
				if !seen[item.ID] {
					items = append(items, item)
					seen[item.ID] = true
				}
			}
			if hasCheckpoint && !newer {
				boundaryFound = true
			}
		}

		if boundaryFound && (target == nil || targetFound) {
			break
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}

	if target != nil && !targetFound {
		return nil, false, nil
	}

	sortDatasets(items)
	return items, target == nil || targetFound, nil
}

func (s *Service) ingestPending(ctx context.Context, sourceID uuid.UUID, items []paimon.DatasetMetadata) (map[uuid.UUID]sweep.Record, error) {
	records := make(map[uuid.UUID]sweep.Record, len(items))
	for _, item := range items {
		processed, err := s.repo.IsDatasetProcessed(ctx, item.ID)
		if err != nil {
			return records, fmt.Errorf("check dataset %s processing marker: %w", item.ID, err)
		}
		if processed {
			continue
		}

		record, err := s.ingestor.IngestWithSource(ctx, item.ID, sourceID, item.ReceivedAt)
		records[item.ID] = record
		if errors.Is(err, sweep.ErrInvalidPayload) {
			// Parse failures are durably recorded by Ingest and therefore must
			// not prevent later valid datasets from being recovered.
			continue
		}
		if err != nil {
			return records, fmt.Errorf("ingest dataset %s: %w", item.ID, err)
		}
	}
	return records, nil
}

func after(item paimon.DatasetMetadata, checkpoint sweep.Checkpoint) bool {
	if item.ReceivedAt.After(checkpoint.ReceivedAt) {
		return true
	}
	if !item.ReceivedAt.Equal(checkpoint.ReceivedAt) {
		return false
	}
	return string(item.ID[:]) > string(checkpoint.DatasetID[:])
}

func sortDatasets(items []paimon.DatasetMetadata) {
	for i := 1; i < len(items); i++ {
		item := items[i]
		j := i - 1
		for j >= 0 && datasetBefore(item, items[j]) {
			items[j+1] = items[j]
			j--
		}
		items[j+1] = item
	}
}

func datasetBefore(left, right paimon.DatasetMetadata) bool {
	if !left.ReceivedAt.Equal(right.ReceivedAt) {
		return left.ReceivedAt.Before(right.ReceivedAt)
	}
	return string(left.ID[:]) < string(right.ID[:])
}
