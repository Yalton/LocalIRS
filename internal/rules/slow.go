package rules

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
)

var slowChecks = []string{
	finding.CheckOSEOL,
	finding.CheckSecurityUpdates,
	finding.CheckRebootRequired,
	finding.CheckImageStale,
	finding.CheckImageCVE,
	finding.CheckProxmoxBackupStale,
	finding.CheckProxmoxStorage,
	finding.CheckZpoolHealth,
}

type osEOLData struct {
	Applicable bool
	OSID       string
	VersionID  string
	EOL        string
}

type securityUpdate struct {
	Name     string `json:"name"`
	Severity string `json:"severity"`
	Source   string `json:"source"`
}

type securityUpdatesData struct {
	Applicable bool
	Updates    []securityUpdate
}

type rebootRequiredData struct {
	Applicable bool
	Required   bool
	Reasons    []string
}

type staleImage struct {
	Reference    string `json:"reference"`
	LocalDigest  string `json:"local_digest"`
	RemoteDigest string `json:"remote_digest"`
	Stale        bool   `json:"stale"`
}

type imageUnavailable struct {
	Reference string `json:"reference"`
	Reason    string `json:"reason"`
}

type imageStaleData struct {
	Applicable  bool
	Images      []staleImage
	Unavailable []imageUnavailable
}

type imageVulnerability struct {
	ID           string `json:"id"`
	Package      string `json:"package"`
	Severity     string `json:"severity"`
	FixedVersion string `json:"fixed_version"`
}

type cveImage struct {
	Reference       string               `json:"reference"`
	Digest          string               `json:"digest"`
	Vulnerabilities []imageVulnerability `json:"vulnerabilities"`
}

type imageCVEData struct {
	Applicable  bool
	Images      []cveImage
	Unavailable []imageUnavailable
}

type backupData struct {
	Applicable            bool
	VMID                  int
	Node                  string
	LastSuccessAt         string
	ExpectedWithinSeconds int64
}

type datastore struct {
	Node    string `json:"node"`
	Storage string `json:"storage"`
	Pct     int    `json:"pct"`
}

type storageData struct {
	Applicable bool
	Datastores []datastore
}

type poolHealth struct {
	Pool        string `json:"pool"`
	Health      string `json:"health"`
	ScrubErrors int    `json:"scrub_errors"`
}

type zpoolData struct {
	Applicable bool
	Pools      []poolHealth
}

type slowCheckResult struct {
	observations []finding.Observation
	covered      bool
}

func EvaluateSlow(input finding.Input) finding.Batch {
	batch := finding.Batch{}
	hosts := append([]finding.HostInput(nil), input.Hosts...)
	sort.SliceStable(hosts, func(i, j int) bool {
		if hosts[i].Host.ID != hosts[j].Host.ID {
			return string(hosts[i].Host.ID[:]) < string(hosts[j].Host.ID[:])
		}
		return hosts[i].Host.Name < hosts[j].Host.Name
	})

	for _, item := range hosts {
		if !item.Host.Enabled || item.Host.ID == uuid.Nil || !item.Present || !item.Reachable {
			continue
		}
		for _, checkName := range slowChecks {
			check, ok := item.Checks[checkName]
			if !ok || check.Status != finding.StatusOK {
				batch.Observations = append(batch.Observations, unavailable(item.Host.ID, checkName, unavailableReason(check, ok)))
				continue
			}

			result, err := evaluateSlowCheckSafely(checkName, item.Host.ID, input.CollectedAt, check.Data)
			if err != nil {
				batch.Observations = append(batch.Observations, unavailable(item.Host.ID, checkName, err.Error()))
				continue
			}
			if result.covered {
				batch.Coverage = append(batch.Coverage, finding.Coverage{HostID: item.Host.ID, Check: checkName})
			}
			batch.Observations = append(batch.Observations, result.observations...)
		}
	}
	return batch
}

func evaluateSlowCheckSafely(checkName string, hostID uuid.UUID, collectedAt time.Time, raw json.RawMessage) (result slowCheckResult, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = slowCheckResult{}
			err = fmt.Errorf("rule evaluator panic: %v", recovered)
		}
	}()

	switch checkName {
	case finding.CheckOSEOL:
		return evaluateOSEOL(hostID, collectedAt, raw)
	case finding.CheckSecurityUpdates:
		return evaluateSecurityUpdates(hostID, raw)
	case finding.CheckRebootRequired:
		return evaluateRebootRequired(hostID, raw)
	case finding.CheckImageStale:
		return evaluateImageStale(hostID, raw)
	case finding.CheckImageCVE:
		return evaluateImageCVE(hostID, raw)
	case finding.CheckProxmoxBackupStale:
		return evaluateBackup(hostID, collectedAt, raw)
	case finding.CheckProxmoxStorage:
		return evaluateStorage(hostID, raw)
	case finding.CheckZpoolHealth:
		return evaluateZpool(hostID, raw)
	default:
		return slowCheckResult{}, fmt.Errorf("unsupported slow check %q", checkName)
	}
}

func evaluateOSEOL(hostID uuid.UUID, collectedAt time.Time, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable *bool  `json:"applicable"`
		OSID       string `json:"os_id"`
		VersionID  string `json:"version_id"`
		EOL        string `json:"eol"`
	}
	if err := decodeCheckData(raw, &payload); err != nil {
		return slowCheckResult{}, err
	}
	if payload.Applicable == nil {
		return slowCheckResult{}, fmt.Errorf("os_eol data missing applicable")
	}
	if !*payload.Applicable {
		return slowCheckResult{covered: true}, nil
	}

	data := osEOLData{
		Applicable: true,
		OSID:       strings.TrimSpace(payload.OSID),
		VersionID:  strings.TrimSpace(payload.VersionID),
		EOL:        strings.TrimSpace(payload.EOL),
	}
	if data.OSID == "" {
		return slowCheckResult{}, fmt.Errorf("os_eol data missing os_id")
	}
	if data.VersionID == "" {
		return slowCheckResult{}, fmt.Errorf("os_eol data missing version_id")
	}
	if data.EOL == "" {
		return slowCheckResult{}, fmt.Errorf("os_eol data missing eol")
	}
	eolAt, err := time.ParseInLocation("2006-01-02", data.EOL, time.UTC)
	if err != nil {
		return slowCheckResult{}, fmt.Errorf("parse os_eol date: %w", err)
	}

	result := slowCheckResult{covered: true}
	subject := data.OSID + ":" + data.VersionID
	switch {
	case !collectedAt.Before(eolAt):
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckOSEOL,
			Subject:  subject,
			Severity: finding.SeverityCritical,
			Evidence: evidence(map[string]any{"applicable": data.Applicable, "os_id": data.OSID, "version_id": data.VersionID, "eol": data.EOL}),
		})
	case eolAt.Sub(collectedAt) <= 90*24*time.Hour:
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckOSEOL,
			Subject:  subject,
			Severity: finding.SeverityWarning,
			Evidence: evidence(map[string]any{"applicable": data.Applicable, "os_id": data.OSID, "version_id": data.VersionID, "eol": data.EOL}),
		})
	}
	return result, nil
}

func evaluateSecurityUpdates(hostID uuid.UUID, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable *bool            `json:"applicable"`
		Updates    []securityUpdate `json:"updates"`
	}
	if err := decodeCheckData(raw, &payload); err != nil {
		return slowCheckResult{}, err
	}
	if payload.Applicable == nil {
		return slowCheckResult{}, fmt.Errorf("security_updates data missing applicable")
	}
	if !*payload.Applicable {
		return slowCheckResult{covered: true}, nil
	}

	data := securityUpdatesData{Applicable: true, Updates: payload.Updates}
	result := slowCheckResult{covered: true}
	buckets := map[string][]securityUpdate{}
	for _, update := range data.Updates {
		normalized := normalizeSeverity(update.Severity)
		buckets[normalized] = append(buckets[normalized], securityUpdate{
			Name:     update.Name,
			Severity: normalized,
			Source:   update.Source,
		})
	}

	order := []string{"critical", "high", "medium", "low", "unknown"}
	for _, severity := range order {
		updates := buckets[severity]
		if len(updates) == 0 {
			continue
		}
		kept := updates
		truncated := false
		if len(kept) > 100 {
			kept = kept[:100]
			truncated = true
		}
		observationSeverity := finding.SeverityWarning
		if severity == "critical" {
			observationSeverity = finding.SeverityCritical
		}
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckSecurityUpdates,
			Subject:  severity,
			Severity: observationSeverity,
			Evidence: evidence(map[string]any{
				"severity":  severity,
				"count":     len(updates),
				"updates":   kept,
				"truncated": truncated,
			}),
		})
	}
	return result, nil
}

func evaluateRebootRequired(hostID uuid.UUID, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable *bool    `json:"applicable"`
		Required   bool     `json:"required"`
		Reasons    []string `json:"reasons"`
	}
	if err := decodeCheckData(raw, &payload); err != nil {
		return slowCheckResult{}, err
	}
	if payload.Applicable == nil {
		return slowCheckResult{}, fmt.Errorf("reboot_required data missing applicable")
	}
	if !*payload.Applicable {
		return slowCheckResult{covered: true}, nil
	}

	data := rebootRequiredData{Applicable: true, Required: payload.Required, Reasons: payload.Reasons}
	result := slowCheckResult{covered: true}
	if data.Required {
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckRebootRequired,
			Subject:  "reboot",
			Severity: finding.SeverityWarning,
			Evidence: evidence(map[string]any{"applicable": data.Applicable, "required": data.Required, "reasons": data.Reasons}),
		})
	}
	return result, nil
}

func evaluateImageStale(hostID uuid.UUID, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable  *bool              `json:"applicable"`
		Images      []staleImage       `json:"images"`
		Unavailable []imageUnavailable `json:"unavailable"`
	}
	if err := decodeCheckData(raw, &payload); err != nil {
		return slowCheckResult{}, err
	}
	if payload.Applicable == nil {
		return slowCheckResult{}, fmt.Errorf("image_stale data missing applicable")
	}
	if !*payload.Applicable {
		return slowCheckResult{covered: true}, nil
	}

	data := imageStaleData{Applicable: true, Images: payload.Images, Unavailable: payload.Unavailable}
	result := slowCheckResult{covered: len(data.Unavailable) == 0}
	for _, image := range data.Images {
		if !image.Stale {
			continue
		}
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckImageStale,
			Subject:  image.Reference,
			Severity: finding.SeverityWarning,
			Evidence: evidence(image),
		})
	}
	if len(data.Unavailable) != 0 {
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckImageStale,
			Subject:  finding.UnavailableSubject,
			Severity: finding.SeverityWarning,
			Evidence: evidence(map[string]any{"unavailable": data.Unavailable}),
		})
	}
	return result, nil
}

func evaluateImageCVE(hostID uuid.UUID, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable  *bool              `json:"applicable"`
		Images      []cveImage         `json:"images"`
		Unavailable []imageUnavailable `json:"unavailable"`
	}
	if err := decodeCheckData(raw, &payload); err != nil {
		return slowCheckResult{}, err
	}
	if payload.Applicable == nil {
		return slowCheckResult{}, fmt.Errorf("image_cve data missing applicable")
	}
	if !*payload.Applicable {
		return slowCheckResult{covered: true}, nil
	}

	data := imageCVEData{Applicable: true, Images: payload.Images, Unavailable: payload.Unavailable}
	result := slowCheckResult{covered: len(data.Unavailable) == 0}
	seen := map[string]struct{}{}
	for _, image := range data.Images {
		for _, vulnerability := range image.Vulnerabilities {
			subject := image.Digest + ":" + vulnerability.ID + ":" + vulnerability.Package
			if _, ok := seen[subject]; ok {
				continue
			}
			seen[subject] = struct{}{}

			normalized := normalizeSeverity(vulnerability.Severity)
			observationSeverity := finding.SeverityWarning
			if normalized == "critical" {
				observationSeverity = finding.SeverityCritical
			}
			result.observations = append(result.observations, finding.Observation{
				HostID:   hostID,
				Check:    finding.CheckImageCVE,
				Subject:  subject,
				Severity: observationSeverity,
				Evidence: evidence(map[string]any{
					"reference":     image.Reference,
					"digest":        image.Digest,
					"id":            vulnerability.ID,
					"package":       vulnerability.Package,
					"severity":      normalized,
					"fixed_version": vulnerability.FixedVersion,
				}),
			})
		}
	}
	if len(data.Unavailable) != 0 {
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckImageCVE,
			Subject:  finding.UnavailableSubject,
			Severity: finding.SeverityWarning,
			Evidence: evidence(map[string]any{"unavailable": data.Unavailable}),
		})
	}
	return result, nil
}

func evaluateBackup(hostID uuid.UUID, collectedAt time.Time, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable            *bool  `json:"applicable"`
		VMID                  int    `json:"vmid"`
		Node                  string `json:"node"`
		LastSuccessAt         string `json:"last_success_at"`
		ExpectedWithinSeconds int64  `json:"expected_within_seconds"`
	}
	if err := decodeCheckData(raw, &payload); err != nil {
		return slowCheckResult{}, err
	}
	if payload.Applicable == nil {
		return slowCheckResult{}, fmt.Errorf("proxmox_backup_stale data missing applicable")
	}
	if !*payload.Applicable {
		return slowCheckResult{covered: true}, nil
	}

	data := backupData{
		Applicable:            true,
		VMID:                  payload.VMID,
		Node:                  strings.TrimSpace(payload.Node),
		LastSuccessAt:         strings.TrimSpace(payload.LastSuccessAt),
		ExpectedWithinSeconds: payload.ExpectedWithinSeconds,
	}
	if data.VMID <= 0 {
		return slowCheckResult{}, fmt.Errorf("vmid must be greater than zero")
	}
	if data.Node == "" {
		return slowCheckResult{}, fmt.Errorf("node must not be empty")
	}
	if data.ExpectedWithinSeconds <= 0 {
		return slowCheckResult{}, fmt.Errorf("expected_within_seconds must be greater than zero")
	}

	result := slowCheckResult{covered: true}
	subject := fmt.Sprintf("vmid:%d", data.VMID)
	if data.LastSuccessAt == "" {
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckProxmoxBackupStale,
			Subject:  subject,
			Severity: finding.SeverityCritical,
			Evidence: evidence(map[string]any{
				"applicable":              data.Applicable,
				"vmid":                    data.VMID,
				"node":                    data.Node,
				"last_success_at":         data.LastSuccessAt,
				"expected_within_seconds": data.ExpectedWithinSeconds,
			}),
		})
		return result, nil
	}

	lastSuccessAt, err := time.Parse(time.RFC3339, data.LastSuccessAt)
	if err != nil {
		return slowCheckResult{}, fmt.Errorf("parse last_success_at: %w", err)
	}
	if collectedAt.Sub(lastSuccessAt) > time.Duration(data.ExpectedWithinSeconds)*time.Second {
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckProxmoxBackupStale,
			Subject:  subject,
			Severity: finding.SeverityWarning,
			Evidence: evidence(map[string]any{
				"applicable":              data.Applicable,
				"vmid":                    data.VMID,
				"node":                    data.Node,
				"last_success_at":         data.LastSuccessAt,
				"expected_within_seconds": data.ExpectedWithinSeconds,
			}),
		})
	}
	return result, nil
}

func evaluateStorage(hostID uuid.UUID, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable *bool `json:"applicable"`
		Datastores []struct {
			Node    string `json:"node"`
			Storage string `json:"storage"`
			Pct     *int   `json:"pct"`
		} `json:"datastores"`
	}
	if err := decodeCheckData(raw, &payload); err != nil {
		return slowCheckResult{}, err
	}
	if payload.Applicable == nil {
		return slowCheckResult{}, fmt.Errorf("proxmox_storage data missing applicable")
	}
	if !*payload.Applicable {
		return slowCheckResult{covered: true}, nil
	}

	data := storageData{Applicable: true, Datastores: make([]datastore, 0, len(payload.Datastores))}
	for _, item := range payload.Datastores {
		name := strings.TrimSpace(item.Storage)
		if name == "" {
			return slowCheckResult{}, fmt.Errorf("datastore storage must not be empty")
		}
		node := strings.TrimSpace(item.Node)
		if node == "" {
			return slowCheckResult{}, fmt.Errorf("datastore %q node must not be empty", name)
		}
		if item.Pct == nil || *item.Pct < 0 || *item.Pct > 100 {
			return slowCheckResult{}, fmt.Errorf("datastore %q has a percentage outside 0..100", name)
		}
		data.Datastores = append(data.Datastores, datastore{Node: node, Storage: name, Pct: *item.Pct})
	}

	result := slowCheckResult{covered: true}
	for _, item := range data.Datastores {
		if severity := pressureSeverity(item.Pct); severity != "" {
			result.observations = append(result.observations, finding.Observation{
				HostID:   hostID,
				Check:    finding.CheckProxmoxStorage,
				Subject:  item.Storage,
				Severity: severity,
				Evidence: evidence(item),
			})
		}
	}
	return result, nil
}

func evaluateZpool(hostID uuid.UUID, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable *bool `json:"applicable"`
		Pools      []struct {
			Pool        string `json:"pool"`
			Health      string `json:"health"`
			ScrubErrors *int   `json:"scrub_errors"`
		} `json:"pools"`
	}
	if err := decodeCheckData(raw, &payload); err != nil {
		return slowCheckResult{}, err
	}
	if payload.Applicable == nil {
		return slowCheckResult{}, fmt.Errorf("zpool_health data missing applicable")
	}
	if !*payload.Applicable {
		return slowCheckResult{covered: true}, nil
	}

	data := zpoolData{Applicable: true, Pools: make([]poolHealth, 0, len(payload.Pools))}
	for _, item := range payload.Pools {
		pool := strings.TrimSpace(item.Pool)
		health := strings.TrimSpace(item.Health)
		if pool == "" {
			return slowCheckResult{}, fmt.Errorf("zpool pool must not be empty")
		}
		if health == "" {
			return slowCheckResult{}, fmt.Errorf("zpool %q health must not be empty", pool)
		}
		if item.ScrubErrors == nil || *item.ScrubErrors < 0 {
			return slowCheckResult{}, fmt.Errorf("zpool %q scrub_errors must be zero or greater", pool)
		}
		data.Pools = append(data.Pools, poolHealth{Pool: pool, Health: health, ScrubErrors: *item.ScrubErrors})
	}

	result := slowCheckResult{covered: true}
	for _, item := range data.Pools {
		if !strings.EqualFold(item.Health, "ONLINE") {
			result.observations = append(result.observations, finding.Observation{
				HostID:   hostID,
				Check:    finding.CheckZpoolHealth,
				Subject:  item.Pool,
				Severity: finding.SeverityCritical,
				Evidence: evidence(item),
			})
		}
		if item.ScrubErrors > 0 {
			result.observations = append(result.observations, finding.Observation{
				HostID:   hostID,
				Check:    finding.CheckZpoolHealth,
				Subject:  item.Pool + ":scrub",
				Severity: finding.SeverityWarning,
				Evidence: evidence(item),
			})
		}
	}
	return result, nil
}

func normalizeSeverity(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "critical":
		return "critical"
	case "high":
		return "high"
	case "medium":
		return "medium"
	case "low":
		return "low"
	default:
		return "unknown"
	}
}
