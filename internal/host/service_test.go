package host

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/inventory"
)

type fakeRepository struct {
	reconciled []Host
	result     ReconcileResult
	err        error
}

func (f *fakeRepository) Reconcile(_ context.Context, hosts []Host, _ time.Time) (ReconcileResult, error) {
	f.reconciled = hosts
	return f.result, f.err
}

func (f *fakeRepository) List(context.Context) ([]Host, error) { return f.reconciled, nil }

func (f *fakeRepository) ByName(_ context.Context, name string) (Host, error) {
	for _, item := range f.reconciled {
		if item.Name == name {
			return item, nil
		}
	}
	return Host{}, ErrNotFound
}

func TestReconcileTranslatesInventoryEntries(t *testing.T) {
	repo := &fakeRepository{}
	fixed := time.Date(2026, 8, 30, 9, 0, 0, 0, time.UTC)
	service := NewService(repo, func() time.Time { return fixed }, uuid.New)

	if _, err := service.Reconcile(context.Background(), []inventory.Entry{
		{Name: "botbox", Kind: "guest"},
		{Name: "nexus", Kind: "node"},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if len(repo.reconciled) != 2 {
		t.Fatalf("expected 2 hosts handed to the repository, got %d", len(repo.reconciled))
	}
	for _, item := range repo.reconciled {
		if item.ID == uuid.Nil {
			t.Fatalf("every host needs an id assigned: %#v", item)
		}
		if !item.Enabled {
			t.Fatalf("an inventory host arrives enabled: %#v", item)
		}
		if !item.FirstSeenAt.Equal(fixed) || !item.LastSeenAt.Equal(fixed) {
			t.Fatalf("timestamps come from the injected clock: %#v", item)
		}
	}
}

func TestReconcileRejectsAnEmptyInventory(t *testing.T) {
	repo := &fakeRepository{}
	service := NewService(repo, time.Now, uuid.New)

	// Reconciling to nothing would disable every host in one step, which is
	// indistinguishable from "the whole fleet vanished" and would silence the
	// entire audit. A caller that means it must disable hosts explicitly.
	if _, err := service.Reconcile(context.Background(), nil); err == nil {
		t.Fatalf("expected an empty reconcile to be refused")
	}
	if repo.reconciled != nil {
		t.Fatalf("nothing may reach the repository when the input is refused")
	}
}
