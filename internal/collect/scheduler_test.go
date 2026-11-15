package collect

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"localirs/internal/sweep"
)

type fakeStore struct {
	mu           sync.Mutex
	runs         []sweep.RunRecord
	lastRun      map[string]sweep.RunRecord
	lastReceived map[string]time.Time
	recordErr    error
	readErr      error

	pruneBefore []time.Time
	pruneResult sweep.PruneResult
	pruneErr    error
	prunePanic  bool
}

func (f *fakeStore) PruneSweepHistory(_ context.Context, before time.Time) (sweep.PruneResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruneBefore = append(f.pruneBefore, before)
	if f.prunePanic {
		panic("prune blew up")
	}
	return f.pruneResult, f.pruneErr
}

func (f *fakeStore) prunes() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.pruneBefore...)
}

func (f *fakeStore) RecordRun(_ context.Context, run sweep.RunRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordErr != nil {
		return f.recordErr
	}
	f.runs = append(f.runs, run)
	return nil
}

func (f *fakeStore) LastRun(_ context.Context, name string) (sweep.RunRecord, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return sweep.RunRecord{}, false, f.readErr
	}
	run, ok := f.lastRun[name]
	return run, ok, nil
}

func (f *fakeStore) LastReceivedAt(_ context.Context, name string) (time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	at, ok := f.lastReceived[name]
	return at, ok, nil
}

func (f *fakeStore) recorded() []sweep.RunRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sweep.RunRecord(nil), f.runs...)
}

type fakeIngestor struct {
	mu   sync.Mutex
	runs []sweep.Run
	err  error
}

func (f *fakeIngestor) Ingest(_ context.Context, run sweep.Run) (sweep.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, run)
	if f.err != nil {
		return sweep.Record{}, f.err
	}
	return sweep.Record{RunID: run.ID, Sweep: run.ExpectSweep, Outcome: sweep.OutcomeOK}, nil
}

func (f *fakeIngestor) ingested() []sweep.Run {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sweep.Run(nil), f.runs...)
}

// runnerFunc adapts a function to Runner.
type runnerFunc func(ctx context.Context, command string) (Output, error)

func (f runnerFunc) Run(ctx context.Context, command string, _ []string) (Output, error) {
	return f(ctx, command)
}

func okRunner(document string) Runner {
	return runnerFunc(func(context.Context, string) (Output, error) {
		code := 0
		return Output{Stdout: []byte(document), StdoutBytes: int64(len(document)), ExitCode: &code}, nil
	})
}

func newTestScheduler(t *testing.T, specs []Spec, runner Runner, ingestor Ingestor, store Store, opts Options) *Scheduler {
	t.Helper()
	scheduler, err := NewScheduler(specs, runner, ingestor, store, opts)
	if err != nil {
		t.Fatalf("new scheduler: %v", err)
	}
	return scheduler
}

// waitFor polls until ok reports true, failing the test after timeout.
func waitFor(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func fastSpec() Spec {
	return Spec{Sweep: "fast", Command: "fake fast", Interval: time.Hour, Timeout: time.Minute}
}

func TestNewSchedulerRefusesAnUnusableSchedule(t *testing.T) {
	for name, specs := range map[string][]Spec{
		"no command":     {{Sweep: "fast", Interval: time.Minute, Timeout: time.Second}},
		"no interval":    {{Sweep: "fast", Command: "x", Timeout: time.Second}},
		"no timeout":     {{Sweep: "fast", Command: "x", Interval: time.Minute}},
		"same sweep two": {fastSpec(), fastSpec()},
	} {
		if _, err := NewScheduler(specs, okRunner(""), &fakeIngestor{}, &fakeStore{}, Options{}); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

func TestRunOnceIngestsTheDocumentAndRecordsTheRun(t *testing.T) {
	store, ingestor := &fakeStore{}, &fakeIngestor{}
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, okRunner(`{"doc":1}`), ingestor, store, Options{})

	run := scheduler.RunOnce(context.Background(), fastSpec())

	if run.Status != sweep.RunOK || run.Error != "" || run.OutputBytes != 9 || run.ExitCode == nil || *run.ExitCode != 0 {
		t.Fatalf("run = %#v, want an ok run of 9 bytes with exit code 0", run)
	}
	ingested := ingestor.ingested()
	if len(ingested) != 1 || ingested[0].ID != run.ID || string(ingested[0].Raw) != `{"doc":1}` || ingested[0].ExpectSweep != "fast" {
		t.Fatalf("ingested = %#v, want the run's document under the run's ID", ingested)
	}
	if !ingested[0].CollectedAt.Equal(run.FinishedAt) {
		t.Fatalf("CollectedAt = %v, want the run's finish time %v", ingested[0].CollectedAt, run.FinishedAt)
	}
	recorded := store.recorded()
	if len(recorded) != 1 || recorded[0].ID != run.ID || recorded[0].Status != sweep.RunOK || recorded[0].Sweep != "fast" {
		t.Fatalf("recorded = %#v, want the one ok run", recorded)
	}
}

func TestRunOnceRecordsAFailedCommandAndIngestsNothing(t *testing.T) {
	store, ingestor := &fakeStore{}, &fakeIngestor{}
	runner := runnerFunc(func(context.Context, string) (Output, error) {
		code := 3
		return Output{Stdout: []byte("half a document"), StdoutBytes: 15, Stderr: "ansible-playbook failed for the fast sweep", ExitCode: &code},
			errors.New("sweep command failed: exit status 3")
	})
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, runner, ingestor, store, Options{})

	run := scheduler.RunOnce(context.Background(), fastSpec())

	if run.Status != sweep.RunFailed || run.ExitCode == nil || *run.ExitCode != 3 {
		t.Fatalf("run = %#v, want a failed run with exit code 3", run)
	}
	if !strings.Contains(run.Error, "exit status 3") || !strings.Contains(run.Error, "ansible-playbook failed for the fast sweep") {
		t.Fatalf("error = %q, want the exit status and the end of stderr", run.Error)
	}
	if len(ingestor.ingested()) != 0 {
		t.Fatalf("a failed command's partial output must not be ingested")
	}
	if recorded := store.recorded(); len(recorded) != 1 || recorded[0].Status != sweep.RunFailed {
		t.Fatalf("recorded = %#v, want the failed run on record", recorded)
	}
}

func TestRunOnceRecordsATimeout(t *testing.T) {
	store, ingestor := &fakeStore{}, &fakeIngestor{}
	runner := runnerFunc(func(ctx context.Context, _ string) (Output, error) {
		<-ctx.Done()
		return Output{Stderr: "TASK [disk_pressure]"}, ctx.Err()
	})
	spec := fastSpec()
	spec.Timeout = 30 * time.Millisecond
	scheduler := newTestScheduler(t, []Spec{spec}, runner, ingestor, store, Options{})

	started := time.Now()
	run := scheduler.RunOnce(context.Background(), spec)

	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("run took %s, want it stopped at the 30ms timeout", took)
	}
	if run.Status != sweep.RunTimeout || !strings.Contains(run.Error, "30ms timeout") || run.ExitCode != nil {
		t.Fatalf("run = %#v, want a timeout naming the limit and no exit code", run)
	}
	if len(ingestor.ingested()) != 0 {
		t.Fatalf("a timed-out command must not be ingested")
	}
	if recorded := store.recorded(); len(recorded) != 1 || recorded[0].Status != sweep.RunTimeout {
		t.Fatalf("recorded = %#v, want the timeout on record", recorded)
	}
}

func TestRunOnceRecordsOversizedOutputAsFailed(t *testing.T) {
	store, ingestor := &fakeStore{}, &fakeIngestor{}
	runner := runnerFunc(func(context.Context, string) (Output, error) {
		return Output{StdoutBytes: 5000}, ErrOutputTooLarge
	})
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, runner, ingestor, store, Options{})

	run := scheduler.RunOnce(context.Background(), fastSpec())

	if run.Status != sweep.RunFailed || !strings.Contains(run.Error, "larger than the limit") || run.OutputBytes != 5000 {
		t.Fatalf("run = %#v, want a failed run naming the output limit", run)
	}
	if len(ingestor.ingested()) != 0 {
		t.Fatalf("oversized output must not be ingested")
	}
}

func TestRunOnceRecordsAnUnparseableDocumentAsInvalid(t *testing.T) {
	store := &fakeStore{}
	ingestor := &fakeIngestor{err: sweep.ErrInvalidPayload}
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, okRunner("not json"), ingestor, store, Options{})

	run := scheduler.RunOnce(context.Background(), fastSpec())

	if run.Status != sweep.RunInvalid || run.Error == "" {
		t.Fatalf("run = %#v, want an invalid run carrying the parse error", run)
	}
}

func TestRunOnceRecordsAnIngestFailureAsFailed(t *testing.T) {
	store := &fakeStore{}
	ingestor := &fakeIngestor{err: errors.New("database down")}
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, okRunner("{}"), ingestor, store, Options{})

	run := scheduler.RunOnce(context.Background(), fastSpec())

	if run.Status != sweep.RunFailed || !strings.Contains(run.Error, "ingest: database down") {
		t.Fatalf("run = %#v, want a failed run naming the ingest error", run)
	}
}

func TestRunOnceSurvivesAStoreThatCannotRecordTheRun(t *testing.T) {
	store := &fakeStore{recordErr: errors.New("database down")}
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, okRunner("{}"), &fakeIngestor{}, store, Options{})

	if run := scheduler.RunOnce(context.Background(), fastSpec()); run.Status != sweep.RunOK {
		t.Fatalf("run = %#v, want ok: the document was ingested", run)
	}
}

func TestRunOnceDoesNotRecordARunInterruptedByShutdown(t *testing.T) {
	store, ingestor := &fakeStore{}, &fakeIngestor{}
	ctx, cancel := context.WithCancel(context.Background())
	runner := runnerFunc(func(runCtx context.Context, _ string) (Output, error) {
		cancel()
		<-runCtx.Done()
		return Output{}, runCtx.Err()
	})
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, runner, ingestor, store, Options{})

	run := scheduler.RunOnce(ctx, fastSpec())

	if run.Status != RunInterrupted {
		t.Fatalf("status = %q, want %q", run.Status, RunInterrupted)
	}
	if len(store.recorded()) != 0 || len(ingestor.ingested()) != 0 {
		t.Fatalf("an interrupted run must leave nothing behind, so the next start runs the sweep again")
	}
}

// TestASweepNeverOverlapsItself runs a command that takes several intervals.
// The next run must wait for it, and the starts that were missed while it
// ran must not be queued up and fired back to back afterwards.
func TestASweepNeverOverlapsItself(t *testing.T) {
	var running, maxRunning, starts atomic.Int32
	release := make(chan struct{})
	runner := runnerFunc(func(ctx context.Context, _ string) (Output, error) {
		now := running.Add(1)
		for {
			seen := maxRunning.Load()
			if now <= seen || maxRunning.CompareAndSwap(seen, now) {
				break
			}
		}
		defer running.Add(-1)
		if starts.Add(1) == 1 {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return Output{Stdout: []byte("{}")}, nil
	})
	interval := 20 * time.Millisecond
	spec := Spec{Sweep: "fast", Command: "x", Interval: interval, Timeout: time.Minute}
	scheduler := newTestScheduler(t, []Spec{spec}, runner, &fakeIngestor{}, &fakeStore{}, Options{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); scheduler.Run(ctx) }()

	// Hold the first run for ten intervals.
	waitFor(t, 5*time.Second, "the first run to start", func() bool { return starts.Load() == 1 })
	time.Sleep(10 * interval)
	if got := starts.Load(); got != 1 {
		t.Fatalf("%d runs started while the first was still running, want 1", got)
	}
	close(release)
	// The second run comes at the next interval boundary, not at once ten times over.
	time.Sleep(interval / 2)
	if got := starts.Load(); got > 2 {
		t.Fatalf("%d runs had started half an interval after the long run ended; the missed starts were queued", got)
	}
	waitFor(t, 5*time.Second, "the schedule to resume", func() bool { return starts.Load() >= 3 })
	cancel()
	<-done

	if got := maxRunning.Load(); got != 1 {
		t.Fatalf("up to %d runs of the same sweep ran at once, want 1", got)
	}
}

// TestAFailedRunDoesNotStopTheSchedule is the "not fatal" rule: the sweep is
// tried again at its next interval, and the other sweep is unaffected.
func TestAFailedRunDoesNotStopTheSchedule(t *testing.T) {
	var fastCalls atomic.Int32
	runner := runnerFunc(func(_ context.Context, command string) (Output, error) {
		if command == "fast" && fastCalls.Add(1) == 1 {
			return Output{Stderr: "boom"}, errors.New("sweep command failed: exit status 1")
		}
		return Output{Stdout: []byte("{}")}, nil
	})
	store := &fakeStore{}
	specs := []Spec{
		{Sweep: "fast", Command: "fast", Interval: 20 * time.Millisecond, Timeout: time.Minute},
		{Sweep: "slow", Command: "slow", Interval: time.Hour, Timeout: time.Minute},
	}
	scheduler := newTestScheduler(t, specs, runner, &fakeIngestor{}, store, Options{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); scheduler.Run(ctx) }()

	waitFor(t, 5*time.Second, "a fast run after the failed one, and the slow run", func() bool {
		var failed, fastOK, slowOK bool
		for _, run := range store.recorded() {
			switch {
			case run.Sweep == "fast" && run.Status == sweep.RunFailed:
				failed = true
			case run.Sweep == "fast" && run.Status == sweep.RunOK:
				fastOK = true
			case run.Sweep == "slow" && run.Status == sweep.RunOK:
				slowOK = true
			}
		}
		return failed && fastOK && slowOK
	})
	cancel()
	<-done
}

func TestFirstRunAfterAStart(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	interval := 5 * time.Minute
	spec := Spec{Sweep: "fast", Command: "x", Interval: interval, Timeout: time.Minute}

	for name, tc := range map[string]struct {
		store *fakeStore
		want  time.Time
	}{
		"never ran: runs at once": {
			store: &fakeStore{},
			want:  now,
		},
		"ran two minutes ago: waits out the interval": {
			store: &fakeStore{lastRun: map[string]sweep.RunRecord{"fast": {StartedAt: now.Add(-2 * time.Minute), Status: sweep.RunOK}}},
			want:  now.Add(3 * time.Minute),
		},
		"last run failed two minutes ago, interval shorter than the retry delay: waits out the interval, so a restart loop cannot hammer the fleet": {
			store: &fakeStore{lastRun: map[string]sweep.RunRecord{"fast": {StartedAt: now.Add(-2 * time.Minute), FinishedAt: now.Add(-time.Minute), Status: sweep.RunFailed}}},
			want:  now.Add(3 * time.Minute),
		},
		"last run is in the future (the clock was set back): runs at once": {
			store: &fakeStore{lastRun: map[string]sweep.RunRecord{"fast": {StartedAt: now.Add(time.Hour), FinishedAt: now.Add(time.Hour), Status: sweep.RunOK}}},
			want:  now,
		},
		"last stored document is in the future: runs at once": {
			store: &fakeStore{lastReceived: map[string]time.Time{"fast": now.Add(2 * time.Minute)}},
			want:  now,
		},
		"overdue: runs at once": {
			store: &fakeStore{lastRun: map[string]sweep.RunRecord{"fast": {StartedAt: now.Add(-time.Hour), Status: sweep.RunOK}}},
			want:  now,
		},
		"no run on record but a document stored a minute ago (first start after the change)": {
			store: &fakeStore{lastReceived: map[string]time.Time{"fast": now.Add(-time.Minute)}},
			want:  now.Add(4 * time.Minute),
		},
		"the newer of the two decides": {
			store: &fakeStore{
				lastRun:      map[string]sweep.RunRecord{"fast": {StartedAt: now.Add(-4 * time.Minute)}},
				lastReceived: map[string]time.Time{"fast": now.Add(-time.Minute)},
			},
			want: now.Add(4 * time.Minute),
		},
		"the store cannot be read: runs at once": {
			store: &fakeStore{readErr: errors.New("database down")},
			want:  now,
		},
	} {
		scheduler := newTestScheduler(t, []Spec{spec}, okRunner("{}"), &fakeIngestor{}, tc.store, Options{Now: func() time.Time { return now }})
		if got := scheduler.firstRun(context.Background(), spec); !got.Equal(tc.want) {
			t.Fatalf("%s: first run at %v, want %v", name, got, tc.want)
		}
	}
}

func TestRunStartsADueSweepAtOnceAndLeavesAFreshOneAlone(t *testing.T) {
	store := &fakeStore{lastRun: map[string]sweep.RunRecord{"slow": {StartedAt: time.Now().Add(-time.Minute)}}}
	specs := []Spec{
		{Sweep: "fast", Command: "fast", Interval: time.Hour, Timeout: time.Minute},
		{Sweep: "slow", Command: "slow", Interval: time.Hour, Timeout: time.Minute},
	}
	scheduler := newTestScheduler(t, specs, okRunner("{}"), &fakeIngestor{}, store, Options{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); scheduler.Run(ctx) }()
	waitFor(t, 5*time.Second, "the never-run fast sweep", func() bool { return len(store.recorded()) >= 1 })
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	recorded := store.recorded()
	if len(recorded) != 1 || recorded[0].Sweep != "fast" {
		t.Fatalf("recorded = %#v, want only the fast sweep: the slow one ran a minute ago", recorded)
	}
}

func TestWithStderrKeepsTheErrorStorable(t *testing.T) {
	message := withStderr("failed", "bad\x00byte "+strings.Repeat("é", maxErrorBytes))
	if len(message) > maxErrorBytes || strings.ContainsRune(message, 0) || !strings.HasPrefix(message, "failed: badbyte ") {
		t.Fatalf("message has %d bytes, NUL=%v, prefix %q", len(message), strings.ContainsRune(message, 0), message[:20])
	}
	if strings.ToValidUTF8(message, "") != message {
		t.Fatalf("message is not valid UTF-8 after the cut")
	}
}

// blockingStore never answers a read until the caller's context ends, like
// a database connection that has stopped responding.
type blockingStore struct{ *fakeStore }

func (b blockingStore) LastRun(ctx context.Context, _ string) (sweep.RunRecord, bool, error) {
	<-ctx.Done()
	return sweep.RunRecord{}, false, ctx.Err()
}

func (b blockingStore) LastReceivedAt(ctx context.Context, _ string) (time.Time, bool, error) {
	<-ctx.Done()
	return time.Time{}, false, ctx.Err()
}

// blockingIngestor is an ingest whose database call never returns.
type blockingIngestor struct{}

func (blockingIngestor) Ingest(ctx context.Context, _ sweep.Run) (sweep.Record, error) {
	<-ctx.Done()
	return sweep.Record{}, ctx.Err()
}

// within fails the test if do has not returned after limit, instead of
// hanging the whole test binary.
func within(t *testing.T, limit time.Duration, what string, do func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); do() }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("%s did not return within %s", what, limit)
	}
}

func TestRunOnceBoundsAnIngestThatNeverReturns(t *testing.T) {
	store := &fakeStore{}
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, okRunner("{}"), blockingIngestor{}, store, Options{IngestTimeout: 30 * time.Millisecond})

	var run sweep.RunRecord
	within(t, 3*time.Second, "a run whose ingest hangs", func() {
		run = scheduler.RunOnce(context.Background(), fastSpec())
	})

	if run.Status != sweep.RunFailed || !strings.Contains(run.Error, "ingest") || !strings.Contains(run.Error, "deadline") {
		t.Fatalf("run = %#v, want failed with the ingest deadline as the reason", run)
	}
	if recorded := store.recorded(); len(recorded) != 1 || recorded[0].Status != sweep.RunFailed {
		t.Fatalf("recorded = %#v, want the failed run", recorded)
	}
}

func TestTheIngestTimeoutDefaultsToTenMinutes(t *testing.T) {
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, okRunner("{}"), &fakeIngestor{}, &fakeStore{}, Options{})
	if scheduler.ingestTimeout != 10*time.Minute || scheduler.storeTimeout != 10*time.Second {
		t.Fatalf("ingest timeout = %s, store timeout = %s, want 10m and 10s", scheduler.ingestTimeout, scheduler.storeTimeout)
	}
}

func TestFirstRunBoundsStoreReadsThatNeverReturn(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, okRunner("{}"), &fakeIngestor{}, blockingStore{&fakeStore{}},
		Options{Now: func() time.Time { return now }, StoreTimeout: 30 * time.Millisecond})

	var got time.Time
	within(t, 3*time.Second, "the first-run decision against a hung store", func() {
		got = scheduler.firstRun(context.Background(), fastSpec())
	})
	if !got.Equal(now) {
		t.Fatalf("first run at %v, want now: a sweep whose history cannot be read runs at once", got)
	}
}

// TestFirstRunAfterAFailedRunOfALongSweep covers the 24-hour sweep, whose
// interval is longer than the retry delay.
func TestFirstRunAfterAFailedRunOfALongSweep(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	spec := Spec{Sweep: "slow", Command: "x", Interval: 24 * time.Hour, Timeout: 30 * time.Minute}
	ranAt := func(started, finished time.Duration, status string) map[string]sweep.RunRecord {
		return map[string]sweep.RunRecord{"slow": {StartedAt: now.Add(started), FinishedAt: now.Add(finished), Status: status}}
	}

	for name, tc := range map[string]struct {
		store *fakeStore
		want  time.Time
	}{
		"failed, ended two minutes ago: retried 15 minutes after it ended": {
			store: &fakeStore{lastRun: ranAt(-3*time.Minute, -2*time.Minute, sweep.RunFailed)},
			want:  now.Add(13 * time.Minute),
		},
		"timed out, ended two minutes ago: the same": {
			store: &fakeStore{lastRun: ranAt(-32*time.Minute, -2*time.Minute, sweep.RunTimeout)},
			want:  now.Add(13 * time.Minute),
		},
		"invalid document, ended two minutes ago: the same": {
			store: &fakeStore{lastRun: ranAt(-3*time.Minute, -2*time.Minute, sweep.RunInvalid)},
			want:  now.Add(13 * time.Minute),
		},
		"failed an hour ago: the retry is overdue, runs at once": {
			store: &fakeStore{lastRun: ranAt(-61*time.Minute, -time.Hour, sweep.RunFailed)},
			want:  now,
		},
		"ok two minutes ago: waits out the interval": {
			store: &fakeStore{lastRun: ranAt(-3*time.Minute, -2*time.Minute, sweep.RunOK)},
			want:  now.Add(24*time.Hour - 3*time.Minute),
		},
		"failed, but a document was stored after that run started: the document decides": {
			store: &fakeStore{
				lastRun:      ranAt(-3*time.Hour, -3*time.Hour+time.Minute, sweep.RunFailed),
				lastReceived: map[string]time.Time{"slow": now.Add(-time.Hour)},
			},
			want: now.Add(23 * time.Hour),
		},
		"failed, with an older document stored: the failed run decides": {
			store: &fakeStore{
				lastRun:      ranAt(-3*time.Minute, -2*time.Minute, sweep.RunFailed),
				lastReceived: map[string]time.Time{"slow": now.Add(-10 * time.Hour)},
			},
			want: now.Add(13 * time.Minute),
		},
		"failed, ending in the future: runs at once": {
			store: &fakeStore{lastRun: ranAt(time.Hour, time.Hour+time.Minute, sweep.RunFailed)},
			want:  now,
		},
	} {
		scheduler := newTestScheduler(t, []Spec{spec}, okRunner("{}"), &fakeIngestor{}, tc.store, Options{Now: func() time.Time { return now }})
		if got := scheduler.firstRun(context.Background(), spec); !got.Equal(tc.want) {
			t.Fatalf("%s: first run at %v, want %v", name, got, tc.want)
		}
	}
}

func TestNextRunRetriesALongSweepSoonAfterAFailure(t *testing.T) {
	started := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	slow := Spec{Sweep: "slow", Interval: 24 * time.Hour, Timeout: 30 * time.Minute}
	fast := Spec{Sweep: "fast", Interval: 5 * time.Minute, Timeout: 4 * time.Minute}

	for name, tc := range map[string]struct {
		spec     Spec
		finished time.Time
		status   string
		want     time.Time
	}{
		"slow ok: a full interval from the start":             {slow, started.Add(10 * time.Minute), sweep.RunOK, started.Add(24 * time.Hour)},
		"slow failed: 15 minutes after it ended":              {slow, started.Add(time.Minute), sweep.RunFailed, started.Add(16 * time.Minute)},
		"slow timed out: 15 minutes after it ended":           {slow, started.Add(30 * time.Minute), sweep.RunTimeout, started.Add(45 * time.Minute)},
		"slow invalid: 15 minutes after it ended":             {slow, started.Add(time.Minute), sweep.RunInvalid, started.Add(16 * time.Minute)},
		"fast failed: its interval is the shorter, unchanged": {fast, started.Add(time.Minute), sweep.RunFailed, started.Add(5 * time.Minute)},
		"fast ok": {fast, started.Add(time.Minute), sweep.RunOK, started.Add(5 * time.Minute)},
		"fast overran its interval: the missed start is skipped": {fast, started.Add(7 * time.Minute), sweep.RunOK, started.Add(10 * time.Minute)},
		"interrupted by shutdown counts as not ok":               {slow, started.Add(time.Minute), RunInterrupted, started.Add(16 * time.Minute)},
	} {
		if got := nextRun(tc.spec, started, tc.finished, tc.status); !got.Equal(tc.want) {
			t.Fatalf("%s: next run at %v, want %v", name, got, tc.want)
		}
	}
}

// TestTheLoopRetriesAFailedLongSweepBeforeItsInterval runs the real loop on
// a clock the test moves: after a failed slow run nothing happens for 14
// minutes, the retry runs once 15 have passed, and after that success the
// sweep is back on its 24-hour interval.
func TestTheLoopRetriesAFailedLongSweepBeforeItsInterval(t *testing.T) {
	var clock atomic.Int64
	start := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	clock.Store(start.UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }

	var calls atomic.Int32
	runner := runnerFunc(func(context.Context, string) (Output, error) {
		if calls.Add(1) == 1 {
			return Output{}, errors.New("sweep command failed: exit status 1")
		}
		return Output{Stdout: []byte("{}")}, nil
	})
	store := &fakeStore{}
	spec := Spec{Sweep: "slow", Command: "slow", Interval: 24 * time.Hour, Timeout: 30 * time.Minute}
	scheduler := newTestScheduler(t, []Spec{spec}, runner, &fakeIngestor{}, store, Options{Now: now})

	// The loop sleeps on a real timer for the time left on the test's
	// clock, so each step below starts a fresh loop, as a restart would;
	// firstRun then applies the same rule to the recorded run.
	runUntil := func(what string, want int) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); scheduler.loop(ctx, spec) }()
		if want > len(store.recorded()) {
			waitFor(t, 5*time.Second, what, func() bool { return len(store.recorded()) >= want })
		} else {
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
		<-done
		if got := len(store.recorded()); got != want {
			t.Fatalf("%s: %d runs recorded, want %d", what, got, want)
		}
		store.mu.Lock()
		store.lastRun = map[string]sweep.RunRecord{"slow": store.runs[len(store.runs)-1]}
		store.mu.Unlock()
	}

	runUntil("the first run, which fails", 1)
	clock.Store(start.Add(14 * time.Minute).UnixNano())
	runUntil("14 minutes after the failure: no retry yet", 1)
	clock.Store(start.Add(15 * time.Minute).UnixNano())
	runUntil("15 minutes after the failure: the retry", 2)
	if recorded := store.recorded(); recorded[0].Status != sweep.RunFailed || recorded[1].Status != sweep.RunOK {
		t.Fatalf("recorded = %#v, want a failed run then an ok one", recorded)
	}
	clock.Store(start.Add(15*time.Minute + 23*time.Hour).UnixNano())
	runUntil("23 hours after the successful retry: nothing, the sweep is back on its interval", 2)
	clock.Store(start.Add(15*time.Minute + 24*time.Hour).UnixNano())
	runUntil("24 hours after the successful retry: the next regular run", 3)
}

func TestAPanicInARunIsRecordedAsFailed(t *testing.T) {
	for name, tc := range map[string]struct {
		runner   Runner
		ingestor Ingestor
	}{
		"in the command runner": {runnerFunc(func(context.Context, string) (Output, error) { panic("runner bug") }), &fakeIngestor{}},
		"in the ingest":         {okRunner("{}"), panickingIngestor{}},
	} {
		store := &fakeStore{}
		scheduler := newTestScheduler(t, []Spec{fastSpec()}, tc.runner, tc.ingestor, store, Options{})

		run := scheduler.RunOnce(context.Background(), fastSpec())

		if run.Status != sweep.RunFailed || !strings.Contains(run.Error, "panic: ") || !strings.Contains(run.Error, "bug") || run.FinishedAt.IsZero() {
			t.Fatalf("%s: run = %#v, want failed, finished, with the panic as the reason", name, run)
		}
		if recorded := store.recorded(); len(recorded) != 1 || recorded[0].ID != run.ID || recorded[0].Status != sweep.RunFailed {
			t.Fatalf("%s: recorded = %#v, want the failed run", name, recorded)
		}
	}
}

type panickingIngestor struct{}

func (panickingIngestor) Ingest(context.Context, sweep.Run) (sweep.Record, error) {
	panic("ingest bug")
}

// TestAPanicInOneSweepStopsNeitherItNorTheOther runs both loops: the fast
// sweep's first run panics, and afterwards the fast sweep runs again and the
// slow sweep runs as if nothing had happened.
func TestAPanicInOneSweepStopsNeitherItNorTheOther(t *testing.T) {
	var fastCalls atomic.Int32
	runner := runnerFunc(func(_ context.Context, command string) (Output, error) {
		if command == "fast" && fastCalls.Add(1) == 1 {
			panic("nil map in the fast path")
		}
		return Output{Stdout: []byte("{}")}, nil
	})
	store := &fakeStore{}
	specs := []Spec{
		{Sweep: "fast", Command: "fast", Interval: 20 * time.Millisecond, Timeout: time.Minute},
		{Sweep: "slow", Command: "slow", Interval: time.Hour, Timeout: time.Minute},
	}
	scheduler := newTestScheduler(t, specs, runner, &fakeIngestor{}, store, Options{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); scheduler.Run(ctx) }()
	waitFor(t, 5*time.Second, "the panicked fast run on record, a later fast run, and the slow run", func() bool {
		var panicked, fastOK, slowOK bool
		for _, run := range store.recorded() {
			switch {
			case run.Sweep == "fast" && run.Status == sweep.RunFailed && strings.Contains(run.Error, "panic"):
				panicked = true
			case run.Sweep == "fast" && run.Status == sweep.RunOK:
				fastOK = true
			case run.Sweep == "slow" && run.Status == sweep.RunOK:
				slowOK = true
			}
		}
		return panicked && fastOK && slowOK
	})
	cancel()
	<-done
}

// envRunner records the per-run settings the scheduler passes.
type envRunner struct {
	mu   sync.Mutex
	envs map[string][]string
}

func (r *envRunner) Run(_ context.Context, command string, env []string) (Output, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.envs == nil {
		r.envs = map[string][]string{}
	}
	r.envs[command] = env
	return Output{Stdout: []byte("{}")}, nil
}

func TestEachRunGivesTheWrapperALimitUnderTheSweepsOwnTimeout(t *testing.T) {
	runner := &envRunner{}
	fast := Spec{Sweep: "fast", Command: "fast", Interval: 5 * time.Minute, Timeout: 240 * time.Second}
	slow := Spec{Sweep: "slow", Command: "slow", Interval: 24 * time.Hour, Timeout: 1800 * time.Second}
	scheduler := newTestScheduler(t, []Spec{fast, slow}, runner, &fakeIngestor{}, &fakeStore{}, Options{})

	scheduler.RunOnce(context.Background(), fast)
	scheduler.RunOnce(context.Background(), slow)

	for command, want := range map[string]string{"fast": "LOCALIRS_SWEEP_TIMEOUT_SECONDS=220", "slow": "LOCALIRS_SWEEP_TIMEOUT_SECONDS=1740"} {
		if got := runner.envs[command]; len(got) != 1 || got[0] != want {
			t.Fatalf("%s run was given %v, want [%s]", command, got, want)
		}
	}
}

func TestWrapperTimeoutSeconds(t *testing.T) {
	for timeout, want := range map[time.Duration]int{
		240 * time.Second:        220,  // the fast default
		1800 * time.Second:       1740, // the slow default
		600 * time.Second:        580,  // margin is 20 s up to a 10-minute timeout
		2 * time.Hour:            6960, // then a thirtieth of the timeout
		30 * time.Second:         10,
		20 * time.Second:         1, // never zero: the wrapper refuses 0
		time.Second:              1,
		90500 * time.Millisecond: 70, // whole seconds, rounded down
	} {
		if got := WrapperTimeoutSeconds(timeout); got != want {
			t.Fatalf("wrapper limit for a %s timeout = %d, want %d", timeout, got, want)
		}
	}
}

// syncBuffer is a log sink that the scheduler's goroutines and the test can
// use at once.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestPruneOnceDeletesHistoryOlderThanTheRetentionAndLogsTheCounts(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{pruneResult: sweep.PruneResult{Sweeps: 288, SweepHosts: 5760, SweepRuns: 290}}
	logs := &syncBuffer{}
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, okRunner("{}"), &fakeIngestor{}, store, Options{
		Now: func() time.Time { return now }, Retention: 30 * 24 * time.Hour, Logger: slog.New(slog.NewTextHandler(logs, nil)),
	})

	scheduler.PruneOnce(context.Background())

	prunes := store.prunes()
	if want := now.Add(-30 * 24 * time.Hour); len(prunes) != 1 || !prunes[0].Equal(want) {
		t.Fatalf("pruned before %v, want once before %v", prunes, want)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("a prune must log one line, got %d: %q", len(lines), logs.String())
	}
	for _, want := range []string{`msg="sweep history pruned"`, "sweeps=288", "sweep_hosts=5760", "sweep_runs=290", "level=INFO"} {
		if !strings.Contains(lines[0], want) {
			t.Fatalf("the prune line must have %s, got %q", want, lines[0])
		}
	}
}

func TestPruningIsOffWithoutARetention(t *testing.T) {
	store := &fakeStore{}
	spec := Spec{Sweep: "fast", Command: "fast", Interval: 10 * time.Millisecond, Timeout: time.Minute}
	scheduler := newTestScheduler(t, []Spec{spec}, okRunner("{}"), &fakeIngestor{}, store, Options{PruneInterval: time.Millisecond})

	scheduler.PruneOnce(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); scheduler.Run(ctx) }()
	waitFor(t, 5*time.Second, "three sweep runs", func() bool { return len(store.recorded()) >= 3 })
	cancel()
	<-done

	if prunes := store.prunes(); len(prunes) != 0 {
		t.Fatalf("with no retention nothing may be pruned, got %d prunes", len(prunes))
	}
}

// TestAFailedPruneStopsNeitherTheSweepsNorLaterPrunes: a prune that returns
// an error, or panics, is logged and tried again at the next interval, and
// the sweeps go on running beside it.
func TestAFailedPruneStopsNeitherTheSweepsNorLaterPrunes(t *testing.T) {
	for name, store := range map[string]*fakeStore{
		"error": {pruneErr: errors.New("connection refused"), pruneResult: sweep.PruneResult{Sweeps: 500, SweepHosts: 10000}},
		"panic": {prunePanic: true},
	} {
		t.Run(name, func(t *testing.T) {
			logs := &syncBuffer{}
			spec := Spec{Sweep: "fast", Command: "fast", Interval: 10 * time.Millisecond, Timeout: time.Minute}
			scheduler := newTestScheduler(t, []Spec{spec}, okRunner("{}"), &fakeIngestor{}, store, Options{
				Retention: time.Hour, PruneInterval: 10 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(logs, nil)),
			})

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); scheduler.Run(ctx) }()
			waitFor(t, 5*time.Second, "three prunes and three ok sweep runs", func() bool {
				ok := 0
				for _, run := range store.recorded() {
					if run.Status == sweep.RunOK {
						ok++
					}
				}
				return len(store.prunes()) >= 3 && ok >= 3
			})
			cancel()
			within(t, 5*time.Second, "the scheduler to stop", func() { <-done })

			if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "sweep history prune") {
				t.Fatalf("the failed prune must be logged as an error, got %q", logs.String())
			}
			if name == "error" && !strings.Contains(logs.String(), "sweeps=500 sweep_hosts=10000") {
				t.Fatalf("a prune that failed part-way must log what it did delete, got %q", logs.String())
			}
		})
	}
}

// TestPruneOnceBoundsAPruneThatNeverReturns: the prune has its own time
// limit, so a database that stops answering cannot hold it for good.
func TestPruneOnceBoundsAPruneThatNeverReturns(t *testing.T) {
	store := blockingPruneStore{&fakeStore{}}
	scheduler := newTestScheduler(t, []Spec{fastSpec()}, okRunner("{}"), &fakeIngestor{}, store, Options{
		Retention: time.Hour, PruneTimeout: 20 * time.Millisecond,
	})
	within(t, 5*time.Second, "the prune to give up", func() { scheduler.PruneOnce(context.Background()) })
}

type blockingPruneStore struct{ *fakeStore }

func (b blockingPruneStore) PruneSweepHistory(ctx context.Context, _ time.Time) (sweep.PruneResult, error) {
	<-ctx.Done()
	return sweep.PruneResult{}, ctx.Err()
}
