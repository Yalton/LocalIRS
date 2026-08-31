package app

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func TestNewHandlerAndServicesIncludesTheSynchronizer(t *testing.T) {
	_, services, err := NewHandlerAndServices(Config{
		AuthToken:     "operator-token",
		PaimonBaseURL: "http://paimon.test",
		PaimonToken:   "paimon-token",
	}, nil, nil)
	if err != nil {
		t.Fatalf("assemble services: %v", err)
	}
	if services.Sync == nil {
		t.Fatalf("production dependency graph must include the synchronizer")
	}
}

func TestPrepareStartupCatchUpBindsAllSourcesBeforeStartingTheListener(t *testing.T) {
	fastSourceID := uuid.MustParse("00000000-0000-0000-0000-0000000000f1")
	slowSourceID := uuid.MustParse("00000000-0000-0000-0000-0000000000f2")
	sync := &fakeSyncService{}

	var calls []string
	err := PrepareStartupCatchUp(context.Background(), sync, map[string]uuid.UUID{
		"slow": slowSourceID,
		"fast": fastSourceID,
	}, func() error {
		calls = append(calls, "start-listener")
		if !sync.catchUpCalled {
			t.Fatal("listener started before CatchUp finished")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("PrepareStartupCatchUp: %v", err)
	}

	wantSources := map[string]uuid.UUID{"fast": fastSourceID, "slow": slowSourceID}
	if sync.setSourceIDs == nil {
		t.Fatal("SetSourceIDs was not called")
	}
	if !sameSourceIDs(sync.setSourceIDs, wantSources) {
		t.Fatalf("SetSourceIDs got %v, want %v", sync.setSourceIDs, wantSources)
	}
	if !sync.catchUpCalled {
		t.Fatal("CatchUp was not called")
	}
	wantCalls := []string{"set-source-ids", "catch-up", "start-listener"}
	if !slices.Equal(callsWithSync(sync, calls), wantCalls) {
		t.Fatalf("call order = %v, want %v", callsWithSync(sync, calls), wantCalls)
	}
}

func TestPrepareStartupCatchUpDoesNotStartTheListenerWhenCatchUpFails(t *testing.T) {
	wantErr := errors.New("catch up failed")
	sync := &fakeSyncService{catchUpErr: wantErr}
	started := false

	err := PrepareStartupCatchUp(context.Background(), sync, map[string]uuid.UUID{"fast": uuid.New()}, func() error {
		started = true
		return nil
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("PrepareStartupCatchUp error = %v, want %v", err, wantErr)
	}
	if started {
		t.Fatal("listener started after CatchUp failed")
	}
}

func TestPrepareStartupCatchUpStopsBeforeListenerWhenRecoveryIsCanceled(t *testing.T) {
	stop, cancel := context.WithCancel(context.Background())
	defer cancel()
	sync := &fakeSyncService{
		catchUpFunc: func(ctx context.Context) error {
			if ctx != stop {
				t.Fatalf("CatchUp context = %v, want startup stop context", ctx)
			}
			cancel()
			return nil
		},
	}
	started := false

	err := PrepareStartupCatchUp(stop, sync, map[string]uuid.UUID{"fast": uuid.New()}, func() error {
		started = true
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("PrepareStartupCatchUp error = %v, want context.Canceled", err)
	}
	if started {
		t.Fatal("listener started after recovery context was canceled")
	}
}

type fakeSyncService struct {
	setSourceIDs  map[string]uuid.UUID
	catchUpCalled bool
	catchUpErr    error
	catchUpFunc   func(context.Context) error
	order         []string
}

func (f *fakeSyncService) SetSourceIDs(sourceIDs map[string]uuid.UUID) {
	f.order = append(f.order, "set-source-ids")
	f.setSourceIDs = make(map[string]uuid.UUID, len(sourceIDs))
	for name, sourceID := range sourceIDs {
		f.setSourceIDs[name] = sourceID
	}
}

func (f *fakeSyncService) CatchUp(ctx context.Context) error {
	f.order = append(f.order, "catch-up")
	f.catchUpCalled = true
	if f.catchUpFunc != nil {
		return f.catchUpFunc(ctx)
	}
	return f.catchUpErr
}

func callsWithSync(sync *fakeSyncService, calls []string) []string {
	out := append([]string(nil), sync.order...)
	out = append(out, calls...)
	return out
}

func sameSourceIDs(got, want map[string]uuid.UUID) bool {
	if len(got) != len(want) {
		return false
	}
	for name, sourceID := range want {
		if got[name] != sourceID {
			return false
		}
	}
	return true
}
