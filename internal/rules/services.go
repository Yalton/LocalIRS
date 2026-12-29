package rules

import (
	"encoding/json"
	"fmt"
	"strings"

	"localirs/internal/alerts"
	"localirs/internal/finding"
)

// restartLoop is how many restarts between two sweeps mean a container is not
// really running, even if the sweep happened to catch it up. Docker waits at
// most a minute between tries, so a container that keeps dying passes this
// within one sweep interval; a deploy recreates it and starts from zero.
const restartLoop = 3

type unitEntry struct {
	Unit   string `json:"unit"`
	Load   string `json:"load"`
	Active string `json:"active"`
	Sub    string `json:"sub"`
}

// serviceProblem is one part of a service that is not running. LookFor is
// the entry as the alerts file spells it; State is in plain words, because it
// goes into the message on the phone.
type serviceProblem struct {
	LookFor string `json:"look_for"`
	State   string `json:"state"`
}

// evaluateServices adds the important services to a fast batch. A service
// that is not running is a critical finding. A service that could not be
// looked at keeps whatever finding it has, and the host gets one warning
// finding naming every such service. A host that did not answer is left out:
// host_unreachable covers it.
func evaluateServices(batch finding.Batch, input finding.Input, services []alerts.Service, previous RestartCounts) finding.Batch {
	byMachine := map[string][]alerts.Service{}
	for _, service := range services {
		byMachine[service.Machine] = append(byMachine[service.Machine], service)
	}
	for _, item := range input.Hosts {
		if !item.Host.Enabled || !item.Present || !item.Reachable {
			continue
		}
		containers, containersBlind := watchedContainers(item.Checks)
		units, unitsBlind := watchedUnits(item.Checks)

		var blind, reasons []string
		for _, service := range byMachine[item.Host.Name] {
			reason := ""
			if len(service.Containers) > 0 && containersBlind != "" {
				reason = containersBlind
			} else if len(service.Units) > 0 && unitsBlind != "" {
				reason = unitsBlind
			}
			if reason != "" {
				blind = append(blind, service.Name)
				reasons = appendNew(reasons, reason)
				continue
			}
			var problems []serviceProblem
			for _, name := range service.Containers {
				if state := containerProblem(containers, name, previous[item.Host.ID]); state != "" {
					problems = append(problems, serviceProblem{LookFor: "container " + name, State: state})
				}
			}
			for _, name := range service.Units {
				if state := unitProblem(units, name); state != "" {
					problems = append(problems, serviceProblem{LookFor: "unit " + name, State: state})
				}
			}
			if len(problems) > 0 {
				batch.Observations = append(batch.Observations, finding.Observation{
					HostID: item.Host.ID, Check: finding.CheckServiceDown, Subject: service.Name,
					Severity: finding.SeverityCritical, Evidence: evidence(map[string]any{"problems": problems}),
				})
			}
		}
		if len(blind) > 0 {
			batch.Observations = append(batch.Observations, finding.Observation{
				HostID: item.Host.ID, Check: finding.CheckServiceDown, Subject: finding.UnavailableSubject,
				Severity: finding.SeverityWarning,
				Evidence: evidence(map[string]any{"reason": strings.Join(reasons, "; "), "services": blind}),
			})
		}
		// Covered even with no services here, so a service that was removed
		// from the file or switched off does not stay open for ever.
		batch.Coverage = append(batch.Coverage, finding.Coverage{HostID: item.Host.ID, Check: finding.CheckServiceDown, KeepPrefixes: blind})
	}
	return batch
}

func appendNew(items []string, item string) []string {
	for _, existing := range items {
		if existing == item {
			return items
		}
	}
	return append(items, item)
}

// watchedContainers returns the host's containers by name, or why they could
// not be read.
func watchedContainers(checks map[string]finding.CheckInput) (map[string]containerEntry, string) {
	check, ok := checks[finding.CheckContainerState]
	if !ok || check.Status != finding.StatusOK {
		return nil, unavailableReason(check, ok)
	}
	byName := map[string]containerEntry{}
	// {"applicable": false} means the host has no Docker at all, so every
	// container that should be there is missing.
	var payload struct {
		Applicable *bool `json:"applicable"`
	}
	if json.Unmarshal(check.Data, &payload) == nil && payload.Applicable != nil && !*payload.Applicable {
		return byName, ""
	}
	var entries []containerEntry
	if err := decodeArray(check.Data, &entries); err != nil {
		return nil, err.Error()
	}
	for _, entry := range entries {
		byName[strings.TrimSpace(entry.Name)] = entry
	}
	return byName, ""
}

func watchedUnits(checks map[string]finding.CheckInput) (map[string]unitEntry, string) {
	check, ok := checks[finding.CheckServiceUnits]
	if !ok || check.Status != finding.StatusOK {
		return nil, unavailableReason(check, ok)
	}
	var entries []unitEntry
	if err := decodeArray(check.Data, &entries); err != nil {
		return nil, err.Error()
	}
	byName := map[string]unitEntry{}
	for _, entry := range entries {
		byName[entry.Unit] = entry
	}
	return byName, ""
}

// containerProblem says in plain words why a container does not count as
// running, or "" when it does.
func containerProblem(containers map[string]containerEntry, name string, previous map[string]int) string {
	entry, ok := containers[name]
	if !ok {
		return "does not exist"
	}
	// Sablier stops idle on-demand containers itself; that is not a failure.
	if entry.Sablier && !strings.EqualFold(entry.State, "running") {
		return ""
	}
	switch strings.ToLower(entry.State) {
	case "running":
	case "exited":
		return fmt.Sprintf("has stopped (exit code %d)", entry.ExitCode)
	case "restarting":
		return "keeps crashing and restarting"
	default:
		return fmt.Sprintf("is not running (Docker calls it %q)", entry.State)
	}
	if before, ok := previous[name]; ok && entry.RestartCount-before >= restartLoop {
		return "keeps crashing and restarting"
	}
	if strings.EqualFold(entry.Health, "unhealthy") {
		return "is running but fails its own health check"
	}
	return ""
}

func unitProblem(units map[string]unitEntry, name string) string {
	entry, ok := units[name]
	if !ok || entry.Load == "not-found" && entry.Active != "active" {
		return "does not exist"
	}
	switch entry.Active {
	case "active", "reloading":
		return ""
	case "failed":
		return "has failed"
	case "activating":
		return "is trying to start"
	default:
		return fmt.Sprintf("is not running (systemd calls it %q)", entry.Active)
	}
}
