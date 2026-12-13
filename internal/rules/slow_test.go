package rules

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
)

var slowCollectedAt = time.Date(2026, time.August, 30, 0, 0, 0, 0, time.UTC)

var slowCheckNames = []string{
	finding.CheckOSEOL,
	finding.CheckSecurityUpdates,
	finding.CheckRebootRequired,
	finding.CheckImageStale,
	finding.CheckImageCVE,
	finding.CheckProxmoxBackupStale,
	finding.CheckProxmoxStorage,
	finding.CheckZpoolHealth,
}

type expectedSlowObservation struct {
	hostID   uuid.UUID
	check    string
	subject  string
	severity string
	evidence string
}

func TestEvaluateSlowHealthyBoundaryAndFindingPayloads(t *testing.T) {
	healthyHostID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	eol90HostID := uuid.MustParse("10000000-0000-0000-0000-000000000090")
	eol91HostID := uuid.MustParse("10000000-0000-0000-0000-000000000091")
	eolNowHostID := uuid.MustParse("10000000-0000-0000-0000-000000000092")
	storageHostID := uuid.MustParse("10000000-0000-0000-0000-000000000093")
	findingHostID := uuid.MustParse("10000000-0000-0000-0000-000000000101")
	noBackupHostID := uuid.MustParse("10000000-0000-0000-0000-000000000102")
	scrubHostID := uuid.MustParse("10000000-0000-0000-0000-000000000103")

	tests := []struct {
		name         string
		input        finding.Input
		wantObs      []expectedSlowObservation
		wantCoverage []string
	}{
		{
			name: "healthy applicable checks provide full slow coverage without findings",
			input: slowInput(
				slowCollectedAt,
				reachableHost(healthyHostID, "healthybox", healthySlowChecks("debian", "12", "2028-06-10")),
			),
			wantCoverage: slowCoveragePairs(healthyHostID),
		},
		{
			name: "documented eol and storage boundaries produce only the threshold findings",
			input: slowInput(
				slowCollectedAt,
				reachableHost(eol90HostID, "eol90box", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckOSEOL, check(finding.StatusOK, `{"applicable":true,"os_id":"debian","version_id":"12","eol":"2026-11-28"}`, ""),
				)),
				reachableHost(eol91HostID, "eol91box", withSlowChecks(
					healthySlowChecks("ubuntu", "24.04", "2028-04-25"),
					finding.CheckOSEOL, check(finding.StatusOK, `{"applicable":true,"os_id":"ubuntu","version_id":"24.04","eol":"2026-11-29"}`, ""),
				)),
				reachableHost(eolNowHostID, "eolnowbox", withSlowChecks(
					healthySlowChecks("centos", "7", "2027-06-30"),
					finding.CheckOSEOL, check(finding.StatusOK, `{"applicable":true,"os_id":"centos","version_id":"7","eol":"2026-08-30"}`, ""),
				)),
				reachableHost(storageHostID, "storagebox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckProxmoxStorage, check(finding.StatusOK, `{"applicable":true,"datastores":[{"node":"pve1","storage":"store-84","pct":84},{"node":"pve1","storage":"store-85","pct":85},{"node":"pve1","storage":"store-91","pct":91},{"node":"pve1","storage":"store-92","pct":92},{"node":"pve1","storage":"store-100","pct":100}]}`, ""),
				)),
			),
			wantObs: []expectedSlowObservation{
				{hostID: eol90HostID, check: finding.CheckOSEOL, subject: "debian:12", severity: finding.SeverityWarning, evidence: `{"applicable":true,"os_id":"debian","version_id":"12","eol":"2026-11-28"}`},
				{hostID: eolNowHostID, check: finding.CheckOSEOL, subject: "centos:7", severity: finding.SeverityCritical, evidence: `{"applicable":true,"os_id":"centos","version_id":"7","eol":"2026-08-30"}`},
				{hostID: storageHostID, check: finding.CheckProxmoxStorage, subject: "store-85", severity: finding.SeverityWarning, evidence: `{"node":"pve1","storage":"store-85","pct":85}`},
				{hostID: storageHostID, check: finding.CheckProxmoxStorage, subject: "store-91", severity: finding.SeverityWarning, evidence: `{"node":"pve1","storage":"store-91","pct":91}`},
				{hostID: storageHostID, check: finding.CheckProxmoxStorage, subject: "store-92", severity: finding.SeverityCritical, evidence: `{"node":"pve1","storage":"store-92","pct":92}`},
				{hostID: storageHostID, check: finding.CheckProxmoxStorage, subject: "store-100", severity: finding.SeverityCritical, evidence: `{"node":"pve1","storage":"store-100","pct":100}`},
			},
			wantCoverage: append(append(append([]string{}, slowCoveragePairs(eol90HostID)...), slowCoveragePairs(eol91HostID)...), append(slowCoveragePairs(eolNowHostID), slowCoveragePairs(storageHostID)...)...),
		},
		{
			name: "finding payloads emit one observation per documented slow rule subject",
			input: slowInput(
				slowCollectedAt,
				reachableHost(findingHostID, "problembox", withSlowChecks(
					healthySlowChecks("debian", "10", "2028-06-10"),
					finding.CheckOSEOL, check(finding.StatusOK, `{"applicable":true,"os_id":"debian","version_id":"10","eol":"2026-08-01"}`, ""),
					finding.CheckSecurityUpdates, check(finding.StatusOK, `{"applicable":true,"updates":[{"name":"openssl","severity":"critical","source":"debian-security"},{"name":"sudo","severity":"high","source":"debian-security"},{"name":"curl","severity":"high","source":"debian-security"},{"name":"libxml2","severity":"low","source":"debian-security"},{"name":"vendor-agent","severity":"unknown","source":"vendor-security"}]}`, ""),
					finding.CheckRebootRequired, check(finding.StatusOK, `{"applicable":true,"required":true,"reasons":["kernel"]}`, ""),
					finding.CheckImageStale, check(finding.StatusOK, `{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","remote_digest":"sha256:222","stale":true},{"reference":"ghcr.io/example/db:latest","local_digest":"sha256:333","remote_digest":"sha256:333","stale":false}],"unavailable":[]}`, ""),
					finding.CheckImageCVE, check(finding.StatusOK, `{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","vulnerabilities":[{"id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"},{"id":"CVE-2099-0002","package":"glibc","severity":"medium","fixed_version":"2.99"},{"id":"CVE-2099-0003","package":"zlib","severity":"low","fixed_version":"1.3.1"},{"id":"CVE-2099-0004","package":"libfoo","severity":"unknown","fixed_version":"2.0.0"}]}],"unavailable":[]}`, ""),
					finding.CheckProxmoxBackupStale, check(finding.StatusOK, `{"applicable":true,"vmid":303,"node":"pve1","last_success_at":"2026-08-28T00:00:00Z","expected_within_seconds":86400}`, ""),
					finding.CheckProxmoxStorage, check(finding.StatusOK, `{"applicable":true,"datastores":[{"node":"pve1","storage":"local-lvm","pct":95}]}`, ""),
					finding.CheckZpoolHealth, check(finding.StatusOK, `{"applicable":true,"pools":[{"pool":"tank","health":"DEGRADED","scrub_errors":3}]}`, ""),
				)),
				reachableHost(noBackupHostID, "nobackupbox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckProxmoxBackupStale, check(finding.StatusOK, `{"applicable":true,"vmid":404,"node":"pve2","last_success_at":"","expected_within_seconds":86400}`, ""),
				)),
				reachableHost(scrubHostID, "scrubbox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckZpoolHealth, check(finding.StatusOK, `{"applicable":true,"pools":[{"pool":"tank-online","health":"ONLINE","scrub_errors":2}]}`, ""),
				)),
			),
			wantObs: []expectedSlowObservation{
				{hostID: findingHostID, check: finding.CheckOSEOL, subject: "debian:10", severity: finding.SeverityCritical, evidence: `{"applicable":true,"os_id":"debian","version_id":"10","eol":"2026-08-01"}`},
				{hostID: findingHostID, check: finding.CheckSecurityUpdates, subject: "critical", severity: finding.SeverityCritical, evidence: `{"severity":"critical","count":1,"updates":[{"name":"openssl","severity":"critical","source":"debian-security"}],"truncated":false}`},
				{hostID: findingHostID, check: finding.CheckSecurityUpdates, subject: "high", severity: finding.SeverityWarning, evidence: `{"severity":"high","count":2,"updates":[{"name":"sudo","severity":"high","source":"debian-security"},{"name":"curl","severity":"high","source":"debian-security"}],"truncated":false}`},
				{hostID: findingHostID, check: finding.CheckSecurityUpdates, subject: "low", severity: finding.SeverityWarning, evidence: `{"severity":"low","count":1,"updates":[{"name":"libxml2","severity":"low","source":"debian-security"}],"truncated":false}`},
				{hostID: findingHostID, check: finding.CheckSecurityUpdates, subject: "unknown", severity: finding.SeverityWarning, evidence: `{"severity":"unknown","count":1,"updates":[{"name":"vendor-agent","severity":"unknown","source":"vendor-security"}],"truncated":false}`},
				{hostID: findingHostID, check: finding.CheckRebootRequired, subject: "reboot", severity: finding.SeverityWarning, evidence: `{"applicable":true,"required":true,"reasons":["kernel"]}`},
				{hostID: findingHostID, check: finding.CheckImageStale, subject: "ghcr.io/example/app:latest", severity: finding.SeverityWarning, evidence: `{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","remote_digest":"sha256:222","stale":true}`},
				{hostID: findingHostID, check: finding.CheckImageCVE, subject: "sha256:111", severity: finding.SeverityCritical, evidence: `{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","critical":1,"high":0,"vulnerabilities":[{"id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"},{"id":"CVE-2099-0002","package":"glibc","severity":"medium","fixed_version":"2.99"},{"id":"CVE-2099-0003","package":"zlib","severity":"low","fixed_version":"1.3.1"},{"id":"CVE-2099-0004","package":"libfoo","severity":"unknown","fixed_version":"2.0.0"}]}`},
				{hostID: findingHostID, check: finding.CheckProxmoxBackupStale, subject: "vmid:303", severity: finding.SeverityWarning, evidence: `{"applicable":true,"vmid":303,"node":"pve1","last_success_at":"2026-08-28T00:00:00Z","expected_within_seconds":86400}`},
				{hostID: findingHostID, check: finding.CheckProxmoxStorage, subject: "local-lvm", severity: finding.SeverityCritical, evidence: `{"node":"pve1","storage":"local-lvm","pct":95}`},
				{hostID: findingHostID, check: finding.CheckZpoolHealth, subject: "tank", severity: finding.SeverityCritical, evidence: `{"pool":"tank","health":"DEGRADED","scrub_errors":3}`},
				{hostID: findingHostID, check: finding.CheckZpoolHealth, subject: "tank:scrub", severity: finding.SeverityWarning, evidence: `{"pool":"tank","health":"DEGRADED","scrub_errors":3}`},
				{hostID: noBackupHostID, check: finding.CheckProxmoxBackupStale, subject: "vmid:404", severity: finding.SeverityCritical, evidence: `{"applicable":true,"vmid":404,"node":"pve2","last_success_at":"","expected_within_seconds":86400}`},
				{hostID: scrubHostID, check: finding.CheckZpoolHealth, subject: "tank-online:scrub", severity: finding.SeverityWarning, evidence: `{"pool":"tank-online","health":"ONLINE","scrub_errors":2}`},
			},
			wantCoverage: slowCoveragePairs(findingHostID, noBackupHostID, scrubHostID),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			batch := EvaluateSlow(tc.input)
			assertSlowObservations(t, batch, tc.wantObs)
			assertSlowCoverage(t, batch, tc.wantCoverage)
			if len(batch.ContainerStates) != 0 {
				t.Fatalf("slow evaluation must not emit container restart state: %#v", batch.ContainerStates)
			}
		})
	}
}

func TestEvaluateSlowUnreachableHostProducesEmptyBatch(t *testing.T) {
	hostID := uuid.MustParse("11000000-0000-0000-0000-000000000001")
	unreachable := reachableHost(hostID, "offlinebox", nil)
	unreachable.Present = false
	unreachable.Reachable = false

	batch := EvaluateSlow(slowInput(slowCollectedAt, unreachable))
	if len(batch.Observations) != 0 || len(batch.Coverage) != 0 || len(batch.ContainerStates) != 0 {
		t.Fatalf("unreachable slow host must produce an empty batch: %#v", batch)
	}
	for _, observation := range batch.Observations {
		if observation.Check == finding.CheckHostUnreachable {
			t.Fatalf("slow evaluator must not emit host_unreachable: %#v", observation)
		}
	}
}

func TestEvaluateSlowBackupStalenessUsesStrictlyGreaterThanWindow(t *testing.T) {
	exactHostID := uuid.MustParse("11000000-0000-0000-0000-000000000002")
	beyondHostID := uuid.MustParse("11000000-0000-0000-0000-000000000003")

	batch := EvaluateSlow(slowInput(
		slowCollectedAt,
		reachableHost(exactHostID, "backup-exact", withSlowChecks(
			healthySlowChecks("debian", "12", "2028-06-10"),
			finding.CheckProxmoxBackupStale, check(finding.StatusOK, `{"applicable":true,"vmid":501,"node":"pve1","last_success_at":"2026-08-29T00:00:00Z","expected_within_seconds":86400}`, ""),
		)),
		reachableHost(beyondHostID, "backup-beyond", withSlowChecks(
			healthySlowChecks("debian", "12", "2028-06-10"),
			finding.CheckProxmoxBackupStale, check(finding.StatusOK, `{"applicable":true,"vmid":502,"node":"pve1","last_success_at":"2026-08-28T23:59:59Z","expected_within_seconds":86400}`, ""),
		)),
	))

	assertSlowObservations(t, batch, []expectedSlowObservation{
		{hostID: beyondHostID, check: finding.CheckProxmoxBackupStale, subject: "vmid:502", severity: finding.SeverityWarning, evidence: `{"applicable":true,"vmid":502,"node":"pve1","last_success_at":"2026-08-28T23:59:59Z","expected_within_seconds":86400}`},
	})
	assertSlowCoverage(t, batch, slowCoveragePairs(exactHostID, beyondHostID))
}

func TestEvaluateSlowZpoolHealthRequiresExactOnline(t *testing.T) {
	tests := []struct {
		name         string
		health       string
		wantCritical bool
	}{
		{name: "exact ONLINE is healthy", health: "ONLINE"},
		{name: "leading whitespace is critical", health: " ONLINE", wantCritical: true},
		{name: "trailing whitespace is critical", health: "ONLINE ", wantCritical: true},
	}

	for index, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hostID := uuid.MustParse(fmt.Sprintf("11000000-0000-0000-0000-%012d", index+4))
			raw := fmt.Sprintf(`{"applicable":true,"pools":[{"pool":"tank","health":%q,"scrub_errors":0}]}`, tc.health)
			batch := EvaluateSlow(slowInput(
				slowCollectedAt,
				reachableHost(hostID, "zfslowerbox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckZpoolHealth, check(finding.StatusOK, raw, ""),
				)),
			))

			var want []expectedSlowObservation
			if tc.wantCritical {
				want = []expectedSlowObservation{{
					hostID:   hostID,
					check:    finding.CheckZpoolHealth,
					subject:  "tank",
					severity: finding.SeverityCritical,
					evidence: fmt.Sprintf(`{"pool":"tank","health":%q,"scrub_errors":0}`, tc.health),
				}}
			}
			assertSlowObservations(t, batch, want)
			assertSlowCoverage(t, batch, slowCoveragePairs(hostID))
		})
	}
}

func TestEvaluateSlowMalformedBlindSpotsAndApplicability(t *testing.T) {
	blindspotHostID := uuid.MustParse("20000000-0000-0000-0000-000000000001")
	malformedHostID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	missingDateHostID := uuid.MustParse("20000000-0000-0000-0000-000000000003")
	badStorageHostID := uuid.MustParse("20000000-0000-0000-0000-000000000004")
	badBackupHostID := uuid.MustParse("20000000-0000-0000-0000-000000000005")
	imageHostID := uuid.MustParse("20000000-0000-0000-0000-000000000006")
	applicableFalseBackupHostID := uuid.MustParse("20000000-0000-0000-0000-000000000007")

	tests := []struct {
		name         string
		input        finding.Input
		wantObs      []expectedSlowObservation
		wantCoverage []string
	}{
		{
			name: "missing checks unavailable reasons and non applicable checks withhold only blind spots",
			input: slowInput(
				slowCollectedAt,
				reachableHost(blindspotHostID, "blindspotbox", map[string]finding.CheckInput{
					finding.CheckOSEOL:           check(finding.StatusOK, `{"applicable":true,"os_id":"debian","version_id":"12","eol":"2028-06-10"}`, ""),
					finding.CheckSecurityUpdates: check(finding.StatusUnavailable, ``, "security metadata query failed"),
					finding.CheckRebootRequired:  check(finding.StatusOK, `{"applicable":true,"required":false,"reasons":[]}`, ""),
					finding.CheckImageStale:      check(finding.StatusOK, `{"applicable":false}`, ""),
					finding.CheckImageCVE:        check(finding.StatusOK, `{"applicable":false}`, ""),
					finding.CheckProxmoxStorage:  check(finding.StatusOK, `{"applicable":false}`, ""),
					finding.CheckZpoolHealth:     check(finding.StatusOK, `{"applicable":false}`, ""),
				}),
			),
			wantObs: []expectedSlowObservation{
				{hostID: blindspotHostID, check: finding.CheckSecurityUpdates, subject: finding.UnavailableSubject, severity: finding.SeverityWarning, evidence: `{"reason":"security metadata query failed"}`},
				{hostID: blindspotHostID, check: finding.CheckProxmoxBackupStale, subject: finding.UnavailableSubject, severity: finding.SeverityWarning, evidence: `{"reason":"check missing from sweep"}`},
			},
			wantCoverage: []string{
				blindspotHostID.String() + "|" + finding.CheckOSEOL,
				blindspotHostID.String() + "|" + finding.CheckRebootRequired,
				blindspotHostID.String() + "|" + finding.CheckImageStale,
				blindspotHostID.String() + "|" + finding.CheckImageCVE,
				blindspotHostID.String() + "|" + finding.CheckProxmoxStorage,
				blindspotHostID.String() + "|" + finding.CheckZpoolHealth,
			},
		},
		{
			name: "applicable false proxmox backup still provides coverage",
			input: slowInput(
				slowCollectedAt,
				reachableHost(applicableFalseBackupHostID, "nobackupapplicablebox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckProxmoxBackupStale, check(finding.StatusOK, `{"applicable":false}`, ""),
				)),
			),
			wantCoverage: slowCoveragePairs(applicableFalseBackupHostID),
		},
		{
			name: "malformed json and invalid slow data mark only the broken checks unavailable",
			input: slowInput(
				slowCollectedAt,
				reachableHost(malformedHostID, "malformedbox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckOSEOL, check(finding.StatusOK, `{`, ""),
					finding.CheckSecurityUpdates, check(finding.StatusOK, `{"applicable":true,"updates":[{"name":"openssl","severity":"critical","source":"debian-security"}]}`, ""),
				)),
				reachableHost(missingDateHostID, "missingdatebox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckOSEOL, check(finding.StatusOK, `{"applicable":true,"os_id":"debian","version_id":"12"}`, ""),
				)),
				reachableHost(badStorageHostID, "badstoragebox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckProxmoxStorage, check(finding.StatusOK, `{"applicable":true,"datastores":[{"node":"pve1","storage":"local-lvm","pct":101}]}`, ""),
				)),
				reachableHost(badBackupHostID, "badbackupbox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckProxmoxBackupStale, check(finding.StatusOK, `{"applicable":true,"vmid":202,"node":"pve1","last_success_at":"2026-08-29T02:00:00Z","expected_within_seconds":0}`, ""),
				)),
			),
			wantObs: []expectedSlowObservation{
				{hostID: malformedHostID, check: finding.CheckOSEOL, subject: finding.UnavailableSubject, severity: finding.SeverityWarning, evidence: `{"reason":"decode check data: unexpected EOF"}`},
				{hostID: malformedHostID, check: finding.CheckSecurityUpdates, subject: "critical", severity: finding.SeverityCritical, evidence: `{"severity":"critical","count":1,"updates":[{"name":"openssl","severity":"critical","source":"debian-security"}],"truncated":false}`},
				{hostID: missingDateHostID, check: finding.CheckOSEOL, subject: finding.UnavailableSubject, severity: finding.SeverityWarning, evidence: `{"reason":"os_eol data missing eol"}`},
				{hostID: badStorageHostID, check: finding.CheckProxmoxStorage, subject: finding.UnavailableSubject, severity: finding.SeverityWarning, evidence: `{"reason":"datastore \"local-lvm\" has a percentage outside 0..100"}`},
				{hostID: badBackupHostID, check: finding.CheckProxmoxBackupStale, subject: finding.UnavailableSubject, severity: finding.SeverityWarning, evidence: `{"reason":"expected_within_seconds must be greater than zero"}`},
			},
			wantCoverage: append(
				append(
					append([]string{}, slowCoveragePairsExcept(malformedHostID, finding.CheckOSEOL)...),
					slowCoveragePairsExcept(missingDateHostID, finding.CheckOSEOL)...,
				),
				append(
					slowCoveragePairsExcept(badStorageHostID, finding.CheckProxmoxStorage),
					slowCoveragePairsExcept(badBackupHostID, finding.CheckProxmoxBackupStale)...,
				)...,
			),
		},
		{
			name: "image partial availability still reports available findings but withholds coverage and deduplicates cves",
			input: slowInput(
				slowCollectedAt,
				reachableHost(imageHostID, "imagebox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckImageStale, check(finding.StatusOK, `{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","remote_digest":"sha256:222","stale":true}],"unavailable":[{"reference":"ghcr.io/example/sidecar:latest","reason":"registry timeout"}]}`, ""),
					finding.CheckImageCVE, check(finding.StatusOK, `{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","vulnerabilities":[{"id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"},{"id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"},{"id":"CVE-2099-0002","package":"glibc","severity":"high","fixed_version":"2.99"}]}],"unavailable":[{"reference":"ghcr.io/example/private:latest","reason":"pull denied"}]}`, ""),
				)),
			),
			wantObs: []expectedSlowObservation{
				{hostID: imageHostID, check: finding.CheckImageStale, subject: "ghcr.io/example/app:latest", severity: finding.SeverityWarning, evidence: `{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","remote_digest":"sha256:222","stale":true}`},
				{hostID: imageHostID, check: finding.CheckImageStale, subject: finding.UnavailableSubject, severity: finding.SeverityWarning, evidence: `{"unavailable":[{"reference":"ghcr.io/example/sidecar:latest","reason":"registry timeout"}]}`},
				{hostID: imageHostID, check: finding.CheckImageCVE, subject: "sha256:111", severity: finding.SeverityCritical, evidence: `{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","critical":1,"high":1,"vulnerabilities":[{"id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"},{"id":"CVE-2099-0002","package":"glibc","severity":"high","fixed_version":"2.99"}]}`},
				{hostID: imageHostID, check: finding.CheckImageCVE, subject: finding.UnavailableSubject, severity: finding.SeverityWarning, evidence: `{"unavailable":[{"reference":"ghcr.io/example/private:latest","reason":"pull denied"}]}`},
			},
			wantCoverage: slowCoveragePairsExcept(imageHostID, finding.CheckImageStale, finding.CheckImageCVE),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			batch := EvaluateSlow(tc.input)
			assertSlowObservations(t, batch, tc.wantObs)
			assertSlowCoverage(t, batch, tc.wantCoverage)
		})
	}
}

func TestEvaluateSlowIncompleteApplicablePayloadsWithholdCoverage(t *testing.T) {
	tests := []struct {
		name  string
		check string
		data  string
	}{
		{name: "security updates omitted", check: finding.CheckSecurityUpdates, data: `{"applicable":true}`},
		{name: "security updates null", check: finding.CheckSecurityUpdates, data: `{"applicable":true,"updates":null}`},
		{name: "reboot required omitted", check: finding.CheckRebootRequired, data: `{"applicable":true,"reasons":[]}`},
		{name: "reboot reasons null", check: finding.CheckRebootRequired, data: `{"applicable":true,"required":false,"reasons":null}`},
		{name: "stale images omitted", check: finding.CheckImageStale, data: `{"applicable":true,"unavailable":[]}`},
		{name: "stale unavailable null", check: finding.CheckImageStale, data: `{"applicable":true,"images":[],"unavailable":null}`},
		{name: "cve images omitted", check: finding.CheckImageCVE, data: `{"applicable":true,"unavailable":[]}`},
		{name: "cve unavailable null", check: finding.CheckImageCVE, data: `{"applicable":true,"images":[],"unavailable":null}`},
		{name: "storage datastores omitted", check: finding.CheckProxmoxStorage, data: `{"applicable":true}`},
		{name: "storage datastores null", check: finding.CheckProxmoxStorage, data: `{"applicable":true,"datastores":null}`},
		{name: "zpool pools omitted", check: finding.CheckZpoolHealth, data: `{"applicable":true}`},
		{name: "zpool pools null", check: finding.CheckZpoolHealth, data: `{"applicable":true,"pools":null}`},
	}

	for index, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hostID := uuid.MustParse(fmt.Sprintf("22000000-0000-0000-0000-%012d", index+1))
			batch := EvaluateSlow(slowInput(
				slowCollectedAt,
				reachableHost(hostID, "incompletebox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					tc.check, check(finding.StatusOK, tc.data, ""),
				)),
			))

			if len(batch.Observations) != 1 {
				t.Fatalf("incomplete %s observations = %#v, want one unavailable observation", tc.check, batch.Observations)
			}
			observation := batch.Observations[0]
			if observation.Check != tc.check || observation.Subject != finding.UnavailableSubject || observation.Severity != finding.SeverityWarning {
				t.Fatalf("incomplete %s observation = %#v, want unavailable warning", tc.check, observation)
			}
			assertSlowCoverage(t, batch, slowCoveragePairsExcept(hostID, tc.check))
		})
	}
}

func TestEvaluateSlowBackupRequiresPresentLastSuccessAt(t *testing.T) {
	tests := []struct {
		name string
		data string
	}{
		{name: "omitted", data: `{"applicable":true,"vmid":202,"node":"pve1","expected_within_seconds":86400}`},
		{name: "null", data: `{"applicable":true,"vmid":202,"node":"pve1","last_success_at":null,"expected_within_seconds":86400}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hostID := uuid.New()
			batch := EvaluateSlow(slowInput(
				slowCollectedAt,
				reachableHost(hostID, "backup-incomplete", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckProxmoxBackupStale, check(finding.StatusOK, tc.data, ""),
				)),
			))

			if len(batch.Observations) != 1 {
				t.Fatalf("backup observations = %#v, want one unavailable observation", batch.Observations)
			}
			observation := batch.Observations[0]
			if observation.Check != finding.CheckProxmoxBackupStale || observation.Subject != finding.UnavailableSubject || observation.Severity != finding.SeverityWarning {
				t.Fatalf("backup observation = %#v, want unavailable warning", observation)
			}
			assertSlowCoverage(t, batch, slowCoveragePairsExcept(hostID, finding.CheckProxmoxBackupStale))
		})
	}
}

func TestEvaluateSlowImageCVECoverageKeepsOnlyUnscannedImages(t *testing.T) {
	hostID := uuid.MustParse("00000000-0000-0000-0000-0000000000c1")
	tests := []struct {
		name        string
		unavailable string
		wantCovered bool
		wantKeep    []string
	}{
		{
			name:        "unscanned images with digests keep only their own findings",
			unavailable: `[{"reference":"ghcr.io/example/private:latest","digest":"sha256:444","reason":"pull denied"},{"reference":"ghcr.io/example/big:latest","digest":"sha256:555","reason":"trivy image scan timed out"}]`,
			wantCovered: true,
			wantKeep:    []string{"sha256:444", "sha256:555"},
		},
		{
			name:        "an unscanned image without a digest withholds the host",
			unavailable: `[{"reference":"ghcr.io/example/private:latest","digest":"sha256:444","reason":"pull denied"},{"reference":"ghcr.io/example/odd:latest","reason":"invalid image entry"}]`,
			wantCovered: false,
		},
		{
			name:        "every image scanned covers the host with nothing kept",
			unavailable: `[]`,
			wantCovered: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			batch := EvaluateSlow(slowInput(slowCollectedAt, reachableHost(hostID, "imagebox", withSlowChecks(
				healthySlowChecks("debian", "12", "2028-06-10"),
				finding.CheckImageCVE, check(finding.StatusOK, `{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","vulnerabilities":[{"id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"}]}],"unavailable":`+tc.unavailable+`}`, ""),
			))))
			var got *finding.Coverage
			for i := range batch.Coverage {
				if batch.Coverage[i].Check == finding.CheckImageCVE {
					got = &batch.Coverage[i]
				}
			}
			if (got != nil) != tc.wantCovered {
				t.Fatalf("image_cve covered = %v, want %v", got != nil, tc.wantCovered)
			}
			if got == nil {
				return
			}
			if !reflect.DeepEqual(got.KeepPrefixes, tc.wantKeep) {
				t.Fatalf("KeepPrefixes = %v, want %v", got.KeepPrefixes, tc.wantKeep)
			}
			// The per-image finding (subject = digest) and an older per-CVE one.
			for _, subject := range []string{"sha256:444", "sha256:444:CVE-2099-0009:zlib"} {
				if kept := got.Keeps(subject); kept != (len(tc.wantKeep) > 0) {
					t.Fatalf("Keeps(%s) = %v with keep %v", subject, kept, tc.wantKeep)
				}
			}
			if got.Keeps("sha256:111:CVE-2099-0001:openssl") || got.Keeps("sha256:4444:CVE-2099-0009:zlib") {
				t.Fatalf("Keeps matched a scanned image's finding or a digest that only shares a prefix")
			}
		})
	}
}

func TestEvaluateSlowMalformedImageEntriesWithholdCoverageAndNeverFormSubjects(t *testing.T) {
	tests := []struct {
		name  string
		check string
		data  string
	}{
		{
			name:  "stale reference omitted",
			check: finding.CheckImageStale,
			data:  `{"applicable":true,"images":[{"local_digest":"sha256:111","remote_digest":"sha256:222","stale":true}],"unavailable":[]}`,
		},
		{
			name:  "stale local digest omitted",
			check: finding.CheckImageStale,
			data:  `{"applicable":true,"images":[{"reference":"repo/app:latest","remote_digest":"sha256:222","stale":true}],"unavailable":[]}`,
		},
		{
			name:  "stale remote digest omitted",
			check: finding.CheckImageStale,
			data:  `{"applicable":true,"images":[{"reference":"repo/app:latest","local_digest":"sha256:111","stale":true}],"unavailable":[]}`,
		},
		{
			name:  "stale flag omitted",
			check: finding.CheckImageStale,
			data:  `{"applicable":true,"images":[{"reference":"repo/app:latest","local_digest":"sha256:111","remote_digest":"sha256:222"}],"unavailable":[]}`,
		},
		{
			name:  "cve reference omitted",
			check: finding.CheckImageCVE,
			data:  `{"applicable":true,"images":[{"digest":"sha256:111","vulnerabilities":[]}],"unavailable":[]}`,
		},
		{
			name:  "cve digest omitted",
			check: finding.CheckImageCVE,
			data:  `{"applicable":true,"images":[{"reference":"repo/app:latest","vulnerabilities":[]}],"unavailable":[]}`,
		},
		{
			name:  "cve vulnerabilities omitted",
			check: finding.CheckImageCVE,
			data:  `{"applicable":true,"images":[{"reference":"repo/app:latest","digest":"sha256:111"}],"unavailable":[]}`,
		},
		{
			name:  "cve id omitted",
			check: finding.CheckImageCVE,
			data:  `{"applicable":true,"images":[{"reference":"repo/app:latest","digest":"sha256:111","vulnerabilities":[{"package":"openssl","severity":"critical","fixed_version":"3.0.99"}]}],"unavailable":[]}`,
		},
		{
			name:  "cve package omitted",
			check: finding.CheckImageCVE,
			data:  `{"applicable":true,"images":[{"reference":"repo/app:latest","digest":"sha256:111","vulnerabilities":[{"id":"CVE-2099-0001","severity":"critical","fixed_version":"3.0.99"}]}],"unavailable":[]}`,
		},
		{
			name:  "cve severity omitted",
			check: finding.CheckImageCVE,
			data:  `{"applicable":true,"images":[{"reference":"repo/app:latest","digest":"sha256:111","vulnerabilities":[{"id":"CVE-2099-0001","package":"openssl","fixed_version":"3.0.99"}]}],"unavailable":[]}`,
		},
	}

	for index, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hostID := uuid.MustParse(fmt.Sprintf("23000000-0000-0000-0000-%012d", index+1))
			batch := EvaluateSlow(slowInput(
				slowCollectedAt,
				reachableHost(hostID, "malformed-image-box", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					tc.check, check(finding.StatusOK, tc.data, ""),
				)),
			))

			if len(batch.Observations) != 1 {
				t.Fatalf("malformed %s observations = %#v, want one unavailable observation", tc.check, batch.Observations)
			}
			observation := batch.Observations[0]
			if observation.Check != tc.check || observation.Subject != finding.UnavailableSubject || observation.Severity != finding.SeverityWarning {
				t.Fatalf("malformed %s observation = %#v, want unavailable warning", tc.check, observation)
			}
			assertSlowCoverage(t, batch, slowCoveragePairsExcept(hostID, tc.check))
		})
	}
}

func TestEvaluateSlowBackupRejectsUnrepresentableWindow(t *testing.T) {
	hostID := uuid.New()
	batch := EvaluateSlow(slowInput(
		slowCollectedAt,
		reachableHost(hostID, "backup-overflow", withSlowChecks(
			healthySlowChecks("debian", "12", "2028-06-10"),
			finding.CheckProxmoxBackupStale, check(finding.StatusOK, `{"applicable":true,"vmid":202,"node":"pve1","last_success_at":"2026-08-29T02:00:00Z","expected_within_seconds":9223372037}`, ""),
		)),
	))

	if len(batch.Observations) != 1 {
		t.Fatalf("overflow backup observations = %#v, want one unavailable observation", batch.Observations)
	}
	observation := batch.Observations[0]
	if observation.Check != finding.CheckProxmoxBackupStale || observation.Subject != finding.UnavailableSubject || observation.Severity != finding.SeverityWarning {
		t.Fatalf("overflow backup observation = %#v, want unavailable warning", observation)
	}
	assertSlowCoverage(t, batch, slowCoveragePairsExcept(hostID, finding.CheckProxmoxBackupStale))
}

func TestEvaluateSlowInvalidStoragePercentagesWithholdCoverage(t *testing.T) {
	tests := []struct {
		name string
		id   uuid.UUID
		data string
	}{
		{
			name: "percentage above one hundred",
			id:   uuid.MustParse("21000000-0000-0000-0000-000000000001"),
			data: `{"applicable":true,"datastores":[{"node":"pve1","storage":"local-lvm","pct":101}]}`,
		},
		{
			name: "negative percentage",
			id:   uuid.MustParse("21000000-0000-0000-0000-000000000002"),
			data: `{"applicable":true,"datastores":[{"node":"pve1","storage":"local-lvm","pct":-1}]}`,
		},
		{
			name: "missing percentage",
			id:   uuid.MustParse("21000000-0000-0000-0000-000000000003"),
			data: `{"applicable":true,"datastores":[{"node":"pve1","storage":"local-lvm"}]}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			batch := EvaluateSlow(slowInput(
				slowCollectedAt,
				reachableHost(tc.id, "invalid-storage", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckProxmoxStorage, check(finding.StatusOK, tc.data, ""),
				)),
			))

			if len(batch.Observations) != 1 {
				t.Fatalf("invalid storage data observations = %#v, want one unavailable observation", batch.Observations)
			}
			observation := batch.Observations[0]
			if observation.Check != finding.CheckProxmoxStorage || observation.Subject != finding.UnavailableSubject || observation.Severity != finding.SeverityWarning {
				t.Fatalf("invalid storage observation = %#v", observation)
			}
			var unavailableEvidence struct {
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(observation.Evidence, &unavailableEvidence); err != nil {
				t.Fatalf("decode unavailable evidence: %v", err)
			}
			if unavailableEvidence.Reason == "" {
				t.Fatalf("invalid storage observation has no reason: %s", observation.Evidence)
			}
			assertSlowCoverage(t, batch, slowCoveragePairsExcept(tc.id, finding.CheckProxmoxStorage))
		})
	}
}

func TestEvaluateSlowProxmoxStorageUnavailableEvidenceWithholdsCoverage(t *testing.T) {
	hostID := uuid.MustParse("21000000-0000-0000-0000-000000000005")

	batch := EvaluateSlow(slowInput(
		slowCollectedAt,
		reachableHost(hostID, "partial-storage-box", withSlowChecks(
			healthySlowChecks("debian", "12", "2028-06-10"),
			finding.CheckProxmoxStorage, check(finding.StatusOK, `{"applicable":true,"datastores":[{"node":"pve1","storage":"local-lvm","pct":84}],"unavailable":[{"check":"proxmox_storage","node":"roguebox","storage":"mystery-store","reason":"proxmox storage node missing from inventory"}]}`, ""),
		)),
	))

	assertSlowObservations(t, batch, []expectedSlowObservation{
		{hostID: hostID, check: finding.CheckProxmoxStorage, subject: finding.UnavailableSubject, severity: finding.SeverityWarning, evidence: `{"unavailable":[{"check":"proxmox_storage","node":"roguebox","storage":"mystery-store","reason":"proxmox storage node missing from inventory"}]}`},
	})
	assertSlowCoverage(t, batch, slowCoveragePairsExcept(hostID, finding.CheckProxmoxStorage))
}

func TestEvaluateSlowSecurityUpdateEvidenceTruncatesAfterFirstHundred(t *testing.T) {
	hostID := uuid.MustParse("21000000-0000-0000-0000-000000000004")
	updates := make([]map[string]any, 101)
	for i := range updates {
		updates[i] = map[string]any{
			"name":     fmt.Sprintf("package-%03d", i),
			"severity": "low",
			"source":   "debian-security",
		}
	}
	data, err := json.Marshal(map[string]any{"applicable": true, "updates": updates})
	if err != nil {
		t.Fatalf("encode security updates: %v", err)
	}

	batch := EvaluateSlow(slowInput(
		slowCollectedAt,
		reachableHost(hostID, "updatesbox", withSlowChecks(
			healthySlowChecks("debian", "12", "2028-06-10"),
			finding.CheckSecurityUpdates, check(finding.StatusOK, string(data), ""),
		)),
	))

	if len(batch.Observations) != 1 {
		t.Fatalf("security update observations = %#v, want one bucket observation", batch.Observations)
	}
	observation := batch.Observations[0]
	if got := slowObservationIdentity(observation); got != hostID.String()+"|"+finding.CheckSecurityUpdates+"|low|"+finding.SeverityWarning {
		t.Fatalf("security update observation identity = %q", got)
	}
	var evidence struct {
		Severity string `json:"severity"`
		Count    int    `json:"count"`
		Updates  []struct {
			Name     string `json:"name"`
			Severity string `json:"severity"`
			Source   string `json:"source"`
		} `json:"updates"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal(observation.Evidence, &evidence); err != nil {
		t.Fatalf("decode security update evidence: %v", err)
	}
	if evidence.Severity != "low" {
		t.Fatalf("evidence severity = %q, want low", evidence.Severity)
	}
	if evidence.Count != len(updates) {
		t.Fatalf("evidence count = %d, want %d", evidence.Count, len(updates))
	}
	if len(evidence.Updates) != 100 {
		t.Fatalf("evidence updates = %d, want first 100 entries", len(evidence.Updates))
	}
	for i, update := range evidence.Updates {
		if update.Name != fmt.Sprintf("package-%03d", i) || update.Severity != "low" || update.Source != "debian-security" {
			t.Fatalf("evidence update %d = %#v, want package-%03d/low/debian-security", i, update, i)
		}
	}
	if !evidence.Truncated {
		t.Fatalf("evidence truncated = false, want true")
	}
	assertSlowCoverage(t, batch, slowCoveragePairs(hostID))
}

func slowInput(collectedAt time.Time, hosts ...finding.HostInput) finding.Input {
	return finding.Input{Sweep: "slow", CollectedAt: collectedAt, Hosts: hosts}
}

func healthySlowChecks(osID, versionID, eol string) map[string]finding.CheckInput {
	return map[string]finding.CheckInput{
		finding.CheckOSEOL:              check(finding.StatusOK, fmt.Sprintf(`{"applicable":true,"os_id":%q,"version_id":%q,"eol":%q}`, osID, versionID, eol), ""),
		finding.CheckSecurityUpdates:    check(finding.StatusOK, `{"applicable":true,"updates":[]}`, ""),
		finding.CheckRebootRequired:     check(finding.StatusOK, `{"applicable":true,"required":false,"reasons":[]}`, ""),
		finding.CheckImageStale:         check(finding.StatusOK, `{"applicable":true,"images":[],"unavailable":[]}`, ""),
		finding.CheckImageCVE:           check(finding.StatusOK, `{"applicable":true,"images":[],"unavailable":[]}`, ""),
		finding.CheckProxmoxBackupStale: check(finding.StatusOK, `{"applicable":true,"vmid":202,"node":"pve1","last_success_at":"2026-08-29T02:00:00Z","expected_within_seconds":93600}`, ""),
		finding.CheckProxmoxStorage:     check(finding.StatusOK, `{"applicable":true,"datastores":[{"node":"pve1","storage":"local-lvm","pct":41}]}`, ""),
		finding.CheckZpoolHealth:        check(finding.StatusOK, `{"applicable":true,"pools":[{"pool":"tank","health":"ONLINE","scrub_errors":0}]}`, ""),
	}
}

func withSlowChecks(base map[string]finding.CheckInput, replacements ...any) map[string]finding.CheckInput {
	if len(replacements)%2 != 0 {
		panic("withSlowChecks requires alternating check names and finding.CheckInput values")
	}
	out := make(map[string]finding.CheckInput, len(base))
	for name, input := range base {
		out[name] = input
	}
	for i := 0; i < len(replacements); i += 2 {
		name, ok := replacements[i].(string)
		if !ok {
			panic("replacement name must be a string")
		}
		input, ok := replacements[i+1].(finding.CheckInput)
		if !ok {
			panic("replacement input must be finding.CheckInput")
		}
		out[name] = input
	}
	return out
}

func slowCoveragePairs(hostIDs ...uuid.UUID) []string {
	var pairs []string
	for _, hostID := range hostIDs {
		pairs = append(pairs, slowCoveragePairsExcept(hostID)...)
	}
	return pairs
}

func slowCoveragePairsExcept(hostID uuid.UUID, omittedChecks ...string) []string {
	omitted := make(map[string]struct{}, len(omittedChecks))
	for _, name := range omittedChecks {
		omitted[name] = struct{}{}
	}
	pairs := make([]string, 0, len(slowCheckNames))
	for _, name := range slowCheckNames {
		if _, skip := omitted[name]; skip {
			continue
		}
		pairs = append(pairs, hostID.String()+"|"+name)
	}
	return pairs
}

func assertSlowObservations(t *testing.T, batch finding.Batch, want []expectedSlowObservation) {
	t.Helper()

	got := make([]string, 0, len(batch.Observations))
	gotByIdentity := make(map[string]finding.Observation, len(batch.Observations))
	for _, item := range batch.Observations {
		identity := slowObservationIdentity(item)
		got = append(got, identity)
		gotByIdentity[identity] = item
	}
	sort.Strings(got)

	wantKeys := make([]string, 0, len(want))
	for _, item := range want {
		wantKeys = append(wantKeys, item.hostID.String()+"|"+item.check+"|"+item.subject+"|"+item.severity)
	}
	sort.Strings(wantKeys)

	if !reflect.DeepEqual(got, wantKeys) {
		t.Fatalf("observations = %v, want %v", got, wantKeys)
	}

	for _, item := range want {
		identity := item.hostID.String() + "|" + item.check + "|" + item.subject + "|" + item.severity
		observation := gotByIdentity[identity]
		if !equalJSONValue(observation.Evidence, item.evidence) {
			t.Fatalf("evidence for %s = %s, want %s", identity, observation.Evidence, item.evidence)
		}
	}
}

func slowObservationIdentity(item finding.Observation) string {
	return item.HostID.String() + "|" + item.Check + "|" + item.Subject + "|" + item.Severity
}

func assertSlowCoverage(t *testing.T, batch finding.Batch, want []string) {
	t.Helper()
	sort.Strings(want)
	if got := coverageKeys(batch); !reflect.DeepEqual(got, want) {
		t.Fatalf("coverage = %v, want %v", got, want)
	}
}

func equalJSONValue(got json.RawMessage, want string) bool {
	var gotValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		return false
	}
	var wantValue any
	if err := json.Unmarshal([]byte(want), &wantValue); err != nil {
		return false
	}
	return reflect.DeepEqual(gotValue, wantValue)
}

// The collectors' appliance and package manager hints reach the evidence, so
// downstream plans need not guess them; unknown values are dropped.
func TestEvaluateSlowCarriesKnownApplianceAndPackageManagerHints(t *testing.T) {
	for _, tc := range []struct {
		name, appliance, packageManager string
		wantEOL, wantUpdates            string
	}{
		{
			name: "known hints", appliance: "TrueNAS_SCALE", packageManager: "apt",
			wantEOL:     `{"appliance":"truenas_scale","applicable":true,"eol":"2026-08-01","os_id":"debian","version_id":"12"}`,
			wantUpdates: `{"count":1,"package_manager":"apt","severity":"unknown","truncated":false,"updates":[{"name":"openssl","severity":"unknown","source":"stable-security"}]}`,
		},
		{
			name: "truenas core hint", appliance: "truenas_core", packageManager: "apt",
			wantEOL:     `{"appliance":"truenas_core","applicable":true,"eol":"2026-08-01","os_id":"debian","version_id":"12"}`,
			wantUpdates: `{"count":1,"package_manager":"apt","severity":"unknown","truncated":false,"updates":[{"name":"openssl","severity":"unknown","source":"stable-security"}]}`,
		},
		{
			name: "unknown hints", appliance: "toaster; rm -rf /", packageManager: "pacman",
			wantEOL:     `{"applicable":true,"eol":"2026-08-01","os_id":"debian","version_id":"12"}`,
			wantUpdates: `{"count":1,"severity":"unknown","truncated":false,"updates":[{"name":"openssl","severity":"unknown","source":"stable-security"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hostID := uuid.MustParse("21000000-0000-0000-0000-000000000005")
			batch := EvaluateSlow(slowInput(
				slowCollectedAt,
				reachableHost(hostID, "nas", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckOSEOL, check(finding.StatusOK, fmt.Sprintf(`{"applicable":true,"os_id":"debian","version_id":"12","eol":"2026-08-01","appliance":%q}`, tc.appliance), ""),
					finding.CheckSecurityUpdates, check(finding.StatusOK, fmt.Sprintf(`{"applicable":true,"package_manager":%q,"updates":[{"name":"openssl","severity":"unknown","source":"stable-security"}]}`, tc.packageManager), ""),
				)),
			))
			got := map[string]string{}
			for _, o := range batch.Observations {
				got[o.Check] = string(o.Evidence)
			}
			if got[finding.CheckOSEOL] != tc.wantEOL || got[finding.CheckSecurityUpdates] != tc.wantUpdates {
				t.Fatalf("evidence = %v", got)
			}
			assertSlowCoverage(t, batch, slowCoveragePairs(hostID))
		})
	}
}

func TestEvaluateSlowImageStaleReportsATagOnceWhenContainersRunDifferentDigests(t *testing.T) {
	hostID := uuid.MustParse("21000000-0000-0000-0000-000000000006")
	batch := EvaluateSlow(slowInput(
		slowCollectedAt,
		reachableHost(hostID, "gameServers", withSlowChecks(
			healthySlowChecks("debian", "12", "2028-06-10"),
			finding.CheckImageStale, check(finding.StatusOK, `{"applicable":true,"images":[
				{"reference":"itzg/minecraft-server:java21","local_digest":"sha256:222","remote_digest":"sha256:222","stale":false},
				{"reference":"itzg/minecraft-server:java21","local_digest":"sha256:111","remote_digest":"sha256:222","stale":true},
				{"reference":"itzg/minecraft-server:java21","local_digest":"sha256:000","remote_digest":"sha256:222","stale":true}
			],"unavailable":[]}`, ""),
		)),
	))
	assertSlowObservations(t, batch, []expectedSlowObservation{
		{hostID: hostID, check: finding.CheckImageStale, subject: "itzg/minecraft-server:java21", severity: finding.SeverityWarning, evidence: `{"reference":"itzg/minecraft-server:java21","local_digest":"sha256:111","remote_digest":"sha256:222","stale":true}`},
	})
	assertSlowCoverage(t, batch, slowCoveragePairs(hostID))
}

func TestEvaluateSlowCappedImageCVEKeepsCoverageAndMarksTheImage(t *testing.T) {
	hostID := uuid.MustParse("21000000-0000-0000-0000-000000000007")
	batch := EvaluateSlow(slowInput(
		slowCollectedAt,
		reachableHost(hostID, "mlbox", withSlowChecks(
			healthySlowChecks("debian", "12", "2028-06-10"),
			finding.CheckImageCVE, check(finding.StatusOK, `{"applicable":true,"images":[
				{"reference":"docker.io/node:22","digest":"sha256:999","capped":true,"total":2417,"vulnerabilities":[{"id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"}]},
				{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","vulnerabilities":[{"id":"CVE-2099-0002","package":"glibc","severity":"high","fixed_version":"2.99"}]}
			],"unavailable":[],"not_scanned":[{"reference":"local-build:dev","image_id":"sha256:ddd444","reason":"locally built image has no registry digest; not scanned"}]}`, ""),
		)),
	))
	assertSlowObservations(t, batch, []expectedSlowObservation{
		{hostID: hostID, check: finding.CheckImageCVE, subject: "sha256:999", severity: finding.SeverityCritical, evidence: `{"reference":"docker.io/node:22","digest":"sha256:999","critical":1,"high":0,"vulnerabilities":[{"id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"}],"capped":true,"total":2417}`},
		{hostID: hostID, check: finding.CheckImageCVE, subject: "sha256:111", severity: finding.SeverityWarning, evidence: `{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","critical":0,"high":1,"vulnerabilities":[{"id":"CVE-2099-0002","package":"glibc","severity":"high","fixed_version":"2.99"}]}`},
	})
	assertSlowCoverage(t, batch, slowCoveragePairs(hostID))
}

// A guest left out of vzdump on purpose is held to its alternate backup's
// marker (localirs-grj): fresh is clean, stale warns, missing is critical,
// and an alternate entry without its marker is unavailable.
func TestEvaluateSlowBackupAlternateMarker(t *testing.T) {
	freshID := uuid.MustParse("12000000-0000-0000-0000-000000000001")
	staleID := uuid.MustParse("12000000-0000-0000-0000-000000000002")
	missingID := uuid.MustParse("12000000-0000-0000-0000-000000000003")
	alt := func(lastSuccess string) string {
		return fmt.Sprintf(`{"applicable":true,"vmid":208,"node":"","source":"alternate","marker_host":"ancillabox","marker_path":"/var/backups/m","reason":"config export","last_success_at":%q,"expected_within_seconds":93600}`, lastSuccess)
	}
	batch := EvaluateSlow(slowInput(
		slowCollectedAt,
		reachableHost(freshID, "alt-fresh", withSlowChecks(
			healthySlowChecks("debian", "12", "2028-06-10"),
			finding.CheckProxmoxBackupStale, check(finding.StatusOK, alt("2026-08-29T12:00:00Z"), ""),
		)),
		reachableHost(staleID, "alt-stale", withSlowChecks(
			healthySlowChecks("debian", "12", "2028-06-10"),
			finding.CheckProxmoxBackupStale, check(finding.StatusOK, alt("2026-08-27T00:00:00Z"), ""),
		)),
		reachableHost(missingID, "alt-missing", withSlowChecks(
			healthySlowChecks("debian", "12", "2028-06-10"),
			finding.CheckProxmoxBackupStale, check(finding.StatusOK, alt(""), ""),
		)),
	))

	evidenceFor := func(lastSuccess string) string {
		return fmt.Sprintf(`{"applicable":true,"expected_within_seconds":93600,"last_success_at":%q,"marker_host":"ancillabox","marker_path":"/var/backups/m","node":"","reason":"config export","source":"alternate","vmid":208}`, lastSuccess)
	}
	assertSlowObservations(t, batch, []expectedSlowObservation{
		{hostID: staleID, check: finding.CheckProxmoxBackupStale, subject: "vmid:208", severity: finding.SeverityWarning, evidence: evidenceFor("2026-08-27T00:00:00Z")},
		{hostID: missingID, check: finding.CheckProxmoxBackupStale, subject: "vmid:208", severity: finding.SeverityCritical, evidence: evidenceFor("")},
	})
	assertSlowCoverage(t, batch, slowCoveragePairs(freshID, staleID, missingID))
}

func TestEvaluateSlowBackupAlternateNeedsMarker(t *testing.T) {
	for name, data := range map[string]string{
		"no marker":      `{"applicable":true,"vmid":208,"node":"","source":"alternate","last_success_at":"","expected_within_seconds":93600}`,
		"unknown source": `{"applicable":true,"vmid":208,"node":"pve1","source":"tape","last_success_at":"","expected_within_seconds":93600}`,
	} {
		t.Run(name, func(t *testing.T) {
			hostID := uuid.New()
			batch := EvaluateSlow(slowInput(
				slowCollectedAt,
				reachableHost(hostID, "alt-bad", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckProxmoxBackupStale, check(finding.StatusOK, data, ""),
				)),
			))
			if len(batch.Observations) != 1 || batch.Observations[0].Subject != finding.UnavailableSubject {
				t.Fatalf("observations = %#v, want one unavailable observation", batch.Observations)
			}
		})
	}
}
