package sweep

import (
	"os"
	"testing"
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
