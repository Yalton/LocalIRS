package sweep

import (
	"time"

	"github.com/google/uuid"
)

// How one run of a sweep command ended. Unlike a sweep's Outcome, which
// describes a document, these describe the command: a failed or timed-out
// run produced no document at all.
const (
	RunOK      = "ok"
	RunInvalid = "invalid"
	RunFailed  = "failed"
	RunTimeout = "timeout"
)

// RunRecord is one finished run of a sweep command, kept whatever its
// result so a collection that failed is on record instead of only missing.
type RunRecord struct {
	// ID is the run id. A run whose document was ingested has a sweeps row
	// with the same run id.
	ID         uuid.UUID
	Sweep      string
	StartedAt  time.Time
	FinishedAt time.Time
	Status     string
	// ExitCode is nil when the command did not exit on its own (it could not
	// start, or it was stopped).
	ExitCode    *int
	OutputBytes int64
	Error       string
}

// PruneResult counts the rows one prune of the sweep history deleted.
type PruneResult struct {
	Sweeps     int64
	SweepHosts int64
	SweepRuns  int64
}
