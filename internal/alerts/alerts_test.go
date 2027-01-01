package alerts

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"localirs/internal/inventory"
)

func TestParseReadsServicesAndDefaults(t *testing.T) {
	cfg, err := Parse([]byte(`
timezone: America/Chicago
watch_address: 0.0.0.0:8091
services:
  - name: Forge
    machine: web
    look_for: [container forge, container forge-db]
    alert: on
    wait: 15m
    send_to: both
    first_step: Look at it.
  - name: Tunnel
    machine: pi
    look_for: [unit wg-quick@wg0.service]
  - name: Old
    machine: gone
    look_for: [unit old.service]
    alert: off
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Wait != DefaultWait || cfg.RemindEvery != DefaultRemindEvery || cfg.Timezone.String() != "America/Chicago" {
		t.Fatalf("settings = %+v", cfg)
	}
	on := cfg.On()
	if len(cfg.Services) != 3 || len(on) != 2 {
		t.Fatalf("services = %+v", cfg.Services)
	}
	if on[0].Wait != 15*time.Minute || len(on[0].Containers) != 2 || on[0].FirstStep != "Look at it." {
		t.Fatalf("first service = %+v", on[0])
	}
	if on[1].SendTo != SendToPhone || !on[0].SendTo.Phone() || !on[0].SendTo.Agent() || strings.Join(cfg.ToAgent(), ",") != "Forge" {
		t.Fatalf("send_to = %q and %q: the phone is the default", on[0].SendTo, on[1].SendTo)
	}
	units := cfg.UnitsByMachine()
	if len(units) != 1 || len(units["pi"]) != 1 {
		t.Fatalf("units = %v: only machines with a watched unit belong here", units)
	}
	if err := cfg.CheckMachines([]string{"web", "pi"}); err != nil {
		t.Fatalf("a switched-off service must not need its machine: %v", err)
	}
	if err := cfg.CheckMachines([]string{"Web", "pi"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown machine accepted: %v", err)
	}
}

func TestParseRefusesMistakes(t *testing.T) {
	const good = "services:\n  - name: A\n    machine: m\n    look_for: [container a]\n"
	for name, text := range map[string]string{
		"unknown key":       good + "    alrt: off\n",
		"unknown reader":    good + "    send_to: pager\n",
		"no machine":        "services:\n  - name: A\n    look_for: [container a]\n",
		"nothing to look":   "services:\n  - name: A\n    machine: m\n",
		"bare name":         "services:\n  - name: A\n    machine: m\n    look_for: [a]\n",
		"option as unit":    "services:\n  - name: A\n    machine: m\n    look_for: [unit --all.service]\n",
		"duplicate name":    good + "  - name: A\n    machine: n\n    look_for: [container b]\n",
		"bad duration":      "wait: soon\n",
		"bad timezone":      "timezone: Mars/Base\n",
		"bad watch address": "watch_address: here\n",
		"reserved name":     "services:\n  - name: __unavailable__\n    machine: m\n    look_for: [container a]\n",
	} {
		if _, err := Parse([]byte(text)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := Parse(nil); err != nil {
		t.Errorf("an empty file is a file with no services: %v", err)
	}
}

// The file that ships must load, and every machine it names must be one that
// ships in the inventory. This is what stops a typing mistake before a deploy.
func TestShippedAlertsFileMatchesTheShippedInventory(t *testing.T) {
	cfg, found, err := LoadFile("../../playbooks/alerts.yml")
	if err != nil || !found {
		t.Fatalf("found = %v, err = %v", found, err)
	}
	data, err := os.ReadFile("../../playbooks/inventory.yml")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := inventory.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	var machines []string
	for _, entry := range entries {
		machines = append(machines, entry.Name)
	}
	if err := cfg.CheckMachines(machines); err != nil {
		t.Fatal(err)
	}
	for _, s := range cfg.On() {
		if strings.TrimSpace(s.FirstStep) == "" {
			t.Errorf("service %q does not say what to do first", s.Name)
		}
	}
}

func TestStoppedOnPurpose(t *testing.T) {
	const services = `
services:
  - {name: Forge, machine: web, look_for: [container forge]}
  - {name: Off, machine: web, look_for: [container spare], alert: off}
`
	cfg, err := Parse([]byte(services + `
stopped_on_purpose:
  - {machine: web, containers: [spare, old-one]}
  - {machine: pi, containers: [forge]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stopped; len(got) != 2 || strings.Join(got["web"], ",") != "spare,old-one" || strings.Join(got["pi"], ",") != "forge" {
		t.Fatalf("stopped = %v", got)
	}
	if err := cfg.CheckMachines([]string{"web"}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `"pi"`) {
		t.Fatalf("err = %v, want the unknown machine named", err)
	}
	for name, entry := range map[string]string{
		"needed by a service": "{machine: web, containers: [forge]}",
		"no machine":          "{containers: [old-one]}",
		"not a name":          "{machine: web, containers: [\"old one\"]}",
	} {
		if _, err := Parse([]byte(services + "stopped_on_purpose:\n  - " + entry + "\n")); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}
