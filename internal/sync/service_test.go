package sync

import (
	"context"
	"errors"
	"reflect"
	stdsync "sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/paimon"
	"localirs/internal/sweep"
)

type fakeLister struct {
	sourceID uuid.UUID
	pages    map[string]paimon.DatasetPage
	cursors  []string
}

func (f *fakeLister) ListDatasets(_ context.Context, sourceID uuid.UUID, cursor string, _ int) (paimon.DatasetPage, error) {
	if sourceID != f.sourceID {
		return paimon.DatasetPage{}, errors.New("wrong source")
	}
	f.cursors = append(f.cursors, cursor)
	page, ok := f.pages[cursor]
	if !ok {
		return paimon.DatasetPage{}, errors.New("unknown cursor")
	}
	return page, nil
}

type fakeIngestor struct {
	mu           stdsync.Mutex
	ids          []uuid.UUID
	marks        map[uuid.UUID]bool
	errors       map[uuid.UUID]error
	entered      chan uuid.UUID
	continueAt   chan struct{}
	returnRecord map[uuid.UUID]sweep.Record
}

type sourceBoundIngestor struct {
	delegate   *fakeIngestor
	sourceID   uuid.UUID
	receivedAt []time.Time
}

func (f *sourceBoundIngestor) Ingest(ctx context.Context, datasetID uuid.UUID) (sweep.Record, error) {
	return f.delegate.Ingest(ctx, datasetID)
}

func (f *sourceBoundIngestor) SetSourceID(sourceID uuid.UUID) {
	f.sourceID = sourceID
}

func (f *sourceBoundIngestor) IngestWithReceivedAt(ctx context.Context, datasetID uuid.UUID, receivedAt time.Time) (sweep.Record, error) {
	f.receivedAt = append(f.receivedAt, receivedAt)
	return f.delegate.Ingest(ctx, datasetID)
}

func (f *fakeIngestor) Ingest(_ context.Context, datasetID uuid.UUID) (sweep.Record, error) {
	if f.entered != nil {
		f.entered <- datasetID
	}
	if f.continueAt != nil {
		<-f.continueAt
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ids = append(f.ids, datasetID)
	if f.marks == nil {
		f.marks = make(map[uuid.UUID]bool)
	}
	if err := f.errors[datasetID]; err == nil || errors.Is(err, sweep.ErrInvalidPayload) {
		f.marks[datasetID] = true
	}
	return f.returnRecord[datasetID], f.errors[datasetID]
}

type fakeProcessedRepository struct {
	mu         stdsync.Mutex
	processed  map[uuid.UUID]bool
	checkpoint sweep.Checkpoint
	has        bool
}

func (f *fakeProcessedRepository) IsDatasetProcessed(_ context.Context, datasetID uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.processed[datasetID], nil
}

func (f *fakeProcessedRepository) LastProcessed(context.Context, uuid.UUID) (sweep.Checkpoint, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.checkpoint, f.has, nil
}

func dataset(id uuid.UUID, at time.Time) paimon.DatasetMetadata {
	return paimon.DatasetMetadata{ID: id, ReceivedAt: at}
}

func TestCatchUpProcessesNewDatasetsOldestFirstAcrossPages(t *testing.T) {
	sourceID := uuid.New()
	olderID := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	newerTieID := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	newestID := uuid.MustParse("00000000-0000-0000-0000-000000000003")
	base := time.Date(2026, 8, 30, 8, 0, 0, 0, time.UTC)
	lister := &fakeLister{
		sourceID: sourceID,
		pages: map[string]paimon.DatasetPage{
			"": {
				Items: []paimon.DatasetMetadata{
					dataset(newestID, base.Add(2*time.Minute)),
					dataset(newerTieID, base.Add(time.Minute)),
				},
				NextCursor: "page-2",
			},
			"page-2": {
				Items: []paimon.DatasetMetadata{dataset(olderID, base)},
			},
		},
	}
	processed := &fakeProcessedRepository{processed: make(map[uuid.UUID]bool)}
	ingestor := &fakeIngestor{marks: processed.processed, returnRecord: make(map[uuid.UUID]sweep.Record)}
	service := NewService(lister, ingestor, processed, nil)
	service.SetSourceID(sourceID)

	if err := service.CatchUp(context.Background()); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	if want := []uuid.UUID{olderID, newerTieID, newestID}; !reflect.DeepEqual(ingestor.ids, want) {
		t.Fatalf("ingest order = %v, want %v", ingestor.ids, want)
	}
	if want := []string{"", "page-2"}; !reflect.DeepEqual(lister.cursors, want) {
		t.Fatalf("page cursors = %v, want %v", lister.cursors, want)
	}
}

func TestCatchUpStopsAtTheProcessedCheckpoint(t *testing.T) {
	sourceID := uuid.New()
	oldID := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	newID := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	base := time.Date(2026, 8, 30, 8, 0, 0, 0, time.UTC)
	lister := &fakeLister{
		sourceID: sourceID,
		pages: map[string]paimon.DatasetPage{
			"": {Items: []paimon.DatasetMetadata{
				dataset(newID, base.Add(time.Minute)),
				dataset(oldID, base),
			}},
		},
	}
	processed := &fakeProcessedRepository{
		processed:  map[uuid.UUID]bool{oldID: true},
		checkpoint: sweep.Checkpoint{SourceID: sourceID, DatasetID: oldID, ReceivedAt: base},
		has:        true,
	}
	ingestor := &fakeIngestor{marks: processed.processed, returnRecord: make(map[uuid.UUID]sweep.Record)}
	service := NewService(lister, ingestor, processed, nil)
	service.SetSourceID(sourceID)

	if err := service.CatchUp(context.Background()); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	if want := []uuid.UUID{newID}; !reflect.DeepEqual(ingestor.ids, want) {
		t.Fatalf("ingested IDs = %v, want %v", ingestor.ids, want)
	}
}

func TestCatchUpContinuesAfterAnInvalidPayload(t *testing.T) {
	sourceID := uuid.New()
	firstID := uuid.New()
	secondID := uuid.New()
	base := time.Date(2026, 8, 30, 8, 0, 0, 0, time.UTC)
	lister := &fakeLister{
		sourceID: sourceID,
		pages: map[string]paimon.DatasetPage{
			"": {Items: []paimon.DatasetMetadata{
				dataset(secondID, base.Add(time.Minute)),
				dataset(firstID, base),
			}},
		},
	}
	processed := &fakeProcessedRepository{processed: make(map[uuid.UUID]bool)}
	ingestor := &fakeIngestor{
		marks:        processed.processed,
		errors:       map[uuid.UUID]error{firstID: sweep.ErrInvalidPayload},
		returnRecord: make(map[uuid.UUID]sweep.Record),
	}
	service := NewService(lister, ingestor, processed, nil)
	service.SetSourceID(sourceID)

	if err := service.CatchUp(context.Background()); err != nil {
		t.Fatalf("invalid payload must not stop catch-up: %v", err)
	}
	if want := []uuid.UUID{firstID, secondID}; !reflect.DeepEqual(ingestor.ids, want) {
		t.Fatalf("ingested IDs = %v, want %v", ingestor.ids, want)
	}
	if !processed.processed[firstID] {
		t.Fatalf("invalid payload must remain marked processed")
	}
}

func TestCatchUpRetriesTheFailedDatasetOnTheNextRun(t *testing.T) {
	sourceID := uuid.New()
	datasetID := uuid.New()
	base := time.Date(2026, 8, 30, 8, 0, 0, 0, time.UTC)
	lister := &fakeLister{sourceID: sourceID, pages: map[string]paimon.DatasetPage{
		"": {Items: []paimon.DatasetMetadata{dataset(datasetID, base)}},
	}}
	processed := &fakeProcessedRepository{processed: make(map[uuid.UUID]bool)}
	ingestor := &fakeIngestor{
		marks:        processed.processed,
		errors:       map[uuid.UUID]error{datasetID: errors.New("database down")},
		returnRecord: make(map[uuid.UUID]sweep.Record),
	}
	service := NewService(lister, ingestor, processed, nil)
	service.SetSourceID(sourceID)

	if err := service.CatchUp(context.Background()); err == nil {
		t.Fatalf("a failed ingest must stop catch-up")
	}
	if processed.processed[datasetID] {
		t.Fatalf("failed dataset must not be marked processed")
	}

	ingestor.errors[datasetID] = nil
	if err := service.CatchUp(context.Background()); err != nil {
		t.Fatalf("retry catch up: %v", err)
	}
	if got := len(ingestor.ids); got != 2 {
		t.Fatalf("ingest attempts = %d, want 2", got)
	}
}

func TestDeliverSerializesConcurrentRequests(t *testing.T) {
	sourceID := uuid.New()
	firstID := uuid.New()
	secondID := uuid.New()
	base := time.Date(2026, 8, 30, 8, 0, 0, 0, time.UTC)
	lister := &fakeLister{sourceID: sourceID, pages: map[string]paimon.DatasetPage{
		"": {Items: []paimon.DatasetMetadata{
			dataset(secondID, base.Add(time.Minute)),
			dataset(firstID, base),
		}},
	}}
	processed := &fakeProcessedRepository{processed: make(map[uuid.UUID]bool)}
	ingestor := &fakeIngestor{
		marks:        processed.processed,
		entered:      make(chan uuid.UUID, 2),
		continueAt:   make(chan struct{}),
		returnRecord: map[uuid.UUID]sweep.Record{firstID: {DatasetID: firstID}, secondID: {DatasetID: secondID}},
	}
	service := NewService(lister, ingestor, processed, nil)
	service.SetSourceID(sourceID)

	var wg stdsync.WaitGroup
	for _, id := range []uuid.UUID{firstID, secondID} {
		wg.Add(1)
		go func(datasetID uuid.UUID) {
			defer wg.Done()
			_, _ = service.Deliver(context.Background(), datasetID)
		}(id)
	}
	firstEntered := <-ingestor.entered
	if firstEntered != firstID {
		t.Fatalf("first concurrent ingest = %v, want %v", firstEntered, firstID)
	}
	select {
	case secondEntered := <-ingestor.entered:
		t.Fatalf("second request entered before first completed: %v", secondEntered)
	case <-time.After(25 * time.Millisecond):
	}
	close(ingestor.continueAt)
	wg.Wait()
	if want := []uuid.UUID{firstID, secondID}; !reflect.DeepEqual(ingestor.ids, want) {
		t.Fatalf("serialized ingest order = %v, want %v", ingestor.ids, want)
	}
}

func TestSetSourceIDBindsTheIngestorSourceFallback(t *testing.T) {
	binder := &sourceBoundIngestor{delegate: &fakeIngestor{}}
	service := NewService(nil, binder, nil, nil)
	sourceID := uuid.New()
	service.SetSourceID(sourceID)
	if binder.sourceID != sourceID {
		t.Fatalf("ingestor source ID = %v, want %v", binder.sourceID, sourceID)
	}
}

func TestCatchUpPassesPaimonTimestampToMetadataAwareIngestor(t *testing.T) {
	sourceID := uuid.New()
	datasetID := uuid.New()
	collectedAt := time.Date(2026, 8, 30, 8, 15, 0, 0, time.UTC)
	lister := &fakeLister{sourceID: sourceID, pages: map[string]paimon.DatasetPage{
		"": {Items: []paimon.DatasetMetadata{dataset(datasetID, collectedAt)}},
	}}
	processed := &fakeProcessedRepository{processed: make(map[uuid.UUID]bool)}
	binder := &sourceBoundIngestor{delegate: &fakeIngestor{marks: processed.processed, returnRecord: make(map[uuid.UUID]sweep.Record)}}
	service := NewService(lister, binder, processed, nil)
	service.SetSourceID(sourceID)

	if err := service.CatchUp(context.Background()); err != nil {
		t.Fatalf("catch up: %v", err)
	}
	if len(binder.receivedAt) != 1 || !binder.receivedAt[0].Equal(collectedAt) {
		t.Fatalf("listing timestamps = %v, want [%v]", binder.receivedAt, collectedAt)
	}
}
