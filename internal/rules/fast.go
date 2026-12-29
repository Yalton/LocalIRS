package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"localirs/internal/alerts"
	"localirs/internal/finding"
)

var fastChecks = []string{
	finding.CheckDiskPressure,
	finding.CheckContainerState,
	finding.CheckSystemdFailed,
	finding.CheckOOMKill,
}

var ErrUnknownSweep = errors.New("unknown sweep")

// RestartCounts is the previous durable state for each container subject on a
// host. The state is deliberately kept separate from findings: a healthy
// container whose restart counter increased still needs to advance the
// baseline without creating an unrelated finding row.
type RestartCounts map[uuid.UUID]map[string]int

// StateRepository supplies the previous container restart counters. Keeping
// this narrow lets the pure evaluator remain usable by tests and future
// offline reporting tools.
type StateRepository interface {
	ContainerRestartCounts(context.Context, []uuid.UUID) (map[uuid.UUID]map[string]int, error)
}

type Service struct {
	state    StateRepository
	services []alerts.Service
	// stopped names the containers that are stopped on purpose, by machine.
	stopped map[string][]string
}

func NewService(state StateRepository) *Service {
	return &Service{state: state}
}

// WithServices sets the important services the fast sweep must find running.
func (s *Service) WithServices(services []alerts.Service) *Service {
	s.services = services
	return s
}

// WithStopped sets the containers that are stopped on purpose, by machine.
// They are no finding while they are stopped; a running one is checked like
// any other.
func (s *Service) WithStopped(byMachine map[string][]string) *Service {
	s.stopped = byMachine
	return s
}

func (s *Service) Evaluate(ctx context.Context, input finding.Input) (finding.Batch, error) {
	switch input.Sweep {
	case "", "fast":
		if s == nil || s.state == nil {
			return EvaluateWithPrevious(input, nil), nil
		}

		hostIDs := make([]uuid.UUID, 0, len(input.Hosts))
		seen := make(map[uuid.UUID]struct{}, len(input.Hosts))
		for _, item := range input.Hosts {
			if item.Host.ID == uuid.Nil {
				continue
			}
			if _, ok := seen[item.Host.ID]; ok {
				continue
			}
			seen[item.Host.ID] = struct{}{}
			hostIDs = append(hostIDs, item.Host.ID)
		}
		previous, err := s.state.ContainerRestartCounts(ctx, hostIDs)
		if err != nil {
			return finding.Batch{}, fmt.Errorf("load container restart state: %w", err)
		}
		batch := leaveOutStopped(EvaluateWithPrevious(input, RestartCounts(previous)), input, s.stopped)
		return evaluateServices(batch, input, s.services, RestartCounts(previous)), nil
	case "slow":
		return EvaluateSlow(input), nil
	default:
		return finding.Batch{}, fmt.Errorf("%w: %q", ErrUnknownSweep, input.Sweep)
	}
}

// leaveOutStopped drops the findings about containers that exited and are
// named as stopped on purpose.
func leaveOutStopped(batch finding.Batch, input finding.Input, stopped map[string][]string) finding.Batch {
	expected := map[uuid.UUID]map[string]bool{}
	for _, item := range input.Hosts {
		for _, name := range stopped[item.Host.Name] {
			if expected[item.Host.ID] == nil {
				expected[item.Host.ID] = map[string]bool{}
			}
			expected[item.Host.ID][name+":exit"] = true
		}
	}
	kept := make([]finding.Observation, 0, len(batch.Observations))
	for _, o := range batch.Observations {
		if o.Check == finding.CheckContainerState && expected[o.HostID][o.Subject] {
			continue
		}
		kept = append(kept, o)
	}
	batch.Observations = kept
	return batch
}

// Evaluate applies the fast rule pack with an empty previous state. It is the
// convenient pure entry point; production ingestion uses Service so restart
// increases compare against the database baseline.
func Evaluate(input finding.Input) finding.Batch {
	if input.Sweep == "slow" {
		return EvaluateSlow(input)
	}
	return EvaluateWithPrevious(input, nil)
}

// EvaluateWithPrevious applies the fast rule pack without I/O. It emits both
// observations and authoritative coverage. An unavailable or malformed check
// deliberately emits a warning observation but no coverage, so it cannot
// resolve a finding merely because its data source went blind.
func EvaluateWithPrevious(input finding.Input, previous RestartCounts) finding.Batch {
	batch := finding.Batch{}
	hosts := append([]finding.HostInput(nil), input.Hosts...)
	sort.SliceStable(hosts, func(i, j int) bool {
		if hosts[i].Host.ID != hosts[j].Host.ID {
			return string(hosts[i].Host.ID[:]) < string(hosts[j].Host.ID[:])
		}
		return hosts[i].Host.Name < hosts[j].Host.Name
	})

	for _, item := range hosts {
		if !item.Host.Enabled || item.Host.ID == uuid.Nil {
			continue
		}
		if !item.Present || !item.Reachable {
			batch.Observations = append(batch.Observations, finding.Observation{
				HostID:   item.Host.ID,
				Check:    finding.CheckHostUnreachable,
				Subject:  item.Host.Name,
				Severity: finding.SeverityCritical,
				Evidence: evidence(map[string]any{"present": item.Present, "reachable": item.Reachable}),
			})
			continue
		}

		batch.Coverage = append(batch.Coverage, finding.Coverage{HostID: item.Host.ID, Check: finding.CheckHostUnreachable})
		for _, checkName := range fastChecks {
			check, ok := item.Checks[checkName]
			if !ok || check.Status != finding.StatusOK {
				batch.Observations = append(batch.Observations, unavailable(item.Host.ID, checkName, unavailableReason(check, ok)))
				continue
			}

			observations, states, containers, err := evaluateCheckSafely(checkName, item.Host.ID, check.Data, previous[item.Host.ID])
			if err != nil {
				batch.Observations = append(batch.Observations, unavailable(item.Host.ID, checkName, err.Error()))
				continue
			}
			batch.Coverage = append(batch.Coverage, finding.Coverage{HostID: item.Host.ID, Check: checkName})
			batch.Observations = append(batch.Observations, observations...)
			batch.ContainerStates = append(batch.ContainerStates, states...)
			if checkName == finding.CheckContainerState {
				batch.Inventories = append(batch.Inventories, finding.ContainerInventory{HostID: item.Host.ID, Containers: containers})
			}
		}
	}
	return batch
}

func unavailableReason(check finding.CheckInput, present bool) string {
	if !present {
		return "check missing from sweep"
	}
	if strings.TrimSpace(check.Reason) != "" {
		return check.Reason
	}
	if check.Status == "" {
		return "check status missing"
	}
	return fmt.Sprintf("check status %q is unavailable", check.Status)
}

func unavailable(hostID uuid.UUID, checkName, reason string) finding.Observation {
	return finding.Observation{
		HostID:   hostID,
		Check:    checkName,
		Subject:  finding.UnavailableSubject,
		Severity: finding.SeverityWarning,
		Evidence: evidence(map[string]string{"reason": reason}),
	}
}

func evidence(value any) []byte {
	encoded, err := json.Marshal(value)
	if err != nil {
		return []byte(`{"reason":"could not encode evidence"}`)
	}
	return encoded
}

func evaluateCheckSafely(checkName string, hostID uuid.UUID, raw json.RawMessage, previous map[string]int) (observations []finding.Observation, states []finding.ContainerState, containers []finding.Container, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			observations = nil
			states = nil
			containers = nil
			err = fmt.Errorf("rule evaluator panic: %v", recovered)
		}
	}()

	switch checkName {
	case finding.CheckDiskPressure:
		observations, err = evaluateDisk(hostID, raw)
	case finding.CheckContainerState:
		observations, states, containers, err = evaluateContainers(hostID, raw, previous)
	case finding.CheckSystemdFailed:
		observations, err = evaluateSystemd(hostID, raw)
	case finding.CheckOOMKill:
		observations, err = evaluateOOM(hostID, raw)
	default:
		err = fmt.Errorf("unsupported fast check %q", checkName)
	}
	return observations, states, containers, err
}

type diskEntry struct {
	Mount    string `json:"mount"`
	Pct      int    `json:"pct"`
	InodePct int    `json:"inode_pct"`
}

func evaluateDisk(hostID uuid.UUID, raw json.RawMessage) ([]finding.Observation, error) {
	var entries []diskEntry
	if err := decodeArray(raw, &entries); err != nil {
		return nil, err
	}
	var observations []finding.Observation
	for _, entry := range entries {
		if strings.TrimSpace(entry.Mount) == "" {
			return nil, fmt.Errorf("disk entry has an empty mount")
		}
		if isContainerOverlayMount(entry.Mount) {
			continue
		}
		if entry.Pct < 0 || entry.Pct > 100 || entry.InodePct < 0 || entry.InodePct > 100 {
			return nil, fmt.Errorf("disk entry %q has a percentage outside 0..100", entry.Mount)
		}
		if severity := pressureSeverity(entry.Pct); severity != "" {
			observations = append(observations, finding.Observation{
				HostID: hostID, Check: finding.CheckDiskPressure, Subject: entry.Mount,
				Severity: severity, Evidence: evidence(entry),
			})
		}
		if severity := pressureSeverity(entry.InodePct); severity != "" {
			observations = append(observations, finding.Observation{
				HostID: hostID, Check: finding.CheckDiskPressure, Subject: entry.Mount + ":inode",
				Severity: severity, Evidence: evidence(entry),
			})
		}
	}
	return observations, nil
}

// Older sweeps can still contain overlay entries even though the current
// collector excludes overlay filesystems by type.
func isContainerOverlayMount(mount string) bool {
	if !strings.HasSuffix(mount, "/merged") {
		return false
	}
	return strings.HasPrefix(mount, "/var/lib/docker/overlay2/") ||
		strings.HasPrefix(mount, "/var/lib/containers/storage/overlay/")
}

func pressureSeverity(percent int) string {
	switch {
	case percent >= 92:
		return finding.SeverityCritical
	case percent >= 85:
		return finding.SeverityWarning
	default:
		return ""
	}
}

// containerEntry is one container_state data entry. The image and Compose
// fields are optional (older sweeps and FreeBSD jails have none) and
// omitted from evidence when empty, so evidence for such entries is
// unchanged.
type containerEntry struct {
	Name              string `json:"name"`
	State             string `json:"state"`
	ExitCode          int    `json:"exit_code"`
	Health            string `json:"health"`
	RestartCount      int    `json:"restart_count"`
	Image             string `json:"image,omitempty"`
	ImageID           string `json:"image_id,omitempty"`
	ComposeProject    string `json:"compose_project,omitempty"`
	ComposeWorkingDir string `json:"compose_working_dir,omitempty"`
	ComposeService    string `json:"compose_service,omitempty"`
	Sablier           bool   `json:"sablier,omitempty"`
}

func evaluateContainers(hostID uuid.UUID, raw json.RawMessage, previous map[string]int) ([]finding.Observation, []finding.ContainerState, []finding.Container, error) {
	// A host with no Docker at all (no CLI and no docker.service) reports
	// {"applicable": false}: it is covered, has no containers, and so clears
	// its inventory. Any other object shape is malformed.
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '{' {
		var payload struct {
			Applicable *bool `json:"applicable"`
		}
		if err := decodeCheckData(raw, &payload); err != nil {
			return nil, nil, nil, err
		}
		if payload.Applicable == nil || *payload.Applicable {
			return nil, nil, nil, fmt.Errorf("container_state object data must be {\"applicable\": false}")
		}
		return nil, []finding.ContainerState{}, []finding.Container{}, nil
	}
	var entries []containerEntry
	if err := decodeArray(raw, &entries); err != nil {
		return nil, nil, nil, err
	}
	var observations []finding.Observation
	states := make([]finding.ContainerState, 0, len(entries))
	containers := make([]finding.Container, 0, len(entries))
	for _, entry := range entries {
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			return nil, nil, nil, fmt.Errorf("container entry has an empty name")
		}
		if entry.RestartCount < 0 {
			return nil, nil, nil, fmt.Errorf("container %q has a negative restart count", name)
		}
		states = append(states, finding.ContainerState{HostID: hostID, Subject: name, RestartCount: entry.RestartCount})
		containers = append(containers, finding.Container{
			HostID: hostID, Name: name, State: entry.State, Image: entry.Image, ImageID: entry.ImageID,
			ComposeProject: entry.ComposeProject, ComposeWorkingDir: entry.ComposeWorkingDir, ComposeService: entry.ComposeService,
		})
		// Sablier stops idle on-demand containers itself, so a stopped one is
		// expected: its exit code is Sablier's stop (137 after the stop
		// timeout).
		// A running one is checked like any other container.
		running := strings.EqualFold(entry.State, "running")
		sablierStopped := entry.Sablier && !running
		if strings.EqualFold(entry.State, "exited") && entry.ExitCode != 0 && !sablierStopped {
			observations = append(observations, containerObservation(hostID, name+":exit", entry))
		}
		// Docker keeps the last health status of a stopped container, so only
		// a running one can be unhealthy.
		if strings.EqualFold(entry.Health, "unhealthy") && running {
			observations = append(observations, containerObservation(hostID, name+":health", entry))
		}
		previousCount, hadPrevious := previous[name]
		if hadPrevious && entry.RestartCount > previousCount {
			observations = append(observations, containerObservation(hostID, name+":restarts", entry))
		}
	}
	return observations, states, containers, nil
}

func containerObservation(hostID uuid.UUID, subject string, entry containerEntry) finding.Observation {
	return finding.Observation{
		HostID: hostID, Check: finding.CheckContainerState, Subject: subject,
		Severity: finding.SeverityWarning, Evidence: evidence(entry),
	}
}

type systemdEntry struct {
	Unit string `json:"unit"`
}

func evaluateSystemd(hostID uuid.UUID, raw json.RawMessage) ([]finding.Observation, error) {
	var entries []systemdEntry
	if err := decodeArray(raw, &entries); err != nil {
		return nil, err
	}
	var observations []finding.Observation
	for _, entry := range entries {
		unit := strings.TrimSpace(entry.Unit)
		if unit == "" {
			continue
		}
		observations = append(observations, finding.Observation{
			HostID: hostID, Check: finding.CheckSystemdFailed, Subject: unit,
			Severity: finding.SeverityWarning, Evidence: evidence(entry),
		})
	}
	return observations, nil
}

type oomEntry struct {
	Process string `json:"process"`
	At      string `json:"at"`
	// Scope is "cgroup" when a container's or unit's own memory limit was
	// hit, "system" when the host ran out. Older collectors send no scope;
	// that is treated as "system".
	Scope string `json:"scope,omitempty"`
}

func evaluateOOM(hostID uuid.UUID, raw json.RawMessage) ([]finding.Observation, error) {
	var entries []oomEntry
	if err := decodeArray(raw, &entries); err != nil {
		return nil, err
	}
	kills := map[string]*oomKills{}
	var order []string
	for _, entry := range entries {
		process := strings.TrimSpace(entry.Process)
		at := strings.TrimSpace(entry.At)
		if process == "" || at == "" {
			return nil, fmt.Errorf("oom event must include process and at")
		}
		severity := oomSeverity(entry.Scope)
		subject := process
		if severity != finding.SeverityCritical {
			subject += ":cgroup"
		}
		group := kills[subject]
		if group == nil {
			group = &oomKills{Process: process, Scope: strings.TrimSpace(entry.Scope), severity: severity}
			kills[subject] = group
			order = append(order, subject)
		}
		group.Count++
		if killed, ok := oomTime(at); ok {
			if group.First == nil || killed.Before(*group.First) {
				group.First = &killed
			}
			if group.Last == nil || killed.After(*group.Last) {
				group.Last = &killed
			}
		}
	}
	var observations []finding.Observation
	for _, subject := range order {
		observations = append(observations, finding.Observation{
			HostID: hostID, Check: finding.CheckOOMKill, Subject: subject,
			Severity: kills[subject].severity, Evidence: evidence(kills[subject]),
		})
	}
	return observations, nil
}

// oomKills is one finding: every kill of one program on one host in the last
// day. Kills at a container's own limit are counted apart from kills because
// the host ran out, since only the second kind is critical.
type oomKills struct {
	Process string `json:"process"`
	Scope   string `json:"scope,omitempty"`
	Count   int    `json:"count"`
	// First and Last are missing when the collector knows no times: FreeBSD
	// logs only that a kill happened since the last boot.
	First *time.Time `json:"first,omitempty"`
	Last  *time.Time `json:"last,omitempty"`

	severity string
}

// oomTime reads journald's timestamp: microseconds since 1970.
func oomTime(at string) (time.Time, bool) {
	micros, err := strconv.ParseInt(at, 10, 64)
	if err != nil || micros <= 0 {
		return time.Time{}, false
	}
	return time.UnixMicro(micros).UTC(), true
}

// oomSeverity rates a kill inside a memory-limited cgroup (a container at its
// cap, such as a test that OOMs on purpose) as a warning: the host is fine.
// A host-wide OOM, or one from a collector that does not say, is critical.
func oomSeverity(scope string) string {
	if strings.TrimSpace(scope) == "cgroup" {
		return finding.SeverityWarning
	}
	return finding.SeverityCritical
}

func decodeArray(raw json.RawMessage, destination any) error {
	return decodeCheckData(raw, destination)
}

func decodeCheckData(raw json.RawMessage, destination any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("check data is empty")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	if err := decoder.Decode(destination); err != nil {
		return fmt.Errorf("decode check data: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("check data contains trailing JSON")
		}
		return fmt.Errorf("decode trailing check data: %w", err)
	}
	return nil
}

var _ finding.Evaluator = (*Service)(nil)
