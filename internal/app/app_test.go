package app

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/collect"
	"localirs/internal/finding"
	"localirs/internal/host"
	"localirs/internal/rules"
	"localirs/internal/sweep"
)

func TestNewHandlerAndServicesIncludesTheScheduler(t *testing.T) {
	cfg, err := LoadConfigFrom(env(minimalEnv()))
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	handler, services, err := NewHandlerAndServices(cfg, nil, nil)
	if err != nil {
		t.Fatalf("assemble services: %v", err)
	}
	if handler == nil || services.Scheduler == nil || services.Sweeps == nil || services.Hosts == nil {
		t.Fatalf("production dependency graph is incomplete: %#v", services)
	}
}

// memoryStore is the storage a sweep touches, held in memory: the host
// registry, the sweeps with their finding batches, and the run records.
type memoryStore struct {
	mu     sync.Mutex
	hosts  map[string]host.Host
	sweeps []sweep.Record
	runs   []sweep.RunRecord
}

func (m *memoryStore) Reconcile(context.Context, []host.Host, time.Time) (host.ReconcileResult, error) {
	return host.ReconcileResult{}, nil
}

func (m *memoryStore) List(context.Context) ([]host.Host, error) {
	items := make([]host.Host, 0, len(m.hosts))
	for _, item := range m.hosts {
		items = append(items, item)
	}
	return items, nil
}

func (m *memoryStore) ByName(_ context.Context, name string) (host.Host, error) {
	item, ok := m.hosts[name]
	if !ok {
		return host.Host{}, host.ErrNotFound
	}
	return item, nil
}

func (m *memoryStore) ContainerRestartCounts(context.Context, []uuid.UUID) (map[uuid.UUID]map[string]int, error) {
	return nil, nil
}

func (m *memoryStore) Record(_ context.Context, record sweep.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweeps = append(m.sweeps, record)
	return nil
}

func (m *memoryStore) LastReceivedAt(_ context.Context, name string) (time.Time, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.sweeps) - 1; i >= 0; i-- {
		if m.sweeps[i].Sweep == name {
			return m.sweeps[i].ReceivedAt, true, nil
		}
	}
	return time.Time{}, false, nil
}

func (m *memoryStore) RecordRun(_ context.Context, run sweep.RunRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs = append(m.runs, run)
	return nil
}

func (m *memoryStore) PruneSweepHistory(context.Context, time.Time) (sweep.PruneResult, error) {
	return sweep.PruneResult{}, nil
}

func (m *memoryStore) LastRun(_ context.Context, name string) (sweep.RunRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.runs) - 1; i >= 0; i-- {
		if m.runs[i].Sweep == name {
			return m.runs[i], true, nil
		}
	}
	return sweep.RunRecord{}, false, nil
}

func (m *memoryStore) snapshot() ([]sweep.Record, []sweep.RunRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]sweep.Record(nil), m.sweeps...), append([]sweep.RunRecord(nil), m.runs...)
}

// TestAScheduledSweepStoresFindingsWithNoPaimonConfigured is the whole
// collection path with nothing but LocalIRS in it. The configuration names
// no Paimon URL, token or webhook. The scheduler runs a fake fast-sweep
// command (it prints the committed fixture) as a real child process, the
// sweep service parses the output, the rule pack evaluates it, and the
// findings reach storage under the local run's ID.
func TestAScheduledSweepStoresFindingsWithNoPaimonConfigured(t *testing.T) {
	fixture, err := filepath.Abs("../../testdata/sweep-fast-fixture.json")
	if err != nil {
		t.Fatalf("resolve fixture: %v", err)
	}
	cfg, err := LoadConfigFrom(env(map[string]string{
		"LOCALIRS_DATABASE_URL":       "postgres://unused.invalid/localirs",
		"LOCALIRS_AUTH_TOKEN":         "operator-token",
		"LOCALIRS_SWEEP_FAST_COMMAND": "cat '" + fixture + "'",
		// The slow sweep's fake fails, which must not disturb the fast one.
		"LOCALIRS_SWEEP_SLOW_COMMAND": "echo 'slow.env is missing' >&2; exit 1",
	}))
	if err != nil {
		t.Fatalf("load config with no Paimon settings: %v", err)
	}

	store := &memoryStore{hosts: map[string]host.Host{}}
	for _, name := range []string{"serviceStore", "mediabox", "botbox"} {
		store.hosts[name] = host.Host{ID: uuid.New(), Name: name, Kind: "guest", Enabled: true}
	}
	sweeps := sweep.NewService(store, store, nil, nil, nil).WithEvaluator(rules.NewService(store))
	scheduler, err := collect.NewScheduler(SweepSpecs(cfg), collect.ExecRunner{MaxOutputBytes: cfg.SweepMaxOutputBytes}, sweeps, store, collect.Options{})
	if err != nil {
		t.Fatalf("new scheduler: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); scheduler.Run(ctx) }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, runs := store.snapshot(); len(runs) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the scheduler did not finish both first runs in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	stored, runs := store.snapshot()
	byName := map[string]sweep.RunRecord{}
	for _, run := range runs {
		byName[run.Sweep] = run
	}
	if byName["fast"].Status != sweep.RunOK {
		t.Fatalf("fast run = %#v, want ok", byName["fast"])
	}
	if slow := byName["slow"]; slow.Status != sweep.RunFailed || slow.ExitCode == nil || *slow.ExitCode != 1 || slow.Error == "" {
		t.Fatalf("slow run = %#v, want a recorded failure with exit code 1", slow)
	}

	if len(stored) != 1 {
		t.Fatalf("stored %d sweeps, want the one fast sweep", len(stored))
	}
	record := stored[0]
	if record.Sweep != "fast" || record.RunID != byName["fast"].ID || record.RunID == uuid.Nil {
		t.Fatalf("sweep = %q run %v, want the fast sweep under run %v", record.Sweep, record.RunID, byName["fast"].ID)
	}
	if record.Outcome != sweep.OutcomeOK || len(record.Hosts) != 3 {
		t.Fatalf("outcome = %q (%s) with %d hosts, want ok with 3", record.Outcome, record.Error, len(record.Hosts))
	}
	// The fixture has mediabox's /mnt/media at 91% (a disk_pressure warning)
	// and botbox unreachable (a critical host_unreachable).
	var diskWarning, unreachable bool
	for _, observation := range record.Evaluation.Observations {
		switch {
		case observation.HostID == store.hosts["mediabox"].ID && observation.Check == finding.CheckDiskPressure && observation.Severity == "warning":
			diskWarning = true
		case observation.HostID == store.hosts["botbox"].ID && observation.Severity == "critical":
			unreachable = true
		}
	}
	if !diskWarning || !unreachable {
		t.Fatalf("findings = %#v, want mediabox's disk warning and botbox unreachable", record.Evaluation.Observations)
	}
}
