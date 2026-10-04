//go:build integration

package storage_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
	"localirs/internal/storage"
)

func TestContainerInventoryIsReplacedPerHostAndKeptWhenBlind(t *testing.T) {
	ctx, pool := newTestPool(t)
	store := storage.NewPostgres(pool)
	databox := seedHost(t, ctx, store, "databox")
	sourceID := uuid.New()
	at := time.Date(2026, 10, 4, 6, 0, 0, 0, time.UTC)

	postgres := finding.Container{HostID: databox.ID, Name: "apps-postgres-1", State: "running", Image: "postgres:17-alpine",
		ImageID: "sha256:9d1e", ComposeProject: "apps", ComposeWorkingDir: "/opt/stacks/apps", ComposeService: "postgres"}
	loner := finding.Container{HostID: databox.ID, Name: "loner", State: "exited", Image: "busybox:1.36", ImageID: "sha256:77aa"}
	first := finding.Batch{Coverage: fullCoverage(databox.ID), Inventories: []finding.ContainerInventory{{HostID: databox.ID, Containers: []finding.Container{postgres, loner}}}}
	firstDataset := uuid.New()
	if err := store.Record(ctx, findingRecord(databox, sourceID, firstDataset, at, first)); err != nil {
		t.Fatalf("record first sweep: %v", err)
	}
	items, err := store.ListContainers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Name != "apps-postgres-1" || items[0].HostName != "databox" ||
		items[0].ComposeWorkingDir != "/opt/stacks/apps" || items[0].ComposeService != "postgres" ||
		items[0].DatasetID != firstDataset || !items[0].UpdatedAt.Equal(at) || items[1].Name != "loner" {
		t.Fatalf("inventory after first sweep = %#v", items)
	}

	second := finding.Batch{Coverage: fullCoverage(databox.ID), Inventories: []finding.ContainerInventory{{HostID: databox.ID, Containers: []finding.Container{postgres}}}}
	if err := store.Record(ctx, findingRecord(databox, sourceID, uuid.New(), at.Add(time.Minute), second)); err != nil {
		t.Fatalf("record second sweep: %v", err)
	}
	if items, err = store.ListContainers(ctx); err != nil || len(items) != 1 || items[0].Name != "apps-postgres-1" {
		t.Fatalf("a removed container must leave the inventory: %#v %v", items, err)
	}

	blind := finding.Batch{Coverage: fullCoverage(databox.ID)}
	if err := store.Record(ctx, findingRecord(databox, sourceID, uuid.New(), at.Add(2*time.Minute), blind)); err != nil {
		t.Fatalf("record blind sweep: %v", err)
	}
	if items, err = store.ListContainers(ctx); err != nil || len(items) != 1 || !items[0].UpdatedAt.Equal(at.Add(time.Minute)) {
		t.Fatalf("a sweep without container_state must keep the last list and its age: %#v %v", items, err)
	}
}
