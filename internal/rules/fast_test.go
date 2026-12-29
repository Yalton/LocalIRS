package rules

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"testing"

	"github.com/google/uuid"

	"localirs/internal/finding"
	"localirs/internal/host"
)

func check(status, data, reason string) finding.CheckInput {
	return finding.CheckInput{Status: status, Data: json.RawMessage(data), Reason: reason}
}

func reachableHost(id uuid.UUID, name string, checks map[string]finding.CheckInput) finding.HostInput {
	return finding.HostInput{
		Host:      host.Host{ID: id, Name: name, Enabled: true},
		Present:   true,
		Reachable: true,
		Checks:    checks,
	}
}

func observationKeys(batch finding.Batch) []string {
	keys := make([]string, 0, len(batch.Observations))
	for _, item := range batch.Observations {
		keys = append(keys, item.Check+"|"+item.Subject+"|"+item.Severity)
	}
	sort.Strings(keys)
	return keys
}

func coverageKeys(batch finding.Batch) []string {
	keys := make([]string, 0, len(batch.Coverage))
	for _, item := range batch.Coverage {
		keys = append(keys, item.HostID.String()+"|"+item.Check)
	}
	sort.Strings(keys)
	return keys
}

func TestEvaluateFastChecksUsesTheDocumentedThresholdsAndSubjects(t *testing.T) {
	hostID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	input := finding.Input{Hosts: []finding.HostInput{reachableHost(hostID, "serviceStore", map[string]finding.CheckInput{
		finding.CheckDiskPressure: check(finding.StatusOK, `[
			{"mount":"/","pct":85,"inode_pct":92},
			{"mount":"/var","pct":92,"inode_pct":84}
		]`, ""),
		finding.CheckContainerState: check(finding.StatusOK, `[
			{"name":"web","state":"exited","exit_code":1,"health":"unhealthy","restart_count":4},
			{"name":"db","state":"running","exit_code":0,"health":"healthy","restart_count":4}
		]`, ""),
		finding.CheckSystemdFailed: check(finding.StatusOK, `[{"unit":"foo.service"}]`, ""),
		finding.CheckOOMKill:       check(finding.StatusOK, `[{"process":"java","at":"123"},{"process":"tail","at":"124","scope":"cgroup"},{"process":"opencode","at":"125","scope":"system"}]`, ""),
	})}}

	batch := EvaluateWithPrevious(input, RestartCounts{hostID: {"web": 3, "db": 4}})
	wantObservations := []string{
		finding.CheckContainerState + "|web:exit|" + finding.SeverityWarning,
		finding.CheckContainerState + "|web:restarts|" + finding.SeverityWarning,
		finding.CheckDiskPressure + "|/|" + finding.SeverityWarning,
		finding.CheckDiskPressure + "|/:inode|" + finding.SeverityCritical,
		finding.CheckDiskPressure + "|/var|" + finding.SeverityCritical,
		finding.CheckOOMKill + "|java|" + finding.SeverityCritical,
		finding.CheckOOMKill + "|opencode|" + finding.SeverityCritical,
		finding.CheckOOMKill + "|tail:cgroup|" + finding.SeverityWarning,
		finding.CheckSystemdFailed + "|foo.service|" + finding.SeverityWarning,
	}
	sort.Strings(wantObservations)
	if got := observationKeys(batch); !reflect.DeepEqual(got, wantObservations) {
		t.Fatalf("observations = %v, want %v", got, wantObservations)
	}
	wantCoverage := []string{
		hostID.String() + "|" + finding.CheckHostUnreachable,
		hostID.String() + "|" + finding.CheckDiskPressure,
		hostID.String() + "|" + finding.CheckContainerState,
		hostID.String() + "|" + finding.CheckSystemdFailed,
		hostID.String() + "|" + finding.CheckOOMKill,
	}
	sort.Strings(wantCoverage)
	if got := coverageKeys(batch); !reflect.DeepEqual(got, wantCoverage) {
		t.Fatalf("coverage = %v, want %v", got, wantCoverage)
	}
}

func TestEvaluateDiskIgnoresContainerOverlayMounts(t *testing.T) {
	hostID := uuid.New()
	observations, err := evaluateDisk(hostID, json.RawMessage(`[
		{"mount":"/","pct":86,"inode_pct":10},
		{"mount":"/var/lib/docker/overlay2/abc/merged","pct":86,"inode_pct":95},
		{"mount":"/var/lib/containers/storage/overlay/def/merged","pct":86,"inode_pct":95},
		{"mount":"/mnt/data","pct":93,"inode_pct":10}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		finding.CheckDiskPressure + "|/|" + finding.SeverityWarning,
		finding.CheckDiskPressure + "|/mnt/data|" + finding.SeverityCritical,
	}
	sort.Strings(want)
	if got := observationKeys(finding.Batch{Observations: observations}); !reflect.DeepEqual(got, want) {
		t.Fatalf("observations = %v, want %v", got, want)
	}
}

func TestEvaluateHealthyEmptyChecksProvideCoverageWithoutFindings(t *testing.T) {
	hostID := uuid.New()
	batch := Evaluate(finding.Input{Hosts: []finding.HostInput{reachableHost(hostID, "botbox", map[string]finding.CheckInput{
		finding.CheckDiskPressure:   check(finding.StatusOK, `[]`, ""),
		finding.CheckContainerState: check(finding.StatusOK, `[]`, ""),
		finding.CheckSystemdFailed:  check(finding.StatusOK, `[]`, ""),
		finding.CheckOOMKill:        check(finding.StatusOK, `[]`, ""),
	})}})
	if len(batch.Observations) != 0 {
		t.Fatalf("healthy checks produced observations: %#v", batch.Observations)
	}
	if len(batch.Coverage) != 5 {
		t.Fatalf("coverage count = %d, want 5", len(batch.Coverage))
	}
}

func TestEvaluateUnavailableAndUnreachableDataDoesNotClaimCoverage(t *testing.T) {
	availableID := uuid.New()
	unreachableID := uuid.New()
	batch := Evaluate(finding.Input{Hosts: []finding.HostInput{
		reachableHost(availableID, "mediabox", map[string]finding.CheckInput{
			finding.CheckDiskPressure:   check(finding.StatusOK, `[]`, ""),
			finding.CheckContainerState: check("unavailable", ``, "docker unavailable"),
			// systemd_failed is deliberately absent and must be visible as a blind spot.
			finding.CheckOOMKill: check(finding.StatusOK, `[]`, ""),
		}),
		{Host: host.Host{ID: unreachableID, Name: "botbox", Enabled: true}, Present: false},
	}})
	wantObservations := []string{
		finding.CheckContainerState + "|" + finding.UnavailableSubject + "|" + finding.SeverityWarning,
		finding.CheckSystemdFailed + "|" + finding.UnavailableSubject + "|" + finding.SeverityWarning,
		finding.CheckHostUnreachable + "|botbox|" + finding.SeverityCritical,
	}
	sort.Strings(wantObservations)
	if got := observationKeys(batch); !reflect.DeepEqual(got, wantObservations) {
		t.Fatalf("observations = %v, want %v", got, wantObservations)
	}
	wantCoverage := []string{
		availableID.String() + "|" + finding.CheckDiskPressure,
		availableID.String() + "|" + finding.CheckHostUnreachable,
		availableID.String() + "|" + finding.CheckOOMKill,
	}
	sort.Strings(wantCoverage)
	if got := coverageKeys(batch); !reflect.DeepEqual(got, wantCoverage) {
		t.Fatalf("coverage = %v", got)
	}
	for _, item := range batch.Coverage {
		if item.HostID == unreachableID {
			t.Fatalf("unreachable host must not provide coverage: %#v", item)
		}
	}
}

func TestEvaluateMalformedCheckKeepsOtherChecksRunning(t *testing.T) {
	hostID := uuid.New()
	batch := Evaluate(finding.Input{Hosts: []finding.HostInput{reachableHost(hostID, "mediabox", map[string]finding.CheckInput{
		finding.CheckDiskPressure:   check(finding.StatusOK, `{`, ""),
		finding.CheckSystemdFailed:  check(finding.StatusOK, `[{"unit":"failed.service"}]`, ""),
		finding.CheckContainerState: check(finding.StatusOK, `[]`, ""),
		finding.CheckOOMKill:        check(finding.StatusOK, `[]`, ""),
	})}})
	keys := observationKeys(batch)
	if !reflect.DeepEqual(keys, []string{finding.CheckDiskPressure + "|" + finding.UnavailableSubject + "|" + finding.SeverityWarning, finding.CheckSystemdFailed + "|failed.service|" + finding.SeverityWarning}) {
		t.Fatalf("observations = %v", keys)
	}
}

func TestEvaluateDispatchesBySweepWithoutCrossPackBlindSpots(t *testing.T) {
	slowHostID := uuid.MustParse("30000000-0000-0000-0000-000000000001")
	fastHostID := uuid.MustParse("30000000-0000-0000-0000-000000000002")
	legacyHostID := uuid.MustParse("30000000-0000-0000-0000-000000000003")

	t.Run("slow input does not receive fast missing check observations", func(t *testing.T) {
		batch := Evaluate(finding.Input{
			Sweep:       "slow",
			CollectedAt: slowCollectedAt,
			Hosts:       []finding.HostInput{reachableHost(slowHostID, "slowbox", healthySlowChecks("debian", "12", "2028-06-10"))},
		})
		if len(batch.Observations) != 0 {
			t.Fatalf("slow sweep must not inherit fast blind spots: %#v", batch.Observations)
		}
		wantCoverage := slowCoveragePairs(slowHostID)
		sort.Strings(wantCoverage)
		if got := coverageKeys(batch); !reflect.DeepEqual(got, wantCoverage) {
			t.Fatalf("coverage = %v, want %v", got, wantCoverage)
		}
	})

	t.Run("fast input does not receive slow missing check observations", func(t *testing.T) {
		batch := Evaluate(finding.Input{Sweep: "fast", Hosts: []finding.HostInput{reachableHost(fastHostID, "fastbox", map[string]finding.CheckInput{
			finding.CheckDiskPressure:   check(finding.StatusOK, `[]`, ""),
			finding.CheckContainerState: check(finding.StatusOK, `[]`, ""),
			finding.CheckSystemdFailed:  check(finding.StatusOK, `[]`, ""),
			finding.CheckOOMKill:        check(finding.StatusOK, `[]`, ""),
		})}})
		if len(batch.Observations) != 0 {
			t.Fatalf("fast sweep must stay isolated from slow blind spots: %#v", batch.Observations)
		}
		wantCoverage := []string{
			fastHostID.String() + "|" + finding.CheckHostUnreachable,
			fastHostID.String() + "|" + finding.CheckDiskPressure,
			fastHostID.String() + "|" + finding.CheckContainerState,
			fastHostID.String() + "|" + finding.CheckSystemdFailed,
			fastHostID.String() + "|" + finding.CheckOOMKill,
		}
		sort.Strings(wantCoverage)
		if got := coverageKeys(batch); !reflect.DeepEqual(got, wantCoverage) {
			t.Fatalf("coverage = %v, want %v", got, wantCoverage)
		}
	})

	t.Run("empty sweep retains the existing fast behavior", func(t *testing.T) {
		batch := Evaluate(finding.Input{Sweep: "", Hosts: []finding.HostInput{reachableHost(legacyHostID, "legacybox", map[string]finding.CheckInput{
			finding.CheckDiskPressure:   check(finding.StatusOK, `[{"mount":"/","pct":85,"inode_pct":84}]`, ""),
			finding.CheckContainerState: check(finding.StatusOK, `[]`, ""),
			finding.CheckSystemdFailed:  check(finding.StatusOK, `[]`, ""),
			finding.CheckOOMKill:        check(finding.StatusOK, `[]`, ""),
		})}})
		wantObservations := []string{
			finding.CheckDiskPressure + "|/|" + finding.SeverityWarning,
		}
		if got := observationKeys(batch); !reflect.DeepEqual(got, wantObservations) {
			t.Fatalf("observations = %v, want %v", got, wantObservations)
		}
		wantCoverage := []string{
			legacyHostID.String() + "|" + finding.CheckHostUnreachable,
			legacyHostID.String() + "|" + finding.CheckDiskPressure,
			legacyHostID.String() + "|" + finding.CheckContainerState,
			legacyHostID.String() + "|" + finding.CheckSystemdFailed,
			legacyHostID.String() + "|" + finding.CheckOOMKill,
		}
		sort.Strings(wantCoverage)
		if got := coverageKeys(batch); !reflect.DeepEqual(got, wantCoverage) {
			t.Fatalf("coverage = %v, want %v", got, wantCoverage)
		}
	})
}

type fakeStateRepository struct {
	counts map[uuid.UUID]map[string]int
	err    error
	calls  int
}

func (f *fakeStateRepository) ContainerRestartCounts(context.Context, []uuid.UUID) (map[uuid.UUID]map[string]int, error) {
	f.calls++
	return f.counts, f.err
}

func TestServiceLoadsPreviousRestartCounts(t *testing.T) {
	hostID := uuid.New()
	input := finding.Input{Hosts: []finding.HostInput{reachableHost(hostID, "serviceStore", map[string]finding.CheckInput{
		finding.CheckDiskPressure:   check(finding.StatusOK, `[]`, ""),
		finding.CheckContainerState: check(finding.StatusOK, `[{"name":"web","state":"running","exit_code":0,"health":"none","restart_count":2}]`, ""),
		finding.CheckSystemdFailed:  check(finding.StatusOK, `[]`, ""),
		finding.CheckOOMKill:        check(finding.StatusOK, `[]`, ""),
	})}}
	service := NewService(&fakeStateRepository{counts: map[uuid.UUID]map[string]int{hostID: {"web": 1}}})
	batch, err := service.Evaluate(context.Background(), input)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if got := observationKeys(batch); !reflect.DeepEqual(got, []string{finding.CheckContainerState + "|web:restarts|" + finding.SeverityWarning}) {
		t.Fatalf("observations = %v", got)
	}
}

func TestServiceSkipsRestartStateForSlowSweep(t *testing.T) {
	hostID := uuid.New()
	state := &fakeStateRepository{err: errors.New("restart state must not load for slow sweep")}
	service := NewService(state)

	batch, err := service.Evaluate(context.Background(), finding.Input{
		Sweep:       "slow",
		CollectedAt: slowCollectedAt,
		Hosts:       []finding.HostInput{reachableHost(hostID, "slowbox", healthySlowChecks("debian", "12", "2028-06-10"))},
	})
	if err != nil {
		t.Fatalf("evaluate slow: %v", err)
	}
	if state.calls != 0 {
		t.Fatalf("slow sweep called restart state repository %d times", state.calls)
	}
	if len(batch.Observations) != 0 {
		t.Fatalf("slow sweep observations = %#v, want none", batch.Observations)
	}
	wantCoverage := slowCoveragePairs(hostID)
	sort.Strings(wantCoverage)
	if got := coverageKeys(batch); !reflect.DeepEqual(got, wantCoverage) {
		t.Fatalf("coverage = %v, want %v", got, wantCoverage)
	}
}

func TestServiceRejectsUnknownSweep(t *testing.T) {
	service := NewService(&fakeStateRepository{})

	_, err := service.Evaluate(context.Background(), finding.Input{Sweep: "mystery"})
	if !errors.Is(err, ErrUnknownSweep) {
		t.Fatalf("evaluate unknown sweep error = %v, want ErrUnknownSweep", err)
	}
}

func TestContainerStateCarriesImageAndComposeDetails(t *testing.T) {
	hostID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	input := finding.Input{Hosts: []finding.HostInput{reachableHost(hostID, "botbox", map[string]finding.CheckInput{
		finding.CheckDiskPressure: check(finding.StatusOK, `[]`, ""),
		finding.CheckContainerState: check(finding.StatusOK, `[
			{"name":"billbot","state":"exited","exit_code":1,"health":"none","restart_count":0,
			 "image":"ghcr.io/yalt/billbot:latest","image_id":"sha256:5b7c","compose_project":"billbot",
			 "compose_working_dir":"/opt/billbot","compose_service":"billbot"},
			{"name":"loner","state":"running","exit_code":0,"health":"none","restart_count":0,
			 "image":"busybox:1.36","image_id":"sha256:77aa"}
		]`, ""),
		finding.CheckSystemdFailed: check(finding.StatusOK, `[]`, ""),
		finding.CheckOOMKill:       check(finding.StatusOK, `[]`, ""),
	})}}

	batch := EvaluateWithPrevious(input, nil)
	if len(batch.Observations) != 1 || batch.Observations[0].Subject != "billbot:exit" {
		t.Fatalf("observations = %#v, want only billbot:exit", batch.Observations)
	}
	var evidence map[string]any
	if err := json.Unmarshal(batch.Observations[0].Evidence, &evidence); err != nil {
		t.Fatal(err)
	}
	if evidence["image"] != "ghcr.io/yalt/billbot:latest" || evidence["compose_working_dir"] != "/opt/billbot" || evidence["compose_service"] != "billbot" {
		t.Fatalf("evidence = %v, want the image and Compose details", evidence)
	}
	want := []finding.ContainerInventory{{HostID: hostID, Containers: []finding.Container{
		{HostID: hostID, Name: "billbot", State: "exited", Image: "ghcr.io/yalt/billbot:latest", ImageID: "sha256:5b7c",
			ComposeProject: "billbot", ComposeWorkingDir: "/opt/billbot", ComposeService: "billbot"},
		{HostID: hostID, Name: "loner", State: "running", Image: "busybox:1.36", ImageID: "sha256:77aa"},
	}}}
	if !reflect.DeepEqual(batch.Inventories, want) {
		t.Fatalf("inventories = %#v, want %#v", batch.Inventories, want)
	}
}

func TestContainerEvidenceWithoutDetailsKeepsItsOldShape(t *testing.T) {
	hostID := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	input := finding.Input{Hosts: []finding.HostInput{reachableHost(hostID, "truenas", map[string]finding.CheckInput{
		finding.CheckDiskPressure:   check(finding.StatusOK, `[]`, ""),
		finding.CheckContainerState: check(finding.StatusOK, `[{"name":"web","state":"exited","exit_code":1,"health":"none","restart_count":0}]`, ""),
		finding.CheckSystemdFailed:  check(finding.StatusOK, `[]`, ""),
		finding.CheckOOMKill:        check(finding.StatusOK, `[]`, ""),
	})}}
	batch := EvaluateWithPrevious(input, nil)
	want := `{"name":"web","state":"exited","exit_code":1,"health":"none","restart_count":0}`
	if len(batch.Observations) != 1 || string(batch.Observations[0].Evidence) != want {
		t.Fatalf("evidence = %s, want exactly %s", batch.Observations[0].Evidence, want)
	}
}

func TestStoppedSablierContainerIsNotAFinding(t *testing.T) {
	hostID := uuid.MustParse("55555555-5555-5555-5555-555555555555")
	input := finding.Input{Hosts: []finding.HostInput{reachableHost(hostID, "mlbox", map[string]finding.CheckInput{
		finding.CheckDiskPressure: check(finding.StatusOK, `[]`, ""),
		finding.CheckContainerState: check(finding.StatusOK, `[
			{"name":"wan22-comfyui","state":"exited","exit_code":137,"health":"unhealthy","restart_count":0,"sablier":true},
			{"name":"speaker-inference","state":"running","exit_code":0,"health":"unhealthy","restart_count":0,"sablier":true},
			{"name":"plain","state":"exited","exit_code":137,"health":"unhealthy","restart_count":0,"sablier":false}
		]`, ""),
		finding.CheckSystemdFailed: check(finding.StatusOK, `[]`, ""),
		finding.CheckOOMKill:       check(finding.StatusOK, `[]`, ""),
	})}}
	batch := EvaluateWithPrevious(input, nil)
	want := []string{
		finding.CheckContainerState + "|plain:exit|" + finding.SeverityWarning,
		finding.CheckContainerState + "|speaker-inference:health|" + finding.SeverityWarning,
	}
	if got := observationKeys(batch); !reflect.DeepEqual(got, want) {
		t.Fatalf("observations = %v, want %v", got, want)
	}
}

func TestBlindContainerStateLeavesTheInventoryAlone(t *testing.T) {
	hostID := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	checks := func(containers finding.CheckInput) finding.Input {
		return finding.Input{Hosts: []finding.HostInput{reachableHost(hostID, "mediabox", map[string]finding.CheckInput{
			finding.CheckDiskPressure:   check(finding.StatusOK, `[]`, ""),
			finding.CheckContainerState: containers,
			finding.CheckSystemdFailed:  check(finding.StatusOK, `[]`, ""),
			finding.CheckOOMKill:        check(finding.StatusOK, `[]`, ""),
		})}}
	}
	blind := EvaluateWithPrevious(checks(check(finding.StatusUnavailable, "", "docker not installed or not running")), nil)
	if len(blind.Inventories) != 0 {
		t.Fatalf("a blind check must not replace the inventory: %#v", blind.Inventories)
	}
	empty := EvaluateWithPrevious(checks(check(finding.StatusOK, `[]`, "")), nil)
	want := []finding.ContainerInventory{{HostID: hostID, Containers: []finding.Container{}}}
	if !reflect.DeepEqual(empty.Inventories, want) {
		t.Fatalf("a host with no containers must clear its inventory: %#v", empty.Inventories)
	}
}

func TestContainerStateNotApplicableIsCoveredWithoutFindings(t *testing.T) {
	hostID := uuid.MustParse("66666666-6666-6666-6666-666666666666")
	checks := func(containers finding.CheckInput) finding.Input {
		return finding.Input{Hosts: []finding.HostInput{reachableHost(hostID, "agentbox", map[string]finding.CheckInput{
			finding.CheckDiskPressure:   check(finding.StatusOK, `[]`, ""),
			finding.CheckContainerState: containers,
			finding.CheckSystemdFailed:  check(finding.StatusOK, `[]`, ""),
			finding.CheckOOMKill:        check(finding.StatusOK, `[]`, ""),
		})}}
	}

	batch := EvaluateWithPrevious(checks(check(finding.StatusOK, `{"applicable":false}`, "")), RestartCounts{hostID: {"old": 2}})
	if len(batch.Observations) != 0 {
		t.Fatalf("a host without Docker produced observations: %#v", batch.Observations)
	}
	wantCoverage := []string{
		hostID.String() + "|" + finding.CheckContainerState,
		hostID.String() + "|" + finding.CheckDiskPressure,
		hostID.String() + "|" + finding.CheckHostUnreachable,
		hostID.String() + "|" + finding.CheckOOMKill,
		hostID.String() + "|" + finding.CheckSystemdFailed,
	}
	if got := coverageKeys(batch); !reflect.DeepEqual(got, wantCoverage) {
		t.Fatalf("coverage = %v, want %v", got, wantCoverage)
	}
	wantInventory := []finding.ContainerInventory{{HostID: hostID, Containers: []finding.Container{}}}
	if !reflect.DeepEqual(batch.Inventories, wantInventory) {
		t.Fatalf("a host without Docker must clear its inventory: %#v", batch.Inventories)
	}

	for _, data := range []string{`{"applicable":true}`, `{}`, `{"applicable":false} []`} {
		malformed := EvaluateWithPrevious(checks(check(finding.StatusOK, data, "")), nil)
		want := []string{finding.CheckContainerState + "|" + finding.UnavailableSubject + "|" + finding.SeverityWarning}
		if got := observationKeys(malformed); !reflect.DeepEqual(got, want) {
			t.Fatalf("data %s: observations = %v, want %v", data, got, want)
		}
		if len(malformed.Inventories) != 0 {
			t.Fatalf("data %s: malformed data must not replace the inventory: %#v", data, malformed.Inventories)
		}
	}
}

func TestMemoryKillsAreOneFindingPerProgram(t *testing.T) {
	observations, err := evaluateOOM(uuid.New(), []byte(`[
		{"process":"java","at":"1798532491840181","scope":"cgroup"},
		{"process":"java","at":"1798503575651766","scope":"cgroup"},
		{"process":"java","at":"1798546553993239","scope":"system"},
		{"process":"java","at":"1798507533399728","scope":"cgroup"},
		{"process":"smbd","at":"boot 2026-12-01T00:00:00Z"},
		{"process":"smbd","at":"boot 2026-12-01T00:00:00Z"}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range observations {
		got = append(got, o.Subject+" "+o.Severity+" "+string(o.Evidence))
	}
	want := []string{
		`java:cgroup warning {"process":"java","scope":"cgroup","count":3,"first":"2026-12-29T00:19:35.651766Z","last":"2026-12-29T08:21:31.840181Z"}`,
		`java critical {"process":"java","scope":"system","count":1,"first":"2026-12-29T12:15:53.993239Z","last":"2026-12-29T12:15:53.993239Z"}`,
		`smbd critical {"process":"smbd","count":2}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("observations = %q\nwant %q", got, want)
	}
}
