package sweep

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"localirs/internal/finding"
)

// TestTheCommittedFixtureSatisfiesTheContract is the gate the fast sweep
// playbooks are held to on a machine with no Ansible installed: it cannot
// run ansible-playbook here, so it runs the Go contract parser over a
// hand-written fixture standing in for a real sweep's output instead.
// testdata/sweep-fast-fixture.json is hand-written against the contract and
// is meant to be refreshed from a real ansibleBox run once one exists; if a
// role's output shape drifts from the contract, refreshing the fixture from
// a real run breaks this test rather than silently producing a sweep with no
// findings.
func TestTheCommittedFixtureSatisfiesTheContract(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/sweep-fast-fixture.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	payload, err := Parse(raw)
	if err != nil {
		t.Fatalf("the committed fixture must satisfy the contract: %v", err)
	}
	if payload.Sweep != "fast" {
		t.Fatalf("fixture sweep = %q", payload.Sweep)
	}

	// The fixture must keep exercising an unreachable host and an unavailable
	// check. Both are asymmetries the aggregation play produces on purpose
	// (see fast_sweep.yml and the container_state role), and a fixture that
	// lost either one would still parse -- so a plain Parse() success is not
	// enough to prove the fixture still covers what it is meant to cover.
	var unreachable, unavailable int
	for _, result := range payload.Hosts {
		if !result.Reachable {
			unreachable++
		}
		for _, check := range result.Checks {
			if check.Status == StatusUnavailable {
				unavailable++
			}
		}
	}
	if unreachable == 0 || unavailable == 0 {
		t.Fatalf("the fixture must exercise both an unreachable host and an unavailable check, got %d and %d", unreachable, unavailable)
	}
}

func TestTheCommittedSlowFixtureSatisfiesTheContract(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/sweep-slow-fixture.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	payload, err := Parse(raw)
	if err != nil {
		t.Fatalf("the committed fixture must satisfy the contract: %v", err)
	}
	if payload.Sweep != "slow" {
		t.Fatalf("fixture sweep = %q", payload.Sweep)
	}

	slowChecks := []string{
		finding.CheckOSEOL,
		finding.CheckSecurityUpdates,
		finding.CheckRebootRequired,
		finding.CheckImageStale,
		finding.CheckImageCVE,
		finding.CheckProxmoxBackupStale,
		finding.CheckProxmoxStorage,
		finding.CheckZpoolHealth,
	}
	slices.Sort(slowChecks)

	var reachableHealthy bool
	var reachableAllFindings bool
	var reachableNotApplicable bool
	var unavailableCheck bool
	var unreachable bool

	for name, result := range payload.Hosts {
		if !result.Reachable {
			unreachable = true
			if len(result.Checks) != 0 {
				t.Fatalf("unreachable host %q must not report checks: %#v", name, result.Checks)
			}
			continue
		}

		names := make([]string, 0, len(result.Checks))
		for check, outcome := range result.Checks {
			names = append(names, check)
			if outcome.Status == StatusUnavailable {
				unavailableCheck = true
			}
		}
		if !slices.Equal(sorted(names), slowChecks) {
			t.Fatalf("reachable host %q checks = %#v, want %#v", name, sorted(names), slowChecks)
		}

		if hostIsHealthy(result) {
			reachableHealthy = true
		}
		if hostExercisesEveryFindingCondition(result) {
			reachableAllFindings = true
		}
		if hostHasNotApplicableImageProxmoxAndZFSChecks(result) {
			reachableNotApplicable = true
		}
	}

	if !reachableHealthy || !reachableAllFindings || !reachableNotApplicable || !unavailableCheck || !unreachable {
		t.Fatalf("slow fixture coverage healthy=%t all_findings=%t not_applicable=%t unavailable=%t unreachable=%t", reachableHealthy, reachableAllFindings, reachableNotApplicable, unavailableCheck, unreachable)
	}
}

func TestParseRejectsInvalidSlowCheckStatusAndReason(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/sweep-slow-fixture.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	tests := []struct {
		name      string
		mutate    func(*Payload)
		wantError string
	}{
		{
			name: "unknown status",
			mutate: func(payload *Payload) {
				setSlowFixtureCheck(payload, "blindspotbox", finding.CheckSecurityUpdates, func(check *CheckResult) {
					check.Status = CheckStatus("broken")
				})
			},
			wantError: `blindspotbox/security_updates has unknown status "broken"`,
		},
		{
			name: "unavailable without reason",
			mutate: func(payload *Payload) {
				setSlowFixtureCheck(payload, "blindspotbox", finding.CheckSecurityUpdates, func(check *CheckResult) {
					check.Reason = ""
				})
			},
			wantError: "blindspotbox/security_updates is unavailable with no reason",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := Parse(raw)
			if err != nil {
				t.Fatalf("parse fixture: %v", err)
			}
			tc.mutate(&payload)
			mutated, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("marshal mutated payload: %v", err)
			}

			_, err = Parse(mutated)
			if err == nil {
				t.Fatal("Parse succeeded, want invalid payload error")
			}
			if !errors.Is(err, ErrInvalidPayload) {
				t.Fatalf("Parse error = %v, want ErrInvalidPayload", err)
			}
			if !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("Parse error = %q, want substring %q", err.Error(), tc.wantError)
			}
		})
	}
}

func setSlowFixtureCheck(payload *Payload, hostName, checkName string, mutate func(*CheckResult)) {
	host, ok := payload.Hosts[hostName]
	if !ok {
		panic("slow fixture host missing: " + hostName)
	}
	check, ok := host.Checks[checkName]
	if !ok {
		panic("slow fixture check missing: " + hostName + "/" + checkName)
	}
	mutate(&check)
	host.Checks[checkName] = check
	payload.Hosts[hostName] = host
}

func sorted(names []string) []string {
	slices.Sort(names)
	return names
}

func hostHasNotApplicableImageProxmoxAndZFSChecks(result HostResult) bool {
	return checkApplicable(result.Checks[finding.CheckImageStale], false) &&
		checkApplicable(result.Checks[finding.CheckImageCVE], false) &&
		checkApplicable(result.Checks[finding.CheckProxmoxBackupStale], false) &&
		checkApplicable(result.Checks[finding.CheckProxmoxStorage], false) &&
		checkApplicable(result.Checks[finding.CheckZpoolHealth], false)
}

func hostIsHealthy(result HostResult) bool {
	if !checkApplicable(result.Checks[finding.CheckOSEOL], true) ||
		!checkApplicable(result.Checks[finding.CheckSecurityUpdates], true) ||
		!checkApplicable(result.Checks[finding.CheckRebootRequired], true) ||
		!checkApplicable(result.Checks[finding.CheckImageStale], true) ||
		!checkApplicable(result.Checks[finding.CheckImageCVE], true) ||
		!checkApplicable(result.Checks[finding.CheckProxmoxBackupStale], true) ||
		!checkApplicable(result.Checks[finding.CheckProxmoxStorage], true) ||
		!checkApplicable(result.Checks[finding.CheckZpoolHealth], true) {
		return false
	}

	return equalJSON(result.Checks[finding.CheckOSEOL].Data, `{"applicable":true,"os_id":"debian","version_id":"12","eol":"2028-06-10"}`) &&
		equalJSON(result.Checks[finding.CheckSecurityUpdates].Data, `{"applicable":true,"updates":[]}`) &&
		equalJSON(result.Checks[finding.CheckRebootRequired].Data, `{"applicable":true,"required":false,"reasons":[]}`) &&
		equalJSON(result.Checks[finding.CheckImageStale].Data, `{"applicable":true,"images":[],"unavailable":[]}`) &&
		equalJSON(result.Checks[finding.CheckImageCVE].Data, `{"applicable":true,"images":[],"unavailable":[]}`) &&
		equalJSON(result.Checks[finding.CheckProxmoxBackupStale].Data, `{"applicable":true,"vmid":202,"node":"pve1","last_success_at":"2026-08-29T02:00:00Z","expected_within_seconds":93600}`) &&
		equalJSON(result.Checks[finding.CheckProxmoxStorage].Data, `{"applicable":true,"datastores":[{"node":"pve1","storage":"local-lvm","pct":41}]}`) &&
		equalJSON(result.Checks[finding.CheckZpoolHealth].Data, `{"applicable":true,"pools":[{"pool":"tank","health":"ONLINE","scrub_errors":0}]}`)
}

func hostExercisesEveryFindingCondition(result HostResult) bool {
	if !checkApplicable(result.Checks[finding.CheckOSEOL], true) ||
		!checkApplicable(result.Checks[finding.CheckSecurityUpdates], true) ||
		!checkApplicable(result.Checks[finding.CheckRebootRequired], true) ||
		!checkApplicable(result.Checks[finding.CheckImageStale], true) ||
		!checkApplicable(result.Checks[finding.CheckImageCVE], true) ||
		!checkApplicable(result.Checks[finding.CheckProxmoxBackupStale], true) ||
		!checkApplicable(result.Checks[finding.CheckProxmoxStorage], true) ||
		!checkApplicable(result.Checks[finding.CheckZpoolHealth], true) {
		return false
	}

	return equalJSON(result.Checks[finding.CheckOSEOL].Data, `{"applicable":true,"os_id":"debian","version_id":"10","eol":"2024-06-30"}`) &&
		equalJSON(result.Checks[finding.CheckSecurityUpdates].Data, `{"applicable":true,"updates":[{"name":"openssl","severity":"critical","source":"debian-security"},{"name":"sudo","severity":"high","source":"debian-security"}]}`) &&
		equalJSON(result.Checks[finding.CheckRebootRequired].Data, `{"applicable":true,"required":true,"reasons":["kernel"]}`) &&
		equalJSON(result.Checks[finding.CheckImageStale].Data, `{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","local_digest":"sha256:111","remote_digest":"sha256:222","stale":true}],"unavailable":[]}`) &&
		equalJSON(result.Checks[finding.CheckImageCVE].Data, `{"applicable":true,"images":[{"reference":"ghcr.io/example/app:latest","digest":"sha256:111","vulnerabilities":[{"id":"CVE-2099-0001","package":"openssl","severity":"critical","fixed_version":"3.0.99"},{"id":"CVE-2099-0002","package":"glibc","severity":"medium","fixed_version":"2.99"}]}],"unavailable":[]}`) &&
		equalJSON(result.Checks[finding.CheckProxmoxBackupStale].Data, `{"applicable":true,"vmid":303,"node":"pve1","last_success_at":"2026-08-20T02:00:00Z","expected_within_seconds":93600}`) &&
		equalJSON(result.Checks[finding.CheckProxmoxStorage].Data, `{"applicable":true,"datastores":[{"node":"pve1","storage":"local-lvm","pct":95}]}`) &&
		equalJSON(result.Checks[finding.CheckZpoolHealth].Data, `{"applicable":true,"pools":[{"pool":"tank","health":"DEGRADED","scrub_errors":3}]}`)
}

func checkApplicable(result CheckResult, want bool) bool {
	if result.Status != StatusOK {
		return false
	}
	var payload struct {
		Applicable *bool `json:"applicable"`
	}
	if err := json.Unmarshal(result.Data, &payload); err != nil {
		return false
	}
	return payload.Applicable != nil && *payload.Applicable == want
}

func equalJSON(got json.RawMessage, want string) bool {
	return canonicalJSON(got) == canonicalJSON(json.RawMessage(want))
}
