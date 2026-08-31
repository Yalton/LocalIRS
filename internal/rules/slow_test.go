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
					finding.CheckSecurityUpdates, check(finding.StatusOK, `{"applicable":true,"updates":[{"name":"openssl","severity":"critical","source":"debian-security"},{"name":"sudo","severity":"high","source":"debian-security"},{"name":"curl","severity":"high","source":"debian-security"}]}`, ""),
					finding.CheckRebootRequired, check(finding.StatusOK, `{"applicable":true,"required":true,"reasons":["kernel"]}`, ""),
					finding.CheckImageStale, check(finding.StatusOK, `{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","remote_digest":"sha256:222","stale":true},{"reference":"ghcr.io/example/db:latest","local_digest":"sha256:333","remote_digest":"sha256:333","stale":false}],"unavailable":[]}`, ""),
					finding.CheckImageCVE, check(finding.StatusOK, `{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","vulnerabilities":[{"id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"},{"id":"CVE-2099-0002","package":"glibc","severity":"medium","fixed_version":"2.99"}]}],"unavailable":[]}`, ""),
					finding.CheckProxmoxBackupStale, check(finding.StatusOK, `{"applicable":true,"vmid":303,"node":"pve1","last_success_at":"2026-08-28T00:00:00Z","expected_within_seconds":86400}`, ""),
					finding.CheckProxmoxStorage, check(finding.StatusOK, `{"applicable":true,"datastores":[{"node":"pve1","storage":"local-lvm","pct":95}]}`, ""),
					finding.CheckZpoolHealth, check(finding.StatusOK, `{"applicable":true,"pools":[{"pool":"tank","health":"DEGRADED","scrub_errors":3}]}`, ""),
				)),
				reachableHost(noBackupHostID, "nobackupbox", withSlowChecks(
					healthySlowChecks("debian", "12", "2028-06-10"),
					finding.CheckProxmoxBackupStale, check(finding.StatusOK, `{"applicable":true,"vmid":404,"node":"pve2","last_success_at":"","expected_within_seconds":86400}`, ""),
				)),
			),
			wantObs: []expectedSlowObservation{
				{hostID: findingHostID, check: finding.CheckOSEOL, subject: "debian:10", severity: finding.SeverityCritical, evidence: `{"applicable":true,"os_id":"debian","version_id":"10","eol":"2026-08-01"}`},
				{hostID: findingHostID, check: finding.CheckSecurityUpdates, subject: "critical", severity: finding.SeverityCritical, evidence: `{"severity":"critical","count":1,"updates":[{"name":"openssl","severity":"critical","source":"debian-security"}],"truncated":false}`},
				{hostID: findingHostID, check: finding.CheckSecurityUpdates, subject: "high", severity: finding.SeverityWarning, evidence: `{"severity":"high","count":2,"updates":[{"name":"sudo","severity":"high","source":"debian-security"},{"name":"curl","severity":"high","source":"debian-security"}],"truncated":false}`},
				{hostID: findingHostID, check: finding.CheckRebootRequired, subject: "reboot", severity: finding.SeverityWarning, evidence: `{"applicable":true,"required":true,"reasons":["kernel"]}`},
				{hostID: findingHostID, check: finding.CheckImageStale, subject: "ghcr.io/example/app:latest", severity: finding.SeverityWarning, evidence: `{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","remote_digest":"sha256:222","stale":true}`},
				{hostID: findingHostID, check: finding.CheckImageCVE, subject: "sha256:111:CVE-2099-0001:openssl", severity: finding.SeverityCritical, evidence: `{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"}`},
				{hostID: findingHostID, check: finding.CheckImageCVE, subject: "sha256:111:CVE-2099-0002:glibc", severity: finding.SeverityWarning, evidence: `{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","id":"CVE-2099-0002","package":"glibc","severity":"medium","fixed_version":"2.99"}`},
				{hostID: findingHostID, check: finding.CheckProxmoxBackupStale, subject: "vmid:303", severity: finding.SeverityWarning, evidence: `{"applicable":true,"vmid":303,"node":"pve1","last_success_at":"2026-08-28T00:00:00Z","expected_within_seconds":86400}`},
				{hostID: findingHostID, check: finding.CheckProxmoxStorage, subject: "local-lvm", severity: finding.SeverityCritical, evidence: `{"node":"pve1","storage":"local-lvm","pct":95}`},
				{hostID: findingHostID, check: finding.CheckZpoolHealth, subject: "tank", severity: finding.SeverityCritical, evidence: `{"pool":"tank","health":"DEGRADED","scrub_errors":3}`},
				{hostID: findingHostID, check: finding.CheckZpoolHealth, subject: "tank:scrub", severity: finding.SeverityWarning, evidence: `{"pool":"tank","health":"DEGRADED","scrub_errors":3}`},
				{hostID: noBackupHostID, check: finding.CheckProxmoxBackupStale, subject: "vmid:404", severity: finding.SeverityCritical, evidence: `{"applicable":true,"vmid":404,"node":"pve2","last_success_at":"","expected_within_seconds":86400}`},
			},
			wantCoverage: append(append([]string{}, slowCoveragePairs(findingHostID)...), slowCoveragePairs(noBackupHostID)...),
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

func TestEvaluateSlowMalformedBlindSpotsAndApplicability(t *testing.T) {
	blindspotHostID := uuid.MustParse("20000000-0000-0000-0000-000000000001")
	malformedHostID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	missingDateHostID := uuid.MustParse("20000000-0000-0000-0000-000000000003")
	badStorageHostID := uuid.MustParse("20000000-0000-0000-0000-000000000004")
	badBackupHostID := uuid.MustParse("20000000-0000-0000-0000-000000000005")
	imageHostID := uuid.MustParse("20000000-0000-0000-0000-000000000006")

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
				{hostID: imageHostID, check: finding.CheckImageCVE, subject: "sha256:111:CVE-2099-0001:openssl", severity: finding.SeverityCritical, evidence: `{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"}`},
				{hostID: imageHostID, check: finding.CheckImageCVE, subject: "sha256:111:CVE-2099-0002:glibc", severity: finding.SeverityWarning, evidence: `{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","id":"CVE-2099-0002","package":"glibc","severity":"high","fixed_version":"2.99"}`},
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
