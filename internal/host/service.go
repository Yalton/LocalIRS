package host

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"localirs/internal/inventory"
)

type Service struct {
	repo  Repository
	now   func() time.Time
	newID func() uuid.UUID
}

func NewService(repo Repository, now func() time.Time, newID func() uuid.UUID) *Service {
	if now == nil {
		now = time.Now
	}
	if newID == nil {
		newID = uuid.New
	}
	return &Service{repo: repo, now: now, newID: newID}
}

// Reconcile makes the registry match the inventory.
//
// An empty input is refused rather than applied. Reconciling to nothing would
// disable every host at once, which reads identically to "the entire fleet
// vanished" and would silence the whole audit -- from an unreadable file, a
// bad deploy, or a typo. Removing a host is a deliberate edit to the
// inventory, one host at a time; it is never the result of reading nothing.
func (s *Service) Reconcile(ctx context.Context, entries []inventory.Entry) (ReconcileResult, error) {
	if len(entries) == 0 {
		return ReconcileResult{}, errors.New("refusing to reconcile an empty inventory: that would disable every host at once")
	}

	at := s.now().UTC()
	hosts := make([]Host, 0, len(entries))
	for _, entry := range entries {
		hosts = append(hosts, Host{
			ID:          s.newID(),
			Name:        entry.Name,
			Kind:        entry.Kind,
			Enabled:     true,
			FirstSeenAt: at,
			LastSeenAt:  at,
		})
	}
	return s.repo.Reconcile(ctx, hosts, at)
}

func (s *Service) List(ctx context.Context) ([]Host, error) { return s.repo.List(ctx) }

func (s *Service) ByName(ctx context.Context, name string) (Host, error) {
	return s.repo.ByName(ctx, name)
}
