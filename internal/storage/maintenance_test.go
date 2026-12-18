//go:build integration

package storage_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
	"localirs/internal/host"
	"localirs/internal/maintenance"
	"localirs/internal/storage"
	"localirs/internal/sweep"
)

// The declared schedule under test: every day at 12:00 UTC, open for one
// hour. The tests place their sweep moments relative to that window.
const testWindowYAML = `
windows:
  - name: test-window
    hosts: "*"
    start: "12:00"
    timezone: UTC
    every_days: 1
    anchor: 2026-08-30
    duration: 60m
`

func hostUnreachableRecord(seeded host.Host, at time.Time, batch finding.Batch) sweep.Record {
	return findingRecord(seeded, uuid.New(), uuid.New(), at, batch)
}

func unreachableBatch(seeded host.Host) finding.Batch {
	return finding.Batch{
		Observations: []finding.Observation{{
			HostID:   seeded.ID,
			Check:    finding.CheckHostUnreachable,
			Subject:  seeded.Name,
			Severity: finding.SeverityCritical,
			Evidence: []byte(`{"present":true,"reachable":false}`),
		}},
	}
}

// TestHostUnreachableInsideMaintenanceWindowIsSuppressed is the bead's core
// promise: during a declared window the expected reboot outage is recorded,
// suppressed with the window's note, and never pages; after the window
// closes the still-down host pages again through the normal expiry path.
func TestHostUnreachableInsideMaintenanceWindowIsSuppressed(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	set, err := maintenance.Parse([]byte(testWindowYAML))
	if err != nil {
		t.Fatalf("parse windows: %v", err)
	}
	store.SetMaintenanceWindows(set)
	seeded := seedHost(t, ctx, store, "agentbox")

	inside := time.Date(2026, 8, 30, 12, 5, 0, 0, time.UTC)
	if err := store.Record(ctx, hostUnreachableRecord(seeded, inside, unreachableBatch(seeded))); err != nil {
		t.Fatalf("record inside window: %v", err)
	}
	findings, err := store.ListFindings(ctx, finding.Query{}, inside.Add(time.Minute))
	if err != nil || len(findings) != 1 {
		t.Fatalf("list findings = %d, err %v", len(findings), err)
	}
	item := findings[0]
	if item.Disposition != finding.DispositionSuppressed {
		t.Fatalf("disposition = %q, want suppressed", item.Disposition)
	}
	if item.Severity != finding.SeverityCritical {
		t.Fatalf("severity = %q, want the finding to stay critical", item.Severity)
	}
	if item.SuppressUntil == nil || !item.SuppressUntil.Equal(time.Date(2026, 8, 30, 13, 0, 0, 0, time.UTC)) {
		t.Fatalf("suppress_until = %v, want the window close 13:00 UTC", item.SuppressUntil)
	}
	if status := item.EffectiveStatus(inside.Add(time.Minute)); status != string(finding.DispositionSuppressed) {
		t.Fatalf("effective status = %q, want suppressed", status)
	}

	// The notifier's own question: a suppressed finding is not an alert
	// candidate, so the phone stays quiet during the wave.
	candidates, err := store.ListAlertCandidates(ctx, []string{finding.CheckHostUnreachable}, 0, inside.Add(time.Minute))
	if err != nil {
		t.Fatalf("list alert candidates: %v", err)
	}
	for _, candidate := range candidates {
		if status := candidate.EffectiveStatus(inside.Add(time.Minute)); status == string(finding.LifecycleNew) || status == string(finding.LifecycleOngoing) {
			t.Fatalf("suppressed finding is an alert candidate: %q", status)
		}
	}

	// The window closes and the host never came back: the next sweep
	// reactivates the finding, so a real outage that started inside a window
	// still pages once the window is over.
	after := time.Date(2026, 8, 30, 13, 5, 0, 0, time.UTC)
	if err := store.Record(ctx, hostUnreachableRecord(seeded, after, unreachableBatch(seeded))); err != nil {
		t.Fatalf("record after window: %v", err)
	}
	findings, err = store.ListFindings(ctx, finding.Query{}, after)
	if err != nil || len(findings) != 1 {
		t.Fatalf("list findings after window = %d, err %v", len(findings), err)
	}
	item = findings[0]
	if item.Disposition != finding.DispositionActive {
		t.Fatalf("disposition after window = %q, want active", item.Disposition)
	}
	if status := item.EffectiveStatus(after); status != string(finding.LifecycleOngoing) {
		t.Fatalf("effective status after window = %q, want ongoing", status)
	}
}

// TestHostUnreachableOutsideMaintenanceWindowStaysCritical is the other half
// of the promise: with no window open, host_unreachable pages as critical.
func TestHostUnreachableOutsideMaintenanceWindowStaysCritical(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	set, err := maintenance.Parse([]byte(testWindowYAML))
	if err != nil {
		t.Fatalf("parse windows: %v", err)
	}
	store.SetMaintenanceWindows(set)
	seeded := seedHost(t, ctx, store, "agentbox")

	outside := time.Date(2026, 8, 30, 14, 5, 0, 0, time.UTC)
	if err := store.Record(ctx, hostUnreachableRecord(seeded, outside, unreachableBatch(seeded))); err != nil {
		t.Fatalf("record outside window: %v", err)
	}
	findings, err := store.ListFindings(ctx, finding.Query{}, outside.Add(time.Minute))
	if err != nil || len(findings) != 1 {
		t.Fatalf("list findings = %d, err %v", len(findings), err)
	}
	item := findings[0]
	if item.Severity != finding.SeverityCritical {
		t.Fatalf("severity = %q, want critical", item.Severity)
	}
	if item.Disposition != finding.DispositionActive {
		t.Fatalf("disposition = %q, want active", item.Disposition)
	}
	if status := item.EffectiveStatus(outside.Add(time.Minute)); status != string(finding.LifecycleNew) {
		t.Fatalf("effective status = %q, want new", status)
	}
}

// TestMaintenanceWindowHostPatternLeavesOtherHostsCritical proves a window
// declared for some hosts does not blanket the whole fleet.
func TestMaintenanceWindowHostPatternLeavesOtherHostsCritical(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	set, err := maintenance.Parse([]byte(`
windows:
  - hosts: agentbox
    start: "12:00"
    timezone: UTC
    anchor: 2026-08-30
    duration: 60m
`))
	if err != nil {
		t.Fatalf("parse windows: %v", err)
	}
	store.SetMaintenanceWindows(set)
	agentbox := seedHost(t, ctx, store, "agentbox")
	truenas := seedHost(t, ctx, store, "truenas")

	inside := time.Date(2026, 8, 30, 12, 5, 0, 0, time.UTC)
	if err := store.Record(ctx, hostUnreachableRecord(agentbox, inside, unreachableBatch(agentbox))); err != nil {
		t.Fatalf("record agentbox: %v", err)
	}
	if err := store.Record(ctx, hostUnreachableRecord(truenas, inside, unreachableBatch(truenas))); err != nil {
		t.Fatalf("record truenas: %v", err)
	}
	findings, err := store.ListFindings(ctx, finding.Query{}, inside.Add(time.Minute))
	if err != nil || len(findings) != 2 {
		t.Fatalf("list findings = %d, err %v", len(findings), err)
	}
	byHost := map[string]finding.Finding{}
	for _, item := range findings {
		byHost[item.HostName] = item
	}
	if byHost["agentbox"].Disposition != finding.DispositionSuppressed {
		t.Fatalf("agentbox disposition = %q, want suppressed", byHost["agentbox"].Disposition)
	}
	if byHost["truenas"].Disposition != finding.DispositionActive {
		t.Fatalf("truenas disposition = %q, want active", byHost["truenas"].Disposition)
	}
}
