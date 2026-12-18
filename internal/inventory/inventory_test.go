package inventory

import (
	"errors"
	"os"
	"testing"
)

const sample = `
all:
  children:
    guests:
      hosts:
        serviceStore: {}
        botbox: {}
    nodes:
      hosts:
        nexus: {}
    standalone:
      hosts:
        pi-one: {}
`

func TestParseReadsEveryGroup(t *testing.T) {
	entries, err := Parse([]byte(sample))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries, got %d: %#v", len(entries), entries)
	}

	kinds := map[string]string{}
	for _, entry := range entries {
		kinds[entry.Name] = entry.Kind
	}
	for name, want := range map[string]string{
		"serviceStore": "guest",
		"botbox":       "guest",
		"nexus":        "node",
		"pi-one":       "standalone",
	} {
		if kinds[name] != want {
			t.Fatalf("%s kind = %q, want %q", name, kinds[name], want)
		}
	}
}

func TestParseIsDeterministicallyOrdered(t *testing.T) {
	// Use an input where group order, insertion order, and alphabetical name
	// order all differ, so the test actually catches a wrong sort key.
	const unordered = `
all:
  children:
    standalone:
      hosts:
        zulu: {}
        apple: {}
    guests:
      hosts:
        bravo: {}
`
	first, err := Parse([]byte(unordered))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	second, err := Parse([]byte(unordered))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("entry %d differs between parses: %#v vs %#v", i, first[i], second[i])
		}
	}
	// Verify the sort key is actually by name, not by insertion or group order.
	for i := 1; i < len(first); i++ {
		if first[i-1].Name > first[i].Name {
			t.Fatalf("entries must be sorted by name: %q precedes %q", first[i-1].Name, first[i].Name)
		}
	}
}

func TestParseRejectsAnUnknownGroup(t *testing.T) {
	// An unrecognized group means the inventory grew a category the registry
	// has no kind for. Silently skipping it would drop hosts out of the audit
	// with nothing to show for it.
	const extra = `
all:
  children:
    printers:
      hosts:
        laserjet: {}
`
	if _, err := Parse([]byte(extra)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for an unknown group, got %v", err)
	}
}

func TestParseRejectsADuplicateHost(t *testing.T) {
	const duplicate = `
all:
  children:
    guests:
      hosts:
        botbox: {}
    nodes:
      hosts:
        botbox: {}
`
	if _, err := Parse([]byte(duplicate)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a host in two groups has an ambiguous kind and must be rejected, got %v", err)
	}
}

func TestParseRejectsAnEmptyInventory(t *testing.T) {
	if _, err := Parse([]byte("all:\n  children: {}\n")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an inventory with no hosts must be rejected rather than yielding an empty registry")
	}
}

func TestParseRejectsAGroupWithNoHosts(t *testing.T) {
	// A group declared in groupKinds but with no hosts is an indentation
	// mistake. It ranges over nothing while the other groups keep the total
	// non-zero, so the empty-inventory check never fires and a whole category
	// of hosts leaves the audit invisibly. The second group matters — without
	// it, the existing empty-inventory guard would catch the case and the test
	// would pass for the wrong reason.
	const emptyGuests = `
all:
  children:
    guests:
      hosts: {}
    nodes:
      hosts:
        nexus: {}
`
	if _, err := Parse([]byte(emptyGuests)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a group with no hosts must be rejected, got %v", err)
	}
}

func TestTheCommittedInventoryParses(t *testing.T) {
	// The real file is what production loads. A syntax error or a new group
	// in it must break a test here rather than at startup on ansibleBox.
	data, err := os.ReadFile("../../playbooks/inventory.yml")
	if err != nil {
		t.Fatalf("read inventory: %v", err)
	}
	entries, err := Parse(data)
	if err != nil {
		t.Fatalf("parse committed inventory: %v", err)
	}
	if len(entries) != 17 {
		t.Fatalf("expected 17 swept hosts (16 guests, 1 standalone, no nodes), got %d", len(entries))
	}
	kinds := map[string]string{}
	for _, entry := range entries {
		kinds[entry.Name] = entry.Kind
	}
	if kinds["agentbox"] != "standalone" {
		t.Fatalf("agentbox kind = %q, want standalone (physical host, no Proxmox VMID)", kinds["agentbox"])
	}
}
