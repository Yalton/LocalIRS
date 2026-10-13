//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	stdsync "sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
	"localirs/internal/host"
	"localirs/internal/storage"
	"localirs/internal/sweep"
)

func findingRecord(seeded host.Host, sourceID, datasetID uuid.UUID, at time.Time, batch finding.Batch) sweep.Record {
	collectedAt := at
	return sweep.Record{
		ID: uuid.New(), SourceID: sourceID, Sweep: "fast", DatasetID: datasetID,
		ReceivedAt: at, CollectedAt: &collectedAt, HostCount: 1, Outcome: sweep.OutcomeOK,
		Hosts:      []sweep.HostRecord{{HostID: seeded.ID, Name: seeded.Name, Reachable: true}},
		Evaluation: batch,
	}
}

func slowFindingRecord(seeded host.Host, sourceID, datasetID uuid.UUID, at time.Time, batch finding.Batch) sweep.Record {
	record := findingRecord(seeded, sourceID, datasetID, at, batch)
	record.Sweep = "slow"
	return record
}

func diskObservation(hostID uuid.UUID, subject string) finding.Observation {
	return finding.Observation{
		HostID: hostID, Check: finding.CheckDiskPressure, Subject: subject,
		Severity: finding.SeverityWarning, Evidence: json.RawMessage(`{"pct":92}`),
	}
}

func slowSecurityObservation(hostID uuid.UUID, severity, evidence string) finding.Observation {
	return finding.Observation{
		HostID: hostID, Check: finding.CheckSecurityUpdates, Subject: "high",
		Severity: severity, Evidence: json.RawMessage(evidence),
	}
}

func slowCoverage(hostID uuid.UUID) []finding.Coverage {
	return []finding.Coverage{{HostID: hostID, Check: finding.CheckSecurityUpdates}}
}

func fullCoverage(hostID uuid.UUID) []finding.Coverage {
	return []finding.Coverage{
		{HostID: hostID, Check: finding.CheckHostUnreachable},
		{HostID: hostID, Check: finding.CheckDiskPressure},
	}
}

func TestFindingLifecycleNewOngoingResolvedAndReopened(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")
	sourceID := uuid.New()
	base := time.Date(2026, 8, 30, 8, 0, 0, 0, time.UTC)

	issue := finding.Batch{Observations: []finding.Observation{diskObservation(seeded.ID, "/")}, Coverage: fullCoverage(seeded.ID)}
	if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), base, issue)); err != nil {
		t.Fatalf("new finding: %v", err)
	}
	assertFindingStatus(t, ctx, store, finding.LifecycleNew)

	if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), base.Add(time.Minute), issue)); err != nil {
		t.Fatalf("ongoing finding: %v", err)
	}
	assertFindingStatus(t, ctx, store, finding.LifecycleOngoing)

	if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), base.Add(2*time.Minute), finding.Batch{Coverage: fullCoverage(seeded.ID)})); err != nil {
		t.Fatalf("resolve finding: %v", err)
	}
	assertFindingStatus(t, ctx, store, finding.LifecycleResolved)

	if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), base.Add(3*time.Minute), issue)); err != nil {
		t.Fatalf("reopen finding: %v", err)
	}
	assertFindingStatus(t, ctx, store, finding.LifecycleNew)

	var events int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM finding_events WHERE event_type IN ('new', 'ongoing', 'resolved', 'reopened')`).Scan(&events); err != nil {
		t.Fatalf("count finding events: %v", err)
	}
	if events != 4 {
		t.Fatalf("event count = %d, want 4 lifecycle transitions", events)
	}
}

func TestDiskFindingEpisodeAndSeverityFollowLifecycle(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "mediabox")
	sourceID := uuid.New()
	start := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	record := func(at time.Time, observations ...finding.Observation) {
		t.Helper()
		batch := finding.Batch{Observations: observations, Coverage: fullCoverage(seeded.ID)}
		if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), at, batch)); err != nil {
			t.Fatal(err)
		}
	}
	read := func(at time.Time) finding.Finding {
		t.Helper()
		items, err := store.ListFindings(ctx, finding.Query{Check: finding.CheckDiskPressure}, at)
		if err != nil || len(items) != 1 {
			t.Fatalf("disk findings = %+v, err = %v", items, err)
		}
		return items[0]
	}
	warning := diskObservation(seeded.ID, "/")
	warning.Evidence = json.RawMessage(`{"pct":86}`)
	critical := warning
	critical.Severity = finding.SeverityCritical
	critical.Evidence = json.RawMessage(`{"pct":94}`)
	record(start, warning)
	first := read(start)
	if got := first; !got.EpisodeStartedAt.Equal(start) || got.Severity != finding.SeverityWarning || got.AlertStateEventID == 0 {
		t.Fatalf("initial disk finding = %+v", got)
	}
	record(start.Add(time.Minute), critical)
	second := read(start.Add(time.Minute))
	if got := second; !got.EpisodeStartedAt.Equal(start) || got.Severity != finding.SeverityCritical || got.AlertStateEventID <= first.AlertStateEventID {
		t.Fatalf("escalated disk finding = %+v", got)
	}
	record(start.Add(2*time.Minute), warning)
	third := read(start.Add(2 * time.Minute))
	if got := third; got.Severity != finding.SeverityWarning || got.AlertStateEventID <= second.AlertStateEventID {
		t.Fatalf("deescalated disk finding = %+v", got)
	}
	record(start.Add(3*time.Minute), critical)
	fourth := read(start.Add(3 * time.Minute))
	if got := fourth; got.Severity != finding.SeverityCritical || got.AlertStateEventID <= third.AlertStateEventID {
		t.Fatalf("reescalated disk finding = %+v", got)
	}
	record(start.Add(4 * time.Minute))
	if got := read(start.Add(4 * time.Minute)); !got.EpisodeStartedAt.Equal(start) || got.ResolvedAt == nil || got.AlertStateEventID != fourth.AlertStateEventID {
		t.Fatalf("resolved disk finding = %+v", got)
	}
	reopen := start.Add(5 * time.Minute)
	record(reopen, warning)
	if got := read(reopen); !got.EpisodeStartedAt.Equal(reopen) || !got.FirstSeen.Equal(start) || got.Severity != finding.SeverityWarning || got.AlertStateEventID <= fourth.AlertStateEventID {
		t.Fatalf("reopened disk finding = %+v", got)
	}
	var transitions int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM finding_events WHERE event_type = 'severity_changed'`).Scan(&transitions); err != nil || transitions != 4 {
		t.Fatalf("severity transitions = %d, err = %v", transitions, err)
	}
}

func TestUnavailableCoverageLeavesExistingFindingOngoing(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")
	sourceID := uuid.New()
	base := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	issue := finding.Batch{Observations: []finding.Observation{diskObservation(seeded.ID, "/")}, Coverage: fullCoverage(seeded.ID)}
	if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), base, issue)); err != nil {
		t.Fatalf("initial finding: %v", err)
	}
	if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), base.Add(30*time.Second), issue)); err != nil {
		t.Fatalf("ongoing finding: %v", err)
	}

	blind := finding.Batch{
		Observations: []finding.Observation{{
			HostID: seeded.ID, Check: finding.CheckDiskPressure, Subject: finding.UnavailableSubject,
			Severity: finding.SeverityWarning, Evidence: json.RawMessage(`{"reason":"df failed"}`),
		}},
		Coverage: []finding.Coverage{{HostID: seeded.ID, Check: finding.CheckHostUnreachable}},
	}
	if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), base.Add(time.Minute), blind)); err != nil {
		t.Fatalf("blind check: %v", err)
	}

	findings, err := store.ListFindings(ctx, finding.Query{Check: finding.CheckDiskPressure}, base.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("list findings: %v", err)
	}
	if len(findings) != 2 {
		t.Fatalf("finding count = %d, want original plus unavailable marker", len(findings))
	}
	statuses := map[string]string{}
	for _, item := range findings {
		statuses[item.Subject] = item.EffectiveStatus(base.Add(2 * time.Minute))
	}
	if statuses["/"] != string(finding.LifecycleOngoing) {
		t.Fatalf("original finding status = %q, want ongoing", statuses["/"])
	}
	if statuses[finding.UnavailableSubject] != string(finding.LifecycleNew) {
		t.Fatalf("unavailable finding status = %q, want new", statuses[finding.UnavailableSubject])
	}
}

func TestSlowFindingPersistsThroughGenericRepository(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "slowStore")
	sourceID := uuid.New()
	datasetID := uuid.New()
	at := time.Date(2026, 8, 30, 9, 15, 0, 0, time.UTC)
	evidence := `{"severity":"high","count":2,"updates":[{"name":"sudo","severity":"high","source":"debian-security"},{"name":"curl","severity":"high","source":"debian-security"}],"truncated":false}`
	batch := finding.Batch{
		Observations: []finding.Observation{slowSecurityObservation(seeded.ID, finding.SeverityWarning, evidence)},
		Coverage:     slowCoverage(seeded.ID),
	}

	if err := store.Record(ctx, slowFindingRecord(seeded, sourceID, datasetID, at, batch)); err != nil {
		t.Fatalf("record slow finding: %v", err)
	}

	items, err := store.ListFindings(ctx, finding.Query{Check: finding.CheckSecurityUpdates}, at.Add(time.Minute))
	if err != nil {
		t.Fatalf("list slow findings: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("slow finding count = %d, want 1", len(items))
	}
	if items[0].Check != finding.CheckSecurityUpdates {
		t.Fatalf("slow finding check = %q, want %q", items[0].Check, finding.CheckSecurityUpdates)
	}
	var gotEvidence any
	if err := json.Unmarshal(items[0].Evidence, &gotEvidence); err != nil {
		t.Fatalf("unmarshal stored slow evidence: %v", err)
	}
	var wantEvidence any
	if err := json.Unmarshal([]byte(evidence), &wantEvidence); err != nil {
		t.Fatalf("unmarshal wanted slow evidence: %v", err)
	}
	if !reflect.DeepEqual(gotEvidence, wantEvidence) {
		t.Fatalf("slow finding evidence = %#v, want %#v", gotEvidence, wantEvidence)
	}
	if items[0].DatasetID != datasetID {
		t.Fatalf("slow finding dataset = %v, want %v", items[0].DatasetID, datasetID)
	}
	if got := items[0].EffectiveStatus(at.Add(time.Minute)); got != string(finding.LifecycleNew) {
		t.Fatalf("slow finding effective status = %q, want %q", got, finding.LifecycleNew)
	}
}

func TestSlowUnavailableObservationDoesNotResolveExistingFinding(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "slowStore")
	sourceID := uuid.New()
	base := time.Date(2026, 8, 30, 9, 45, 0, 0, time.UTC)
	initialEvidence := `{"severity":"high","count":1,"updates":[{"name":"sudo","severity":"high","source":"debian-security"}],"truncated":false}`
	initial := finding.Batch{
		Observations: []finding.Observation{slowSecurityObservation(seeded.ID, finding.SeverityWarning, initialEvidence)},
		Coverage:     slowCoverage(seeded.ID),
	}
	if err := store.Record(ctx, slowFindingRecord(seeded, sourceID, uuid.New(), base, initial)); err != nil {
		t.Fatalf("record initial slow finding: %v", err)
	}
	if err := store.Record(ctx, slowFindingRecord(seeded, sourceID, uuid.New(), base.Add(30*time.Second), initial)); err != nil {
		t.Fatalf("record ongoing slow finding: %v", err)
	}

	unavailableEvidence := `{"reason":"security metadata query failed"}`
	unavailable := finding.Batch{
		Observations: []finding.Observation{{
			HostID: seeded.ID, Check: finding.CheckSecurityUpdates, Subject: finding.UnavailableSubject,
			Severity: finding.SeverityWarning, Evidence: json.RawMessage(unavailableEvidence),
		}},
	}
	if err := store.Record(ctx, slowFindingRecord(seeded, sourceID, uuid.New(), base.Add(time.Minute), unavailable)); err != nil {
		t.Fatalf("record unavailable slow observation: %v", err)
	}

	items, err := store.ListFindings(ctx, finding.Query{Check: finding.CheckSecurityUpdates}, base.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("list slow findings after unavailable: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("slow finding count after unavailable = %d, want 2", len(items))
	}

	statuses := map[string]string{}
	for _, item := range items {
		statuses[item.Subject] = item.EffectiveStatus(base.Add(2 * time.Minute))
	}
	if statuses["high"] != string(finding.LifecycleOngoing) {
		t.Fatalf("existing slow finding status = %q, want ongoing", statuses["high"])
	}
	if statuses[finding.UnavailableSubject] != string(finding.LifecycleNew) {
		t.Fatalf("slow unavailable status = %q, want new", statuses[finding.UnavailableSubject])
	}
}

func TestImageCVECoverageResolvesScannedImagesAndKeepsUnscannedOnes(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "imageStore")
	sourceID := uuid.New()
	base := time.Date(2026, 10, 13, 9, 0, 0, 0, time.UTC)
	cve := func(subject string) finding.Observation {
		return finding.Observation{
			HostID: seeded.ID, Check: finding.CheckImageCVE, Subject: subject,
			Severity: finding.SeverityWarning, Evidence: json.RawMessage(`{"severity":"high"}`),
		}
	}
	// sha256:444 still has a per-CVE finding from before the per-image shape.
	scanned, unscanned, unscannedPerImage := "sha256:111", "sha256:444:CVE-2099-0002:zlib", "sha256:444"
	initial := finding.Batch{
		Observations: []finding.Observation{cve(scanned), cve(unscanned), cve(unscannedPerImage)},
		Coverage:     []finding.Coverage{{HostID: seeded.ID, Check: finding.CheckImageCVE}},
	}
	if err := store.Record(ctx, slowFindingRecord(seeded, sourceID, uuid.New(), base, initial)); err != nil {
		t.Fatalf("record initial image findings: %v", err)
	}

	// Next sweep: sha256:111 was rescanned and its CVE is gone; sha256:444
	// could not be scanned, so its finding is neither confirmed nor refuted.
	later := finding.Batch{
		Coverage: []finding.Coverage{{HostID: seeded.ID, Check: finding.CheckImageCVE, KeepPrefixes: []string{"sha256:444"}}},
	}
	if err := store.Record(ctx, slowFindingRecord(seeded, sourceID, uuid.New(), base.Add(time.Hour), later)); err != nil {
		t.Fatalf("record later image sweep: %v", err)
	}

	items, err := store.ListFindings(ctx, finding.Query{Check: finding.CheckImageCVE}, base.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("list image findings: %v", err)
	}
	statuses := map[string]string{}
	for _, item := range items {
		statuses[item.Subject] = item.EffectiveStatus(base.Add(2 * time.Hour))
	}
	if statuses[scanned] != string(finding.LifecycleResolved) {
		t.Fatalf("scanned image finding = %q, want resolved", statuses[scanned])
	}
	for _, subject := range []string{unscanned, unscannedPerImage} {
		if statuses[subject] != string(finding.LifecycleNew) {
			t.Fatalf("unscanned image finding %s = %q, want new (kept open)", subject, statuses[subject])
		}
	}
}

func TestFindingPersistenceFailureRollsBackTheWholeSweep(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")
	sourceID := uuid.New()
	datasetID := uuid.New()
	unknownHostID := uuid.New()
	batch := finding.Batch{
		Observations: []finding.Observation{
			diskObservation(seeded.ID, "/"),
			diskObservation(unknownHostID, "/unknown"),
		},
		Coverage: fullCoverage(seeded.ID),
	}
	if err := store.Record(ctx, findingRecord(seeded, sourceID, datasetID, time.Now().UTC(), batch)); err == nil {
		t.Fatalf("unknown finding host must fail persistence")
	}

	for table := range map[string]bool{"sweeps": true, "findings": true, "finding_events": true, "dataset_processing": true} {
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("table %s has %d rows after rollback", table, count)
		}
	}
}

func TestConcurrentLegacyBackfillsClaimTheDatasetOnce(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")
	sourceID := uuid.New()
	datasetID := uuid.New()
	at := time.Date(2026, 8, 30, 9, 30, 0, 0, time.UTC)
	legacySweepID := uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO sweeps (id, sweep, dataset_id, received_at, collected_at, host_count, outcome)
		VALUES ($1, 'fast', $2, $3, $3, 1, 'ok')
	`, legacySweepID, datasetID, at); err != nil {
		t.Fatalf("seed legacy sweep: %v", err)
	}

	record := findingRecord(seeded, sourceID, datasetID, at.Add(time.Minute), finding.Batch{
		Observations: []finding.Observation{diskObservation(seeded.ID, "/")},
		Coverage:     fullCoverage(seeded.ID),
	})
	errorsCh := make(chan error, 2)
	var wg stdsync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errorsCh <- store.Record(ctx, record)
		}()
	}
	wg.Wait()
	close(errorsCh)
	for err := range errorsCh {
		if err != nil {
			t.Fatalf("concurrent legacy backfill: %v", err)
		}
	}

	items, err := store.ListFindings(ctx, finding.Query{}, at.Add(2*time.Minute))
	if err != nil || len(items) != 1 {
		t.Fatalf("findings after concurrent backfill = %#v err=%v", items, err)
	}
	if items[0].LifecycleStatus != finding.LifecycleNew {
		t.Fatalf("legacy backfill lifecycle = %q, want new", items[0].LifecycleStatus)
	}
	var newEvents, ongoingEvents, markers int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM finding_events WHERE event_type = 'new'`).Scan(&newEvents); err != nil {
		t.Fatalf("count new events: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM finding_events WHERE event_type = 'ongoing'`).Scan(&ongoingEvents); err != nil {
		t.Fatalf("count ongoing events: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM dataset_processing WHERE dataset_id = $1`, datasetID).Scan(&markers); err != nil {
		t.Fatalf("count processing markers: %v", err)
	}
	if newEvents != 1 || ongoingEvents != 0 || markers != 1 {
		t.Fatalf("new events=%d ongoing events=%d markers=%d, want 1/0/1", newEvents, ongoingEvents, markers)
	}
}

func TestFindingReopensFourTimesThenAutoSuppressesForFlapping(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")
	sourceID := uuid.New()
	base := time.Date(2026, 8, 30, 10, 0, 0, 0, time.UTC)
	issue := finding.Batch{Observations: []finding.Observation{diskObservation(seeded.ID, "/")}, Coverage: fullCoverage(seeded.ID)}
	if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), base, issue)); err != nil {
		t.Fatalf("initial finding: %v", err)
	}
	for cycle := 0; cycle < 4; cycle++ {
		resolvedAt := base.Add(time.Duration(cycle*2+1) * time.Minute)
		reopenedAt := base.Add(time.Duration(cycle*2+2) * time.Minute)
		if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), resolvedAt, finding.Batch{Coverage: fullCoverage(seeded.ID)})); err != nil {
			t.Fatalf("resolve cycle %d: %v", cycle, err)
		}
		if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), reopenedAt, issue)); err != nil {
			t.Fatalf("reopen cycle %d: %v", cycle, err)
		}
	}

	items, err := store.ListFindings(ctx, finding.Query{}, base.Add(9*time.Minute))
	if err != nil {
		t.Fatalf("list flapping finding: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("finding count = %d, want 1", len(items))
	}
	if got := items[0].EffectiveStatus(base.Add(9 * time.Minute)); got != string(finding.DispositionSuppressed) {
		t.Fatalf("flapping finding status = %q, want suppressed", got)
	}
	if items[0].SuppressUntil == nil || !items[0].SuppressUntil.After(base.Add(9*time.Minute)) {
		t.Fatalf("flapping suppression must have a future expiry: %v", items[0].SuppressUntil)
	}

	var flappingEvents int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM finding_events WHERE event_type = 'flapping'`).Scan(&flappingEvents); err != nil {
		t.Fatalf("count flapping events: %v", err)
	}
	if flappingEvents != 1 {
		t.Fatalf("flapping event count = %d, want 1", flappingEvents)
	}
}

func TestFindingRepositoryTracksContainerStateAndManualDisposition(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")
	sourceID := uuid.New()
	at := time.Date(2026, 8, 30, 11, 0, 0, 0, time.UTC)
	batch := finding.Batch{
		Observations: []finding.Observation{diskObservation(seeded.ID, "/")},
		Coverage:     fullCoverage(seeded.ID),
		ContainerStates: []finding.ContainerState{{
			HostID: seeded.ID, Subject: "web", RestartCount: 7,
		}},
	}
	if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), at, batch)); err != nil {
		t.Fatalf("record finding and state: %v", err)
	}
	state, err := store.ContainerRestartCounts(ctx, []uuid.UUID{seeded.ID})
	if err != nil {
		t.Fatalf("read container state: %v", err)
	}
	if state[seeded.ID]["web"] != 7 {
		t.Fatalf("restart state = %#v, want web=7", state)
	}

	items, err := store.ListFindings(ctx, finding.Query{}, at.Add(time.Minute))
	if err != nil || len(items) != 1 {
		t.Fatalf("list before ack: count=%d err=%v", len(items), err)
	}
	if err := store.Ack(ctx, items[0].FindingID, "operator checked the mount", at.Add(2*time.Minute)); err != nil {
		t.Fatalf("ack: %v", err)
	}
	items, err = store.ListFindings(ctx, finding.Query{Status: string(finding.DispositionAcked)}, at.Add(3*time.Minute))
	if err != nil || len(items) != 1 || items[0].AckNote != "operator checked the mount" {
		t.Fatalf("acked finding = %#v err=%v", items, err)
	}

	until := at.Add(time.Hour)
	if err := store.Suppress(ctx, items[0].FindingID, &until, "maintenance window", at.Add(4*time.Minute)); err != nil {
		t.Fatalf("suppress: %v", err)
	}
	items, err = store.ListFindings(ctx, finding.Query{Status: string(finding.DispositionSuppressed)}, at.Add(5*time.Minute))
	if err != nil || len(items) != 1 {
		t.Fatalf("suppressed finding = %#v err=%v", items, err)
	}
	items, err = store.ListFindings(ctx, finding.Query{Status: "new,ongoing"}, at.Add(5*time.Minute))
	if err != nil || len(items) != 0 {
		t.Fatalf("open findings while suppressed = %#v err=%v", items, err)
	}
	items, err = store.ListFindings(ctx, finding.Query{Status: "ongoing, suppressed"}, at.Add(5*time.Minute))
	if err != nil || len(items) != 1 {
		t.Fatalf("ongoing or suppressed = %#v err=%v", items, err)
	}
	if _, err := store.ListFindings(ctx, finding.Query{Status: "new,bogus"}, at); !errors.Is(err, finding.ErrInvalidInput) {
		t.Fatalf("unknown status in list err = %v, want ErrInvalidInput", err)
	}
}

func TestSuppressionRulesMatchSlashSubjectsAndCanBeRemoved(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "serviceStore")
	sourceID := uuid.New()
	base := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	suppression, err := store.CreateSuppression(ctx, finding.SuppressionInput{CheckPattern: finding.CheckDiskPressure, Note: "known maintenance"}, base)
	if err != nil {
		t.Fatalf("create suppression: %v", err)
	}
	items, err := store.ListSuppressions(ctx)
	if err != nil || len(items) != 1 || items[0].ID != suppression.ID {
		t.Fatalf("list suppressions = %#v err=%v", items, err)
	}

	issue := finding.Batch{Observations: []finding.Observation{diskObservation(seeded.ID, "/var")}, Coverage: fullCoverage(seeded.ID)}
	if err := store.Record(ctx, findingRecord(seeded, sourceID, uuid.New(), base.Add(time.Minute), issue)); err != nil {
		t.Fatalf("record suppressed issue: %v", err)
	}
	findings, err := store.ListFindings(ctx, finding.Query{}, base.Add(2*time.Minute))
	if err != nil || len(findings) != 1 || findings[0].EffectiveStatus(base.Add(2*time.Minute)) != string(finding.DispositionSuppressed) {
		t.Fatalf("suppressed issue = %#v err=%v", findings, err)
	}

	if err := store.DeleteSuppression(ctx, suppression.ID); err != nil {
		t.Fatalf("delete suppression: %v", err)
	}
	if err := store.DeleteSuppression(ctx, suppression.ID); !errors.Is(err, finding.ErrNotFound) {
		t.Fatalf("deleting a missing suppression error = %v, want ErrNotFound", err)
	}
}

func assertFindingStatus(t *testing.T, ctx context.Context, store *storage.Postgres, want finding.LifecycleStatus) {
	t.Helper()
	items, err := store.ListFindings(ctx, finding.Query{}, time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("list findings: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("finding count = %d, want 1", len(items))
	}
	if items[0].LifecycleStatus != want {
		t.Fatalf("lifecycle status = %q, want %q", items[0].LifecycleStatus, want)
	}
}
