package finding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"localirs/internal/host"
)

const (
	CheckHostUnreachable = "host_unreachable"
	CheckDiskPressure    = "disk_pressure"
	CheckContainerState  = "container_state"
	CheckSystemdFailed   = "systemd_failed"
	CheckOOMKill         = "oom_kill"
	CheckOSEOL           = "os_eol"
	CheckSecurityUpdates = "security_updates"
	CheckRebootRequired  = "reboot_required"
	CheckImageStale      = "image_stale"
	CheckImageCVE        = "image_cve"
	CheckZpoolHealth     = "zpool_health"
	// CheckServiceDown is an important service (internal/alerts) that is not
	// running. Its subject is the service's name; an UnavailableSubject
	// finding means the services on that host could not be looked at.
	CheckServiceDown = "service_down"
	// CheckServiceUnits is the collector block behind it: the state of the
	// systemd units the alerts file names.
	CheckServiceUnits  = "service_units"
	UnavailableSubject = "__unavailable__"

	SeverityCritical = "critical"
	SeverityWarning  = "warning"
	SeverityInfo     = "info"

	StatusOK          = "ok"
	StatusUnavailable = "unavailable"
)

type LifecycleStatus string

const (
	LifecycleNew      LifecycleStatus = "new"
	LifecycleOngoing  LifecycleStatus = "ongoing"
	LifecycleResolved LifecycleStatus = "resolved"
)

type Disposition string

const (
	DispositionActive     Disposition = "active"
	DispositionAcked      Disposition = "acked"
	DispositionSuppressed Disposition = "suppressed"
)

type HostInput struct {
	Host      host.Host
	Present   bool
	Reachable bool
	Checks    map[string]CheckInput
}

type CheckInput struct {
	Status string
	Reason string
	Data   json.RawMessage
}

type Input struct {
	Sweep string
	// RunID is the local sweep run the document came from.
	RunID       uuid.UUID
	CollectedAt time.Time
	Hosts       []HostInput
}

type Observation struct {
	HostID   uuid.UUID
	Check    string
	Subject  string
	Severity string
	Evidence json.RawMessage
}

func (o Observation) Validate() error {
	if o.HostID == uuid.Nil {
		return errors.New("finding host ID must not be nil")
	}
	if strings.TrimSpace(o.Check) == "" {
		return errors.New("finding check must not be empty")
	}
	if strings.TrimSpace(o.Subject) == "" {
		return errors.New("finding subject must not be empty")
	}
	switch o.Severity {
	case SeverityCritical, SeverityWarning, SeverityInfo:
		return nil
	default:
		return fmt.Errorf("unknown finding severity %q", o.Severity)
	}
}

// Coverage says a host/check was fully evaluated, so its open findings the
// batch did not observe can resolve. KeepPrefixes exempts findings whose
// subject is one of them or starts with it plus ":" -- for image_cve, the
// digests of images that could not be scanned this sweep, whose earlier
// findings (per image, or per CVE before 2026-10-13) are neither confirmed
// nor refuted.
type Coverage struct {
	HostID       uuid.UUID
	Check        string
	KeepPrefixes []string
}

// Keeps reports whether a finding subject is exempt from resolution.
func (c Coverage) Keeps(subject string) bool {
	for _, prefix := range c.KeepPrefixes {
		if subject == prefix || strings.HasPrefix(subject, prefix+":") {
			return true
		}
	}
	return false
}

type ContainerState struct {
	HostID       uuid.UUID
	Subject      string
	RestartCount int
}

// Container is one container from a host's latest container_state data:
// the image it runs and, when Compose started it, the project, folder and
// service. HostName, DatasetID and UpdatedAt are filled when it is listed.
type Container struct {
	HostID            uuid.UUID
	HostName          string
	Name              string
	State             string
	Image             string
	ImageID           string
	ComposeProject    string
	ComposeWorkingDir string
	ComposeService    string
	// DatasetID is the id of the sweep document the row came from: the local
	// sweep run id, or for a row written before LocalIRS ran its own sweeps,
	// the id of the external dataset. The API reports it as "dataset_id".
	DatasetID uuid.UUID
	UpdatedAt time.Time
}

// ContainerInventory replaces one host's container list. The evaluator
// emits it only when container_state succeeded, so a blind sweep keeps the
// previous list.
type ContainerInventory struct {
	HostID     uuid.UUID
	Containers []Container
}

type Batch struct {
	Observations    []Observation
	Coverage        []Coverage
	ContainerStates []ContainerState
	Inventories     []ContainerInventory
}

// Evaluator turns one parsed sweep into observations and authoritative
// coverage. Coverage is separate from observations because an empty healthy
// check must resolve old findings, while an unavailable check must leave them
// untouched.
type Evaluator interface {
	Evaluate(context.Context, Input) (Batch, error)
}

type Finding struct {
	FindingID       string
	HostID          uuid.UUID
	HostName        string
	Check           string
	Subject         string
	Severity        string
	LifecycleStatus LifecycleStatus
	Disposition     Disposition
	FirstSeen       time.Time
	// EpisodeStartedAt is FirstSeen for the first occurrence and the latest
	// reopen time after a resolution. It is stable across ongoing sweeps.
	EpisodeStartedAt time.Time
	// AlertStateEventID identifies the latest new, reopened, or severity
	// transition event. Each transition gets a distinct durable alert key.
	AlertStateEventID int64
	LastSeen          time.Time
	ResolvedAt        *time.Time
	Evidence          json.RawMessage
	// DatasetID is the id of the sweep document that last wrote the finding:
	// the local sweep run id, or for a finding last written before LocalIRS
	// ran its own sweeps, the id of the external dataset. The API reports it
	// as "dataset_id".
	DatasetID     uuid.UUID
	AckNote       string
	SuppressUntil *time.Time
}

// EffectiveStatus projects the two internal state dimensions into the public
// API vocabulary. Resolution always wins: a resolved issue is historical even
// if an old suppression or acknowledgement annotation remains attached.
func (f Finding) EffectiveStatus(now time.Time) string {
	if f.LifecycleStatus == LifecycleResolved {
		return string(LifecycleResolved)
	}
	if f.Disposition == DispositionSuppressed && (f.SuppressUntil == nil || f.SuppressUntil.After(now)) {
		return string(DispositionSuppressed)
	}
	if f.Disposition == DispositionAcked {
		return string(DispositionAcked)
	}
	return string(f.LifecycleStatus)
}

func IDFor(hostID uuid.UUID, check, subject string) string {
	digest := sha256.New()
	digest.Write(hostID[:])
	digest.Write([]byte{0})
	digest.Write([]byte(check))
	digest.Write([]byte{0})
	digest.Write([]byte(subject))
	return hex.EncodeToString(digest.Sum(nil))
}

// Query filters the findings list. The image checks are left out unless Check
// names one: they have a report of their own (ImageReport), and there are far
// more of them than of everything else together.
type Query struct {
	Host     string
	Check    string
	Status   string
	Severity string
}

// ImageChecks are the checks about container images that the image report
// covers.
var ImageChecks = []string{CheckImageCVE, CheckImageStale}

type Suppression struct {
	ID             uuid.UUID
	HostPattern    string
	CheckPattern   string
	SubjectPattern string
	ExpiresAt      *time.Time
	Note           string
	CreatedAt      time.Time
}

type SuppressionInput struct {
	HostPattern    string
	CheckPattern   string
	SubjectPattern string
	ExpiresAt      *time.Time
	Note           string
}

var (
	ErrNotFound     = errors.New("finding not found")
	ErrInvalidInput = errors.New("invalid finding input")
)

// Repository is the operator-facing finding store. Sweep persistence uses
// the concrete storage transaction directly so observations, events, rule
// state, and processing markers commit together.
type Repository interface {
	ListFindings(context.Context, Query, time.Time) ([]Finding, error)
	Ack(context.Context, string, string, time.Time) error
	Suppress(context.Context, string, *time.Time, string, time.Time) error
	ListSuppressions(context.Context) ([]Suppression, error)
	CreateSuppression(context.Context, SuppressionInput, time.Time) (Suppression, error)
	DeleteSuppression(context.Context, uuid.UUID) error
}

// Alert is a finding the phone has been told about and not yet told is over,
// with the finding's present state.
type Alert struct {
	FindingID       string
	HostName        string
	HostEnabled     bool
	Check           string
	Subject         string
	Severity        string
	LifecycleStatus LifecycleStatus
	Evidence        json.RawMessage
	ResolvedAt      *time.Time
	// Since is when the problem started, LastSentAt when a message about it
	// last went out.
	Since      time.Time
	LastSentAt time.Time
}

// HostCheckKey joins a host name and a check into one map key.
func HostCheckKey(hostName, check string) string { return hostName + "\x00" + check }
