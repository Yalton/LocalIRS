package notify

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"localirs/internal/finding"
)

const (
	maxEvidenceRunes = 200
	maxSummaryLines  = 15
	maxLineRunes     = 120
	maxBodyBytes     = 3500
)

// priorityOver marks the message that a problem has ended.
const priorityOver = "default"

// Message is one message, in the terms of ntfy: Priority and Tags are its
// names. Ref is the same when the same message is sent a second time.
type Message struct {
	Title, Body, Priority, Tags string
	Ref                         string
}

// reference makes a message's Ref from its text, from the problems it is about
// and from what the caller already put there.
func reference(m Message, ids []string) string {
	ids = append([]string(nil), ids...)
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join(append(ids, m.Title, m.Body, m.Ref), "\x00")))
	return "localirs-" + hex.EncodeToString(sum[:16])
}

// problemMessage says in plain words what is wrong, since when, on which
// machine, and what to do first. The findings share one host and check; the
// first is described and the rest are counted.
func (n *Notifier) problemMessage(group []finding.Finding, now time.Time) Message {
	f := group[0]
	since := n.clock(f.EpisodeStartedAt, now)
	var title, body, first string
	switch {
	case f.Check == finding.CheckHostUnreachable:
		title = f.HostName + " is not answering"
		body = fmt.Sprintf("The machine %s has not answered since %s.", f.HostName, since)
		if names := n.servicesOn(f.HostName); len(names) > 0 {
			body += " Important on it: " + strings.Join(names, ", ") + "."
		}
		first = "Check that it has power and network. If it is a virtual machine, open its console on the machine that hosts it."
	case f.Check == finding.CheckServiceDown && f.Subject == finding.UnavailableSubject:
		var ev struct {
			Reason   string   `json:"reason"`
			Services []string `json:"services"`
		}
		_ = json.Unmarshal(f.Evidence, &ev)
		title = "Cannot check services on " + f.HostName
		body = fmt.Sprintf("LocalIRS has not been able to look at these services on %s since %s: %s. They may be fine or down.", f.HostName, since, strings.Join(ev.Services, ", "))
		if ev.Reason != "" {
			body += "\nReason: " + truncateRunes(ev.Reason, maxEvidenceRunes)
		}
		first = "Open one of them to see whether it works. Then ask an agent why LocalIRS cannot see " + f.HostName + "."
	case f.Check == finding.CheckServiceDown:
		var ev struct {
			Problems []struct {
				LookFor string `json:"look_for"`
				State   string `json:"state"`
			} `json:"problems"`
		}
		_ = json.Unmarshal(f.Evidence, &ev)
		title = f.Subject + " is down"
		body = fmt.Sprintf("%s has been down since %s, on the machine %s.", f.Subject, since, f.HostName)
		for _, p := range ev.Problems {
			body += fmt.Sprintf("\nThe %s %s.", p.LookFor, p.State)
		}
		if first = n.services[f.Subject].FirstStep; first == "" {
			first = "Read the end of its log on " + f.HostName + ", then start it again."
		}
	case f.Check == finding.CheckDiskPressure:
		var ev struct {
			Mount    string `json:"mount"`
			Pct      int    `json:"pct"`
			InodePct int    `json:"inode_pct"`
		}
		_ = json.Unmarshal(f.Evidence, &ev)
		if strings.HasSuffix(f.Subject, ":inode") {
			title = fmt.Sprintf("%s has almost no room for more files", f.HostName)
			body = fmt.Sprintf("The disk %s on %s has used %d%% of the files it can hold, since %s.", ev.Mount, f.HostName, ev.InodePct, since)
		} else {
			title = fmt.Sprintf("A disk on %s is %d%% full", f.HostName, ev.Pct)
			body = fmt.Sprintf("The disk %s on %s is %d%% full. It passed the limit at %s.", f.Subject, f.HostName, ev.Pct, since)
		}
		first = "Free some space: old container images and logs are the usual cause."
	case f.Check == finding.CheckZpoolHealth && f.Subject != finding.UnavailableSubject:
		var ev struct {
			Pool   string `json:"pool"`
			Health string `json:"health"`
			Pct    int    `json:"pct"`
		}
		_ = json.Unmarshal(f.Evidence, &ev)
		if strings.HasSuffix(f.Subject, ":capacity") {
			title = fmt.Sprintf("The storage pool %s is %d%% full", ev.Pool, ev.Pct)
			body = fmt.Sprintf("The storage pool %s on %s is %d%% full. It passed the limit at %s.", ev.Pool, f.HostName, ev.Pct, since)
			first = "Delete old snapshots or files you no longer need on " + f.HostName + "."
		} else {
			title = "The storage pool " + ev.Pool + " has a problem"
			body = fmt.Sprintf("The storage pool %s on %s reports %s instead of ONLINE, since %s. A disk may have failed.", ev.Pool, f.HostName, ev.Health, since)
			first = "Look at the pool's disks on " + f.HostName + " before you restart anything."
		}
	case f.Check == finding.CheckOOMKill:
		if last := lastKill(f); last != nil {
			since = n.clock(*last, now)
		}
		title = f.HostName + " ran out of memory"
		body = fmt.Sprintf("%s ran out of memory at %s, so the system stopped the program %s.", f.HostName, since, f.Subject)
		if count := oomEvidence(f).Count; count > 1 {
			body += fmt.Sprintf(" That happened %d times in the last day.", count)
		}
		first = "Check that " + f.Subject + " is running again."
	default:
		title = fmt.Sprintf("%s: %s", f.HostName, strings.ReplaceAll(f.Check, "_", " "))
		body = fmt.Sprintf("%s on %s, since %s.", f.Subject, f.HostName, since)
		if details := evidenceSummary(f.Evidence); details != "" {
			body += "\n" + details
		}
		first = "Ask an agent to look at this finding in LocalIRS."
	}
	if extra := len(group) - 1; extra > 0 {
		body += fmt.Sprintf("\nThere are %d more like this on %s.", extra, f.HostName)
	}
	return Message{Title: title, Body: body + "\nFirst: " + first, Priority: "urgent", Tags: "rotating_light"}
}

type oomKills struct {
	Count int        `json:"count"`
	Last  *time.Time `json:"last"`
}

func oomEvidence(f finding.Finding) (ev oomKills) {
	_ = json.Unmarshal(f.Evidence, &ev)
	return ev
}

// lastKill is when an oom_kill finding's program was last killed, or nil when
// that is not known.
func lastKill(f finding.Finding) *time.Time {
	if f.Check != finding.CheckOOMKill {
		return nil
	}
	return oomEvidence(f).Last
}

// overMessage says that a problem someone was told about has ended.
func (n *Notifier) overMessage(a finding.Alert, now time.Time) Message {
	end := now
	if a.ResolvedAt != nil && a.LifecycleStatus == finding.LifecycleResolved {
		end = *a.ResolvedAt
	}
	lasted := "It lasted " + roughly(end.Sub(a.Since)) + "."
	var title, body string
	switch {
	case a.Check == finding.CheckHostUnreachable:
		title = a.HostName + " is answering again"
		body = "The machine " + a.HostName + " answers again."
	case a.Check == finding.CheckServiceDown && a.Subject == finding.UnavailableSubject:
		title = "Services on " + a.HostName + " can be checked again"
		body = "LocalIRS can look at the services on " + a.HostName + " again."
	case a.Check == finding.CheckServiceDown:
		title = a.Subject + " is running again"
		body = fmt.Sprintf("%s runs again on %s.", a.Subject, a.HostName)
	case a.Check == finding.CheckDiskPressure:
		title = "A disk on " + a.HostName + " has room again"
		body = fmt.Sprintf("The disk %s on %s is below the limit again.", strings.TrimSuffix(a.Subject, ":inode"), a.HostName)
	case a.Check == finding.CheckZpoolHealth && a.Subject != finding.UnavailableSubject:
		pool, capacity := strings.CutSuffix(a.Subject, ":capacity")
		title = "The storage pool " + pool + " is in order again"
		body = fmt.Sprintf("The storage pool %s on %s is healthy again.", pool, a.HostName)
		if capacity {
			title = "The storage pool " + pool + " has room again"
			body = fmt.Sprintf("The storage pool %s on %s is below the limit again.", pool, a.HostName)
		}
	default:
		title = fmt.Sprintf("Over: %s, %s", a.HostName, strings.ReplaceAll(a.Check, "_", " "))
		body = fmt.Sprintf("%s on %s is in order again.", a.Subject, a.HostName)
	}
	return Message{Title: title, Body: body + " " + lasted + " Nothing needs doing.", Priority: priorityOver, Tags: "white_check_mark"}
}

func (n *Notifier) servicesOn(machine string) []string {
	var names []string
	for _, s := range n.cfg.Alerts.On() {
		if s.Machine == machine {
			names = append(names, s.Name)
		}
	}
	return names
}

// clock writes a time the way a person says it, with the date when it was
// not today.
func (n *Notifier) clock(at, now time.Time) string {
	at, now = at.In(n.cfg.Alerts.Timezone), now.In(n.cfg.Alerts.Timezone)
	text := at.Format("3:04 PM MST")
	if at.Format(time.DateOnly) != now.Format(time.DateOnly) {
		text += at.Format(" on Mon Jan 2")
	}
	return text
}

func roughly(d time.Duration) string {
	count := func(value int, unit string) string {
		if value == 1 {
			return "about 1 " + unit
		}
		return fmt.Sprintf("about %d %ss", value, unit)
	}
	switch {
	case d < time.Minute:
		return "less than a minute"
	case d < 2*time.Hour:
		return count(int(d.Round(time.Minute)/time.Minute), "minute")
	case d < 48*time.Hour:
		return count(int(d.Round(time.Hour)/time.Hour), "hour")
	default:
		return count(int(d.Round(24*time.Hour)/(24*time.Hour)), "day")
	}
}

func summary(lines []string) string {
	var b strings.Builder
	for i, line := range lines {
		if i == maxSummaryLines {
			fmt.Fprintf(&b, "... and %d more", len(lines)-i)
			break
		}
		fmt.Fprintf(&b, "%s\n", truncateRunes(line, maxLineRunes))
	}
	return strings.TrimRight(b.String(), "\n")
}

func evidenceSummary(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return truncateRunes(strings.Join(strings.Fields(string(raw)), " "), maxEvidenceRunes)
	}
	if s := buf.String(); s == "null" || s == "{}" {
		return ""
	}
	return "Details: " + truncateRunes(buf.String(), maxEvidenceRunes)
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}

func truncate(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// headerSafe keeps a title to printable ASCII on one line: HTTP headers are
// not the place for control characters or raw UTF-8.
func headerSafe(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		} else {
			b.WriteByte('?')
		}
	}
	return truncate(b.String(), 250)
}
