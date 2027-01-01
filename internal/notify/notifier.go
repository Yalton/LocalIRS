// Package notify tells the owner's phone, and an agent for the services that
// ask for it, when something severe is wrong and when it is over.
//
// It keeps no queue. Every cycle compares the open findings with the alerts
// already sent (both in the database) and sends the difference, so a message
// that is held back -- by a maintenance window, a suppression, a cooldown or
// an ntfy outage -- is sent later if the problem is still there.
//
// The phone and the agent each have their own record of what they were told.
// A message the agent cannot get goes to the phone instead.
package notify

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"localirs/internal/alerts"
	"localirs/internal/finding"
)

// SummaryThreshold is the most messages sent one by one; more than this in
// one cycle go out as a single summary.
const SummaryThreshold = 5

// Store is the part of storage the notifier needs. Implementations bind it to
// one notifier name.
type Store interface {
	ListOpenProblems(ctx context.Context, checks []string) ([]finding.Finding, error)
	ListAlerts(ctx context.Context) ([]finding.Alert, error)
	LastSent(ctx context.Context, since time.Time) (map[string]time.Time, error)
	SaveSent(ctx context.Context, since map[string]time.Time, at time.Time) error
	CloseAlerts(ctx context.Context, ids []string, at time.Time) error
}

// Sender delivers one message. Another way to reach a phone or an agent is
// another implementation.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// Prober is a Sender that can say whether its server is up.
type Prober interface {
	Probe(ctx context.Context) error
}

// Channel is one reader of the messages: how to reach it and what it was told.
type Channel struct {
	Sender Sender
	Store  Store
	name   string
}

// Config is what the notifier needs.
type Config struct {
	Checks   []string
	Interval time.Duration
	// Cooldown is the least time between two alerts for the same host and
	// check, so a storm (dozens of OOM kills in an hour) wakes the phone
	// once. What it holds back is sent when it ends, in one message, if it is
	// still open. It never applies to a dead service or an unreachable host.
	Cooldown time.Duration
	// Alerts holds the important services, the waits and the time zone.
	Alerts alerts.Config
}

type Notifier struct {
	cfg      Config
	phone    Channel
	agent    *Channel
	logger   *slog.Logger
	now      func() time.Time
	checks   map[string]bool
	services map[string]alerts.Service

	mu     sync.Mutex
	lastOK time.Time
}

// New makes a notifier. The phone is required, because it is what remains when
// an agent cannot be reached; a nil agent sends everything to the phone.
func New(cfg Config, phone Channel, agent *Channel, logger *slog.Logger) *Notifier {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Alerts.Timezone == nil {
		cfg.Alerts.Timezone = time.UTC
	}
	phone.name = "phone"
	if agent != nil {
		named := *agent
		named.name = "agent"
		agent = &named
	}
	n := &Notifier{cfg: cfg, phone: phone, agent: agent, logger: logger, now: time.Now,
		checks: map[string]bool{}, services: map[string]alerts.Service{}, lastOK: time.Now()}
	for _, c := range cfg.Checks {
		n.checks[c] = true
	}
	for _, s := range cfg.Alerts.On() {
		n.services[s.Name] = s
	}
	return n
}

// Run delivers once at start and then every interval until ctx ends.
func (n *Notifier) Run(ctx context.Context) {
	for {
		if err := n.Cycle(ctx); err != nil && ctx.Err() == nil {
			n.logger.Error("notifier cycle failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(n.cfg.Interval):
		}
	}
}

// LastOK is when the last cycle ended with everything due delivered and the
// phone's server answering, or the start time before the first one. A time that
// falls behind means the phone hears nothing, whatever the cause. An agent that
// cannot be reached does not hold it back, because the phone is told instead.
func (n *Notifier) LastOK() time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.lastOK
}

// Cycle sends what is due, first to the agent and then to the phone. It also
// asks the phone's server whether it is up, because a dead one would otherwise
// go unnoticed until the moment it is needed.
func (n *Notifier) Cycle(ctx context.Context) error {
	err := n.deliver(ctx)
	if prober, ok := n.phone.Sender.(Prober); ok && err == nil {
		err = prober.Probe(ctx)
	}
	if err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lastOK = n.now()
	return nil
}

func (n *Notifier) deliver(ctx context.Context) error {
	now := n.now()
	problems, err := n.phone.Store.ListOpenProblems(ctx, n.cfg.Checks)
	if err != nil {
		return fmt.Errorf("list open problems: %w", err)
	}
	missed := n.deliverToAgent(ctx, now, problems)
	return n.deliverTo(ctx, now, n.phone, problems, func(f finding.Finding) bool {
		return n.sendTo(f).Phone() || missed(f)
	})
}

// deliverToAgent returns which problems the agent should have been told about
// and was not, so that the phone is told. They stay due for the agent too.
func (n *Notifier) deliverToAgent(ctx context.Context, now time.Time, problems []finding.Finding) (missed func(finding.Finding) bool) {
	forAgent := func(f finding.Finding) bool { return n.sendTo(f).Agent() }
	if n.agent == nil {
		return forAgent
	}
	err := n.deliverTo(ctx, now, *n.agent, problems, forAgent)
	if err == nil {
		return func(finding.Finding) bool { return false }
	}
	n.logger.Error("could not tell the agent; the phone is told instead", "error", err)
	told := map[string]bool{}
	sentAlerts, err := n.agent.Store.ListAlerts(ctx)
	if err != nil {
		n.logger.Error("list what the agent was told", "error", err)
	}
	for _, a := range sentAlerts {
		told[a.FindingID] = true
	}
	return func(f finding.Finding) bool { return forAgent(f) && !told[f.FindingID] }
}

// deliverTo sends one channel the new problems it wants, then the end of every
// problem it was told about, then reminders. On the first failure it stops,
// and the rest is retried next time.
func (n *Notifier) deliverTo(ctx context.Context, now time.Time, to Channel, problems []finding.Finding, wants func(finding.Finding) bool) error {
	sentAlerts, err := to.Store.ListAlerts(ctx)
	if err != nil {
		return fmt.Errorf("list sent alerts: %w", err)
	}
	if err := n.sendNew(ctx, now, to, problems, sentAlerts, wants); err != nil {
		return err
	}
	if err := n.sendOver(ctx, now, to, sentAlerts); err != nil {
		return err
	}
	return n.sendReminders(ctx, now, to, problems, sentAlerts, wants)
}

// sendTo is who hears about a problem. Only a service can name an agent: a
// dead machine, or one LocalIRS cannot look at, may have taken the agent or
// its mail with it.
func (n *Notifier) sendTo(f finding.Finding) alerts.SendTo {
	if f.Check != finding.CheckServiceDown {
		return alerts.SendToPhone
	}
	return n.services[f.Subject].SendTo
}

// speaksFor reports whether the notifier is set up to talk about a finding.
func (n *Notifier) speaksFor(check, subject string) bool {
	if check != finding.CheckServiceDown {
		return n.checks[check]
	}
	_, on := n.services[subject]
	return on || subject == finding.UnavailableSubject && len(n.services) > 0
}

// audible is false for a problem someone has acknowledged or silenced, and
// for a service on a host that is itself unreachable: the host's own message
// covers it.
func (n *Notifier) audible(f finding.Finding, now time.Time, hostsDown map[string]bool) bool {
	status := f.EffectiveStatus(now)
	if status != string(finding.LifecycleNew) && status != string(finding.LifecycleOngoing) {
		return false
	}
	return f.Check != finding.CheckServiceDown || !hostsDown[f.HostName]
}

func unreachableHosts(problems []finding.Finding) map[string]bool {
	down := map[string]bool{}
	for _, f := range problems {
		if f.Check == finding.CheckHostUnreachable {
			down[f.HostName] = true
		}
	}
	return down
}

// confirmed reports whether a problem has lasted long enough to speak about.
// A dead service or an unreachable host must have been seen by two sweeps in
// a row (one sweep that finds it well resolves the finding) and have lasted
// the configured wait.
func (n *Notifier) confirmed(f finding.Finding, now time.Time) bool {
	wait := n.cfg.Alerts.Wait
	switch f.Check {
	case finding.CheckHostUnreachable:
	case finding.CheckServiceDown:
		if f.Subject == finding.UnavailableSubject {
			wait = n.cfg.Alerts.BlindAfter
		} else if own := n.services[f.Subject].Wait; own > 0 {
			wait = own
		}
	default:
		return true
	}
	return f.LifecycleStatus == finding.LifecycleOngoing && now.Sub(f.EpisodeStartedAt) >= wait
}

// isDown marks the two checks that mean something the owner uses is gone.
func isDown(check string) bool {
	return check == finding.CheckHostUnreachable || check == finding.CheckServiceDown
}

// lasting reports whether a check describes a state that goes on and then
// ends. A killed process is something that happened, so a reminder or an "it is
// over" would say nothing.
func lasting(check string) bool {
	return check != finding.CheckOOMKill
}

// killedSince reports whether a program was killed for lack of memory again
// after the last message about it. All its kills of a day are one finding, and
// a new kill is news.
func killedSince(f finding.Finding, sent time.Time) bool {
	last := lastKill(f)
	return last != nil && last.After(sent)
}

func (n *Notifier) sendNew(ctx context.Context, now time.Time, to Channel, problems []finding.Finding, sentAlerts []finding.Alert, wants func(finding.Finding) bool) error {
	told := make(map[string]time.Time, len(sentAlerts))
	for _, a := range sentAlerts {
		told[a.FindingID] = a.LastSentAt
	}
	lastSent := map[string]time.Time{}
	if n.cfg.Cooldown > 0 {
		var err error
		if lastSent, err = to.Store.LastSent(ctx, now.Add(-n.cfg.Cooldown)); err != nil {
			return fmt.Errorf("read last sent times: %w", err)
		}
	}
	hostsDown := unreachableHosts(problems)

	// Each group is one message: a dead service or host alone, the rest by
	// host and check.
	var groups [][]finding.Finding
	index := map[string]int{}
	for _, f := range problems {
		if at, ok := told[f.FindingID]; ok && !killedSince(f, at) {
			continue
		}
		if !wants(f) || !n.speaksFor(f.Check, f.Subject) || !n.audible(f, now, hostsDown) || !n.confirmed(f, now) {
			continue
		}
		if n.cfg.Cooldown > 0 && !isDown(f.Check) {
			key := finding.HostCheckKey(f.HostName, f.Check)
			if _, cooling := lastSent[key]; cooling {
				continue
			}
			if at, ok := index[key]; ok {
				groups[at] = append(groups[at], f)
				continue
			}
			index[key] = len(groups)
		}
		groups = append(groups, []finding.Finding{f})
	}
	// Machines and services first: they matter most if sending fails half-way.
	sort.SliceStable(groups, func(i, j int) bool { return isDown(groups[i][0].Check) && !isDown(groups[j][0].Check) })

	if len(groups) > SummaryThreshold {
		var lines []string
		since := map[string]time.Time{}
		for _, group := range groups {
			lines = append(lines, n.problemMessage(group, now).Title)
			for _, f := range group {
				since[f.FindingID] = f.EpisodeStartedAt
			}
		}
		m := Message{Title: fmt.Sprintf("%d problems at once", len(groups)), Body: summary(lines), Priority: "urgent", Tags: "rotating_light"}
		return n.sendAndSave(ctx, to, m, since, now)
	}
	for _, group := range groups {
		since := map[string]time.Time{}
		for _, f := range group {
			since[f.FindingID] = f.EpisodeStartedAt
		}
		m := n.problemMessage(group, now)
		if to.name == n.phone.name && !n.sendTo(group[0]).Phone() {
			m.Body += "\nAn agent should have been told instead, but its mail could not be sent."
		}
		if err := n.sendAndSave(ctx, to, m, since, now); err != nil {
			return err
		}
	}
	return nil
}

func (n *Notifier) sendOver(ctx context.Context, now time.Time, to Channel, sentAlerts []finding.Alert) error {
	var silent []string
	var over []finding.Alert
	for _, a := range sentAlerts {
		// A service_down finding for a host LocalIRS cannot look at is a
		// warning, and every other alert is about a critical finding; one
		// that has dropped below critical is over.
		stillWrong := a.LifecycleStatus != finding.LifecycleResolved &&
			(a.Severity == finding.SeverityCritical || a.Check == finding.CheckServiceDown)
		switch {
		case !a.HostEnabled || !n.speaksFor(a.Check, a.Subject):
			silent = append(silent, a.FindingID)
		case stillWrong:
		case !lasting(a.Check):
			silent = append(silent, a.FindingID)
		default:
			over = append(over, a)
		}
	}
	if len(silent) > 0 {
		if err := to.Store.CloseAlerts(ctx, silent, now); err != nil {
			return fmt.Errorf("close alerts: %w", err)
		}
	}
	// Two outages of one service can end in the same words; their starts differ.
	started := func(a finding.Alert) string { return a.Since.UTC().Format(time.RFC3339Nano) }
	if len(over) > SummaryThreshold {
		var lines, ids, starts []string
		for _, a := range over {
			starts = append(starts, started(a))
			lines, ids = append(lines, n.overMessage(a, now).Title), append(ids, a.FindingID)
		}
		m := Message{Title: fmt.Sprintf("%d problems are over", len(over)), Body: summary(lines), Priority: priorityOver, Tags: "white_check_mark", Ref: strings.Join(starts, " ")}
		return n.sendAndClose(ctx, to, m, ids, now)
	}
	for _, a := range over {
		m := n.overMessage(a, now)
		m.Ref = started(a)
		if err := n.sendAndClose(ctx, to, m, []string{a.FindingID}, now); err != nil {
			return err
		}
	}
	return nil
}

func (n *Notifier) sendReminders(ctx context.Context, now time.Time, to Channel, problems []finding.Finding, sentAlerts []finding.Alert, wants func(finding.Finding) bool) error {
	if n.cfg.Alerts.RemindEvery <= 0 {
		return nil
	}
	open := make(map[string]finding.Finding, len(problems))
	for _, f := range problems {
		open[f.FindingID] = f
	}
	hostsDown := unreachableHosts(problems)
	since := map[string]time.Time{}
	var due []finding.Finding
	var last []string
	for _, a := range sentAlerts {
		f, ok := open[a.FindingID]
		if !ok || !lasting(f.Check) || !wants(f) || !n.speaksFor(f.Check, f.Subject) || !n.audible(f, now, hostsDown) || now.Sub(a.LastSentAt) < n.cfg.Alerts.RemindEvery {
			continue
		}
		f.EpisodeStartedAt = a.Since
		due = append(due, f)
		last = append(last, a.LastSentAt.UTC().Format(time.RFC3339Nano))
		since[a.FindingID] = a.Since
	}
	if len(due) == 0 {
		return nil
	}
	var m Message
	if len(due) == 1 {
		m = n.problemMessage(due, now)
		m.Title = "Still: " + m.Title
	} else {
		var lines []string
		for _, f := range due {
			lines = append(lines, n.problemMessage([]finding.Finding{f}, now).Title+", since "+n.clock(f.EpisodeStartedAt, now))
		}
		m = Message{Title: fmt.Sprintf("Still open: %d problems", len(due)), Body: summary(lines), Tags: "rotating_light"}
	}
	m.Priority = "high"
	// Each day's reminder is a message of its own.
	m.Ref = strings.Join(last, " ")
	return n.sendAndSave(ctx, to, m, since, now)
}

func (n *Notifier) sendAndSave(ctx context.Context, to Channel, m Message, since map[string]time.Time, now time.Time) error {
	ids := make([]string, 0, len(since))
	for id, start := range since {
		ids = append(ids, id+"@"+start.UTC().Format(time.RFC3339Nano))
	}
	m.Ref = reference(m, ids)
	if err := to.Sender.Send(ctx, m); err != nil {
		return err
	}
	if err := to.Store.SaveSent(ctx, since, now); err != nil {
		return fmt.Errorf("record sent alert: %w", err)
	}
	n.logger.Info("alert sent", "to", to.name, "title", m.Title, "findings", len(since))
	return nil
}

func (n *Notifier) sendAndClose(ctx context.Context, to Channel, m Message, ids []string, now time.Time) error {
	m.Ref = reference(m, ids)
	if err := to.Sender.Send(ctx, m); err != nil {
		return err
	}
	if err := to.Store.CloseAlerts(ctx, ids, now); err != nil {
		return fmt.Errorf("close alerts: %w", err)
	}
	n.logger.Info("over message sent", "to", to.name, "title", m.Title, "findings", len(ids))
	return nil
}
