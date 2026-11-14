package collect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// DefaultStopGrace is how long a command gets between SIGTERM and SIGKILL.
// run-sweep.sh passes the SIGTERM on to timeout(1), which gives
// ansible-playbook 10 seconds before it kills it, so the grace has to be
// longer than that.
const DefaultStopGrace = 15 * time.Second

// stderrTailBytes is how much of the end of a command's stderr is kept for
// the failure record. Ansible's progress output is long; the reason a run
// failed is at the end.
const stderrTailBytes = 2048

// ExecRunner runs sweep commands as `sh -c <command>`, with the service's
// own environment and working directory.
type ExecRunner struct {
	// MaxOutputBytes is the largest stdout a command may produce. A command
	// that writes more is stopped and its run fails.
	MaxOutputBytes int64
	// StopGrace is the time between SIGTERM and SIGKILL when a command is
	// stopped. Zero means DefaultStopGrace.
	StopGrace time.Duration
}

func (r ExecRunner) Run(ctx context.Context, command string) (Output, error) {
	if r.MaxOutputBytes <= 0 {
		return Output{}, errors.New("sweep command output limit must be positive")
	}
	grace := r.StopGrace
	if grace <= 0 {
		grace = DefaultStopGrace
	}

	ctx, stop := context.WithCancel(ctx)
	defer stop()

	stdout := &cappedBuffer{limit: r.MaxOutputBytes, onOverflow: stop}
	stderr := &tailBuffer{limit: stderrTailBytes}

	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// The command gets its own process group so that stopping it reaches
	// everything it started (run-sweep.sh, ansible-playbook, ssh), not only
	// the shell.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	cmd.Env = commandEnviron(os.Environ())
	cmd.WaitDelay = grace

	if err := cmd.Start(); err != nil {
		return Output{}, fmt.Errorf("start sweep command: %w", err)
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		// The command was stopped. Whatever in its process group ignored
		// SIGTERM for the whole grace period is killed, so nothing is left
		// holding the fleet's SSH connections.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}

	output := Output{Stdout: stdout.Bytes(), StdoutBytes: stdout.Written(), Stderr: stderr.String()}
	if cmd.ProcessState != nil && cmd.ProcessState.Exited() {
		code := cmd.ProcessState.ExitCode()
		output.ExitCode = &code
	}
	if stdout.Overflowed() {
		output.Stdout = nil
		return output, fmt.Errorf("%w of %d bytes", ErrOutputTooLarge, r.MaxOutputBytes)
	}
	if ctx.Err() != nil {
		return output, fmt.Errorf("sweep command stopped: %w", context.Cause(ctx))
	}
	if waitErr != nil {
		return output, fmt.Errorf("sweep command failed: %w", waitErr)
	}
	return output, nil
}

// cappedBuffer keeps stdout up to limit bytes. The first write past the
// limit calls onOverflow, which stops the command; later writes are counted
// and dropped, so memory use stays at the limit however much is written.
type cappedBuffer struct {
	limit      int64
	onOverflow func()

	mu         sync.Mutex
	buf        bytes.Buffer
	written    int64
	overflowed bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.written += int64(len(p))
	if b.overflowed {
		return len(p), nil
	}
	if int64(b.buf.Len())+int64(len(p)) > b.limit {
		b.overflowed = true
		b.buf.Reset()
		if b.onOverflow != nil {
			b.onOverflow()
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *cappedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func (b *cappedBuffer) Written() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.written
}

func (b *cappedBuffer) Overflowed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.overflowed
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	limit int

	mu  sync.Mutex
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.limit {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.limit:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(strings.ToValidUTF8(string(b.buf), "?"))
}

// withheldEnv are the service's own credentials. A sweep command has no use
// for them, and it starts ansible-playbook and ssh, so they are not passed
// on. Everything else is: the command needs HOME, PATH, the SSH agent and
// the LOCALIRS_SLOW_* and LOCALIRS_SWEEP_TIMEOUT_SECONDS settings.
var withheldEnv = []string{"LOCALIRS_DATABASE_URL", "LOCALIRS_AUTH_TOKEN", "LOCALIRS_READ_TOKEN"}

func commandEnviron(environ []string) []string {
	kept := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		withheld := false
		for _, secret := range withheldEnv {
			if name == secret {
				withheld = true
				break
			}
		}
		if !withheld {
			kept = append(kept, entry)
		}
	}
	return kept
}
