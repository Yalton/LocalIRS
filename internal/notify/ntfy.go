// Package notify delivers severe findings to a phone through ntfy.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"localirs/internal/finding"
)

const (
	// SummaryThreshold is the most findings sent one by one; more than this
	// in one cycle go out as a single summary message.
	SummaryThreshold = 5

	maxEvidenceRunes = 200
	maxSummaryLines  = 15
	maxLineRunes     = 120
	maxBodyBytes     = 3500
)

// FindingSource lists critical, unresolved findings of the given checks whose
// AlertStateEventID is above afterEventID.
type FindingSource interface {
	ListAlertCandidates(ctx context.Context, checks []string, afterEventID int64, now time.Time) ([]finding.Finding, error)
}

// WatermarkStore keeps the highest delivered event id across restarts.
type WatermarkStore interface {
	Watermark(ctx context.Context) (int64, error)
	SetWatermark(ctx context.Context, eventID int64) error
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
	// check. A storm (dozens of OOM kills in an hour) then wakes the phone
	// once. Zero sends every finding.
	Cooldown time.Duration
}

type Notifier struct {
	cfg    Config
	source FindingSource
	store  WatermarkStore
	client *http.Client
	logger *slog.Logger
	now    func() time.Time
	checks map[string]bool
	// lastSent is when each "host\x00check" was last alerted. It lives in
	// memory: a restart can repeat at most one alert per host and check.
	lastSent map[string]time.Time
}

func New(cfg Config, source FindingSource, store WatermarkStore, client *http.Client, logger *slog.Logger) *Notifier {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	checks := make(map[string]bool, len(cfg.Checks))
	for _, c := range cfg.Checks {
		checks[c] = true
	}
	return &Notifier{cfg: cfg, source: source, store: store, client: client, logger: logger, now: time.Now, checks: checks, lastSent: map[string]time.Time{}}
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

// Cycle sends every eligible finding newer than the watermark. The watermark
// advances only past findings ntfy accepted with a 2xx; on the first failure
// the cycle stops and the rest is retried next time.
func (n *Notifier) Cycle(ctx context.Context) error {
	watermark, err := n.store.Watermark(ctx)
	if err != nil {
		return fmt.Errorf("read watermark: %w", err)
	}
	now := n.now()
	candidates, err := n.source.ListAlertCandidates(ctx, n.cfg.Checks, watermark, now)
	if err != nil {
		return fmt.Errorf("list findings: %w", err)
	}
	var eligible []finding.Finding
	for _, f := range candidates {
		if f.Severity != finding.SeverityCritical || !n.checks[f.Check] || f.AlertStateEventID <= watermark {
			continue
		}
		if s := f.EffectiveStatus(now); s != "new" && s != "ongoing" {
			continue
		}
		eligible = append(eligible, f)
	}
	if len(eligible) == 0 {
		return nil
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].AlertStateEventID < eligible[j].AlertStateEventID })
	last := eligible[len(eligible)-1].AlertStateEventID

	// Drop findings whose host and check alerted within the cooldown, and
	// repeats of one host and check inside this cycle.
	var toSend []finding.Finding
	seen := map[string]bool{}
	for _, f := range eligible {
		k := alertKey(f)
		if n.cfg.Cooldown > 0 && (seen[k] || n.coolingDown(k, now)) {
			continue
		}
		seen[k] = true
		toSend = append(toSend, f)
	}
	if len(toSend) == 0 {
		n.logger.Info("ntfy alerts held by cooldown", "count", len(eligible))
		return n.advance(ctx, last, 0)
	}

	if len(toSend) > SummaryThreshold {
		title := fmt.Sprintf("LocalIRS: %d critical findings", len(toSend))
		if err := n.send(ctx, title, summaryBody(toSend), "rotating_light"); err != nil {
			return err
		}
		n.markSent(toSend, now)
		return n.advance(ctx, last, len(toSend))
	}
	for _, f := range toSend {
		title := fmt.Sprintf("CRITICAL %s: %s", f.HostName, f.Check)
		if err := n.send(ctx, title, findingBody(f), "rotating_light,"+f.Check); err != nil {
			return err
		}
		n.markSent([]finding.Finding{f}, now)
		if err := n.advance(ctx, f.AlertStateEventID, 1); err != nil {
			return err
		}
	}
	return n.advance(ctx, last, 0)
}

func alertKey(f finding.Finding) string { return f.HostName + "\x00" + f.Check }

func (n *Notifier) coolingDown(key string, now time.Time) bool {
	t, ok := n.lastSent[key]
	return ok && n.cfg.Cooldown > 0 && now.Sub(t) < n.cfg.Cooldown
}

func (n *Notifier) markSent(fs []finding.Finding, now time.Time) {
	for _, f := range fs {
		n.lastSent[alertKey(f)] = now
	}
}

func (n *Notifier) advance(ctx context.Context, eventID int64, sent int) error {
	if err := n.store.SetWatermark(ctx, eventID); err != nil {
		return fmt.Errorf("persist watermark %d: %w", eventID, err)
	}
	if sent > 0 {
		n.logger.Info("ntfy alerts sent", "count", sent, "watermark", eventID)
	}
	return nil
}

func (n *Notifier) send(ctx context.Context, title, body, tags string) error {
	url := strings.TrimRight(n.cfg.URL, "/") + "/" + strings.Trim(n.cfg.Topic, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("build ntfy request: %w", err)
	}
	req.Header.Set("Title", headerSafe(title))
	req.Header.Set("Priority", "urgent")
	req.Header.Set("Tags", tags)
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

func findingBody(f finding.Finding) string {
	body := fmt.Sprintf("Host: %s\nCheck: %s\nSubject: %s", f.HostName, f.Check, f.Subject)
	if ev := evidenceSummary(f.Evidence); ev != "" {
		body += "\n" + ev
	}
	return truncate(body, maxBodyBytes)
}

func summaryBody(fs []finding.Finding) string {
	var b strings.Builder
	for i, f := range fs {
		if i == maxSummaryLines {
			fmt.Fprintf(&b, "... and %d more", len(fs)-i)
			break
		}
		fmt.Fprintf(&b, "%s\n", truncateRunes(fmt.Sprintf("%s %s %s", f.HostName, f.Check, f.Subject), maxLineRunes))
	}
	return truncate(strings.TrimRight(b.String(), "\n"), maxBodyBytes)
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
	return "Evidence: " + truncateRunes(buf.String(), maxEvidenceRunes)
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
