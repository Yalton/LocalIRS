package sweep

import (
	"errors"
	"testing"
)

const valid = `{
  "schema": "localirs.sweep.v1",
  "sweep": "fast",
  "hosts": {
    "serviceStore": {
      "reachable": true,
      "checks": {
        "disk_pressure": {"status": "ok", "data": [{"mount": "/", "pct": 41, "inode_pct": 3}]},
        "systemd_failed": {"status": "unavailable", "reason": "sudo denied"}
      }
    },
    "botbox": {"reachable": false, "checks": {}}
  }
}`

func TestParseAcceptsTheContract(t *testing.T) {
	payload, err := Parse([]byte(valid))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if payload.Sweep != "fast" {
		t.Fatalf("sweep = %q", payload.Sweep)
	}
	if len(payload.Hosts) != 2 {
		t.Fatalf("expected 2 hosts, got %d", len(payload.Hosts))
	}

	serviceStore := payload.Hosts["serviceStore"]
	if !serviceStore.Reachable {
		t.Fatalf("serviceStore should be reachable")
	}
	if got := serviceStore.Checks["disk_pressure"].Status; got != StatusOK {
		t.Fatalf("disk_pressure status = %q", got)
	}
	if got := serviceStore.Checks["systemd_failed"]; got.Status != StatusUnavailable || got.Reason != "sudo denied" {
		t.Fatalf("systemd_failed did not round-trip: %#v", got)
	}
}

func TestParseRejectsAnUnknownSchema(t *testing.T) {
	// A payload from a future or foreign producer must be refused loudly. A
	// parser that shrugged and read what it recognized would silently audit
	// a fraction of the fleet.
	const wrong = `{"schema": "localirs.sweep.v2", "sweep": "fast", "hosts": {"a": {"reachable": true, "checks": {}}}}`
	if _, err := Parse([]byte(wrong)); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestParseRejectsAnUnknownSweepName(t *testing.T) {
	const wrong = `{"schema": "localirs.sweep.v1", "sweep": "medium", "hosts": {"a": {"reachable": true, "checks": {}}}}`
	if _, err := Parse([]byte(wrong)); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestParseRejectsAnEmptyHostSet(t *testing.T) {
	// Zero hosts is not a quiet fleet, it is a broken sweep -- and treating it
	// as success would mark every host as simply "not reported" forever.
	const empty = `{"schema": "localirs.sweep.v1", "sweep": "fast", "hosts": {}}`
	if _, err := Parse([]byte(empty)); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestParseRejectsAnUnknownCheckStatus(t *testing.T) {
	const wrong = `{"schema": "localirs.sweep.v1", "sweep": "fast", "hosts": {"a": {"reachable": true, "checks": {"disk_pressure": {"status": "maybe"}}}}}`
	if _, err := Parse([]byte(wrong)); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestParseRequiresAReasonOnAnUnavailableCheck(t *testing.T) {
	// "unavailable" with no reason is a blind spot with no explanation, which
	// is exactly what the report's blind-spot section exists to prevent.
	const wrong = `{"schema": "localirs.sweep.v1", "sweep": "fast", "hosts": {"a": {"reachable": true, "checks": {"disk_pressure": {"status": "unavailable"}}}}}`
	if _, err := Parse([]byte(wrong)); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestParseRejectsMalformedJSON(t *testing.T) {
	if _, err := Parse([]byte("{not json")); !errors.Is(err, ErrInvalidPayload) {
		t.Fatalf("expected ErrInvalidPayload, got %v", err)
	}
}

func TestChecksSHA256IsStableAndSensitive(t *testing.T) {
	payload, err := Parse([]byte(valid))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	first := payload.Hosts["serviceStore"].ChecksSHA256()

	again, err := Parse([]byte(valid))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if again.Hosts["serviceStore"].ChecksSHA256() != first {
		t.Fatalf("the same payload must hash identically across parses")
	}

	changed, err := Parse([]byte(`{
	  "schema": "localirs.sweep.v1",
	  "sweep": "fast",
	  "hosts": {
	    "serviceStore": {
	      "reachable": true,
	      "checks": {
	        "disk_pressure": {"status": "ok", "data": [{"mount": "/", "pct": 42, "inode_pct": 3}]},
	        "systemd_failed": {"status": "unavailable", "reason": "sudo denied"}
	      }
	    }
	  }
	}`))
	if err != nil {
		t.Fatalf("parse changed: %v", err)
	}
	if changed.Hosts["serviceStore"].ChecksSHA256() == first {
		t.Fatalf("a changed check value must change the hash, or per-host change detection is blind")
	}
}

func TestChecksSHA256DetectsLargeIntegerChanges(t *testing.T) {
	// canonicalJSON must preserve large integers exactly, not convert them to
	// float64. Otherwise, values above 2^53 (nanosecond timestamps, byte counts,
	// inode numbers) collide: 9007199254740993 and 9007199254740992 both become
	// 9007199254740992 via float64. A changed value then fingerprints as
	// unchanged and is reported as quiet. A fingerprint that can miss a change
	// is worse than no fingerprint, because it is trusted.
	large1, err := Parse([]byte(`{"schema":"localirs.sweep.v1","sweep":"fast","hosts":{"h":{"reachable":true,"checks":{"n":{"status":"ok","data":9007199254740993}}}}}`))
	if err != nil {
		t.Fatalf("parse large1: %v", err)
	}
	large2, err := Parse([]byte(`{"schema":"localirs.sweep.v1","sweep":"fast","hosts":{"h":{"reachable":true,"checks":{"n":{"status":"ok","data":9007199254740992}}}}}`))
	if err != nil {
		t.Fatalf("parse large2: %v", err)
	}
	if large1.Hosts["h"].ChecksSHA256() == large2.Hosts["h"].ChecksSHA256() {
		t.Fatalf("two different large integers must produce different hashes; UseNumber() is not in effect")
	}
}

func TestChecksSHA256IsIndependentOfMapIterationOrder(t *testing.T) {
	// Go randomizes map iteration per instance, so hashing the same logical
	// check set from many freshly built maps is what actually proves the sort
	// is doing its job. The previous version of this test permuted JSON key
	// order, which encoding/json discards on the way into a map -- it
	// exercised nothing, and with two keys it would have missed a removed
	// sort about half the time.
	build := func() HostResult {
		checks := make(map[string]CheckResult, 8)
		for _, name := range []string{"zulu", "alpha", "mike", "bravo", "yankee", "charlie", "x-ray", "delta"} {
			checks[name] = CheckResult{Status: StatusOK}
		}
		return HostResult{Reachable: true, Checks: checks}
	}

	want := build().ChecksSHA256()
	for i := 0; i < 64; i++ {
		if got := build().ChecksSHA256(); got != want {
			t.Fatalf("iteration %d produced %s, want %s -- the hash depends on map order", i, got, want)
		}
	}
}
