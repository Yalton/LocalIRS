package host

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

var ErrNotFound = errors.New("host not found")

type Host struct {
	ID          uuid.UUID
	Name        string
	Kind        string
	Enabled     bool
	FirstSeenAt time.Time
	LastSeenAt  time.Time
}

// ReconcileResult reports what one reconcile changed. It exists so a caller
// can log or assert on drift instead of discovering it by diffing the table:
// a host disappearing from the inventory is a real event an operator should
// see, not a silent row update.
type ReconcileResult struct {
	Added   []string
	Seen    []string
	Removed []string
}

type Repository interface {
	// Reconcile makes the stored set match the given hosts: inserting the new,
	// touching last_seen_at on the existing, and DISABLING -- never deleting --
	// any stored host absent from the input.
	Reconcile(ctx context.Context, hosts []Host, at time.Time) (ReconcileResult, error)
	List(ctx context.Context) ([]Host, error)
	ByName(ctx context.Context, name string) (Host, error)
}
