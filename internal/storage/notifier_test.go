//go:build integration

package storage_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
	"localirs/internal/storage"
)

func TestNotifierWatermarkPersistsAndNeverMovesBack(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)

	if got, err := store.NotifierWatermark(ctx, "ntfy"); err != nil || got != 0 {
		t.Fatalf("fresh watermark = %d, %v", got, err)
	}
	if err := store.SetNotifierWatermark(ctx, "ntfy", 42); err != nil {
		t.Fatal(err)
	}
	if err := store.SetNotifierWatermark(ctx, "ntfy", 10); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.NotifierWatermark(ctx, "ntfy"); got != 42 {
		t.Fatalf("watermark = %d, want 42", got)
	}
	if got, _ := store.NotifierWatermark(ctx, "other"); got != 0 {
		t.Fatalf("other notifier watermark = %d", got)
	}
}

func TestAlertCandidatesCarryEventIDsForEveryCheck(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "pve1")
	at := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	obs := func(check, subject, severity string) finding.Observation {
		return finding.Observation{HostID: seeded.ID, Check: check, Subject: subject, Severity: severity, Evidence: json.RawMessage(`{}`)}
	}
	cover := []finding.Coverage{{HostID: seeded.ID, Check: finding.CheckOOMKill}, {HostID: seeded.ID, Check: finding.CheckDiskPressure}}
	batch := finding.Batch{Coverage: cover, Observations: []finding.Observation{
		obs(finding.CheckOOMKill, "postgres", finding.SeverityCritical),
		obs(finding.CheckDiskPressure, "/", finding.SeverityWarning),
	}}
	if err := store.Record(ctx, findingRecord(seeded, uuid.New(), uuid.New(), at, batch)); err != nil {
		t.Fatal(err)
	}
	got, err := store.ListAlertCandidates(ctx, []string{finding.CheckOOMKill, finding.CheckDiskPressure}, 0, at)
	if err != nil || len(got) != 1 || got[0].Check != finding.CheckOOMKill || got[0].AlertStateEventID == 0 || got[0].HostName != "pve1" {
		t.Fatalf("candidates = %+v, err = %v", got, err)
	}
	if again, _ := store.ListAlertCandidates(ctx, []string{finding.CheckOOMKill}, got[0].AlertStateEventID, at); len(again) != 0 {
		t.Fatalf("watermark not honoured: %+v", again)
	}
	// Resolving removes it from the candidates.
	if err := store.Record(ctx, findingRecord(seeded, uuid.New(), uuid.New(), at.Add(time.Minute), finding.Batch{Coverage: cover})); err != nil {
		t.Fatal(err)
	}
	if gone, _ := store.ListAlertCandidates(ctx, []string{finding.CheckOOMKill}, 0, at); len(gone) != 0 {
		t.Fatalf("resolved finding still a candidate: %+v", gone)
	}
}
