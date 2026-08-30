package sweep

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

var ErrInvalidPayload = errors.New("invalid sweep payload")

// SchemaV1 is the only payload version this build understands. The field is
// checked rather than ignored so a producer that changes shape is refused
// loudly: a parser that read whatever it recognized from an unknown version
// would audit a fraction of the fleet and report success.
const SchemaV1 = "localirs.sweep.v1"

// CheckStatus is what a check reports about itself. There are exactly two
// values. `data` is a FIELD, not a status -- the spec's prose says "ok, data,
// or unavailable", but its own example shows data accompanying an ok status,
// and that is the shape implemented here.
type CheckStatus string

const (
	StatusOK          CheckStatus = "ok"
	StatusUnavailable CheckStatus = "unavailable"
)

// sweepNames is closed for the same reason SchemaV1 is checked: a sweep name
// nothing recognizes has no interval, no schedule, and no meaning downstream.
var sweepNames = map[string]bool{"fast": true, "slow": true}

type Payload struct {
	Schema string                `json:"schema"`
	Sweep  string                `json:"sweep"`
	Hosts  map[string]HostResult `json:"hosts"`
}

type HostResult struct {
	Reachable bool                   `json:"reachable"`
	Checks    map[string]CheckResult `json:"checks"`
}

// CheckResult is one check's outcome on one host. An unavailable check always
// carries a reason: a blind spot with no explanation is precisely what the
// report's blind-spot section exists to surface, and one with no reason cannot
// be acted on.
type CheckResult struct {
	Status CheckStatus     `json:"status"`
	Data   json.RawMessage `json:"data,omitempty"`
	Reason string          `json:"reason,omitempty"`
}

// Parse validates a raw sweep payload into the contract. Every rejection wraps
// ErrInvalidPayload so the ingestion path can record one visible `invalid`
// sweep rather than distinguishing a dozen failure types it would treat alike.
func Parse(raw []byte) (Payload, error) {
	var payload Payload
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return Payload{}, fmt.Errorf("%w: %s", ErrInvalidPayload, err)
	}

	if payload.Schema != SchemaV1 {
		return Payload{}, fmt.Errorf("%w: schema is %q, this build understands only %q", ErrInvalidPayload, payload.Schema, SchemaV1)
	}
	if !sweepNames[payload.Sweep] {
		return Payload{}, fmt.Errorf("%w: unknown sweep name %q", ErrInvalidPayload, payload.Sweep)
	}
	if len(payload.Hosts) == 0 {
		return Payload{}, fmt.Errorf("%w: no hosts reported; an empty sweep is a broken sweep, not a quiet fleet", ErrInvalidPayload)
	}

	for name, result := range payload.Hosts {
		for check, outcome := range result.Checks {
			switch outcome.Status {
			case StatusOK:
			case StatusUnavailable:
				if outcome.Reason == "" {
					return Payload{}, fmt.Errorf("%w: %s/%s is unavailable with no reason", ErrInvalidPayload, name, check)
				}
			default:
				return Payload{}, fmt.Errorf("%w: %s/%s has unknown status %q", ErrInvalidPayload, name, check, outcome.Status)
			}
		}
	}
	return payload, nil
}

// ChecksSHA256 fingerprints one host's check block for per-host change
// detection. Keys are sorted before hashing because Ansible does not guarantee
// map order, and a hash sensitive to it would mark every host changed on every
// sweep -- which is the same as detecting nothing.
func (h HostResult) ChecksSHA256() string {
	names := make([]string, 0, len(h.Checks))
	for name := range h.Checks {
		names = append(names, name)
	}
	sort.Strings(names)

	digest := sha256.New()
	fmt.Fprintf(digest, "reachable=%t\n", h.Reachable)
	for _, name := range names {
		outcome := h.Checks[name]
		fmt.Fprintf(digest, "%s\x00%s\x00%s\x00%s\n", name, outcome.Status, outcome.Reason, canonicalJSON(outcome.Data))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// canonicalJSON re-marshals a raw value through Go's encoder so that
// insignificant formatting differences -- whitespace, key order within a
// nested object -- do not change the fingerprint.
func canonicalJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	// UseNumber, not a plain Unmarshal into any: JSON numbers would otherwise
	// become float64, whose 53-bit mantissa cannot hold the integers check
	// data legitimately carries -- nanosecond timestamps, byte counts, inode
	// numbers. Two distinct values above that range collide into one
	// canonical string, so a host whose value actually changed would
	// fingerprint as unchanged and be reported as quiet. A fingerprint that
	// can miss a change is worse than no fingerprint, because it is trusted.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return string(raw)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return string(raw)
	}
	return string(encoded)
}
