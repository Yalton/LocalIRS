// Package maintenance holds the declared maintenance windows: recurring
// periods during which host unreachability is expected -- the scheduled
// Ansible reboot wave, a planned NAS restart -- and host_unreachable
// findings for the matching hosts are recorded and suppressed instead of
// paging the owner. Windows live in a small YAML file so the schedule is
// declared next to the inventory it describes, not baked into code.
//
// A window never hides a finding: ingest stores it with the suppressed
// disposition and the window's note, exactly like a manual suppression, and
// the finding pages again the moment the window closes if the host is still
// down. Windows suppress host_unreachable only; every other check keeps its
// normal severity.
package maintenance

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	// Embed the tzdata so a scheduled window's timezone resolves on any
	// host, even one stripped of /usr/share/zoneinfo.
	"gopkg.in/yaml.v3"
	_ "time/tzdata"

	"localirs/internal/finding"
)

// DefaultDuration is how long a window stays open when the file does not say.
const DefaultDuration = time.Hour

var ErrInvalid = errors.New("invalid maintenance window config")

// Window is one concrete occurrence of a schedule that covers a moment: the
// open interval [StartsAt, EndsAt) during which the host pattern's
// host_unreachable findings are expected.
type Window struct {
	Name        string
	HostPattern string
	StartsAt    time.Time
	EndsAt      time.Time
	Note        string
}

// schedule is one parsed window declaration. Every occurrence starts at the
// same wall-clock time (hour:minute, in loc), staying open for Duration, on
// dates the occurrence rule picks: either every EveryDays days from the
// anchor date, or the days of each month a dayRule names.
type schedule struct {
	name        string
	hostPattern string
	loc         *time.Location
	hour        int
	minute      int
	duration    time.Duration
	note        string
	// start is the anchor date at the scheduled wall-clock time, in loc.
	// It is set only by the interval rule.
	start     time.Time
	everyDays int
	days      *dayRule
}

// dayRule picks the days of a month a window can start on, the way cron's
// day-of-month field does: every odd day ("odd", which is what cron's "*/2"
// means and resets at each month boundary), every even day ("even"), or an
// explicit list.
type dayRule struct {
	odd  bool
	even bool
	set  map[int]struct{}
}

func (r dayRule) matches(day int) bool {
	switch {
	case r.odd:
		return day%2 == 1
	case r.even:
		return day%2 == 0
	default:
		_, ok := r.set[day]
		return ok
	}
}

// Set is the parsed maintenance window file. The zero Set declares no
// windows.
type Set struct {
	schedules []schedule
}

type windowFile struct {
	Windows []windowEntry `yaml:"windows"`
}

type windowEntry struct {
	Name      string `yaml:"name"`
	Hosts     string `yaml:"hosts"`
	Start     string `yaml:"start"`
	Timezone  string `yaml:"timezone"`
	EveryDays *int   `yaml:"every_days"`
	Anchor    string `yaml:"anchor"`
	Days      string `yaml:"days"`
	Duration  string `yaml:"duration"`
	Note      string `yaml:"note"`
}

// Parse reads a maintenance window file. An empty windows list is valid and
// declares no windows; anything malformed is an error naming the window.
func Parse(data []byte) (Set, error) {
	var file windowFile
	if err := yaml.Unmarshal(data, &file); err != nil {
		return Set{}, fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	set := Set{}
	for i, entry := range file.Windows {
		sc, err := entry.schedule(i)
		if err != nil {
			return Set{}, err
		}
		set.schedules = append(set.schedules, sc)
	}
	return set, nil
}

// LoadFile reads the maintenance window file at path. An empty path, or a
// path with no file behind it, yields the empty Set: the feature stays off
// until an operator declares windows, and main logs that verdict at startup.
// A file that exists but does not parse is an error.
func LoadFile(path string) (Set, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return Set{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Set{}, nil
		}
		return Set{}, fmt.Errorf("read maintenance config %s: %w", path, err)
	}
	set, err := Parse(data)
	if err != nil {
		return Set{}, fmt.Errorf("parse maintenance config %s: %w", path, err)
	}
	return set, nil
}

func (e windowEntry) schedule(index int) (schedule, error) {
	sc := schedule{
		name:        strings.TrimSpace(e.Name),
		hostPattern: strings.TrimSpace(e.Hosts),
		everyDays:   1,
		duration:    DefaultDuration,
	}
	where := fmt.Sprintf("windows[%d]", index)
	if sc.hostPattern == "" {
		return schedule{}, fmt.Errorf("%w: %s hosts must not be empty", ErrInvalid, where)
	}
	if strings.TrimSpace(e.Timezone) == "" {
		return schedule{}, fmt.Errorf("%w: %s timezone is required", ErrInvalid, where)
	}
	loc, err := time.LoadLocation(strings.TrimSpace(e.Timezone))
	if err != nil {
		return schedule{}, fmt.Errorf("%w: %s unknown timezone %q", ErrInvalid, where, e.Timezone)
	}
	sc.loc = loc

	hour, minute, err := parseClock(e.Start)
	if err != nil {
		return schedule{}, fmt.Errorf("%w: %s %s", ErrInvalid, where, err)
	}
	sc.hour, sc.minute = hour, minute

	days := strings.TrimSpace(e.Days)
	if days != "" {
		if e.EveryDays != nil || strings.TrimSpace(e.Anchor) != "" {
			return schedule{}, fmt.Errorf("%w: %s days cannot be combined with every_days or anchor", ErrInvalid, where)
		}
		rule, err := parseDayRule(days)
		if err != nil {
			return schedule{}, fmt.Errorf("%w: %s %s", ErrInvalid, where, err)
		}
		sc.days = &rule
	} else {
		if strings.TrimSpace(e.Anchor) == "" {
			return schedule{}, fmt.Errorf("%w: %s anchor is required (a YYYY-MM-DD date on which a window starts), or declare days", ErrInvalid, where)
		}
		anchor, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(e.Anchor), sc.loc)
		if err != nil {
			return schedule{}, fmt.Errorf("%w: %s anchor must be a YYYY-MM-DD date, got %q", ErrInvalid, where, e.Anchor)
		}
		sc.start = time.Date(anchor.Year(), anchor.Month(), anchor.Day(), hour, minute, 0, 0, sc.loc)
		if e.EveryDays != nil {
			sc.everyDays = *e.EveryDays
		}
		if sc.everyDays < 1 {
			return schedule{}, fmt.Errorf("%w: %s every_days must be at least 1", ErrInvalid, where)
		}
	}
	if strings.TrimSpace(e.Duration) != "" {
		duration, err := time.ParseDuration(strings.TrimSpace(e.Duration))
		if err != nil {
			return schedule{}, fmt.Errorf("%w: %s duration must be a Go duration like 90m, got %q", ErrInvalid, where, e.Duration)
		}
		sc.duration = duration
	}
	if sc.duration <= 0 {
		return schedule{}, fmt.Errorf("%w: %s duration must be positive", ErrInvalid, where)
	}
	if sc.note = strings.TrimSpace(e.Note); sc.note == "" {
		if sc.name != "" {
			sc.note = "maintenance window: " + sc.name
		} else {
			sc.note = "maintenance window for " + sc.hostPattern
		}
	}
	return sc, nil
}

// parseClock reads a 24-hour "HH:MM" wall-clock time.
func parseClock(value string) (hour, minute int, err error) {
	invalid := fmt.Errorf("start must be a 24-hour HH:MM time, got %q", value)
	parts := strings.Split(strings.TrimSpace(value), ":")
	if len(parts) != 2 {
		return 0, 0, invalid
	}
	hour, err1 := strconv.Atoi(parts[0])
	minute, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || len(parts[0]) > 2 || len(parts[1]) > 2 {
		return 0, 0, invalid
	}
	if hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, 0, invalid
	}
	return hour, minute, nil
}

// Empty reports whether the Set declares no windows.
func (s Set) Empty() bool { return len(s.schedules) == 0 }

// Count is how many schedules the Set declares.
func (s Set) Count() int { return len(s.schedules) }

// parseDayRule reads a "days" value: "odd", "even", or a comma-separated
// list of day-of-month numbers from 1 to 31.
func parseDayRule(value string) (dayRule, error) {
	switch strings.ToLower(value) {
	case "odd":
		return dayRule{odd: true}, nil
	case "even":
		return dayRule{even: true}, nil
	}
	rule := dayRule{set: make(map[int]struct{})}
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		day, err := strconv.Atoi(part)
		if err != nil || day < 1 || day > 31 {
			return dayRule{}, fmt.Errorf("days must be \"odd\", \"even\" or a list of day numbers 1-31, got %q", value)
		}
		rule.set[day] = struct{}{}
	}
	return rule, nil
}

// ActiveAt returns every window occurrence open at the given moment. The
// window is half-open: a moment equal to StartsAt is inside, one equal to
// EndsAt is not.
func (s Set) ActiveAt(at time.Time) []Window {
	var windows []Window
	for _, sc := range s.schedules {
		for _, start := range sc.startsAround(at) {
			end := start.Add(sc.duration)
			if at.Before(start) || !at.Before(end) {
				continue
			}
			windows = append(windows, Window{
				Name:        sc.name,
				HostPattern: sc.hostPattern,
				StartsAt:    start.UTC(),
				EndsAt:      end.UTC(),
				Note:        sc.note,
			})
		}
	}
	return windows
}

// Suppressions turns the windows open at a moment into finding suppressions
// for the ingest path: host_unreachable only, matching hosts, expiring with
// the window. A host still unreachable after the window closes pages again
// through the normal suppression-expiry lifecycle.
func (s Set) Suppressions(at time.Time) []finding.Suppression {
	active := s.ActiveAt(at)
	result := make([]finding.Suppression, 0, len(active))
	for _, window := range active {
		until := window.EndsAt
		result = append(result, finding.Suppression{
			HostPattern:    window.HostPattern,
			CheckPattern:   finding.CheckHostUnreachable,
			SubjectPattern: "*",
			ExpiresAt:      &until,
			Note:           window.Note,
		})
	}
	return result
}

// startsAround returns the occurrence start times that could cover at, from
// both rules. The interval rule checks the neighbours of the floor index to
// absorb a DST transition, which can move an occurrence by up to an hour
// away from naive day arithmetic; the day rule checks the days around at,
// which also carries a window across a month boundary (the 31st's window
// reaching into the 1st when it runs long, and odd-day restarts).
func (sc schedule) startsAround(at time.Time) []time.Time {
	atLocal := at.In(sc.loc)
	if sc.days != nil {
		var starts []time.Time
		for offset := -1; offset <= 1; offset++ {
			day := atLocal.AddDate(0, 0, offset)
			if !sc.days.matches(day.Day()) {
				continue
			}
			starts = append(starts, time.Date(day.Year(), day.Month(), day.Day(), sc.hour, sc.minute, 0, 0, sc.loc))
		}
		return starts
	}
	atMidnight := time.Date(atLocal.Year(), atLocal.Month(), atLocal.Day(), 0, 0, 0, 0, sc.loc)
	anchorMidnight := time.Date(sc.start.Year(), sc.start.Month(), sc.start.Day(), 0, 0, 0, 0, sc.loc)
	days := int(atMidnight.Sub(anchorMidnight).Hours() / 24)
	k := floorDiv(days, sc.everyDays)
	starts := make([]time.Time, 0, 3)
	for _, candidate := range []int{k - 1, k, k + 1} {
		starts = append(starts, sc.start.AddDate(0, 0, candidate*sc.everyDays))
	}
	return starts
}

func floorDiv(numerator, denominator int) int {
	result := numerator / denominator
	if numerator%denominator != 0 && (numerator < 0) != (denominator < 0) {
		result--
	}
	return result
}
