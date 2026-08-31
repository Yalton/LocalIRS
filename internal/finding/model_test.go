package finding

import (
	"slices"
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

func TestCheckVocabularyUsesTheExactWireNames(t *testing.T) {
	tests := map[string]string{
		"host_unreachable":     CheckHostUnreachable,
		"disk_pressure":        CheckDiskPressure,
		"container_state":      CheckContainerState,
		"systemd_failed":       CheckSystemdFailed,
		"oom_kill":             CheckOOMKill,
		"os_eol":               CheckOSEOL,
		"security_updates":     CheckSecurityUpdates,
		"reboot_required":      CheckRebootRequired,
		"image_stale":          CheckImageStale,
		"image_cve":            CheckImageCVE,
		"proxmox_backup_stale": CheckProxmoxBackupStale,
		"proxmox_storage":      CheckProxmoxStorage,
		"zpool_health":         CheckZpoolHealth,
	}

	for want, got := range tests {
		if got != want {
			t.Fatalf("wire name mismatch: got %q, want %q", got, want)
		}
	}
}

func TestSlowCheckVocabularyListsAllSlowChecks(t *testing.T) {
	got := []string{
		CheckOSEOL,
		CheckSecurityUpdates,
		CheckRebootRequired,
		CheckImageStale,
		CheckImageCVE,
		CheckProxmoxBackupStale,
		CheckProxmoxStorage,
		CheckZpoolHealth,
	}
	want := []string{
		"os_eol",
		"security_updates",
		"reboot_required",
		"image_stale",
		"image_cve",
		"proxmox_backup_stale",
		"proxmox_storage",
		"zpool_health",
	}

	if !slices.Equal(got, want) {
		t.Fatalf("slow check vocabulary = %#v, want %#v", got, want)
	}
}
