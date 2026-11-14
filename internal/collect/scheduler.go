// Package collect runs the sweep commands on their own schedules and hands
// each command's output to the ingest path.
package collect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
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

// Spec is one sweep's schedule.
type Spec struct {
	// Sweep is the sweep name the command must produce: "fast" or "slow".
	Sweep string
	// Command is run with `sh -c`. Its stdout is the sweep document.
	Command string
	// Interval is the time from one run's start to the next run's start.
	Interval time.Duration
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

// Runner runs one sweep command to completion. It returns a nil error only
// when the command exited 0 within the output limit. When ctx ends first it
// stops the command, including the processes the command started.
type Runner interface {
	Run(ctx context.Context, command string) (Output, error)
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
}

// Options are the scheduler's optional dependencies; the zero value works.
type Options struct {
	Now    func() time.Time
	NewID  func() uuid.UUID
	Logger *slog.Logger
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
	return &Scheduler{
		specs: append([]Spec(nil), specs...), runner: runner, ingestor: ingestor, store: store,
		now: opts.Now, newID: opts.NewID, logger: opts.Logger,
	}, nil
}

// Run schedules every sweep until ctx ends, then returns once every loop has
// stopped and any command still running has been stopped with it. Nothing a
// sweep does makes Run return early: a failed run is recorded and logged, and
// the sweep is tried again at its next interval.
func (s *Scheduler) Run(ctx context.Context) {
	var wg sync.WaitGroup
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
		s.RunOnce(ctx, spec)
		// The schedule is counted from the run's start. A run that took
		// longer than the interval does not queue the starts it missed: the
		// next one is the first interval boundary still in the future.
		next = started.Add(spec.Interval)
		if now := s.now(); !next.After(now) {
			missed := now.Sub(started) / spec.Interval
			next = started.Add((missed + 1) * spec.Interval)
		}
	}
}

// firstRun decides when a sweep first runs after a start: one interval after
// the last time it ran or last stored a document, or at once when that is
// already past or it has never run. A restart therefore brings an overdue
// sweep up to date straight away without repeating one that is still fresh;
// the slow sweep is not rerun on every restart.
func (s *Scheduler) firstRun(ctx context.Context, spec Spec) time.Time {
	now := s.now()
	var last time.Time
	if run, ok, err := s.store.LastRun(ctx, spec.Sweep); err != nil {
		s.logger.Error("could not read the last sweep run; running now", "error_class", "persistence", "sweep", spec.Sweep, "error", err)
		return now
	} else if ok {
		last = run.StartedAt
	}
	if at, ok, err := s.store.LastReceivedAt(ctx, spec.Sweep); err != nil {
		s.logger.Error("could not read the last stored sweep; running now", "error_class", "persistence", "sweep", spec.Sweep, "error", err)
		return now
	} else if ok && at.After(last) {
		last = at
	}
	if last.IsZero() {
		return now
	}
	if next := last.Add(spec.Interval); next.After(now) {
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
func (s *Scheduler) RunOnce(ctx context.Context, spec Spec) sweep.RunRecord {
	run := sweep.RunRecord{ID: s.newID(), Sweep: spec.Sweep, StartedAt: s.now().UTC()}
	s.logger.Info("sweep run started", "sweep", spec.Sweep, "run_id", run.ID)

	commandCtx, cancel := context.WithTimeout(ctx, spec.Timeout)
	output, err := s.runner.Run(commandCtx, spec.Command)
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
		record, ingestErr := s.ingestor.Ingest(ctx, sweep.Run{
			ID: run.ID, CollectedAt: run.FinishedAt, Raw: output.Stdout, ExpectSweep: spec.Sweep,
		})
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
	recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancelRecord()
	if err := s.store.RecordRun(recordCtx, run); err != nil {
		s.logger.Error("could not record the sweep run", "error_class", "persistence", "sweep", spec.Sweep, "run_id", run.ID, "status", run.Status, "error", err)
	}
	return run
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
