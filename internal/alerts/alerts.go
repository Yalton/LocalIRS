// Package alerts reads the alerts file: which services send a message
// when they die and to whom, and how long LocalIRS waits before it sends. The file is
// plain YAML that ships beside the inventory (playbooks/alerts.yml), so
// changing what is watched never needs a code change.
package alerts

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	// Embed the tzdata so the file's timezone resolves on any host.
	_ "time/tzdata"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultWait is how long something must stay down before a message goes
	// out. With a sweep every five minutes that means two sweeps in a row, so
	// a deploy that restarts a container for a minute sends nothing.
	DefaultWait = 5 * time.Minute
	// DefaultBlindAfter is how long LocalIRS may be unable to look at an
	// important service before it says so.
	DefaultBlindAfter = time.Hour
	// DefaultRemindEvery is how often a message repeats while the problem
	// stays.
	DefaultRemindEvery = 24 * time.Hour
)

var ErrInvalid = errors.New("invalid alerts config")

// SendTo is who hears about a service that is down. The zero value is the
// phone.
type SendTo string

const (
	SendToPhone SendTo = "phone"
	SendToAgent SendTo = "agent"
	SendToBoth  SendTo = "both"
)

func (s SendTo) Phone() bool { return s != SendToAgent }
func (s SendTo) Agent() bool { return s == SendToAgent || s == SendToBoth }

// Service is one important service: the containers and systemd units that
// must run on one machine for it to work.
type Service struct {
	Name       string
	Machine    string
	Containers []string
	Units      []string
	// Alert is the on/off switch. A service that is off is not looked at.
	Alert bool
	// Wait overrides Config.Wait for this service; zero means use it.
	Wait   time.Duration
	SendTo SendTo
	// FirstStep is what the message tells the reader to do first. Empty
	// means a standard text.
	FirstStep string
}

// Config is the parsed alerts file.
type Config struct {
	Timezone    *time.Location
	Wait        time.Duration
	BlindAfter  time.Duration
	RemindEvery time.Duration
	// WatchAddress is where the watch health route is also served, for a
	// watcher on another machine. Empty keeps it on the main address only.
	WatchAddress string
	Services     []Service
	// Stopped names the containers that are stopped on purpose, by machine.
	Stopped map[string][]string
}

// Default is the configuration of a LocalIRS without an alerts file: no
// important services, standard waits, times in UTC.
func Default() Config {
	return Config{Timezone: time.UTC, Wait: DefaultWait, BlindAfter: DefaultBlindAfter, RemindEvery: DefaultRemindEvery}
}

type file struct {
	Timezone     string         `yaml:"timezone"`
	Wait         string         `yaml:"wait"`
	BlindAfter   string         `yaml:"blind_after"`
	RemindEvery  string         `yaml:"remind_every"`
	WatchAddress string         `yaml:"watch_address"`
	Services     []serviceEntry `yaml:"services"`
	Stopped      []stoppedEntry `yaml:"stopped_on_purpose"`
}

type stoppedEntry struct {
	Machine    string   `yaml:"machine"`
	Containers []string `yaml:"containers"`
}

type serviceEntry struct {
	Name      string   `yaml:"name"`
	Machine   string   `yaml:"machine"`
	LookFor   []string `yaml:"look_for"`
	Alert     *bool    `yaml:"alert"`
	Wait      string   `yaml:"wait"`
	SendTo    string   `yaml:"send_to"`
	FirstStep string   `yaml:"first_step"`
}

var (
	containerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	// unitName allows what systemd allows, and never a leading dash: the
	// name becomes an argument of systemctl.
	unitName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9:_.\\@-]*\.[a-z]+$`)
)

// Parse reads an alerts file. An unknown key is an error, so a typing mistake
// cannot quietly leave a service unwatched.
func Parse(data []byte) (Config, error) {
	var f file
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("%w: %s", ErrInvalid, err)
	}
	cfg := Default()
	if zone := strings.TrimSpace(f.Timezone); zone != "" {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			return Config{}, fmt.Errorf("%w: unknown timezone %q", ErrInvalid, zone)
		}
		cfg.Timezone = loc
	}
	for _, item := range []struct {
		name, value string
		target      *time.Duration
	}{
		{"wait", f.Wait, &cfg.Wait},
		{"blind_after", f.BlindAfter, &cfg.BlindAfter},
		{"remind_every", f.RemindEvery, &cfg.RemindEvery},
	} {
		if err := parseDuration(item.name, item.value, item.target); err != nil {
			return Config{}, err
		}
	}
	if cfg.WatchAddress = strings.TrimSpace(f.WatchAddress); cfg.WatchAddress != "" {
		if _, _, err := net.SplitHostPort(cfg.WatchAddress); err != nil {
			return Config{}, fmt.Errorf("%w: watch_address must be an address and port such as 0.0.0.0:8091, got %q", ErrInvalid, cfg.WatchAddress)
		}
	}
	seen := map[string]bool{}
	for i, entry := range f.Services {
		service, err := entry.service(i)
		if err != nil {
			return Config{}, err
		}
		if seen[service.Name] {
			return Config{}, fmt.Errorf("%w: two services are named %q", ErrInvalid, service.Name)
		}
		seen[service.Name] = true
		cfg.Services = append(cfg.Services, service)
	}
	if err := cfg.readStopped(f.Stopped); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// readStopped fills Stopped. A container that must run for an important
// service cannot also be stopped on purpose.
func (c *Config) readStopped(entries []stoppedEntry) error {
	needed := map[[2]string]string{}
	for _, s := range c.On() {
		for _, name := range s.Containers {
			needed[[2]string{s.Machine, name}] = s.Name
		}
	}
	for i, entry := range entries {
		machine := strings.TrimSpace(entry.Machine)
		if machine == "" {
			return fmt.Errorf("%w: stopped_on_purpose[%d] has no machine", ErrInvalid, i)
		}
		for _, name := range entry.Containers {
			if name = strings.TrimSpace(name); !containerName.MatchString(name) {
				return fmt.Errorf("%w: stopped_on_purpose on %s: %q is not a container name", ErrInvalid, machine, name)
			}
			if service, ok := needed[[2]string{machine, name}]; ok {
				return fmt.Errorf("%w: container %s on %s is stopped_on_purpose, but the service %q needs it", ErrInvalid, name, machine, service)
			}
			if c.Stopped == nil {
				c.Stopped = map[string][]string{}
			}
			c.Stopped[machine] = append(c.Stopped[machine], name)
		}
	}
	return nil
}

func parseDuration(name, value string, target *time.Duration) error {
	if value = strings.TrimSpace(value); value == "" {
		return nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed < time.Minute {
		return fmt.Errorf("%w: %s must be a time of at least 1m, such as 5m or 24h, got %q", ErrInvalid, name, value)
	}
	*target = parsed
	return nil
}

func (e serviceEntry) service(index int) (Service, error) {
	s := Service{Name: strings.TrimSpace(e.Name), Machine: strings.TrimSpace(e.Machine), FirstStep: strings.TrimSpace(e.FirstStep), Alert: true}
	if s.Name == "" {
		return Service{}, fmt.Errorf("%w: services[%d] has no name", ErrInvalid, index)
	}
	// Two underscores are reserved for LocalIRS's own finding subjects.
	if strings.HasPrefix(s.Name, "__") {
		return Service{}, fmt.Errorf("%w: service name %q must not start with two underscores", ErrInvalid, s.Name)
	}
	if s.Machine == "" {
		return Service{}, fmt.Errorf("%w: service %q has no machine", ErrInvalid, s.Name)
	}
	if e.Alert != nil {
		s.Alert = *e.Alert
	}
	if err := parseDuration("service "+s.Name+" wait", e.Wait, &s.Wait); err != nil {
		return Service{}, err
	}
	switch s.SendTo = SendTo(strings.TrimSpace(e.SendTo)); s.SendTo {
	case "":
		s.SendTo = SendToPhone
	case SendToPhone, SendToAgent, SendToBoth:
	default:
		return Service{}, fmt.Errorf("%w: service %q: send_to must be phone, agent or both, got %q", ErrInvalid, s.Name, e.SendTo)
	}
	for _, item := range e.LookFor {
		kind, name, _ := strings.Cut(strings.TrimSpace(item), " ")
		name = strings.TrimSpace(name)
		switch {
		case kind == "container" && containerName.MatchString(name):
			s.Containers = append(s.Containers, name)
		case kind == "unit" && unitName.MatchString(name):
			s.Units = append(s.Units, name)
		default:
			return Service{}, fmt.Errorf("%w: service %q: look_for entries are \"container NAME\" or \"unit NAME.service\", got %q", ErrInvalid, s.Name, item)
		}
	}
	if len(s.Containers)+len(s.Units) == 0 {
		return Service{}, fmt.Errorf("%w: service %q has nothing in look_for", ErrInvalid, s.Name)
	}
	return s, nil
}

// LoadFile reads the alerts file at path. A missing file is the default
// configuration: found tells the caller, who should say so at startup.
func LoadFile(path string) (cfg Config, found bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), false, nil
	}
	if err != nil {
		return Config{}, false, fmt.Errorf("read alerts config %s: %w", path, err)
	}
	cfg, err = Parse(data)
	if err != nil {
		return Config{}, true, fmt.Errorf("parse alerts config %s: %w", path, err)
	}
	return cfg, true, nil
}

// CheckMachines reports entries whose machine is not in the inventory:
// nothing would ever look at them.
func (c Config) CheckMachines(machines []string) error {
	known := make(map[string]bool, len(machines))
	for _, name := range machines {
		known[name] = true
	}
	for _, s := range c.Services {
		if s.Alert && !known[s.Machine] {
			return fmt.Errorf("%w: service %q is on machine %q, which is not in the inventory (names are case-sensitive)", ErrInvalid, s.Name, s.Machine)
		}
	}
	for machine := range c.Stopped {
		if !known[machine] {
			return fmt.Errorf("%w: stopped_on_purpose names machine %q, which is not in the inventory (names are case-sensitive)", ErrInvalid, machine)
		}
	}
	return nil
}

// On returns the services that are switched on.
func (c Config) On() []Service {
	var on []Service
	for _, s := range c.Services {
		if s.Alert {
			on = append(on, s)
		}
	}
	return on
}

// UnitsByMachine lists the systemd units the fast sweep must ask each machine
// about. Containers need no list: the sweep reports every container.
func (c Config) UnitsByMachine() map[string][]string {
	units := map[string][]string{}
	for _, s := range c.On() {
		units[s.Machine] = append(units[s.Machine], s.Units...)
	}
	for machine, names := range units {
		if len(names) == 0 {
			delete(units, machine)
			continue
		}
		sort.Strings(names)
	}
	return units
}

// ToAgent names the services that are on and ask for an agent.
func (c Config) ToAgent() []string {
	var names []string
	for _, s := range c.On() {
		if s.SendTo.Agent() {
			names = append(names, s.Name)
		}
	}
	return names
}
