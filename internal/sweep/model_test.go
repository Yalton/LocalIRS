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

func TestChecksSHA256IgnoresKeyOrder(t *testing.T) {
	// Ansible does not guarantee key order, and a hash that changed with it
	// would report every host as changed on every sweep.
	a, err := Parse([]byte(`{"schema":"localirs.sweep.v1","sweep":"fast","hosts":{"h":{"reachable":true,"checks":{"x":{"status":"ok"},"y":{"status":"ok"}}}}}`))
	if err != nil {
		t.Fatalf("parse a: %v", err)
	}
	b, err := Parse([]byte(`{"schema":"localirs.sweep.v1","sweep":"fast","hosts":{"h":{"reachable":true,"checks":{"y":{"status":"ok"},"x":{"status":"ok"}}}}}`))
	if err != nil {
		t.Fatalf("parse b: %v", err)
	}
	if a.Hosts["h"].ChecksSHA256() != b.Hosts["h"].ChecksSHA256() {
		t.Fatalf("check key order must not affect the hash")
	}
}
