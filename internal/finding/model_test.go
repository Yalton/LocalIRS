package finding

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestIDForIsStableAndUsesEveryIdentityComponent(t *testing.T) {
	hostID := uuid.New()
	base := IDFor(hostID, CheckDiskPressure, "/")
	if base != IDFor(hostID, CheckDiskPressure, "/") {
		t.Fatalf("same finding identity produced different IDs")
	}
	for name, got := range map[string]string{
		"host":    IDFor(uuid.New(), CheckDiskPressure, "/"),
		"check":   IDFor(hostID, CheckContainerState, "/"),
		"subject": IDFor(hostID, CheckDiskPressure, "/var"),
	} {
		if got == base {
			t.Fatalf("changing %s did not change finding ID", name)
		}
	}
}

func TestEffectiveStatusPrecedence(t *testing.T) {
	now := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	finding := Finding{LifecycleStatus: LifecycleNew, Disposition: DispositionActive}
	if got := finding.EffectiveStatus(now); got != string(LifecycleNew) {
		t.Fatalf("active status = %q", got)
	}
	finding.Disposition = DispositionAcked
	if got := finding.EffectiveStatus(now); got != string(DispositionAcked) {
		t.Fatalf("acked status = %q", got)
	}
	until := now.Add(time.Hour)
	finding.Disposition, finding.SuppressUntil = DispositionSuppressed, &until
	if got := finding.EffectiveStatus(now); got != string(DispositionSuppressed) {
		t.Fatalf("suppressed status = %q", got)
	}
	finding.LifecycleStatus = LifecycleResolved
	if got := finding.EffectiveStatus(now); got != string(LifecycleResolved) {
		t.Fatalf("resolved status = %q", got)
	}
}

func TestInputZeroValueLeavesSweepEmpty(t *testing.T) {
	var input Input
	if input.Sweep != "" {
		t.Fatalf("zero-value sweep = %q, want empty", input.Sweep)
	}
}
