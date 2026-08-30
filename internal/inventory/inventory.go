package inventory

import (
	"errors"
	"fmt"
	"sort"

	"gopkg.in/yaml.v3"
)

var ErrInvalid = errors.New("invalid inventory")

// Entry is one host the inventory declares, with the kind implied by the group
// it sits in.
type Entry struct {
	Name string
	Kind string
}

// groupKinds maps an Ansible group to the host kind the registry stores. It is
// a closed set: a group outside it means the inventory grew a category nothing
// here knows how to classify, and quietly skipping those hosts would drop them
// out of the audit with no visible trace.
var groupKinds = map[string]string{
	"guests":     "guest",
	"nodes":      "node",
	"standalone": "standalone",
}

type inventoryFile struct {
	All struct {
		Children map[string]struct {
			Hosts map[string]any `yaml:"hosts"`
		} `yaml:"children"`
	} `yaml:"all"`
}

// Parse reads the Ansible inventory LocalIRS and Ansible share. Entries come
// back sorted by name so a reconcile diff is stable rather than depending on
// Go's map iteration order.
func Parse(data []byte) ([]Entry, error) {
	var file inventoryFile
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalid, err)
	}

	entries := make([]Entry, 0, 24)
	seen := make(map[string]string)
	for group, body := range file.All.Children {
		kind, known := groupKinds[group]
		if !known {
			return nil, fmt.Errorf("%w: unknown group %q; add it to groupKinds or move its hosts", ErrInvalid, group)
		}
		// A declared group with no hosts is a mistake, not a configuration.
		// Ranging over it contributes nothing while the other groups keep the
		// total non-zero, so the empty-inventory check below never fires and a
		// whole category of hosts leaves the audit invisibly. An operator who
		// genuinely has no hosts of a kind deletes the group heading; being
		// told to do that is far cheaper than losing fourteen guests to an
		// indentation slip.
		if len(body.Hosts) == 0 {
			return nil, fmt.Errorf("%w: group %q declares no hosts", ErrInvalid, group)
		}
		for name := range body.Hosts {
			if previous, duplicate := seen[name]; duplicate {
				return nil, fmt.Errorf("%w: host %q appears in both %q and %q, so its kind is ambiguous", ErrInvalid, name, previous, group)
			}
			seen[name] = group
			entries = append(entries, Entry{Name: name, Kind: kind})
		}
	}

	if len(entries) == 0 {
		return nil, fmt.Errorf("%w: no hosts found; an empty registry would make every sweep look complete", ErrInvalid)
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries, nil
}
