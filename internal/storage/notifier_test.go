//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
	"localirs/internal/host"
	"localirs/internal/maintenance"
	"localirs/internal/storage"
)

func observe(seeded host.Host, check, subject, severity string) finding.Observation {
	return finding.Observation{HostID: seeded.ID, Check: check, Subject: subject, Severity: severity, Evidence: json.RawMessage(`{}`)}
}

func sweepOf(t *testing.T, ctx context.Context, store *storage.Postgres, seeded host.Host, at time.Time, covered []string, observations ...finding.Observation) {
	t.Helper()
	batch := finding.Batch{Observations: observations}
	for _, check := range covered {
		batch.Coverage = append(batch.Coverage, finding.Coverage{HostID: seeded.ID, Check: check})
	}
	if err := store.Record(ctx, findingRecord(seeded, uuid.New(), uuid.New(), at, batch)); err != nil {
		t.Fatal(err)
	}
}

func subjects(items []finding.Finding) []string {
	out := []string{}
	for _, item := range items {
		out = append(out, item.Subject)
	}
	sort.Strings(out)
	return out
}

var noon = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

func TestOpenProblemsAndTheirAlerts(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	phone := storage.NotifierStore{P: store, Name: "ntfy"}
	seeded := seedHost(t, ctx, store, "web1")
	covered := []string{finding.CheckDiskPressure, finding.CheckServiceDown}
	disk := observe(seeded, finding.CheckDiskPressure, "/", finding.SeverityCritical)
	service := observe(seeded, finding.CheckServiceDown, "Forgejo", finding.SeverityCritical)
	blind := observe(seeded, finding.CheckServiceDown, finding.UnavailableSubject, finding.SeverityWarning)
	small := observe(seeded, finding.CheckDiskPressure, "/var", finding.SeverityWarning)
	sweepOf(t, ctx, store, seeded, noon, covered, disk, service, blind, small)
	sweepOf(t, ctx, store, seeded, noon.Add(5*time.Minute), covered, disk, service, blind, small)

	problems, err := phone.ListOpenProblems(ctx, []string{finding.CheckDiskPressure})
	if err != nil || !reflect.DeepEqual(subjects(problems), []string{"/", "Forgejo", finding.UnavailableSubject}) {
		t.Fatalf("open problems = %v, %v", subjects(problems), err)
	}
	since := map[string]time.Time{}
	for _, p := range problems {
		if !p.EpisodeStartedAt.Equal(noon) || p.LifecycleStatus != finding.LifecycleOngoing || p.HostName != "web1" {
			t.Fatalf("problem = %+v, want it ongoing since noon", p)
		}
		since[p.FindingID] = p.EpisodeStartedAt
	}

	told := noon.Add(5 * time.Minute)
	if err := phone.SaveSent(ctx, since, told); err != nil {
		t.Fatal(err)
	}
	if other, err := (storage.NotifierStore{P: store, Name: "other"}).ListAlerts(ctx); err != nil || len(other) != 0 {
		t.Fatalf("another notifier sees %v, %v", other, err)
	}
	last, err := phone.LastSent(ctx, noon)
	if err != nil || !last[finding.HostCheckKey("web1", finding.CheckDiskPressure)].Equal(told) || len(last) != 2 {
		t.Fatalf("last sent = %v, %v", last, err)
	}

	// The service recovers. Its alert is still open until it is closed.
	sweepOf(t, ctx, store, seeded, noon.Add(10*time.Minute), covered, disk)
	alerts, err := phone.ListAlerts(ctx)
	if err != nil || len(alerts) != 3 {
		t.Fatalf("alerts = %v, %v", alerts, err)
	}
	var over []string
	for _, a := range alerts {
		if a.LifecycleStatus == finding.LifecycleResolved {
			if a.ResolvedAt == nil || !a.ResolvedAt.Equal(noon.Add(10*time.Minute)) || !a.Since.Equal(noon) || !a.HostEnabled {
				t.Fatalf("alert = %+v", a)
			}
			over = append(over, a.FindingID)
		}
	}
	if err := phone.CloseAlerts(ctx, over, noon.Add(11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if alerts, _ = phone.ListAlerts(ctx); len(alerts) != 1 || alerts[0].Subject != "/" {
		t.Fatalf("open alerts = %+v, want the disk only", alerts)
	}

	// It dies again: a new problem with a new start, and the alert reopens.
	again := noon.Add(time.Hour)
	sweepOf(t, ctx, store, seeded, again, covered, disk, service)
	problems, _ = phone.ListOpenProblems(ctx, nil)
	if len(problems) != 1 || !problems[0].EpisodeStartedAt.Equal(again) {
		t.Fatalf("problems = %+v, want one that started at %v", problems, again)
	}
	if err := phone.SaveSent(ctx, map[string]time.Time{problems[0].FindingID: again}, again); err != nil {
		t.Fatal(err)
	}
	// A reminder must not move the start.
	if err := phone.SaveSent(ctx, map[string]time.Time{problems[0].FindingID: again.Add(time.Hour)}, again.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	alerts, _ = phone.ListAlerts(ctx)
	if len(alerts) != 2 || !alerts[1].Since.Equal(again) || !alerts[1].LastSentAt.Equal(again.Add(time.Hour)) {
		t.Fatalf("alerts = %+v", alerts)
	}

	// The machine leaves the inventory: no more problems, and the open
	// alerts say so.
	seedHost(t, ctx, store, "web2")
	if problems, _ = phone.ListOpenProblems(ctx, []string{finding.CheckDiskPressure}); len(problems) != 0 {
		t.Fatalf("problems of a removed machine: %+v", problems)
	}
	if alerts, _ = phone.ListAlerts(ctx); len(alerts) != 2 || alerts[0].HostEnabled {
		t.Fatalf("alerts = %+v, want both marked as on a removed machine", alerts)
	}
}

// TestUpgradeDoesNotRepeatWhatTheWatermarkCovered runs migration 009 on a
// database as the previous version leaves it.
func TestUpgradeDoesNotRepeatWhatTheWatermarkCovered(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "web1")
	covered := []string{finding.CheckDiskPressure}
	told := observe(seeded, finding.CheckDiskPressure, "/told", finding.SeverityCritical)
	silenced := observe(seeded, finding.CheckDiskPressure, "/silenced", finding.SeverityCritical)
	minor := observe(seeded, finding.CheckDiskPressure, "/minor", finding.SeverityWarning)
	gone := observe(seeded, finding.CheckDiskPressure, "/gone", finding.SeverityCritical)
	if _, err := store.CreateSuppression(ctx, finding.SuppressionInput{HostPattern: "*", CheckPattern: "*", SubjectPattern: "/silenced", Note: "test"}, noon); err != nil {
		t.Fatal(err)
	}
	sweepOf(t, ctx, store, seeded, noon, covered, told, silenced, minor, gone)
	sweepOf(t, ctx, store, seeded, noon.Add(time.Minute), covered, told, silenced, minor)
	for _, statement := range []string{
		`DROP TABLE notifier_alerts`,
		`DELETE FROM localirs_schema_migrations WHERE name = '009_notifier_alerts.sql'`,
		`INSERT INTO notifier_watermarks (name, last_event_id, updated_at) SELECT 'ntfy', max(id), now() FROM finding_events`,
	} {
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	late := observe(seeded, finding.CheckDiskPressure, "/late", finding.SeverityCritical)
	sweepOf(t, ctx, store, seeded, noon.Add(2*time.Minute), covered, told, silenced, minor, late)

	if err := storage.ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	alerts, err := storage.NotifierStore{P: store, Name: "ntfy"}.ListAlerts(ctx)
	if err != nil || len(alerts) != 1 || alerts[0].Subject != "/told" || !alerts[0].Since.Equal(noon) {
		t.Fatalf("counted as told = %+v, %v; want /told only", alerts, err)
	}
}

func disposition(t *testing.T, ctx context.Context, store *storage.Postgres, subject string, at time.Time) string {
	t.Helper()
	items, err := store.ListFindings(ctx, finding.Query{}, at)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Subject == subject {
			return item.EffectiveStatus(at)
		}
	}
	t.Fatalf("no finding for %q", subject)
	return ""
}

func TestSilencingAHostSilencesItsServices(t *testing.T) {
	for name, tc := range map[string]struct {
		pattern finding.SuppressionInput
		want    string
	}{
		"host_unreachable by name": {finding.SuppressionInput{HostPattern: "web1", CheckPattern: "host_unreachable", SubjectPattern: "web1"}, "suppressed"},
		"host_unreachable, any":    {finding.SuppressionInput{HostPattern: "web1", CheckPattern: "host_unreachable", SubjectPattern: "*"}, "suppressed"},
		"everything on the host":   {finding.SuppressionInput{HostPattern: "web1", CheckPattern: "*", SubjectPattern: "*"}, "suppressed"},
		"another host":             {finding.SuppressionInput{HostPattern: "web2", CheckPattern: "*", SubjectPattern: "*"}, "ongoing"},
		"another check":            {finding.SuppressionInput{HostPattern: "web1", CheckPattern: "disk_pressure", SubjectPattern: "*"}, "ongoing"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, pool := newTestPool(t)
			store := storage.NewPostgres(pool)
			seeded := seedHost(t, ctx, store, "web1")
			until := noon.Add(45 * time.Minute)
			tc.pattern.ExpiresAt, tc.pattern.Note = &until, "planned restart"
			if _, err := store.CreateSuppression(ctx, tc.pattern, noon); err != nil {
				t.Fatal(err)
			}
			down := observe(seeded, finding.CheckServiceDown, "Paperclip", finding.SeverityCritical)
			covered := []string{finding.CheckServiceDown}
			sweepOf(t, ctx, store, seeded, noon.Add(time.Minute), covered, down)
			sweepOf(t, ctx, store, seeded, noon.Add(6*time.Minute), covered, down)
			if got := disposition(t, ctx, store, "Paperclip", noon.Add(7*time.Minute)); got != tc.want {
				t.Fatalf("status = %q, want %q", got, tc.want)
			}
			// Up and down again inside the same silence.
			sweepOf(t, ctx, store, seeded, noon.Add(11*time.Minute), covered)
			sweepOf(t, ctx, store, seeded, noon.Add(16*time.Minute), covered, down)
			sweepOf(t, ctx, store, seeded, noon.Add(21*time.Minute), covered, down)
			if got := disposition(t, ctx, store, "Paperclip", noon.Add(22*time.Minute)); got != tc.want {
				t.Fatalf("status after it reopened = %q, want %q", got, tc.want)
			}
			// Still down when the silence ends.
			if got := disposition(t, ctx, store, "Paperclip", noon.Add(46*time.Minute)); got != "ongoing" {
				t.Fatalf("status after the silence = %q, want ongoing", got)
			}
		})
	}
}

func TestAMaintenanceWindowCoversServices(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	windows, err := maintenance.Parse([]byte(testWindowYAML))
	if err != nil {
		t.Fatal(err)
	}
	store.SetMaintenanceWindows(windows)
	seeded := seedHost(t, ctx, store, "web1")
	at := time.Date(2026, 8, 30, 12, 5, 0, 0, time.UTC)
	sweepOf(t, ctx, store, seeded, at, nil, observe(seeded, finding.CheckServiceDown, "Paperclip", finding.SeverityCritical))
	if got := disposition(t, ctx, store, "Paperclip", at); got != "suppressed" {
		t.Fatalf("status = %q, want suppressed", got)
	}
}

func TestAServiceThatKeepsDyingIsNotSilencedAsFlapping(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "web1")
	covered := []string{finding.CheckServiceDown, finding.CheckDiskPressure}
	at := noon
	for i := 0; i < 7; i++ {
		sweepOf(t, ctx, store, seeded, at, covered,
			observe(seeded, finding.CheckServiceDown, "Paperclip", finding.SeverityCritical),
			observe(seeded, finding.CheckDiskPressure, "/", finding.SeverityCritical))
		sweepOf(t, ctx, store, seeded, at.Add(5*time.Minute), covered)
		at = at.Add(10 * time.Minute)
	}
	sweepOf(t, ctx, store, seeded, at, covered,
		observe(seeded, finding.CheckServiceDown, "Paperclip", finding.SeverityCritical),
		observe(seeded, finding.CheckDiskPressure, "/", finding.SeverityCritical))
	if got := disposition(t, ctx, store, "Paperclip", at); got != "new" {
		t.Fatalf("service status = %q, want new", got)
	}
	if got := disposition(t, ctx, store, "/", at); got != "suppressed" {
		t.Fatalf("disk status = %q, want it silenced as flapping", got)
	}
}

// TestRetiredChecksCloseWithoutAMessage runs migration 010 on a database with
// open findings of the checks it retires.
func TestRetiredChecksCloseWithoutAMessage(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	phone := storage.NotifierStore{P: store, Name: "ntfy"}
	seeded := seedHost(t, ctx, store, "web1")
	covered := []string{"proxmox_backup_stale", "proxmox_storage", finding.CheckDiskPressure}
	sweepOf(t, ctx, store, seeded, noon, covered,
		observe(seeded, "proxmox_backup_stale", "vmid:1", finding.SeverityCritical),
		observe(seeded, "proxmox_storage", "local", finding.SeverityWarning),
		observe(seeded, finding.CheckDiskPressure, "/", finding.SeverityCritical))
	for _, statement := range []string{
		`INSERT INTO notifier_alerts (name, finding_id, since, last_sent_at) SELECT 'ntfy', finding_id, now(), now() FROM findings WHERE severity = 'critical'`,
		`DELETE FROM localirs_schema_migrations WHERE name = '010_retire_proxmox_checks.sql'`,
	} {
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if err := storage.ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for subject, want := range map[string]string{"vmid:1": "resolved", "local": "resolved", "/": "new"} {
		if got := disposition(t, ctx, store, subject, time.Now()); got != want {
			t.Errorf("%s is %q, want %q", subject, got, want)
		}
	}
	alerts, err := phone.ListAlerts(ctx)
	if err != nil || len(alerts) != 1 || alerts[0].Subject != "/" {
		t.Fatalf("open alerts = %+v, %v; want the disk only", alerts, err)
	}
	var events int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM finding_events WHERE event_type = 'resolved' AND from_status = 'new'`).Scan(&events); err != nil || events != 2 {
		t.Fatalf("resolved events = %d, %v; want 2", events, err)
	}
}

// TestGroupedMemoryKillsAreNotSentAgain runs migration 011 on a database with
// one finding per kill, as the version before it left them.
func TestGroupedMemoryKillsAreNotSentAgain(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	phone := storage.NotifierStore{P: store, Name: "ntfy"}
	seeded := seedHost(t, ctx, store, "games")
	covered := []string{finding.CheckOOMKill}
	sweepOf(t, ctx, store, seeded, noon, covered,
		observe(seeded, finding.CheckOOMKill, "java@1", finding.SeverityCritical),
		observe(seeded, finding.CheckOOMKill, "java@2", finding.SeverityCritical),
		observe(seeded, finding.CheckOOMKill, "untold@3", finding.SeverityCritical),
		observe(seeded, finding.CheckOOMKill, "dotnet@4", finding.SeverityWarning))
	sent := noon.Add(time.Minute)
	if err := phone.SaveSent(ctx, map[string]time.Time{
		finding.IDFor(seeded.ID, finding.CheckOOMKill, "java@1"): noon,
		finding.IDFor(seeded.ID, finding.CheckOOMKill, "java@2"): noon,
	}, sent); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM localirs_schema_migrations WHERE name = '011_group_oom_kills.sql'`); err != nil {
		t.Fatal(err)
	}
	if err := storage.ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	// The next sweep finds the same kills, grouped.
	sweepOf(t, ctx, store, seeded, noon.Add(5*time.Minute), covered,
		observe(seeded, finding.CheckOOMKill, "java", finding.SeverityCritical),
		observe(seeded, finding.CheckOOMKill, "dotnet:cgroup", finding.SeverityWarning))
	problems, err := phone.ListOpenProblems(ctx, []string{finding.CheckOOMKill})
	if err != nil || !reflect.DeepEqual(subjects(problems), []string{"java"}) {
		t.Fatalf("open problems = %v, %v; want java once", subjects(problems), err)
	}
	alerts, err := phone.ListAlerts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	told := false
	for _, a := range alerts {
		told = told || a.FindingID == problems[0].FindingID && a.LastSentAt.Equal(sent)
	}
	if !told {
		t.Fatalf("alerts = %+v; the grouped finding must count as told at %s", alerts, sent)
	}
}

// TestImageFindingsAreListedOnlyByName keeps the everyday list free of image
// findings.
func TestImageFindingsAreListedOnlyByName(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	seeded := seedHost(t, ctx, store, "web1")
	sweepOf(t, ctx, store, seeded, noon, finding.ImageChecks,
		observe(seeded, finding.CheckImageCVE, "sha256:a", finding.SeverityCritical),
		observe(seeded, finding.CheckImageStale, "app:1", finding.SeverityWarning),
		observe(seeded, finding.CheckDiskPressure, "/", finding.SeverityCritical))
	for check, want := range map[string][]string{"": {"/"}, finding.CheckImageCVE: {"sha256:a"}, finding.CheckImageStale: {"app:1"}} {
		items, err := store.ListFindings(ctx, finding.Query{Check: check}, noon)
		if err != nil || !reflect.DeepEqual(subjects(items), want) {
			t.Errorf("check %q lists %v, %v; want %v", check, subjects(items), err, want)
		}
	}
}
