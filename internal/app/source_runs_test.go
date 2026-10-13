package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/paimon"
)

type fakeSourceGetter struct {
	source paimon.Source
	err    error
	asked  []uuid.UUID
}

func (f *fakeSourceGetter) GetSource(_ context.Context, id uuid.UUID) (paimon.Source, error) {
	f.asked = append(f.asked, id)
	return f.source, f.err
}

type fakeSourceIDs map[string]uuid.UUID

func (f fakeSourceIDs) SourceID(name string) (uuid.UUID, bool) {
	id, ok := f[name]
	return id, ok
}

func TestPaimonSourceRunsReadsTheBoundSource(t *testing.T) {
	fastID := uuid.New()
	at := time.Date(2026, 10, 6, 18, 5, 0, 0, time.UTC)
	status := "unchanged"
	getter := &fakeSourceGetter{source: paimon.Source{ID: fastID, LastRunAt: &at, LastStatus: &status}}
	runs := paimonSourceRuns{client: getter, sources: fakeSourceIDs{"fast": fastID}}

	run, ok, err := runs.LastSourceRun(context.Background(), "fast")
	if err != nil || !ok || !run.At.Equal(at) || run.Status != "unchanged" {
		t.Fatalf("run = %#v ok=%v err=%v", run, ok, err)
	}
	if len(getter.asked) != 1 || getter.asked[0] != fastID {
		t.Fatalf("asked for %v, want %v", getter.asked, fastID)
	}

	if _, ok, err := runs.LastSourceRun(context.Background(), "slow"); ok || err != nil {
		t.Fatalf("an unbound sweep must report no run, got ok=%v err=%v", ok, err)
	}

	getter.source = paimon.Source{ID: fastID}
	if _, ok, err := runs.LastSourceRun(context.Background(), "fast"); ok || err != nil {
		t.Fatalf("a source that never ran must report no run, got ok=%v err=%v", ok, err)
	}

	getter.err = errors.New("paimon down")
	if _, _, err := runs.LastSourceRun(context.Background(), "fast"); err == nil {
		t.Fatalf("a Paimon error must be returned")
	}
}
