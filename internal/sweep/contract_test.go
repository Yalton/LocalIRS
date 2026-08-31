package sweep

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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

	wantHosts := inventoryHosts(t)
	gotHosts := sorted(hostNames(payload.Hosts))
	if !slices.Equal(gotHosts, wantHosts) {
		t.Fatalf("slow fixture hosts = %#v, want inventory hosts %#v", gotHosts, wantHosts)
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

	var unavailableCheck bool
	var unreachable bool
	var notApplicableCheck bool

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
				continue
			}
			if checkApplicable(outcome, false) {
				notApplicableCheck = true
			}
		}
		if !slices.Equal(sorted(names), slowChecks) {
			t.Fatalf("reachable host %q checks = %#v, want %#v", name, sorted(names), slowChecks)
		}
	}

	if !notApplicableCheck || !unavailableCheck || !unreachable {
		t.Fatalf("slow fixture coverage not_applicable=%t unavailable=%t unreachable=%t", notApplicableCheck, unavailableCheck, unreachable)
	}
}

func TestParseRejectsInvalidSlowCheckStatusAndReason(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/sweep-slow-fixture.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	tests := []struct {
		name            string
		mutate          func(*Payload, string)
		wantErrorSuffix string
	}{
		{
			name: "unknown status",
			mutate: func(payload *Payload, hostName string) {
				setSlowFixtureCheck(payload, hostName, finding.CheckSecurityUpdates, func(check *CheckResult) {
					check.Status = CheckStatus("broken")
				})
			},
			wantErrorSuffix: `security_updates has unknown status "broken"`,
		},
		{
			name: "unavailable without reason",
			mutate: func(payload *Payload, hostName string) {
				setSlowFixtureCheck(payload, hostName, finding.CheckSecurityUpdates, func(check *CheckResult) {
					check.Reason = ""
				})
			},
			wantErrorSuffix: "security_updates is unavailable with no reason",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := Parse(raw)
			if err != nil {
				t.Fatalf("parse fixture: %v", err)
			}
			hostName := firstHostWithCheckStatus(t, payload, finding.CheckSecurityUpdates, StatusUnavailable)
			tc.mutate(&payload, hostName)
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
			wantError := hostName + "/" + tc.wantErrorSuffix
			if !strings.Contains(err.Error(), wantError) {
				t.Fatalf("Parse error = %q, want substring %q", err.Error(), wantError)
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

func firstHostWithCheckStatus(t *testing.T, payload Payload, checkName string, wantStatus CheckStatus) string {
	t.Helper()

	for hostName, result := range payload.Hosts {
		check, ok := result.Checks[checkName]
		if ok && check.Status == wantStatus {
			return hostName
		}
	}
	t.Fatalf("fixture host with %s status %q not found", checkName, wantStatus)
	return ""
}

func hostNames(hosts map[string]HostResult) []string {
	names := make([]string, 0, len(hosts))
	for name := range hosts {
		names = append(names, name)
	}
	return names
}

func inventoryHosts(t *testing.T) []string {
	t.Helper()

	raw, err := os.ReadFile("../../playbooks/inventory.yml")
	if err != nil {
		t.Fatalf("read inventory: %v", err)
	}

	var inventory struct {
		All struct {
			Children map[string]struct {
				Hosts map[string]any `yaml:"hosts"`
			} `yaml:"children"`
		} `yaml:"all"`
	}
	if err := yaml.Unmarshal(raw, &inventory); err != nil {
		t.Fatalf("parse inventory: %v", err)
	}

	names := make([]string, 0, 32)
	for _, child := range inventory.All.Children {
		for host := range child.Hosts {
			names = append(names, host)
		}
	}
	return sorted(names)
}
