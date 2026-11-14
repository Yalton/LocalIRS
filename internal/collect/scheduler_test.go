package collect

import (
	"context"
	"errors"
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

func (f runnerFunc) Run(ctx context.Context, command string) (Output, error) { return f(ctx, command) }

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
		"last run failed two minutes ago: still waits, so a restart loop cannot hammer the fleet": {
			store: &fakeStore{lastRun: map[string]sweep.RunRecord{"fast": {StartedAt: now.Add(-2 * time.Minute), Status: sweep.RunFailed}}},
			want:  now.Add(3 * time.Minute),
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
