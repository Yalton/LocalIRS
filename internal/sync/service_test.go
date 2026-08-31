package sync

import (
	"context"
	"errors"
	"reflect"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/paimon"
	"localirs/internal/sweep"
)

type listCall struct {
	sourceID uuid.UUID
	cursor   string
}

type fakeLister struct {
	pages map[uuid.UUID]map[string]paimon.DatasetPage
	calls []listCall
}

func (f *fakeLister) ListDatasets(_ context.Context, sourceID uuid.UUID, cursor string, _ int) (paimon.DatasetPage, error) {
	f.calls = append(f.calls, listCall{sourceID: sourceID, cursor: cursor})
	sourcePages, ok := f.pages[sourceID]
	if !ok {
		return paimon.DatasetPage{}, errors.New("wrong source")
	}
	page, ok := sourcePages[cursor]
	if !ok {
		return paimon.DatasetPage{}, errors.New("unknown cursor")
	}
	return page, nil
}

type ingestCall struct {
	datasetID  uuid.UUID
	sourceID   uuid.UUID
	receivedAt time.Time
}

type fakeIngestor struct {
	mu           stdsync.Mutex
	calls        []ingestCall
	marks        map[uuid.UUID]bool
	errors       map[uuid.UUID]error
	entered      chan ingestCall
	continueAt   chan struct{}
	returnRecord map[uuid.UUID]sweep.Record
}

func (f *fakeIngestor) IngestWithSource(_ context.Context, datasetID uuid.UUID, sourceID uuid.UUID, receivedAt time.Time) (sweep.Record, error) {
	call := ingestCall{datasetID: datasetID, sourceID: sourceID, receivedAt: receivedAt}
	if f.entered != nil {
		f.entered <- call
	}
	if f.continueAt != nil {
		<-f.continueAt
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	if f.marks == nil {
		f.marks = make(map[uuid.UUID]bool)
	}
	err := f.errors[datasetID]
	if err == nil || errors.Is(err, sweep.ErrInvalidPayload) {
		f.marks[datasetID] = true
	}
	record := f.returnRecord[datasetID]
	if record.DatasetID == uuid.Nil {
		record.DatasetID = datasetID
	}
	return record, err
}

type fakeProcessedRepository struct {
	mu            stdsync.Mutex
	processed     map[uuid.UUID]bool
	checkpoints   map[uuid.UUID]sweep.Checkpoint
	hasCheckpoint map[uuid.UUID]bool
}

func (f *fakeProcessedRepository) IsDatasetProcessed(_ context.Context, datasetID uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.processed[datasetID], nil
}

func (f *fakeProcessedRepository) LastProcessed(_ context.Context, sourceID uuid.UUID) (sweep.Checkpoint, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.checkpoints[sourceID], f.hasCheckpoint[sourceID], nil
}

func dataset(id uuid.UUID, sourceID uuid.UUID, at time.Time) paimon.DatasetMetadata {
	return paimon.DatasetMetadata{ID: id, SourceID: sourceID, ReceivedAt: at}
}

func TestCatchUpProcessesConfiguredSourcesDeterministically(t *testing.T) {
	fastSourceID := uuid.MustParse("00000000-0000-0000-0000-0000000000f1")
	slowSourceID := uuid.MustParse("00000000-0000-0000-0000-0000000000f2")
	fastCheckpointID := uuid.MustParse("00000000-0000-0000-0000-000000000101")
	fastTieLowID := uuid.MustParse("00000000-0000-0000-0000-000000000102")
	fastTieHighID := uuid.MustParse("00000000-0000-0000-0000-000000000103")
	fastNewestID := uuid.MustParse("00000000-0000-0000-0000-000000000104")
	slowOlderID := uuid.MustParse("00000000-0000-0000-0000-000000000201")
	slowNewestID := uuid.MustParse("00000000-0000-0000-0000-000000000202")
	base := time.Date(2026, 8, 30, 8, 0, 0, 0, time.UTC)

	lister := &fakeLister{
		pages: map[uuid.UUID]map[string]paimon.DatasetPage{
			fastSourceID: {
				"": {
					Items: []paimon.DatasetMetadata{
						dataset(fastNewestID, fastSourceID, base.Add(2*time.Minute)),
						dataset(fastTieHighID, fastSourceID, base.Add(time.Minute)),
					},
					NextCursor: "fast-page-2",
				},
				"fast-page-2": {
					Items: []paimon.DatasetMetadata{
						dataset(fastTieLowID, fastSourceID, base.Add(time.Minute)),
						dataset(fastCheckpointID, fastSourceID, base),
					},
				},
			},
			slowSourceID: {
				"": {
					Items: []paimon.DatasetMetadata{
						dataset(slowNewestID, slowSourceID, base.Add(4*time.Minute)),
						dataset(slowOlderID, slowSourceID, base.Add(3*time.Minute)),
					},
				},
			},
		},
	}
	processed := &fakeProcessedRepository{
		processed: map[uuid.UUID]bool{
			fastCheckpointID: true,
		},
		checkpoints: map[uuid.UUID]sweep.Checkpoint{
			fastSourceID: {SourceID: fastSourceID, DatasetID: fastCheckpointID, ReceivedAt: base},
		},
		hasCheckpoint: map[uuid.UUID]bool{
			fastSourceID: true,
		},
	}
	ingestor := &fakeIngestor{
		marks:        processed.processed,
		returnRecord: make(map[uuid.UUID]sweep.Record),
	}
	service := NewService(lister, ingestor, processed, nil)
	service.SetSourceIDs(map[string]uuid.UUID{
		"slow": slowSourceID,
		"fast": fastSourceID,
	})

	if err := service.CatchUp(context.Background()); err != nil {
		t.Fatalf("catch up: %v", err)
	}

	if want := []ingestCall{
		{datasetID: fastTieLowID, sourceID: fastSourceID, receivedAt: base.Add(time.Minute)},
		{datasetID: fastTieHighID, sourceID: fastSourceID, receivedAt: base.Add(time.Minute)},
		{datasetID: fastNewestID, sourceID: fastSourceID, receivedAt: base.Add(2 * time.Minute)},
		{datasetID: slowOlderID, sourceID: slowSourceID, receivedAt: base.Add(3 * time.Minute)},
		{datasetID: slowNewestID, sourceID: slowSourceID, receivedAt: base.Add(4 * time.Minute)},
	}; !reflect.DeepEqual(ingestor.calls, want) {
		t.Fatalf("ingest calls = %#v, want %#v", ingestor.calls, want)
	}

	if want := []listCall{
		{sourceID: fastSourceID, cursor: ""},
		{sourceID: fastSourceID, cursor: "fast-page-2"},
		{sourceID: slowSourceID, cursor: ""},
	}; !reflect.DeepEqual(lister.calls, want) {
		t.Fatalf("list calls = %#v, want %#v", lister.calls, want)
	}
}

func TestCatchUpContinuesAfterInvalidPayloadAcrossSources(t *testing.T) {
	fastSourceID := uuid.MustParse("00000000-0000-0000-0000-0000000000a1")
	slowSourceID := uuid.MustParse("00000000-0000-0000-0000-0000000000a2")
	invalidID := uuid.MustParse("00000000-0000-0000-0000-000000000301")
	fastGoodID := uuid.MustParse("00000000-0000-0000-0000-000000000302")
	slowGoodID := uuid.MustParse("00000000-0000-0000-0000-000000000303")
	base := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)

	lister := &fakeLister{
		pages: map[uuid.UUID]map[string]paimon.DatasetPage{
			fastSourceID: {
				"": {
					Items: []paimon.DatasetMetadata{
						dataset(fastGoodID, fastSourceID, base.Add(time.Minute)),
						dataset(invalidID, fastSourceID, base),
					},
				},
			},
			slowSourceID: {
				"": {
					Items: []paimon.DatasetMetadata{
						dataset(slowGoodID, slowSourceID, base.Add(2*time.Minute)),
					},
				},
			},
		},
	}
	processed := &fakeProcessedRepository{processed: make(map[uuid.UUID]bool)}
	ingestor := &fakeIngestor{
		marks:        processed.processed,
		errors:       map[uuid.UUID]error{invalidID: sweep.ErrInvalidPayload},
		returnRecord: make(map[uuid.UUID]sweep.Record),
	}
	service := NewService(lister, ingestor, processed, nil)
	service.SetSourceIDs(map[string]uuid.UUID{
		"slow": slowSourceID,
		"fast": fastSourceID,
	})

	if err := service.CatchUp(context.Background()); err != nil {
		t.Fatalf("invalid payload must not stop catch-up: %v", err)
	}

	if want := []ingestCall{
		{datasetID: invalidID, sourceID: fastSourceID, receivedAt: base},
		{datasetID: fastGoodID, sourceID: fastSourceID, receivedAt: base.Add(time.Minute)},
		{datasetID: slowGoodID, sourceID: slowSourceID, receivedAt: base.Add(2 * time.Minute)},
	}; !reflect.DeepEqual(ingestor.calls, want) {
		t.Fatalf("ingest calls = %#v, want %#v", ingestor.calls, want)
	}
	if !processed.processed[invalidID] {
		t.Fatalf("invalid payload must remain marked processed")
	}
}

func TestCatchUpStopsOnSourceFailureWithoutMarkingLaterItems(t *testing.T) {
	fastSourceID := uuid.MustParse("00000000-0000-0000-0000-0000000000b1")
	slowSourceID := uuid.MustParse("00000000-0000-0000-0000-0000000000b2")
	fastGoodID := uuid.MustParse("00000000-0000-0000-0000-000000000401")
	slowFailID := uuid.MustParse("00000000-0000-0000-0000-000000000402")
	slowLaterID := uuid.MustParse("00000000-0000-0000-0000-000000000403")
	base := time.Date(2026, 8, 30, 10, 0, 0, 0, time.UTC)

	lister := &fakeLister{
		pages: map[uuid.UUID]map[string]paimon.DatasetPage{
			fastSourceID: {
				"": {
					Items: []paimon.DatasetMetadata{
						dataset(fastGoodID, fastSourceID, base),
					},
				},
			},
			slowSourceID: {
				"": {
					Items: []paimon.DatasetMetadata{
						dataset(slowLaterID, slowSourceID, base.Add(2*time.Minute)),
						dataset(slowFailID, slowSourceID, base.Add(time.Minute)),
					},
				},
			},
		},
	}
	processed := &fakeProcessedRepository{processed: make(map[uuid.UUID]bool)}
	ingestor := &fakeIngestor{
		marks:        processed.processed,
		errors:       map[uuid.UUID]error{slowFailID: errors.New("database down")},
		returnRecord: make(map[uuid.UUID]sweep.Record),
	}
	service := NewService(lister, ingestor, processed, nil)
	service.SetSourceIDs(map[string]uuid.UUID{
		"slow": slowSourceID,
		"fast": fastSourceID,
	})

	err := service.CatchUp(context.Background())
	if err == nil || !strings.Contains(err.Error(), slowFailID.String()) {
		t.Fatalf("catch up error = %v, want dataset-specific failure", err)
	}

	if want := []ingestCall{
		{datasetID: fastGoodID, sourceID: fastSourceID, receivedAt: base},
		{datasetID: slowFailID, sourceID: slowSourceID, receivedAt: base.Add(time.Minute)},
	}; !reflect.DeepEqual(ingestor.calls, want) {
		t.Fatalf("ingest calls = %#v, want %#v", ingestor.calls, want)
	}
	if !processed.processed[fastGoodID] {
		t.Fatalf("successful source item must be marked processed")
	}
	if processed.processed[slowFailID] {
		t.Fatalf("failed dataset must not be marked processed")
	}
	if processed.processed[slowLaterID] {
		t.Fatalf("later item in failed source must not be marked processed")
	}
}

func TestCatchUpRequiresConfiguredSourcesBeforeListing(t *testing.T) {
	lister := &fakeLister{}
	processed := &fakeProcessedRepository{processed: make(map[uuid.UUID]bool)}
	ingestor := &fakeIngestor{marks: processed.processed, returnRecord: make(map[uuid.UUID]sweep.Record)}
	service := NewService(lister, ingestor, processed, nil)

	err := service.CatchUp(context.Background())
	if !errors.Is(err, ErrSourceIDsNotConfigured) {
		t.Fatalf("catch up error = %v, want %v", err, ErrSourceIDsNotConfigured)
	}
	if len(lister.calls) != 0 {
		t.Fatalf("ListDatasets called %d times, want 0", len(lister.calls))
	}
}

func TestDeliverAcrossConfiguredSources(t *testing.T) {
	fastSourceID := uuid.MustParse("00000000-0000-0000-0000-0000000000d1")
	slowSourceID := uuid.MustParse("00000000-0000-0000-0000-0000000000d2")
	base := time.Date(2026, 8, 30, 11, 0, 0, 0, time.UTC)
	alreadyProcessedID := uuid.MustParse("00000000-0000-0000-0000-000000000501")
	targetID := uuid.MustParse("00000000-0000-0000-0000-000000000502")
	slowNewestID := uuid.MustParse("00000000-0000-0000-0000-000000000503")
	slowCheckpointID := uuid.MustParse("00000000-0000-0000-0000-000000000504")
	fastSeenID := uuid.MustParse("00000000-0000-0000-0000-000000000505")
	missingID := uuid.MustParse("00000000-0000-0000-0000-000000000506")

	tests := []struct {
		name      string
		datasetID uuid.UUID
		setupRepo func() *fakeProcessedRepository
		setupList func() *fakeLister
		check     func(*testing.T, sweep.Record, error, *fakeLister, *fakeIngestor)
	}{
		{
			name:      "finds target only in slow source and replays in source order",
			datasetID: targetID,
			setupRepo: func() *fakeProcessedRepository {
				return &fakeProcessedRepository{
					processed: make(map[uuid.UUID]bool),
					checkpoints: map[uuid.UUID]sweep.Checkpoint{
						slowSourceID: {SourceID: slowSourceID, DatasetID: slowCheckpointID, ReceivedAt: base},
					},
					hasCheckpoint: map[uuid.UUID]bool{
						slowSourceID: true,
					},
				}
			},
			setupList: func() *fakeLister {
				return &fakeLister{
					pages: map[uuid.UUID]map[string]paimon.DatasetPage{
						fastSourceID: {
							"": {
								Items: []paimon.DatasetMetadata{
									dataset(fastSeenID, fastSourceID, base.Add(5*time.Minute)),
								},
							},
						},
						slowSourceID: {
							"": {
								Items: []paimon.DatasetMetadata{
									dataset(slowNewestID, slowSourceID, base.Add(2*time.Minute)),
									dataset(targetID, slowSourceID, base.Add(time.Minute)),
									dataset(slowCheckpointID, slowSourceID, base),
								},
							},
						},
					},
				}
			},
			check: func(t *testing.T, record sweep.Record, err error, lister *fakeLister, ingestor *fakeIngestor) {
				t.Helper()
				if err != nil {
					t.Fatalf("deliver: %v", err)
				}
				if record.DatasetID != targetID {
					t.Fatalf("record dataset = %v, want %v", record.DatasetID, targetID)
				}
				if want := []listCall{
					{sourceID: fastSourceID, cursor: ""},
					{sourceID: slowSourceID, cursor: ""},
				}; !reflect.DeepEqual(lister.calls, want) {
					t.Fatalf("list calls = %#v, want %#v", lister.calls, want)
				}
				if want := []ingestCall{
					{datasetID: targetID, sourceID: slowSourceID, receivedAt: base.Add(time.Minute)},
					{datasetID: slowNewestID, sourceID: slowSourceID, receivedAt: base.Add(2 * time.Minute)},
				}; !reflect.DeepEqual(ingestor.calls, want) {
					t.Fatalf("ingest calls = %#v, want %#v", ingestor.calls, want)
				}
			},
		},
		{
			name:      "returns zero record for an already-processed redelivery",
			datasetID: alreadyProcessedID,
			setupRepo: func() *fakeProcessedRepository {
				return &fakeProcessedRepository{
					processed: map[uuid.UUID]bool{alreadyProcessedID: true},
				}
			},
			setupList: func() *fakeLister {
				return &fakeLister{
					pages: map[uuid.UUID]map[string]paimon.DatasetPage{},
				}
			},
			check: func(t *testing.T, record sweep.Record, err error, lister *fakeLister, ingestor *fakeIngestor) {
				t.Helper()
				if err != nil {
					t.Fatalf("deliver: %v", err)
				}
				if !reflect.DeepEqual(record, sweep.Record{}) {
					t.Fatalf("record = %#v, want zero record", record)
				}
				if len(lister.calls) != 0 {
					t.Fatalf("ListDatasets called %d times, want 0", len(lister.calls))
				}
				if len(ingestor.calls) != 0 {
					t.Fatalf("ingestor called %d times, want 0", len(ingestor.calls))
				}
			},
		},
		{
			name:      "returns named error when target is missing from all configured sources",
			datasetID: missingID,
			setupRepo: func() *fakeProcessedRepository {
				return &fakeProcessedRepository{
					processed: make(map[uuid.UUID]bool),
				}
			},
			setupList: func() *fakeLister {
				return &fakeLister{
					pages: map[uuid.UUID]map[string]paimon.DatasetPage{
						fastSourceID: {
							"": {
								Items: []paimon.DatasetMetadata{
									dataset(fastSeenID, fastSourceID, base.Add(5*time.Minute)),
								},
							},
						},
						slowSourceID: {
							"": {
								Items: []paimon.DatasetMetadata{
									dataset(slowNewestID, slowSourceID, base.Add(2*time.Minute)),
									dataset(targetID, slowSourceID, base.Add(time.Minute)),
								},
							},
						},
					},
				}
			},
			check: func(t *testing.T, _ sweep.Record, err error, lister *fakeLister, ingestor *fakeIngestor) {
				t.Helper()
				if !errors.Is(err, ErrDatasetNotFoundInConfiguredSources) {
					t.Fatalf("deliver error = %v, want %v", err, ErrDatasetNotFoundInConfiguredSources)
				}
				if want := []listCall{
					{sourceID: fastSourceID, cursor: ""},
					{sourceID: slowSourceID, cursor: ""},
				}; !reflect.DeepEqual(lister.calls, want) {
					t.Fatalf("list calls = %#v, want %#v", lister.calls, want)
				}
				if len(ingestor.calls) != 0 {
					t.Fatalf("ingestor called %d times, want 0", len(ingestor.calls))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			processed := tt.setupRepo()
			lister := tt.setupList()
			ingestor := &fakeIngestor{
				marks: processed.processed,
				returnRecord: map[uuid.UUID]sweep.Record{
					targetID: {DatasetID: targetID},
				},
			}
			service := NewService(lister, ingestor, processed, nil)
			service.SetSourceIDs(map[string]uuid.UUID{
				"slow": slowSourceID,
				"fast": fastSourceID,
			})

			record, err := service.Deliver(context.Background(), tt.datasetID)
			tt.check(t, record, err, lister, ingestor)
		})
	}
}

func TestDeliverSerializesConcurrentRequests(t *testing.T) {
	sourceID := uuid.MustParse("00000000-0000-0000-0000-0000000000e1")
	firstID := uuid.MustParse("00000000-0000-0000-0000-000000000601")
	secondID := uuid.MustParse("00000000-0000-0000-0000-000000000602")
	base := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)

	lister := &fakeLister{
		pages: map[uuid.UUID]map[string]paimon.DatasetPage{
			sourceID: {
				"": {
					Items: []paimon.DatasetMetadata{
						dataset(secondID, sourceID, base.Add(time.Minute)),
						dataset(firstID, sourceID, base),
					},
				},
			},
		},
	}
	processed := &fakeProcessedRepository{processed: make(map[uuid.UUID]bool)}
	ingestor := &fakeIngestor{
		marks:        processed.processed,
		entered:      make(chan ingestCall, 2),
		continueAt:   make(chan struct{}),
		returnRecord: map[uuid.UUID]sweep.Record{firstID: {DatasetID: firstID}, secondID: {DatasetID: secondID}},
	}
	service := NewService(lister, ingestor, processed, nil)
	service.SetSourceIDs(map[string]uuid.UUID{"fast": sourceID})

	var wg stdsync.WaitGroup
	for _, id := range []uuid.UUID{firstID, secondID} {
		wg.Add(1)
		go func(datasetID uuid.UUID) {
			defer wg.Done()
			_, _ = service.Deliver(context.Background(), datasetID)
		}(id)
	}

	firstEntered := <-ingestor.entered
	if firstEntered.datasetID != firstID {
		t.Fatalf("first concurrent ingest = %#v, want dataset %v", firstEntered, firstID)
	}
	select {
	case secondEntered := <-ingestor.entered:
		t.Fatalf("second request entered before first completed: %#v", secondEntered)
	case <-time.After(25 * time.Millisecond):
	}

	close(ingestor.continueAt)
	wg.Wait()

	if want := []ingestCall{
		{datasetID: firstID, sourceID: sourceID, receivedAt: base},
		{datasetID: secondID, sourceID: sourceID, receivedAt: base.Add(time.Minute)},
	}; !reflect.DeepEqual(ingestor.calls, want) {
		t.Fatalf("serialized ingest order = %#v, want %#v", ingestor.calls, want)
	}
}
