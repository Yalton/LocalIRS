package collect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"localirs/internal/sweep"
)

func testRunner() ExecRunner {
	return ExecRunner{MaxOutputBytes: 1 << 20, StopGrace: 300 * time.Millisecond}
}

// processGone reports whether the process whose pid a command wrote to
// pidFile has exited.
func processGone(t *testing.T, pidFile string) bool {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", raw, err)
	}
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func TestExecRunnerReturnsStdoutAndKeepsStderrApart(t *testing.T) {
	output, err := testRunner().Run(context.Background(), `echo progress >&2; printf '{"doc":1}'`)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if string(output.Stdout) != `{"doc":1}` || output.StdoutBytes != 9 || output.Stderr != "progress" {
		t.Fatalf("output = %#v, want the document on stdout and progress on stderr", output)
	}
	if output.ExitCode == nil || *output.ExitCode != 0 {
		t.Fatalf("exit code = %v, want 0", output.ExitCode)
	}
}

func TestExecRunnerReportsANonZeroExit(t *testing.T) {
	output, err := testRunner().Run(context.Background(), `echo "the fast sweep produced no document" >&2; exit 7`)
	if err == nil {
		t.Fatalf("a non-zero exit must be an error")
	}
	if output.ExitCode == nil || *output.ExitCode != 7 || output.Stderr != "the fast sweep produced no document" {
		t.Fatalf("output = %#v, want exit code 7 and the stderr text", output)
	}
}

func TestExecRunnerReportsACommandThatCannotStart(t *testing.T) {
	output, err := testRunner().Run(context.Background(), `/nonexistent/run-sweep.sh fast`)
	if err == nil || output.ExitCode == nil || *output.ExitCode != 127 {
		t.Fatalf("err = %v, output = %#v; want the shell's 127 for a missing command", err, output)
	}
}

func TestExecRunnerKeepsOnlyTheEndOfStderr(t *testing.T) {
	output, err := testRunner().Run(context.Background(), `head -c 100000 /dev/zero | tr '\0' x >&2; echo the-reason >&2; exit 1`)
	if err == nil {
		t.Fatalf("expected the exit status to surface")
	}
	if len(output.Stderr) > stderrTailBytes || !strings.HasSuffix(output.Stderr, "the-reason") {
		t.Fatalf("stderr has %d bytes ending %q, want at most %d ending with the reason", len(output.Stderr), output.Stderr[max(0, len(output.Stderr)-20):], stderrTailBytes)
	}
}

// TestExecRunnerStopsACommandThatPrintsTooMuch uses a command that would
// print forever: the run must end, and with nothing kept in memory.
func TestExecRunnerStopsACommandThatPrintsTooMuch(t *testing.T) {
	runner := ExecRunner{MaxOutputBytes: 4096, StopGrace: 300 * time.Millisecond}

	started := time.Now()
	output, err := runner.Run(context.Background(), `yes localirs`)

	if !errors.Is(err, ErrOutputTooLarge) {
		t.Fatalf("err = %v, want ErrOutputTooLarge", err)
	}
	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("the endless command ran for %s before it was stopped", took)
	}
	if output.Stdout != nil || output.StdoutBytes <= 4096 {
		t.Fatalf("stdout kept %d bytes of %d written, want none kept and more than the limit counted", len(output.Stdout), output.StdoutBytes)
	}
}

func TestExecRunnerAcceptsOutputAtTheLimit(t *testing.T) {
	runner := ExecRunner{MaxOutputBytes: 4096}
	output, err := runner.Run(context.Background(), `head -c 4096 /dev/zero`)
	if err != nil || len(output.Stdout) != 4096 {
		t.Fatalf("err = %v, %d bytes; want 4096 bytes accepted", err, len(output.Stdout))
	}
}

// TestExecRunnerStopsTheWholeProcessGroupOnTimeout checks that what the
// command started is stopped too. The real command starts ansible-playbook
// and ssh; one left running would hold the fleet's SSH connections.
func TestExecRunnerStopsTheWholeProcessGroupOnTimeout(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	started := time.Now()
	_, err := testRunner().Run(ctx, `sleep 60 & echo $! > `+pidFile+`; wait`)

	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("stopping took %s", took)
	}
	waitFor(t, 5*time.Second, "the command's child to exit", func() bool { return processGone(t, pidFile) })
}

// TestExecRunnerKillsACommandThatIgnoresSIGTERM covers the grace period: a
// command that will not stop when asked is killed, children included.
func TestExecRunnerKillsACommandThatIgnoresSIGTERM(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	started := time.Now()
	_, err := testRunner().Run(ctx, `trap '' TERM; sleep 60 & echo $! > `+pidFile+`; wait`)

	if err == nil {
		t.Fatalf("expected an error for a stopped command")
	}
	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("killing took %s, want about the 300ms grace", took)
	}
	waitFor(t, 5*time.Second, "the SIGTERM-ignoring child to be killed", func() bool { return processGone(t, pidFile) })
}

func TestExecRunnerWithholdsTheServiceCredentials(t *testing.T) {
	t.Setenv("LOCALIRS_AUTH_TOKEN", "operator-secret")
	t.Setenv("LOCALIRS_READ_TOKEN", "reader-secret")
	t.Setenv("LOCALIRS_DATABASE_URL", "postgres://user:db-secret@127.0.0.1/localirs")
	t.Setenv("LOCALIRS_SWEEP_TIMEOUT_SECONDS", "220")

	output, err := testRunner().Run(context.Background(), `env`)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	environment := string(output.Stdout)
	for _, secret := range []string{"operator-secret", "reader-secret", "db-secret"} {
		if strings.Contains(environment, secret) {
			t.Fatalf("the sweep command was given %q", secret)
		}
	}
	if !strings.Contains(environment, "LOCALIRS_SWEEP_TIMEOUT_SECONDS=220") || !strings.Contains(environment, "PATH=") {
		t.Fatalf("the sweep command lost the settings it needs:\n%s", environment)
	}
}

// TestSchedulerStopsARunningCommandOnShutdown is the SIGTERM path: main
// cancels the scheduler's context and waits for Run. The command must be
// stopped, Run must return, and the cut-short run must not be recorded.
func TestSchedulerStopsARunningCommandOnShutdown(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	store, ingestor := &fakeStore{}, &fakeIngestor{}
	spec := Spec{Sweep: "fast", Command: `sleep 60 & echo $! > ` + pidFile + `; wait`, Interval: time.Hour, Timeout: 30 * time.Minute}
	scheduler := newTestScheduler(t, []Spec{spec}, testRunner(), ingestor, store, Options{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); scheduler.Run(ctx) }()
	waitFor(t, 5*time.Second, "the command to start", func() bool {
		_, err := os.Stat(pidFile)
		return err == nil
	})
	time.Sleep(20 * time.Millisecond) // let the shell finish writing the pid

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("the scheduler did not stop within 10s of shutdown")
	}
	waitFor(t, 5*time.Second, "the command's child to exit", func() bool { return processGone(t, pidFile) })
	if len(store.recorded()) != 0 || len(ingestor.ingested()) != 0 {
		t.Fatalf("a run cut short by shutdown must leave nothing behind")
	}
}

func TestSchedulerRecordsARealCommandTimeout(t *testing.T) {
	store := &fakeStore{}
	spec := Spec{Sweep: "fast", Command: `echo "TASK [slow host]" >&2; sleep 60`, Interval: time.Hour, Timeout: 200 * time.Millisecond}
	scheduler := newTestScheduler(t, []Spec{spec}, testRunner(), &fakeIngestor{}, store, Options{})

	run := scheduler.RunOnce(context.Background(), spec)

	if run.Status != sweep.RunTimeout || !strings.Contains(run.Error, "TASK [slow host]") {
		t.Fatalf("run = %#v, want a timeout carrying the end of stderr", run)
	}
}
