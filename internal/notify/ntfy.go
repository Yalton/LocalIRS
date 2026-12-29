// Package notify tells the owner's phone, through ntfy, when something severe
// is wrong and when it is over.
//
// It keeps no queue. Every cycle compares the open findings with the alerts
// already sent (both in the database) and sends the difference, so a message
// that is held back -- by a maintenance window, a suppression, a cooldown or
// an ntfy outage -- is sent later if the problem is still there.
package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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

// Config is what the notifier needs. Token is sent as a Bearer credential and
// is never logged.
type Config struct {
	URL      string
	Topic    string
	Token    string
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
	store    Store
	client   *http.Client
	logger   *slog.Logger
	now      func() time.Time
	checks   map[string]bool
	services map[string]alerts.Service

	mu     sync.Mutex
	lastOK time.Time
}

func New(cfg Config, store Store, client *http.Client, logger *slog.Logger) *Notifier {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Alerts.Timezone == nil {
		cfg.Alerts.Timezone = time.UTC
	}
	n := &Notifier{cfg: cfg, store: store, client: client, logger: logger, now: time.Now,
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
			n.logger.Error("ntfy notifier cycle failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(n.cfg.Interval):
		}
	}
}

// LastOK is when the last cycle ended with everything due delivered and ntfy
// answering, or the start time before the first one. A time that falls behind
// means the phone hears nothing, whatever the cause.
func (n *Notifier) LastOK() time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.lastOK
}

// Cycle sends what is due: new problems, then problems that are over, then
// reminders. On the first failure it stops, and the rest is retried next
// time. It also asks ntfy whether it is up, because a dead ntfy would
// otherwise go unnoticed until the moment it is needed.
func (n *Notifier) Cycle(ctx context.Context) error {
	err := n.deliver(ctx)
	if err == nil {
		err = n.probe(ctx)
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
	problems, err := n.store.ListOpenProblems(ctx, n.cfg.Checks)
	if err != nil {
		return fmt.Errorf("list open problems: %w", err)
	}
	sentAlerts, err := n.store.ListAlerts(ctx)
	if err != nil {
		return fmt.Errorf("list sent alerts: %w", err)
	}
	if err := n.sendNew(ctx, now, problems, sentAlerts); err != nil {
		return err
	}
	if err := n.sendOver(ctx, now, sentAlerts); err != nil {
		return err
	}
	return n.sendReminders(ctx, now, problems, sentAlerts)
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

func (n *Notifier) sendNew(ctx context.Context, now time.Time, problems []finding.Finding, sentAlerts []finding.Alert) error {
	told := make(map[string]time.Time, len(sentAlerts))
	for _, a := range sentAlerts {
		told[a.FindingID] = a.LastSentAt
	}
	lastSent := map[string]time.Time{}
	if n.cfg.Cooldown > 0 {
		var err error
		if lastSent, err = n.store.LastSent(ctx, now.Add(-n.cfg.Cooldown)); err != nil {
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
		if !n.speaksFor(f.Check, f.Subject) || !n.audible(f, now, hostsDown) || !n.confirmed(f, now) {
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
	// Machines and services first: they matter most if ntfy fails half-way.
	sort.SliceStable(groups, func(i, j int) bool { return isDown(groups[i][0].Check) && !isDown(groups[j][0].Check) })

	if len(groups) > SummaryThreshold {
		var lines []string
		since := map[string]time.Time{}
		for _, group := range groups {
			lines = append(lines, n.problemMessage(group, now).title)
			for _, f := range group {
				since[f.FindingID] = f.EpisodeStartedAt
			}
		}
		m := message{title: fmt.Sprintf("%d problems at once", len(groups)), body: summary(lines), priority: "urgent", tags: "rotating_light"}
		return n.sendAndSave(ctx, m, since, now)
	}
	for _, group := range groups {
		since := map[string]time.Time{}
		for _, f := range group {
			since[f.FindingID] = f.EpisodeStartedAt
		}
		if err := n.sendAndSave(ctx, n.problemMessage(group, now), since, now); err != nil {
			return err
		}
	}
	return nil
}

func (n *Notifier) sendOver(ctx context.Context, now time.Time, sentAlerts []finding.Alert) error {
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
		if err := n.store.CloseAlerts(ctx, silent, now); err != nil {
			return fmt.Errorf("close alerts: %w", err)
		}
	}
	if len(over) > SummaryThreshold {
		var lines, ids []string
		for _, a := range over {
			lines, ids = append(lines, n.overMessage(a, now).title), append(ids, a.FindingID)
		}
		m := message{title: fmt.Sprintf("%d problems are over", len(over)), body: summary(lines), priority: "default", tags: "white_check_mark"}
		return n.sendAndClose(ctx, m, ids, now)
	}
	for _, a := range over {
		if err := n.sendAndClose(ctx, n.overMessage(a, now), []string{a.FindingID}, now); err != nil {
			return err
		}
	}
	return nil
}

func (n *Notifier) sendReminders(ctx context.Context, now time.Time, problems []finding.Finding, sentAlerts []finding.Alert) error {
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
	for _, a := range sentAlerts {
		f, ok := open[a.FindingID]
		if !ok || !lasting(f.Check) || !n.speaksFor(f.Check, f.Subject) || !n.audible(f, now, hostsDown) || now.Sub(a.LastSentAt) < n.cfg.Alerts.RemindEvery {
			continue
		}
		f.EpisodeStartedAt = a.Since
		due = append(due, f)
		since[a.FindingID] = a.Since
	}
	if len(due) == 0 {
		return nil
	}
	var m message
	if len(due) == 1 {
		m = n.problemMessage(due, now)
		m.title = "Still: " + m.title
	} else {
		var lines []string
		for _, f := range due {
			lines = append(lines, n.problemMessage([]finding.Finding{f}, now).title+", since "+n.clock(f.EpisodeStartedAt, now))
		}
		m = message{title: fmt.Sprintf("Still open: %d problems", len(due)), body: summary(lines), tags: "rotating_light"}
	}
	m.priority = "high"
	return n.sendAndSave(ctx, m, since, now)
}

func (n *Notifier) sendAndSave(ctx context.Context, m message, since map[string]time.Time, now time.Time) error {
	if err := n.send(ctx, m); err != nil {
		return err
	}
	if err := n.store.SaveSent(ctx, since, now); err != nil {
		return fmt.Errorf("record sent alert: %w", err)
	}
	n.logger.Info("ntfy alert sent", "title", m.title, "findings", len(since))
	return nil
}

func (n *Notifier) sendAndClose(ctx context.Context, m message, ids []string, now time.Time) error {
	if err := n.send(ctx, m); err != nil {
		return err
	}
	if err := n.store.CloseAlerts(ctx, ids, now); err != nil {
		return fmt.Errorf("close alerts: %w", err)
	}
	n.logger.Info("ntfy over message sent", "title", m.title, "findings", len(ids))
	return nil
}

func (n *Notifier) send(ctx context.Context, m message) error {
	url := strings.TrimRight(n.cfg.URL, "/") + "/" + strings.Trim(n.cfg.Topic, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(truncate(m.body, maxBodyBytes)))
	if err != nil {
		return fmt.Errorf("build ntfy request: %w", err)
	}
	req.Header.Set("Title", headerSafe(m.title))
	req.Header.Set("Priority", m.priority)
	req.Header.Set("Tags", m.tags)
	if n.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+n.cfg.Token)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("send to ntfy: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("ntfy returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// probe asks ntfy's own health route whether the server is up. Only no answer
// or a server error counts as down: a server without that route still
// delivers.
func (n *Notifier) probe(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(n.cfg.URL, "/")+"/v1/health", nil)
	if err != nil {
		return fmt.Errorf("build ntfy health request: %w", err)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("reach ntfy: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode >= 500 {
		return errors.New("ntfy is unhealthy: " + resp.Status)
	}
	return nil
}
