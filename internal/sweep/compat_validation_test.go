package sweep

import (
	"encoding/json"
	"os"
	"testing"
)

func TestValidateSlowCompatPayloadAcceptsUnknownNodeStorageEvidenceAndRequiresWithheldCoverage(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/sweep-slow-fixture.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	payload, err := Parse(raw)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}

	host := payload.Hosts["serviceStore"]
	host.Checks["proxmox_storage"] = CheckResult{
		Status: StatusOK,
		Data: json.RawMessage(`{
			"applicable": true,
			"datastores": [
				{"node":"godmachine","storage":"local-lvm","pct":95}
			],
			"unavailable": [
				{"check":"proxmox_storage","node":"roguebox","storage":"mystery-store","reason":"proxmox storage node missing from inventory"}
			]
		}`),
	}
	payload.Hosts["serviceStore"] = host

	mutated, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	if err := ValidateSlowCompatPayload(mutated); err != nil {
		t.Fatalf("ValidateSlowCompatPayload: %v", err)
	}
}

func TestValidateSlowPayloadAcceptsHealthyRealCaptureAndRejectsMalformed(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/sweep-slow-fixture.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	if err := ValidateSlowPayload(raw); err != nil {
		t.Fatalf("ValidateSlowPayload should accept healthy slow capture without unavailable evidence: %v", err)
	}
	if err := ValidateSlowCompatPayload(raw); err == nil {
		t.Fatalf("ValidateSlowCompatPayload should still require unavailable storage evidence")
	}
	if err := ValidateSlowPayload([]byte(`{"sweep":"fast","hosts":{}}`)); err == nil {
		t.Fatalf("ValidateSlowPayload should reject non-slow sweep payload")
	}
	if err := ValidateSlowPayload([]byte(`not-json`)); err == nil {
		t.Fatalf("ValidateSlowPayload should reject malformed JSON")
	}
}
