package maintenance

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"localirs/internal/finding"
)

const completeWindow = `
windows:
  - name: scheduled-reboot-wave
    hosts: "*"
    start: "04:00"
    timezone: America/Chicago
    every_days: 2
    anchor: 2026-12-17
    duration: 90m
    note: "Ansible scheduled maintenance reboot wave"
`

func mustParse(t *testing.T, data string) Set {
	t.Helper()
	set, err := Parse([]byte(data))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return set
}

func chicago() *time.Location {
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		panic(err)
	}
	return loc
}

func TestParseReadsACompleteWindow(t *testing.T) {
	set := mustParse(t, completeWindow)
	if set.Empty() || set.Count() != 1 {
		t.Fatalf("set = empty %v count %d, want one window", set.Empty(), set.Count())
	}
	window := set.ActiveAt(time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC))[0]
	if window.Name != "scheduled-reboot-wave" || window.HostPattern != "*" {
		t.Fatalf("window = %#v", window)
	}
	// 04:00 CST on 2026-12-17 is 10:00 UTC; the window runs 90 minutes.
	if !window.StartsAt.Equal(time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("start = %v, want 10:00 UTC", window.StartsAt)
	}
	if !window.EndsAt.Equal(time.Date(2026, 12, 17, 11, 30, 0, 0, time.UTC)) {
		t.Fatalf("end = %v, want 11:30 UTC", window.EndsAt)
	}
	if window.Note != "Ansible scheduled maintenance reboot wave" {
		t.Fatalf("note = %q", window.Note)
	}
}

func TestParseAppliesDefaultsAndDerivesANote(t *testing.T) {
	set := mustParse(t, `
windows:
  - hosts: agentbox
    start: 02:30
    timezone: UTC
    anchor: 2026-12-01
`)
	if set.Count() != 1 {
		t.Fatalf("count = %d, want 1", set.Count())
	}
	// Defaults: every day, one hour open.
	in := time.Date(2026, 12, 3, 2, 30, 0, 0, time.UTC)
	active := set.ActiveAt(in)
	if len(active) != 1 {
		t.Fatalf("active at %v = %d windows, want 1", in, len(active))
	}
	if active[0].EndsAt.Sub(active[0].StartsAt) != DefaultDuration {
		t.Fatalf("duration = %v, want %v", active[0].EndsAt.Sub(active[0].StartsAt), DefaultDuration)
	}
	if active[0].Note != "maintenance window for agentbox" {
		t.Fatalf("note = %q", active[0].Note)
	}
}

func TestParseRejectsMalformedWindows(t *testing.T) {
	cases := map[string]string{
		"missing hosts": `
windows:
  - start: "04:00"
    timezone: UTC
    anchor: 2026-12-17
`,
		"missing timezone": `
windows:
  - hosts: "*"
    start: "04:00"
    anchor: 2026-12-17
`,
		"unknown timezone": `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: Midgard
    anchor: 2026-12-17
`,
		"missing start": `
windows:
  - hosts: "*"
    timezone: UTC
    anchor: 2026-12-17
`,
		"bad clock": `
windows:
  - hosts: "*"
    start: "25:00"
    timezone: UTC
    anchor: 2026-12-17
`,
		"missing anchor": `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: UTC
`,
		"bad anchor": `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: UTC
    anchor: tomorrow
`,
		"zero every_days": `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: UTC
    anchor: 2026-12-17
    every_days: 0
`,
		"negative duration": `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: UTC
    anchor: 2026-12-17
    duration: -5m
`,
		"bad duration": `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: UTC
    anchor: 2026-12-17
    duration: soon
`,
		"not a mapping": "- just\n- a\n- list",
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(data)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("parse error = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestParseAcceptsAnEmptyWindowList(t *testing.T) {
	set := mustParse(t, "windows: []\n")
	if !set.Empty() {
		t.Fatal("empty window list must produce an empty set")
	}
}

func TestActiveAtCoversTheScheduledOccurrenceOnly(t *testing.T) {
	set := mustParse(t, completeWindow)
	loc := chicago()
	cst := func(day, hour, minute int) time.Time {
		return time.Date(2026, 12, day, hour, minute, 0, 0, loc)
	}
	cases := []struct {
		at     time.Time
		active bool
	}{
		// The anchor day itself, one minute before the window opens.
		{cst(17, 3, 59), false},
		// The opening instant is inside; the closing instant is not.
		{cst(17, 4, 0), true},
		{cst(17, 5, 29), true},
		{cst(17, 5, 30), false},
		// The wave repeats every 2 days from the anchor: odd December days.
		{cst(15, 4, 0), true},
		{cst(18, 4, 0), false},
		{cst(19, 4, 30), true},
		{cst(31, 5, 0), true},
		// Far away in time.
		{cst(25, 12, 0), false},
		{time.Date(2027, 6, 1, 12, 0, 0, 0, time.UTC), false},
	}
	for _, item := range cases {
		active := set.ActiveAt(item.at)
		if item.active && len(active) != 1 {
			t.Fatalf("at %v: active = %d windows, want 1", item.at, len(active))
		}
		if !item.active && len(active) != 0 {
			t.Fatalf("at %v: active = %d windows (%v), want none", item.at, len(active), active)
		}
	}
}

func TestActiveAtKeepsTheWallClockTimeAcrossADSTTransition(t *testing.T) {
	// Chicago springs forward on 2026-11-01. The schedule is declared in
	// wall-clock time, so the occurrence after the transition still starts
	// at 04:00 local -- which is an hour later in UTC terms.
	set := mustParse(t, `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: America/Chicago
    every_days: 1
    anchor: 2026-10-30
`)
	before := set.ActiveAt(time.Date(2026, 10, 31, 9, 30, 0, 0, time.UTC))[0] // 04:30 CDT
	if before.StartsAt.Hour() != 9 || before.EndsAt.Hour() != 10 {
		t.Fatalf("pre-transition window = %v..%v, want 09:00..10:00 UTC", before.StartsAt, before.EndsAt)
	}
	after := set.ActiveAt(time.Date(2026, 11, 2, 10, 30, 0, 0, time.UTC))[0] // 04:30 CST = 10:30 UTC
	if after.StartsAt.Hour() != 10 || after.EndsAt.Hour() != 11 {
		t.Fatalf("post-transition window = %v..%v, want 10:00..11:00 UTC", after.StartsAt, after.EndsAt)
	}
}

func TestSuppressionsCoverHostUnreachableOnly(t *testing.T) {
	set := mustParse(t, completeWindow)
	at := time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC)
	suppressions := set.Suppressions(at)
	if len(suppressions) != 1 {
		t.Fatalf("suppressions = %d, want 1", len(suppressions))
	}
	item := suppressions[0]
	if item.CheckPattern != finding.CheckHostUnreachable {
		t.Fatalf("check pattern = %q, want %q", item.CheckPattern, finding.CheckHostUnreachable)
	}
	if item.SubjectPattern != "*" || item.HostPattern != "*" {
		t.Fatalf("patterns = %q/%q", item.HostPattern, item.SubjectPattern)
	}
	if item.ExpiresAt == nil || !item.ExpiresAt.Equal(time.Date(2026, 12, 17, 11, 30, 0, 0, time.UTC)) {
		t.Fatalf("expires = %v, want the window close", item.ExpiresAt)
	}
	if item.Note == "" {
		t.Fatal("suppression note must not be empty; it becomes the finding event note")
	}
	if len(set.Suppressions(time.Date(2026, 12, 18, 10, 30, 0, 0, time.UTC))) != 0 {
		t.Fatal("no suppression outside a window")
	}
}

func TestLoadFileTreatsAMissingFileAsOff(t *testing.T) {
	set, err := LoadFile(filepath.Join(t.TempDir(), "maintenance.yml"))
	if err != nil || !set.Empty() {
		t.Fatalf("load missing file = %#v, %v; want an empty set and no error", set, err)
	}
	if set, err := LoadFile("  "); err != nil || !set.Empty() {
		t.Fatalf("load empty path = %#v, %v; want an empty set and no error", set, err)
	}
}

func TestLoadFileFailsOnAnUnparseableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maintenance.yml")
	if err := os.WriteFile(path, []byte("windows:\n  - hosts: 42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFile(path); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("load bad file error = %v, want an error naming %s", err, path)
	}
}

func TestFloorDivRoundsTowardNegativeInfinity(t *testing.T) {
	cases := []struct {
		num, den, want int
	}{
		{0, 2, 0}, {1, 2, 0}, {3, 2, 1}, {-1, 2, -1}, {-3, 2, -2}, {-4, 2, -2},
	}
	for _, item := range cases {
		if got := floorDiv(item.num, item.den); got != item.want {
			t.Fatalf("floorDiv(%d, %d) = %d, want %d", item.num, item.den, got, item.want)
		}
	}
}

func TestActiveAtDaysRuleMatchesCronOddDaysAcrossMonthBoundaries(t *testing.T) {
	// The deployed reboot wave runs on cron "0 4 */2", which means odd days
	// of the month and restarts at 1 on the first of each month. An
	// every-days-from-anchor rule would drift there; the odd-day rule does
	// not.
	set := mustParse(t, `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: America/Chicago
    days: odd
    duration: 90m
`)
	cases := []struct {
		at     time.Time
		active bool
	}{
		{time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC), true},  // 04:30 CST odd day
		{time.Date(2026, 12, 18, 10, 30, 0, 0, time.UTC), false}, // even day
		{time.Date(2026, 12, 31, 10, 30, 0, 0, time.UTC), true},  // 31st, odd
		{time.Date(2027, 1, 1, 10, 30, 0, 0, time.UTC), true},    // month restarts at odd 1
		{time.Date(2027, 1, 2, 10, 30, 0, 0, time.UTC), false},   // even
		{time.Date(2027, 1, 3, 10, 30, 0, 0, time.UTC), true},    // odd
		{time.Date(2026, 12, 17, 9, 59, 0, 0, time.UTC), false},  // before 04:00 CST
		{time.Date(2026, 12, 17, 11, 30, 0, 0, time.UTC), false}, // window closed
	}
	for _, item := range cases {
		active := set.ActiveAt(item.at)
		if item.active != (len(active) == 1) {
			t.Fatalf("at %v: active = %v, want active=%v", item.at, active, item.active)
		}
	}
}

func TestActiveAtDaysRuleWithExplicitDays(t *testing.T) {
	set := mustParse(t, `
windows:
  - hosts: "truenas"
    start: "02:00"
    timezone: UTC
    days: 1,15
`)
	if len(set.ActiveAt(time.Date(2026, 12, 15, 2, 30, 0, 0, time.UTC))) != 1 {
		t.Fatal("the 15th must open the window")
	}
	if len(set.ActiveAt(time.Date(2026, 12, 16, 2, 30, 0, 0, time.UTC))) != 0 {
		t.Fatal("the 16th must not")
	}
	if len(set.ActiveAt(time.Date(2027, 1, 1, 2, 30, 0, 0, time.UTC))) != 1 {
		t.Fatal("the 1st must open the window in any month")
	}
}

func TestParseRejectsConflictingOrBadDays(t *testing.T) {
	cases := map[string]string{
		"days with anchor": `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: UTC
    days: odd
    anchor: 2026-12-17
`,
		"days with every_days": `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: UTC
    days: odd
    every_days: 2
`,
		"day out of range": `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: UTC
    days: 32
`,
		"garbage days": `
windows:
  - hosts: "*"
    start: "04:00"
    timezone: UTC
    days: sometimes
`,
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(data)); !errors.Is(err, ErrInvalid) {
				t.Fatalf("parse error = %v, want ErrInvalid", err)
			}
		})
	}
}

// TestTheShippedWindowFileParses pins the file the deploy ships: it must
// parse, declare the scheduled reboot wave, and be open during the wave the
// bead was filed for (2026-12-17, 04:04-04:15 CST).
func TestTheShippedWindowFileParses(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "playbooks", "maintenance.yml"))
	if err != nil {
		t.Fatalf("read shipped maintenance file: %v", err)
	}
	set, err := Parse(data)
	if err != nil {
		t.Fatalf("parse shipped maintenance file: %v", err)
	}
	if set.Empty() {
		t.Fatal("the shipped file declares no windows")
	}
	at := time.Date(2026, 12, 17, 10, 10, 0, 0, time.UTC) // 04:10 CST, inside the wave
	active := set.ActiveAt(at)
	if len(active) != 1 || active[0].HostPattern != "*" {
		t.Fatalf("active at the 2026-12-17 wave = %v, want one all-hosts window", active)
	}
}
