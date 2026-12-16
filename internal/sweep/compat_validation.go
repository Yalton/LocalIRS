package sweep

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
	"localirs/internal/host"
	"localirs/internal/rules"
)

var compatValidationNamespace = uuid.MustParse("6f3af2bb-431b-4a31-a498-0c8645344ff6")

var compatValidationCollectedAt = time.Date(2026, time.August, 31, 0, 0, 0, 0, time.UTC)

type compatStorageUnavailable struct {
	Check   string `json:"check,omitempty"`
	Node    string `json:"node,omitempty"`
	Storage string `json:"storage,omitempty"`
	Reason  string `json:"reason"`
}

// ValidateSlowCompatPayload proves the emitted slow compat payload is accepted
// by the Go consumer and that proxmox storage blind spots keep coverage
// non-authoritative instead of being silently discarded.
func ValidateSlowCompatPayload(raw []byte) error {
	return validateSlowPayload(raw, true)
}

// ValidateSlowPayload validates a real or synthetic slow sweep payload offline:
// it parses the JSON, checks proxmox_storage structure, runs slow rules
// evaluation, and verifies that any reported unavailable storage entries
// withhold authoritative coverage. Unlike ValidateSlowCompatPayload, a healthy
// real capture with no unavailable storage entries is accepted.
func ValidateSlowPayload(raw []byte) error {
	return validateSlowPayload(raw, false)
}

func validateSlowPayload(raw []byte, requireUnavailable bool) error {
	payload, err := Parse(raw)
	if err != nil {
		return fmt.Errorf("parse compat payload: %w", err)
	}
	if payload.Sweep != "slow" {
		return fmt.Errorf("compat payload sweep = %q, want slow", payload.Sweep)
	}

	expectedUnavailable := map[string][]compatStorageUnavailable{}
	for hostName, result := range payload.Hosts {
		check, ok := result.Checks[finding.CheckProxmoxStorage]
		if !ok || check.Status != StatusOK {
			continue
		}

		var storage struct {
			Applicable  *bool                       `json:"applicable"`
			Unavailable *[]compatStorageUnavailable `json:"unavailable"`
		}
		if err := json.Unmarshal(check.Data, &storage); err != nil {
			return fmt.Errorf("%s/%s decode: %w", hostName, finding.CheckProxmoxStorage, err)
		}
		if storage.Applicable == nil {
			return fmt.Errorf("%s/%s missing applicable", hostName, finding.CheckProxmoxStorage)
		}
		if !*storage.Applicable || storage.Unavailable == nil || len(*storage.Unavailable) == 0 {
			continue
		}

		entries := make([]compatStorageUnavailable, 0, len(*storage.Unavailable))
		for index, item := range *storage.Unavailable {
			item.Check = strings.TrimSpace(item.Check)
			item.Node = strings.TrimSpace(item.Node)
			item.Storage = strings.TrimSpace(item.Storage)
			item.Reason = strings.TrimSpace(item.Reason)
			if item.Reason == "" {
				return fmt.Errorf("%s/%s unavailable[%d] missing reason", hostName, finding.CheckProxmoxStorage, index)
			}
			if item.Check == "" && item.Node == "" && item.Storage == "" {
				return fmt.Errorf("%s/%s unavailable[%d] missing location", hostName, finding.CheckProxmoxStorage, index)
			}
			entries = append(entries, item)
		}
		expectedUnavailable[hostName] = entries
	}
	if requireUnavailable && len(expectedUnavailable) == 0 {
		return fmt.Errorf("compat payload missing proxmox storage unavailable evidence")
	}

	batch := rules.EvaluateSlow(compatInputFromPayload(payload))
	coverage := compatibilityCoverage(batch.Coverage)

	for hostName, unavailable := range expectedUnavailable {
		hostID := compatHostID(hostName)
		if coverage[hostID.String()+"|"+finding.CheckProxmoxStorage] {
			return fmt.Errorf("%s/%s coverage remained authoritative despite unavailable evidence", hostName, finding.CheckProxmoxStorage)
		}

		observation, ok := compatObservation(batch.Observations, hostID, finding.CheckProxmoxStorage, finding.UnavailableSubject)
		if !ok {
			return fmt.Errorf("%s/%s unavailable observation missing", hostName, finding.CheckProxmoxStorage)
		}

		wantEvidence, err := json.Marshal(map[string]any{"unavailable": unavailable})
		if err != nil {
			return fmt.Errorf("%s/%s marshal expected unavailable evidence: %w", hostName, finding.CheckProxmoxStorage, err)
		}
		if canonicalJSON(observation.Evidence) != canonicalJSON(wantEvidence) {
			return fmt.Errorf(
				"%s/%s unavailable evidence changed: got %s want %s",
				hostName,
				finding.CheckProxmoxStorage,
				observation.Evidence,
				wantEvidence,
			)
		}
	}

	return nil
}

func compatInputFromPayload(payload Payload) finding.Input {
	hostNames := make([]string, 0, len(payload.Hosts))
	for hostName := range payload.Hosts {
		hostNames = append(hostNames, hostName)
	}
	sort.Strings(hostNames)

	input := finding.Input{
		Sweep:       payload.Sweep,
		CollectedAt: compatValidationCollectedAt,
		Hosts:       make([]finding.HostInput, 0, len(hostNames)),
	}
	for _, hostName := range hostNames {
		result := payload.Hosts[hostName]
		checks := make(map[string]finding.CheckInput, len(result.Checks))
		for checkName, check := range result.Checks {
			checks[checkName] = finding.CheckInput{
				Status: string(check.Status),
				Reason: check.Reason,
				Data:   check.Data,
			}
		}
		input.Hosts = append(input.Hosts, finding.HostInput{
			Host: host.Host{
				ID:      compatHostID(hostName),
				Name:    hostName,
				Enabled: true,
			},
			Present:   result.Reachable,
			Reachable: result.Reachable,
			Checks:    checks,
		})
	}
	return input
}

func compatHostID(hostName string) uuid.UUID {
	return uuid.NewSHA1(compatValidationNamespace, []byte(hostName))
}

func compatibilityCoverage(items []finding.Coverage) map[string]bool {
	coverage := make(map[string]bool, len(items))
	for _, item := range items {
		coverage[item.HostID.String()+"|"+item.Check] = true
	}
	return coverage
}

func compatObservation(observations []finding.Observation, hostID uuid.UUID, checkName, subject string) (finding.Observation, bool) {
	for _, item := range observations {
		if item.HostID == hostID && item.Check == checkName && item.Subject == subject {
			return item, true
		}
	}
	return finding.Observation{}, false
}
