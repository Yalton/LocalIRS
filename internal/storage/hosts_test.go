//go:build integration

package storage_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/host"
	"localirs/internal/storage"
)

func TestReconcileAddsSeesAndDisables(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	at := time.Now().UTC().Truncate(time.Second)

	first, err := store.Reconcile(ctx, []host.Host{
		{ID: uuid.New(), Name: "botbox", Kind: "guest"},
		{ID: uuid.New(), Name: "nexus", Kind: "node"},
	}, at)
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if len(first.Added) != 2 || len(first.Seen) != 0 || len(first.Removed) != 0 {
		t.Fatalf("first reconcile should add both: %#v", first)
	}

	botbox, err := store.ByName(ctx, "botbox")
	if err != nil {
		t.Fatalf("by name: %v", err)
	}

	// A second reconcile that drops nexus must disable it, not delete it, and
	// must leave botbox's identity untouched.
	second, err := store.Reconcile(ctx, []host.Host{
		{ID: uuid.New(), Name: "botbox", Kind: "guest"},
	}, at.Add(time.Minute))
	if err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	if len(second.Seen) != 1 || second.Seen[0] != "botbox" {
		t.Fatalf("botbox should be seen, not re-added: %#v", second)
	}
	if len(second.Removed) != 1 || second.Removed[0] != "nexus" {
		t.Fatalf("nexus should be reported removed: %#v", second)
	}

	again, err := store.ByName(ctx, "botbox")
	if err != nil {
		t.Fatalf("by name after reconcile: %v", err)
	}
	if again.ID != botbox.ID {
		t.Fatalf("an existing host must keep its id, was %v now %v", botbox.ID, again.ID)
	}
	if !again.LastSeenAt.After(botbox.LastSeenAt) {
		t.Fatalf("last_seen_at must advance for a host still in the inventory")
	}

	nexus, err := store.ByName(ctx, "nexus")
	if err != nil {
		t.Fatalf("a removed host must still exist: %v", err)
	}
	if nexus.Enabled {
		t.Fatalf("a host absent from the inventory must be disabled")
	}
}

func TestByNameReportsAnUnknownHost(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)

	if _, err := store.ByName(ctx, "nowhere"); !errors.Is(err, host.ErrNotFound) {
		t.Fatalf("expected host.ErrNotFound, got %v", err)
	}
}
