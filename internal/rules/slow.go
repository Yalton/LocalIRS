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
	Appliance  string
}

type securityUpdate struct {
	Name     string `json:"name"`
	Severity string `json:"severity"`
	Source   string `json:"source"`
}

type securityUpdatesData struct {
	Applicable     bool
	Updates        []securityUpdate
	PackageManager string
}

// knownAppliances and knownPackageManagers bound the optional hints the
// collectors report; any other value is dropped rather than passed on.
var (
	knownAppliances      = map[string]bool{"truenas_scale": true, "truenas_core": true, "proxmox_ve": true, "none": true}
	knownPackageManagers = map[string]bool{"apt": true, "dnf": true}
)

func knownHint(value string, known map[string]bool) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if known[value] {
		return value
	}
	return ""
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
	Digest    string `json:"digest,omitempty"`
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

// cveImage is one scanned image. Capped is set when Trivy found more than
// the helper's cap and only the most severe were kept; Total is then the
// full count.
type cveImage struct {
	Reference       string               `json:"reference"`
	Digest          string               `json:"digest"`
	Vulnerabilities []imageVulnerability `json:"vulnerabilities"`
	Capped          bool                 `json:"capped,omitempty"`
	Total           int                  `json:"total,omitempty"`
}

type imageCVEData struct {
	Applicable  bool
	Images      []cveImage
	Unavailable []imageUnavailable
}

type staleImagePayload struct {
	Reference    *string `json:"reference"`
	LocalDigest  *string `json:"local_digest"`
	RemoteDigest *string `json:"remote_digest"`
	Stale        *bool   `json:"stale"`
}

type imageVulnerabilityPayload struct {
	ID           *string `json:"id"`
	Package      *string `json:"package"`
	Severity     *string `json:"severity"`
	FixedVersion *string `json:"fixed_version"`
}

type cveImagePayload struct {
	Reference       *string                      `json:"reference"`
	Digest          *string                      `json:"digest"`
	Vulnerabilities *[]imageVulnerabilityPayload `json:"vulnerabilities"`
	Capped          *bool                        `json:"capped"`
	Total           *int                         `json:"total"`
}

type backupData struct {
	Applicable            bool
	VMID                  int
	Node                  string
	LastSuccessAt         string
	ExpectedWithinSeconds int64
	// Source is "alternate" when the guest is left out of vzdump on purpose
	// and another backup covers it: its last success is the mtime of
	// MarkerPath on MarkerHost (localirs-grj). Empty means vzdump.
	Source     string
	MarkerHost string
	MarkerPath string
	Reason     string
}

func (d backupData) evidence() json.RawMessage {
	fields := map[string]any{
		"applicable":              d.Applicable,
		"vmid":                    d.VMID,
		"node":                    d.Node,
		"last_success_at":         d.LastSuccessAt,
		"expected_within_seconds": d.ExpectedWithinSeconds,
	}
	if d.Source != "" {
		fields["source"] = d.Source
		fields["marker_host"] = d.MarkerHost
		fields["marker_path"] = d.MarkerPath
		fields["reason"] = d.Reason
	}
	return evidence(fields)
}

type datastore struct {
	Node    string `json:"node"`
	Storage string `json:"storage"`
	Pct     int    `json:"pct"`
}

type storageUnavailable struct {
	Check   string `json:"check,omitempty"`
	Node    string `json:"node,omitempty"`
	Storage string `json:"storage,omitempty"`
	Reason  string `json:"reason"`
}

type storageData struct {
	Applicable  bool
	Datastores  []datastore
	Unavailable []storageUnavailable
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
	keepPrefixes []string
}

const maxBackupWindowSeconds = int64(1<<63-1) / int64(time.Second)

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
				batch.Coverage = append(batch.Coverage, finding.Coverage{HostID: item.Host.ID, Check: checkName, KeepPrefixes: result.keepPrefixes})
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
		Appliance  string `json:"appliance"`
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
		Appliance:  knownHint(payload.Appliance, knownAppliances),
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
			Evidence: evidence(osEOLEvidence(data)),
		})
	case eolAt.Sub(collectedAt) <= 90*24*time.Hour:
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckOSEOL,
			Subject:  subject,
			Severity: finding.SeverityWarning,
			Evidence: evidence(osEOLEvidence(data)),
		})
	}
	return result, nil
}

func osEOLEvidence(data osEOLData) map[string]any {
	fields := map[string]any{"applicable": data.Applicable, "os_id": data.OSID, "version_id": data.VersionID, "eol": data.EOL}
	if data.Appliance != "" {
		fields["appliance"] = data.Appliance
	}
	return fields
}

func evaluateSecurityUpdates(hostID uuid.UUID, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable     *bool             `json:"applicable"`
		Updates        *[]securityUpdate `json:"updates"`
		PackageManager string            `json:"package_manager"`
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
	if payload.Updates == nil {
		return slowCheckResult{}, fmt.Errorf("security_updates data missing updates")
	}

	data := securityUpdatesData{Applicable: true, Updates: make([]securityUpdate, 0, len(*payload.Updates)), PackageManager: knownHint(payload.PackageManager, knownPackageManagers)}
	for index, update := range *payload.Updates {
		update.Name = strings.TrimSpace(update.Name)
		update.Severity = strings.TrimSpace(update.Severity)
		update.Source = strings.TrimSpace(update.Source)
		if update.Name == "" {
			return slowCheckResult{}, fmt.Errorf("security update %d missing name", index)
		}
		if update.Severity == "" {
			return slowCheckResult{}, fmt.Errorf("security update %d missing severity", index)
		}
		if update.Source == "" {
			return slowCheckResult{}, fmt.Errorf("security update %d missing source", index)
		}
		data.Updates = append(data.Updates, update)
	}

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
			Evidence: evidence(securityUpdatesEvidence(severity, len(updates), kept, truncated, data.PackageManager)),
		})
	}
	return result, nil
}

func securityUpdatesEvidence(severity string, count int, kept []securityUpdate, truncated bool, packageManager string) map[string]any {
	fields := map[string]any{
		"severity":  severity,
		"count":     count,
		"updates":   kept,
		"truncated": truncated,
	}
	if packageManager != "" {
		fields["package_manager"] = packageManager
	}
	return fields
}

func evaluateRebootRequired(hostID uuid.UUID, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable *bool     `json:"applicable"`
		Required   *bool     `json:"required"`
		Reasons    *[]string `json:"reasons"`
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
	if payload.Required == nil {
		return slowCheckResult{}, fmt.Errorf("reboot_required data missing required")
	}
	if payload.Reasons == nil {
		return slowCheckResult{}, fmt.Errorf("reboot_required data missing reasons")
	}

	data := rebootRequiredData{Applicable: true, Required: *payload.Required, Reasons: *payload.Reasons}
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
		Applicable  *bool                `json:"applicable"`
		Images      *[]staleImagePayload `json:"images"`
		Unavailable *[]imageUnavailable  `json:"unavailable"`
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
	if payload.Images == nil {
		return slowCheckResult{}, fmt.Errorf("image_stale data missing images")
	}
	if payload.Unavailable == nil {
		return slowCheckResult{}, fmt.Errorf("image_stale data missing unavailable")
	}
	images, err := normalizeStaleImages(*payload.Images)
	if err != nil {
		return slowCheckResult{}, err
	}
	unavailableImages, err := normalizeImageUnavailable(*payload.Unavailable)
	if err != nil {
		return slowCheckResult{}, err
	}

	data := imageStaleData{Applicable: true, Images: images, Unavailable: unavailableImages}
	result := slowCheckResult{covered: len(data.Unavailable) == 0}
	// Containers on one tag can run different digests, so a reference can
	// appear more than once. The subject is the reference: it is reported
	// once, from its first stale digest.
	reported := map[string]struct{}{}
	for _, image := range data.Images {
		if !image.Stale {
			continue
		}
		if _, ok := reported[image.Reference]; ok {
			continue
		}
		reported[image.Reference] = struct{}{}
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
		Applicable  *bool               `json:"applicable"`
		Images      *[]cveImagePayload  `json:"images"`
		Unavailable *[]imageUnavailable `json:"unavailable"`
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
	if payload.Images == nil {
		return slowCheckResult{}, fmt.Errorf("image_cve data missing images")
	}
	if payload.Unavailable == nil {
		return slowCheckResult{}, fmt.Errorf("image_cve data missing unavailable")
	}
	images, err := normalizeCVEImages(*payload.Images)
	if err != nil {
		return slowCheckResult{}, err
	}
	unavailableImages, err := normalizeImageUnavailable(*payload.Unavailable)
	if err != nil {
		return slowCheckResult{}, err
	}

	data := imageCVEData{Applicable: true, Images: images, Unavailable: unavailableImages}
	// Coverage is per image: an image that could not be scanned keeps its own
	// open finding (subject is its digest, or starts with it for the older
	// one-per-CVE findings), and every other image's
	// unobserved findings still resolve. An unavailable entry without a digest
	// cannot be matched to its findings, so it withholds the whole host.
	result := slowCheckResult{covered: true}
	for _, item := range data.Unavailable {
		if item.Digest == "" {
			result.covered, result.keepPrefixes = false, nil
			break
		}
		result.keepPrefixes = append(result.keepPrefixes, item.Digest)
	}
	// One finding per image: its subject is the digest and its evidence lists
	// the CVEs, so the operator sees one thing to update or rebuild, not one
	// row per CVE. An image with no reported CVEs has no finding, and its
	// earlier one resolves.
	seen := map[string]struct{}{}
	for _, image := range data.Images {
		if _, ok := seen[image.Digest]; ok || len(image.Vulnerabilities) == 0 {
			continue
		}
		seen[image.Digest] = struct{}{}

		listed := make([]map[string]any, 0, len(image.Vulnerabilities))
		listedKeys := map[string]struct{}{}
		critical, high := 0, 0
		for _, vulnerability := range image.Vulnerabilities {
			key := vulnerability.ID + ":" + vulnerability.Package
			if _, ok := listedKeys[key]; ok {
				continue
			}
			listedKeys[key] = struct{}{}
			normalized := normalizeSeverity(vulnerability.Severity)
			switch normalized {
			case "critical":
				critical++
			case "high":
				high++
			}
			listed = append(listed, map[string]any{
				"id":            vulnerability.ID,
				"package":       vulnerability.Package,
				"severity":      normalized,
				"fixed_version": vulnerability.FixedVersion,
			})
		}
		observationSeverity := finding.SeverityWarning
		if critical > 0 {
			observationSeverity = finding.SeverityCritical
		}
		fields := map[string]any{
			"reference":       image.Reference,
			"digest":          image.Digest,
			"critical":        critical,
			"high":            high,
			"vulnerabilities": listed,
		}
		if image.Capped {
			fields["capped"] = true
			fields["total"] = image.Total
		}
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckImageCVE,
			Subject:  image.Digest,
			Severity: observationSeverity,
			Evidence: evidence(fields),
		})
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

func normalizeStaleImages(payload []staleImagePayload) ([]staleImage, error) {
	images := make([]staleImage, 0, len(payload))
	for index, item := range payload {
		if item.Reference == nil || strings.TrimSpace(*item.Reference) == "" {
			return nil, fmt.Errorf("image_stale image %d missing reference", index)
		}
		if item.LocalDigest == nil || strings.TrimSpace(*item.LocalDigest) == "" {
			return nil, fmt.Errorf("image_stale image %d missing local_digest", index)
		}
		if item.RemoteDigest == nil || strings.TrimSpace(*item.RemoteDigest) == "" {
			return nil, fmt.Errorf("image_stale image %d missing remote_digest", index)
		}
		if item.Stale == nil {
			return nil, fmt.Errorf("image_stale image %d missing stale", index)
		}
		images = append(images, staleImage{
			Reference:    strings.TrimSpace(*item.Reference),
			LocalDigest:  strings.TrimSpace(*item.LocalDigest),
			RemoteDigest: strings.TrimSpace(*item.RemoteDigest),
			Stale:        *item.Stale,
		})
	}
	return images, nil
}

func normalizeCVEImages(payload []cveImagePayload) ([]cveImage, error) {
	images := make([]cveImage, 0, len(payload))
	for imageIndex, item := range payload {
		if item.Reference == nil || strings.TrimSpace(*item.Reference) == "" {
			return nil, fmt.Errorf("image_cve image %d missing reference", imageIndex)
		}
		if item.Digest == nil || strings.TrimSpace(*item.Digest) == "" {
			return nil, fmt.Errorf("image_cve image %d missing digest", imageIndex)
		}
		if item.Vulnerabilities == nil {
			return nil, fmt.Errorf("image_cve image %d missing vulnerabilities", imageIndex)
		}

		vulnerabilities := make([]imageVulnerability, 0, len(*item.Vulnerabilities))
		for vulnerabilityIndex, vulnerability := range *item.Vulnerabilities {
			if vulnerability.ID == nil || strings.TrimSpace(*vulnerability.ID) == "" {
				return nil, fmt.Errorf("image_cve image %d vulnerability %d missing id", imageIndex, vulnerabilityIndex)
			}
			if vulnerability.Package == nil || strings.TrimSpace(*vulnerability.Package) == "" {
				return nil, fmt.Errorf("image_cve image %d vulnerability %d missing package", imageIndex, vulnerabilityIndex)
			}
			if vulnerability.Severity == nil || strings.TrimSpace(*vulnerability.Severity) == "" {
				return nil, fmt.Errorf("image_cve image %d vulnerability %d missing severity", imageIndex, vulnerabilityIndex)
			}

			fixedVersion := ""
			if vulnerability.FixedVersion != nil {
				fixedVersion = strings.TrimSpace(*vulnerability.FixedVersion)
			}
			vulnerabilities = append(vulnerabilities, imageVulnerability{
				ID:           strings.TrimSpace(*vulnerability.ID),
				Package:      strings.TrimSpace(*vulnerability.Package),
				Severity:     strings.TrimSpace(*vulnerability.Severity),
				FixedVersion: fixedVersion,
			})
		}
		image := cveImage{
			Reference:       strings.TrimSpace(*item.Reference),
			Digest:          strings.TrimSpace(*item.Digest),
			Vulnerabilities: vulnerabilities,
		}
		if item.Capped != nil && *item.Capped {
			if item.Total == nil || *item.Total < len(vulnerabilities) {
				return nil, fmt.Errorf("image_cve image %d is capped without a total of at least its vulnerability count", imageIndex)
			}
			image.Capped = true
			image.Total = *item.Total
		}
		images = append(images, image)
	}
	return images, nil
}

func normalizeImageUnavailable(payload []imageUnavailable) ([]imageUnavailable, error) {
	unavailable := make([]imageUnavailable, 0, len(payload))
	for index, item := range payload {
		item.Reference = strings.TrimSpace(item.Reference)
		item.Digest = strings.TrimSpace(item.Digest)
		item.Reason = strings.TrimSpace(item.Reason)
		if item.Reference == "" {
			return nil, fmt.Errorf("image unavailable entry %d missing reference", index)
		}
		if item.Reason == "" {
			return nil, fmt.Errorf("image unavailable entry %d missing reason", index)
		}
		unavailable = append(unavailable, item)
	}
	return unavailable, nil
}

func evaluateBackup(hostID uuid.UUID, collectedAt time.Time, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable            *bool   `json:"applicable"`
		VMID                  int     `json:"vmid"`
		Node                  string  `json:"node"`
		LastSuccessAt         *string `json:"last_success_at"`
		ExpectedWithinSeconds int64   `json:"expected_within_seconds"`
		Source                string  `json:"source"`
		MarkerHost            string  `json:"marker_host"`
		MarkerPath            string  `json:"marker_path"`
		Reason                string  `json:"reason"`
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
	if payload.LastSuccessAt == nil {
		return slowCheckResult{}, fmt.Errorf("proxmox_backup_stale data missing last_success_at")
	}

	data := backupData{
		Applicable:            true,
		VMID:                  payload.VMID,
		Node:                  strings.TrimSpace(payload.Node),
		LastSuccessAt:         strings.TrimSpace(*payload.LastSuccessAt),
		ExpectedWithinSeconds: payload.ExpectedWithinSeconds,
		Source:                strings.TrimSpace(payload.Source),
		MarkerHost:            strings.TrimSpace(payload.MarkerHost),
		MarkerPath:            strings.TrimSpace(payload.MarkerPath),
		Reason:                strings.TrimSpace(payload.Reason),
	}
	if data.VMID <= 0 {
		return slowCheckResult{}, fmt.Errorf("vmid must be greater than zero")
	}
	switch data.Source {
	case "":
		if data.Node == "" {
			return slowCheckResult{}, fmt.Errorf("node must not be empty")
		}
	case "alternate":
		if data.MarkerHost == "" || data.MarkerPath == "" {
			return slowCheckResult{}, fmt.Errorf("alternate backup needs marker_host and marker_path")
		}
	default:
		return slowCheckResult{}, fmt.Errorf("unknown backup source %q", data.Source)
	}
	if data.ExpectedWithinSeconds <= 0 {
		return slowCheckResult{}, fmt.Errorf("expected_within_seconds must be greater than zero")
	}
	if data.ExpectedWithinSeconds > maxBackupWindowSeconds {
		return slowCheckResult{}, fmt.Errorf("expected_within_seconds is too large")
	}

	result := slowCheckResult{covered: true}
	subject := fmt.Sprintf("vmid:%d", data.VMID)
	if data.LastSuccessAt == "" {
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckProxmoxBackupStale,
			Subject:  subject,
			Severity: finding.SeverityCritical,
			Evidence: data.evidence(),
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
			Evidence: data.evidence(),
		})
	}
	return result, nil
}

func evaluateStorage(hostID uuid.UUID, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable *bool `json:"applicable"`
		Datastores *[]struct {
			Node    string `json:"node"`
			Storage string `json:"storage"`
			Pct     *int   `json:"pct"`
		} `json:"datastores"`
		Unavailable *[]storageUnavailable `json:"unavailable"`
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
	if payload.Datastores == nil {
		return slowCheckResult{}, fmt.Errorf("proxmox_storage data missing datastores")
	}

	unavailableDatastores, err := normalizeStorageUnavailable(payload.Unavailable)
	if err != nil {
		return slowCheckResult{}, err
	}

	data := storageData{
		Applicable:  true,
		Datastores:  make([]datastore, 0, len(*payload.Datastores)),
		Unavailable: unavailableDatastores,
	}
	for _, item := range *payload.Datastores {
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

	result := slowCheckResult{covered: len(data.Unavailable) == 0}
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
	if len(data.Unavailable) != 0 {
		result.observations = append(result.observations, finding.Observation{
			HostID:   hostID,
			Check:    finding.CheckProxmoxStorage,
			Subject:  finding.UnavailableSubject,
			Severity: finding.SeverityWarning,
			Evidence: evidence(map[string]any{"unavailable": data.Unavailable}),
		})
	}
	return result, nil
}

func normalizeStorageUnavailable(payload *[]storageUnavailable) ([]storageUnavailable, error) {
	if payload == nil {
		return nil, nil
	}

	unavailable := make([]storageUnavailable, 0, len(*payload))
	for index, item := range *payload {
		item.Check = strings.TrimSpace(item.Check)
		item.Node = strings.TrimSpace(item.Node)
		item.Storage = strings.TrimSpace(item.Storage)
		item.Reason = strings.TrimSpace(item.Reason)
		if item.Reason == "" {
			return nil, fmt.Errorf("storage unavailable entry %d missing reason", index)
		}
		if item.Check == "" && item.Node == "" && item.Storage == "" {
			return nil, fmt.Errorf("storage unavailable entry %d missing location", index)
		}
		unavailable = append(unavailable, item)
	}
	return unavailable, nil
}

func evaluateZpool(hostID uuid.UUID, raw json.RawMessage) (slowCheckResult, error) {
	var payload struct {
		Applicable *bool `json:"applicable"`
		Pools      *[]struct {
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
	if payload.Pools == nil {
		return slowCheckResult{}, fmt.Errorf("zpool_health data missing pools")
	}

	data := zpoolData{Applicable: true, Pools: make([]poolHealth, 0, len(*payload.Pools))}
	for _, item := range *payload.Pools {
		pool := strings.TrimSpace(item.Pool)
		health := item.Health
		normalizedHealth := strings.TrimSpace(health)
		if pool == "" {
			return slowCheckResult{}, fmt.Errorf("zpool pool must not be empty")
		}
		if normalizedHealth == "" {
			return slowCheckResult{}, fmt.Errorf("zpool %q health must not be empty", pool)
		}
		if item.ScrubErrors == nil || *item.ScrubErrors < 0 {
			return slowCheckResult{}, fmt.Errorf("zpool %q scrub_errors must be zero or greater", pool)
		}
		data.Pools = append(data.Pools, poolHealth{Pool: pool, Health: health, ScrubErrors: *item.ScrubErrors})
	}

	result := slowCheckResult{covered: true}
	for _, item := range data.Pools {
		if item.Health != "ONLINE" {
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
