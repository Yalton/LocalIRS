package notify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"localirs/internal/finding"
)

type fakeSource struct{ items []finding.Finding }

func (s *fakeSource) ListAlertCandidates(_ context.Context, _ []string, _ int64, _ time.Time) ([]finding.Finding, error) {
	return s.items, nil
}

type memStore struct {
	mu  sync.Mutex
	id  int64
	err error
}

func (m *memStore) Watermark(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.id, nil
}

func (m *memStore) SetWatermark(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	if id > m.id {
		m.id = id
	}
	return nil
}

type sent struct {
	Title, Priority, Tags, Auth, Path, Body string
}

type fakeNtfy struct {
	*httptest.Server
	mu     sync.Mutex
	msgs   []sent
	status int
}

func newFakeNtfy(t *testing.T) *fakeNtfy {
	f := &fakeNtfy{status: 200}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := new(strings.Builder)
		_, _ = fmt.Fprint(buf, readAll(r))
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.status >= 300 {
			w.WriteHeader(f.status)
			return
		}
		f.msgs = append(f.msgs, sent{r.Header.Get("Title"), r.Header.Get("Priority"), r.Header.Get("Tags"), r.Header.Get("Authorization"), r.URL.Path, buf.String()})
		w.WriteHeader(200)
	}))
	t.Cleanup(f.Close)
	return f
}

func readAll(r *http.Request) string {
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String()
		}
	}
}

func (f *fakeNtfy) messages() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sent(nil), f.msgs...)
}

func (f *fakeNtfy) setStatus(s int) {
	f.mu.Lock()
	f.status = s
	f.mu.Unlock()
}

var defaultChecks = []string{"host_unreachable", "disk_pressure", "oom_kill"}

func crit(id int64, check, host string) finding.Finding {
	return finding.Finding{
		HostName: host, Check: check, Subject: "subj-" + fmt.Sprint(id), Severity: finding.SeverityCritical,
		LifecycleStatus: finding.LifecycleNew, Disposition: finding.DispositionActive,
		AlertStateEventID: id, Evidence: []byte(`{"used_percent": 97}`),
	}
}

func setup(t *testing.T, items ...finding.Finding) (*Notifier, *fakeNtfy, *memStore, *fakeSource) {
	f := newFakeNtfy(t)
	src := &fakeSource{items: items}
	store := &memStore{}
	n := New(Config{URL: f.URL + "/", Topic: "alerts", Token: "s3cret", Checks: defaultChecks, Interval: time.Minute}, src, store, nil, nil)
	return n, f, store, src
}

func TestSendsCriticalAllowlistedOpenFinding(t *testing.T) {
	n, f, store, _ := setup(t, crit(7, "disk_pressure", "pve1"))
	if err := n.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	msgs := f.messages()
	if len(msgs) != 1 {
		t.Fatalf("got %d messages", len(msgs))
	}
	m := msgs[0]
	if m.Path != "/alerts" || m.Priority != "urgent" || m.Auth != "Bearer s3cret" || !strings.Contains(m.Tags, "disk_pressure") {
		t.Fatalf("bad request: %+v", m)
	}
	for _, want := range []string{"pve1", "disk_pressure", "subj-7", "97"} {
		if !strings.Contains(m.Title+m.Body, want) {
			t.Fatalf("message missing %q: %+v", want, m)
		}
	}
	if store.id != 7 {
		t.Fatalf("watermark = %d", store.id)
	}
}

func TestIgnoresIneligibleFindings(t *testing.T) {
	warn := crit(1, "disk_pressure", "a")
	warn.Severity = finding.SeverityWarning
	other := crit(2, "image_cve", "a")
	acked := crit(3, "disk_pressure", "a")
	acked.Disposition = finding.DispositionAcked
	supp := crit(4, "disk_pressure", "a")
	supp.Disposition = finding.DispositionSuppressed
	resolved := crit(5, "disk_pressure", "a")
	resolved.LifecycleStatus = finding.LifecycleResolved
	n, f, store, _ := setup(t, warn, other, acked, supp, resolved)
	if err := n.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.messages()) != 0 || store.id != 0 {
		t.Fatalf("sent %d, watermark %d", len(f.messages()), store.id)
	}
}

func TestExpiredSuppressionStillAlerts(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	s := crit(9, "oom_kill", "a")
	s.Disposition = finding.DispositionSuppressed
	s.SuppressUntil = &past
	n, f, _, _ := setup(t, s)
	if err := n.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.messages()) != 1 {
		t.Fatal("expired suppression should alert")
	}
}

func TestDoesNotResendAfterWatermark(t *testing.T) {
	n, f, store, src := setup(t, crit(7, "disk_pressure", "a"))
	for i := 0; i < 2; i++ {
		if err := n.Cycle(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.messages()) != 1 {
		t.Fatalf("resent: %d", len(f.messages()))
	}
	// A source that ignores the watermark must still not cause a resend, and
	// a new event past it must.
	src.items = append(src.items, crit(8, "oom_kill", "b"))
	if err := n.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.messages()) != 2 || store.id != 8 {
		t.Fatalf("messages %d watermark %d", len(f.messages()), store.id)
	}
}

func TestRetriesAfterNtfyFailure(t *testing.T) {
	n, f, store, _ := setup(t, crit(7, "disk_pressure", "a"))
	f.setStatus(500)
	if err := n.Cycle(context.Background()); err == nil {
		t.Fatal("want error on 500")
	}
	if store.id != 0 {
		t.Fatalf("watermark advanced to %d after failure", store.id)
	}
	f.setStatus(200)
	if err := n.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.messages()) != 1 || store.id != 7 {
		t.Fatalf("messages %d watermark %d", len(f.messages()), store.id)
	}
}

func TestWatermarkPersistFailureIsReported(t *testing.T) {
	n, _, store, _ := setup(t, crit(7, "disk_pressure", "a"))
	store.err = errors.New("db down")
	if err := n.Cycle(context.Background()); err == nil {
		t.Fatal("want error")
	}
}

func TestSummaryWhenMoreThanFive(t *testing.T) {
	var items []finding.Finding
	for i := int64(1); i <= 6; i++ {
		items = append(items, crit(i, "host_unreachable", fmt.Sprintf("host%d", i)))
	}
	n, f, store, _ := setup(t, items...)
	if err := n.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	msgs := f.messages()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Title, "6") || !strings.Contains(msgs[0].Body, "host6") {
		t.Fatalf("bad summary: %+v", msgs)
	}
	if store.id != 6 {
		t.Fatalf("watermark %d", store.id)
	}
}

func TestFiveAreSentIndividually(t *testing.T) {
	var items []finding.Finding
	for i := int64(1); i <= 5; i++ {
		items = append(items, crit(i, "host_unreachable", fmt.Sprintf("host%d", i)))
	}
	n, f, _, _ := setup(t, items...)
	if err := n.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.messages()) != 5 {
		t.Fatalf("got %d", len(f.messages()))
	}
}

func TestPartialFailureAdvancesOnlyPastDelivered(t *testing.T) {
	n, f, store, _ := setup(t, crit(1, "oom_kill", "a"), crit(2, "oom_kill", "b"))
	var mu sync.Mutex
	calls := 0
	f.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		c := calls
		mu.Unlock()
		if c == 2 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
	})
	if err := n.Cycle(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if store.id != 1 {
		t.Fatalf("watermark %d, want 1", store.id)
	}
}

func TestEvidenceIsTruncated(t *testing.T) {
	f := crit(1, "oom_kill", "a")
	f.Evidence = []byte(`{"x":"` + strings.Repeat("y", 5000) + `"}`)
	body := findingBody(f)
	if len(body) > 600 {
		t.Fatalf("body too long: %d", len(body))
	}
}

func TestCooldownHoldsStormToOneAlert(t *testing.T) {
	n, f, store, src := setup(t)
	n.cfg.Cooldown = 6 * time.Hour
	clock := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	n.now = func() time.Time { return clock }

	// A storm in one cycle: 8 OOM kills on one host, one on another.
	for i := int64(1); i <= 8; i++ {
		src.items = append(src.items, crit(i, "oom_kill", "gameServers"))
	}
	src.items = append(src.items, crit(9, "oom_kill", "mediabox"))
	if err := n.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(f.messages()); got != 2 {
		t.Fatalf("storm sent %d messages, want 2 (one per host)", got)
	}
	if store.id != 9 {
		t.Fatalf("watermark %d, want 9", store.id)
	}

	// More kills an hour later stay quiet, but the watermark moves past them.
	clock = clock.Add(time.Hour)
	src.items = []finding.Finding{crit(10, "oom_kill", "gameServers"), crit(11, "disk_pressure", "gameServers")}
	if err := n.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	msgs := f.messages()
	if len(msgs) != 3 || !strings.Contains(msgs[2].Tags, "disk_pressure") {
		t.Fatalf("want only the disk_pressure alert, got %+v", msgs)
	}
	if store.id != 11 {
		t.Fatalf("watermark %d, want 11", store.id)
	}

	// After the cooldown the same host and check alerts again.
	clock = clock.Add(6 * time.Hour)
	src.items = []finding.Finding{crit(12, "oom_kill", "gameServers")}
	if err := n.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(f.messages()); got != 4 {
		t.Fatalf("after cooldown got %d messages, want 4", got)
	}
}

func TestZeroCooldownSendsEveryFinding(t *testing.T) {
	n, f, _, _ := setup(t, crit(1, "oom_kill", "a"), crit(2, "oom_kill", "a"))
	if err := n.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(f.messages()); got != 2 {
		t.Fatalf("got %d, want 2", got)
	}
}
