// Package collect runs the sweep commands on their own schedules and hands
// each command's output to the ingest path.
package collect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"localirs/internal/sweep"
)

// recordTimeout bounds the write of a run's result. It is taken from a
// context detached from shutdown, so a run that failed just as the service
// was asked to stop is still put on record.
const recordTimeout = 10 * time.Second

const (
	// DefaultIngestTimeout bounds one ingest. An ingest holds the sweep
	// service's lock, so one that never returned would park both sweeps for
	// good while /healthz went on answering.
	DefaultIngestTimeout = 10 * time.Minute
	// DefaultStoreTimeout bounds each read the scheduler makes to decide
	// when a sweep first runs.
	DefaultStoreTimeout = 10 * time.Second
	// RetryAfterFailure is how soon a sweep is tried again after a run that
	// was not ok, when its interval is longer than this. It is counted from
	// the end of the failed run. The 24-hour sweep would otherwise leave a
	// single failure standing for a day.
	RetryAfterFailure = 15 * time.Minute
	// DefaultPruneInterval is how often old sweep history is deleted.
	DefaultPruneInterval = 24 * time.Hour
	// DefaultPruneTimeout bounds one prune. Batches already committed stay
	// deleted; the rest waits for the next prune.
	DefaultPruneTimeout = 10 * time.Minute
	// WrapperTimeoutEnv is the setting run-sweep.sh reads for its own limit
	// on ansible-playbook. The scheduler sets it for every run.
	WrapperTimeoutEnv = "LOCALIRS_SWEEP_TIMEOUT_SECONDS"
)

// WrapperTimeoutSeconds is the limit the scheduler gives run-sweep.sh for a
// sweep whose own timeout is timeout: the timeout less a margin of 20
// seconds or one thirtieth of it, whichever is larger, in whole seconds and
// never under one. The margin lets the wrapper stop the playbook, report
// why on stderr and exit before the scheduler's timeout would cut it off.
// It gives the values the two sweeps have always used: 220 for 240 seconds
// and 1740 for 1800.
func WrapperTimeoutSeconds(timeout time.Duration) int {
	margin := timeout / 30
	if margin < 20*time.Second {
		margin = 20 * time.Second
	}
	seconds := int((timeout - margin) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

// Spec is one sweep's schedule.
type Spec struct {
	// Sweep is the sweep name the command must produce: "fast" or "slow".
	Sweep string
	// Command is run with `sh -c`. Its stdout is the sweep document.
	Command string
	// Interval is the time from one run's start to the next run's start.
	Interval time.Duration
	// Env holds extra NAME=value settings for the command.
	Env []string
	// Timeout is how long one run of the command may take.
	Timeout time.Duration
}

// Output is what a finished command left behind.
type Output struct {
	// Stdout is the command's stdout, at most the runner's output limit.
	Stdout []byte
	// StdoutBytes counts every byte the command wrote to stdout, including
	// any past the limit.
	StdoutBytes int64
	// Stderr is the end of the command's stderr, for the failure record.
	Stderr string
	// ExitCode is nil when the command did not exit on its own.
	ExitCode *int
}

// ErrOutputTooLarge is returned by a Runner that stopped a command because
// its stdout passed the output limit.
var ErrOutputTooLarge = errors.New("sweep command output is larger than the limit")

// Runner runs one sweep command to completion. env holds NAME=value
// settings for this run, which replace any the service's own environment
// has under the same names. It returns a nil error only when the command
// exited 0 within the output limit. When ctx ends first it stops the
// command.
type Runner interface {
	Run(ctx context.Context, command string, env []string) (Output, error)
}

// Ingestor is the sweep service's ingest path.
type Ingestor interface {
	Ingest(ctx context.Context, run sweep.Run) (sweep.Record, error)
}

// Store is what the scheduler reads and writes about runs.
type Store interface {
	RecordRun(ctx context.Context, run sweep.RunRecord) error
	LastRun(ctx context.Context, sweepName string) (sweep.RunRecord, bool, error)
	// LastReceivedAt is when a document of this sweep was last stored. It
	// covers sweeps stored before sweep_runs existed.
	LastReceivedAt(ctx context.Context, sweepName string) (time.Time, bool, error)
	// PruneSweepHistory deletes sweeps (with their host rows) and sweep runs
	// older than before, always keeping the newest of each per sweep, which
	// is what LastRun and LastReceivedAt read.
	PruneSweepHistory(ctx context.Context, before time.Time) (sweep.PruneResult, error)
}

// Options are the scheduler's optional dependencies; the zero value works.
type Options struct {
	Now    func() time.Time
	NewID  func() uuid.UUID
	Logger *slog.Logger
	// IngestTimeout and StoreTimeout default to DefaultIngestTimeout and
	// DefaultStoreTimeout.
	IngestTimeout time.Duration
	StoreTimeout  time.Duration
	// Retention is how long sweeps, sweep_hosts and sweep_runs rows are
	// kept. Zero or less switches pruning off.
	Retention time.Duration
	// PruneInterval and PruneTimeout default to DefaultPruneInterval and
	// DefaultPruneTimeout.
	PruneInterval time.Duration
	PruneTimeout  time.Duration
}

// Scheduler runs each Spec in its own loop. One loop per sweep is what
// guarantees a sweep never overlaps itself: the next run cannot start before
// the previous one has returned. The fast and the slow sweep do run at the
// same time, as they always have; their ingests are serialized by the sweep
// service.
type Scheduler struct {
	specs    []Spec
	runner   Runner
	ingestor Ingestor
	store    Store
	now      func() time.Time
	newID    func() uuid.UUID
	logger   *slog.Logger

	ingestTimeout time.Duration
	storeTimeout  time.Duration

	retention     time.Duration
	pruneInterval time.Duration
	pruneTimeout  time.Duration
}

func NewScheduler(specs []Spec, runner Runner, ingestor Ingestor, store Store, opts Options) (*Scheduler, error) {
	if runner == nil || ingestor == nil || store == nil {
		return nil, errors.New("scheduler dependencies are required")
	}
	seen := make(map[string]bool, len(specs))
	for _, spec := range specs {
		if spec.Sweep == "" || spec.Command == "" {
			return nil, fmt.Errorf("sweep %q needs a name and a command", spec.Sweep)
		}
		if spec.Interval <= 0 || spec.Timeout <= 0 {
			return nil, fmt.Errorf("sweep %q needs a positive interval and timeout", spec.Sweep)
		}
		if seen[spec.Sweep] {
			return nil, fmt.Errorf("sweep %q is scheduled twice", spec.Sweep)
		}
		seen[spec.Sweep] = true
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewID == nil {
		opts.NewID = uuid.New
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if opts.IngestTimeout <= 0 {
		opts.IngestTimeout = DefaultIngestTimeout
	}
	if opts.StoreTimeout <= 0 {
		opts.StoreTimeout = DefaultStoreTimeout
	}
	if opts.PruneInterval <= 0 {
		opts.PruneInterval = DefaultPruneInterval
	}
	if opts.PruneTimeout <= 0 {
		opts.PruneTimeout = DefaultPruneTimeout
	}
	return &Scheduler{
		specs: append([]Spec(nil), specs...), runner: runner, ingestor: ingestor, store: store,
		now: opts.Now, newID: opts.NewID, logger: opts.Logger,
		ingestTimeout: opts.IngestTimeout, storeTimeout: opts.StoreTimeout,
		retention: opts.Retention, pruneInterval: opts.PruneInterval, pruneTimeout: opts.PruneTimeout,
	}, nil
}

// Run schedules every sweep until ctx ends, then returns once every loop has
// stopped and any command still running has been stopped with it. Nothing a
// sweep does makes Run return early: a failed run is recorded and logged, and
// the sweep is tried again at its next interval, or after RetryAfterFailure
// if that is sooner. Old sweep history is pruned in a loop of its own, so a
// prune that fails or runs long never delays or stops a sweep.
func (s *Scheduler) Run(ctx context.Context) {
	var wg sync.WaitGroup
	if s.retention > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.pruneLoop(ctx)
		}()
	}
	for _, spec := range s.specs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.loop(ctx, spec)
		}()
	}
	wg.Wait()
}

func (s *Scheduler) loop(ctx context.Context, spec Spec) {
	next := s.firstRun(ctx, spec)
	for {
		if wait := next.Sub(s.now()); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		if ctx.Err() != nil {
			return
		}
		started := s.now()
		run := s.RunOnce(ctx, spec)
		next = nextRun(spec, started, s.now(), run.Status)
	}
}

// pruneLoop prunes once at the start and then every prune interval until ctx
// ends.
func (s *Scheduler) pruneLoop(ctx context.Context) {
	for {
		s.PruneOnce(ctx)
		timer := time.NewTimer(s.pruneInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// PruneOnce deletes the sweep history older than the retention and logs one
// line with the row counts. It never returns an error and never panics: a
// failed prune is logged and tried again at the next interval, and the rows
// it did not reach are simply still there. With no retention it does
// nothing.
func (s *Scheduler) PruneOnce(ctx context.Context) {
	if s.retention <= 0 {
		return
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.Error("sweep history prune panicked", "error_class", "prune_panic", "panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
		}
	}()
	started := s.now()
	before := started.Add(-s.retention).UTC()
	pruneCtx, cancel := context.WithTimeout(ctx, s.pruneTimeout)
	defer cancel()
	result, err := s.store.PruneSweepHistory(pruneCtx, before)
	counts := []any{
		"older_than", before, "retention", s.retention,
		"sweeps", result.Sweeps, "sweep_hosts", result.SweepHosts, "sweep_runs", result.SweepRuns,
		"duration", s.now().Sub(started).Round(time.Millisecond),
	}
	switch {
	case err == nil:
		s.logger.Info("sweep history pruned", counts...)
	case ctx.Err() != nil:
		s.logger.Info("sweep history prune interrupted by shutdown", counts...)
	default:
		s.logger.Error("sweep history prune failed; it is tried again at the next interval", append(counts, "error_class", "persistence", "error", err)...)
	}
}

// retriesEarly reports whether a sweep with this interval is tried again
// sooner than its interval after a run that was not ok.
func retriesEarly(spec Spec) bool { return spec.Interval > RetryAfterFailure }

// nextRun decides when a sweep runs again after a run that started at
// started, ended at finished and ended with status.
//
// The schedule is counted from the run's start. A run that took longer than
// the interval does not queue the starts it missed: the next one is the
// first interval boundary still in the future.
//
// After a run that was not ok, a sweep whose interval is longer than
// RetryAfterFailure is tried again that long after the run ended. Counting
// from the end keeps a sweep that times out every time from running back to
// back. The next ok run puts the sweep back on its interval.
func nextRun(spec Spec, started, finished time.Time, status string) time.Time {
	if status != sweep.RunOK && retriesEarly(spec) {
		return finished.Add(RetryAfterFailure)
	}
	next := started.Add(spec.Interval)
	if !next.After(finished) {
		missed := finished.Sub(started) / spec.Interval
		next = started.Add((missed + 1) * spec.Interval)
	}
	return next
}

// firstRun decides when a sweep first runs after a start: one interval after
// the last time it ran or last stored a document, or at once when that is
// already past or it has never run. A restart therefore brings an overdue
// sweep up to date straight away without repeating one that is still fresh;
// the slow sweep is not rerun on every restart.
//
// When the last run on record was not ok, the retry rule of nextRun applies
// instead, so a restart neither forgets a pending retry nor brings it
// forward. A last time that lies in the future (the clock was set back) is
// not trusted: the sweep runs at once.
func (s *Scheduler) firstRun(ctx context.Context, spec Spec) time.Time {
	now := s.now()

	runCtx, cancelRun := context.WithTimeout(ctx, s.storeTimeout)
	run, haveRun, err := s.store.LastRun(runCtx, spec.Sweep)
	cancelRun()
	if err != nil {
		s.logger.Error("could not read the last sweep run; running now", "error_class", "persistence", "sweep", spec.Sweep, "error", err)
		return now
	}
	receivedCtx, cancelReceived := context.WithTimeout(ctx, s.storeTimeout)
	received, haveReceived, err := s.store.LastReceivedAt(receivedCtx, spec.Sweep)
	cancelReceived()
	if err != nil {
		s.logger.Error("could not read the last stored sweep; running now", "error_class", "persistence", "sweep", spec.Sweep, "error", err)
		return now
	}

	var last time.Time
	if haveRun {
		last = run.StartedAt
	}
	if haveReceived && received.After(last) {
		last = received
	}
	if last.IsZero() {
		return now
	}
	next := last.Add(spec.Interval)
	if haveRun && run.Status != "" && run.Status != sweep.RunOK && retriesEarly(spec) && !received.After(run.StartedAt) {
		// The newest thing on record is a run that was not ok.
		last = run.FinishedAt
		next = run.FinishedAt.Add(RetryAfterFailure)
	}
	if last.After(now) {
		s.logger.Warn("the last sweep on record is in the future; running now", "sweep", spec.Sweep, "last", last)
		return now
	}
	if next.After(now) {
		s.logger.Info("sweep scheduled", "sweep", spec.Sweep, "next_run_in", next.Sub(now).Round(time.Second))
		return next
	}
	return now
}

// RunOnce runs one sweep command, ingests its document and records how the
// run ended. It never returns an error: every failure is recorded in
// sweep_runs and logged. A run cut short because ctx ended (the service is
// stopping) is logged and not recorded, so the next start sees the sweep as
// due.
//
// A panic anywhere in the run is caught here: it is logged with its stack,
// the run is recorded as failed, and the caller carries on, so one sweep's
// bug cannot take the service or the other sweep down with it.
func (s *Scheduler) RunOnce(ctx context.Context, spec Spec) (run sweep.RunRecord) {
	run = sweep.RunRecord{ID: s.newID(), Sweep: spec.Sweep, StartedAt: s.now().UTC()}
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		run.FinishedAt = s.now().UTC()
		run.Status = sweep.RunFailed
		run.Error = withStderr(fmt.Sprintf("panic: %v", recovered), "")
		s.logger.Error("sweep run panicked", "error_class", "sweep_panic", "sweep", spec.Sweep, "run_id", run.ID, "panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
		s.recordRun(ctx, spec, run)
	}()
	s.logger.Info("sweep run started", "sweep", spec.Sweep, "run_id", run.ID)

	commandCtx, cancel := context.WithTimeout(ctx, spec.Timeout)
	env := []string{WrapperTimeoutEnv + "=" + strconv.Itoa(WrapperTimeoutSeconds(spec.Timeout))}
	env = append(env, spec.Env...)
	output, err := s.runner.Run(commandCtx, spec.Command, env)
	timedOut := errors.Is(commandCtx.Err(), context.DeadlineExceeded)
	cancel()

	run.FinishedAt = s.now().UTC()
	run.ExitCode = output.ExitCode
	run.OutputBytes = output.StdoutBytes

	if ctx.Err() != nil {
		s.logger.Info("sweep run interrupted by shutdown", "sweep", spec.Sweep, "run_id", run.ID)
		run.Status = RunInterrupted
		return run
	}

	switch {
	case errors.Is(err, ErrOutputTooLarge):
		run.Status = sweep.RunFailed
		run.Error = err.Error()
	case timedOut && err != nil:
		run.Status = sweep.RunTimeout
		run.Error = withStderr(fmt.Sprintf("stopped after the %s timeout", spec.Timeout), output.Stderr)
	case err != nil:
		run.Status = sweep.RunFailed
		run.Error = withStderr(err.Error(), output.Stderr)
	default:
		ingestCtx, cancelIngest := context.WithTimeout(ctx, s.ingestTimeout)
		record, ingestErr := s.ingestor.Ingest(ingestCtx, sweep.Run{
			ID: run.ID, CollectedAt: run.FinishedAt, Raw: output.Stdout, ExpectSweep: spec.Sweep,
		})
		cancelIngest()
		switch {
		case ingestErr == nil:
			run.Status = sweep.RunOK
			s.logger.Info("sweep ingested", "sweep", spec.Sweep, "run_id", run.ID, "outcome", record.Outcome, "hosts", len(record.Hosts), "duration", run.FinishedAt.Sub(run.StartedAt))
		case errors.Is(ingestErr, sweep.ErrInvalidPayload):
			run.Status = sweep.RunInvalid
			run.Error = ingestErr.Error()
		case ctx.Err() != nil:
			s.logger.Info("sweep ingest interrupted by shutdown", "sweep", spec.Sweep, "run_id", run.ID)
			run.Status = RunInterrupted
			return run
		default:
			run.Status = sweep.RunFailed
			run.Error = "ingest: " + ingestErr.Error()
		}
	}

	if run.Status != sweep.RunOK {
		s.logger.Error("sweep run failed", "error_class", "sweep_"+run.Status, "sweep", spec.Sweep, "run_id", run.ID, "error", run.Error)
	}
	s.recordRun(ctx, spec, run)
	return run
}

func (s *Scheduler) recordRun(ctx context.Context, spec Spec, run sweep.RunRecord) {
	recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancelRecord()
	if err := s.store.RecordRun(recordCtx, run); err != nil {
		s.logger.Error("could not record the sweep run", "error_class", "persistence", "sweep", spec.Sweep, "run_id", run.ID, "status", run.Status, "error", err)
	}
}

// RunInterrupted is the status RunOnce returns, and never stores, for a run
// cut short by shutdown.
const RunInterrupted = "interrupted"

// maxErrorBytes bounds what one failed run writes to sweep_runs.error.
const maxErrorBytes = 4096

func withStderr(message, stderr string) string {
	if stderr != "" {
		message += ": " + stderr
	}
	if len(message) > maxErrorBytes {
		message = message[:maxErrorBytes]
	}
	// Postgres refuses a NUL byte or a broken UTF-8 sequence in TEXT, and a
	// command's stderr can hold either; the cut above can also split a rune.
	return strings.ToValidUTF8(strings.ReplaceAll(message, "\x00", ""), "?")
}
