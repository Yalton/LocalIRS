package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"localirs/internal/alerts"
	"localirs/internal/finding"
)

// memStore keeps findings and sent alerts the way the database does.
type memStore struct {
	findings map[string]finding.Finding
	disabled map[string]bool
	alerts   map[string]memAlert
	saveErr  error
}

type memAlert struct {
	since, lastSent time.Time
	closed          bool
}

func (m *memStore) ordered() []finding.Finding {
	items := make([]finding.Finding, 0, len(m.findings))
	for _, f := range m.findings {
		items = append(items, f)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].FindingID < items[j].FindingID })
	return items
}

func (m *memStore) ListOpenProblems(_ context.Context, checks []string) ([]finding.Finding, error) {
	var out []finding.Finding
	for _, f := range m.ordered() {
		wanted := f.Check == finding.CheckServiceDown
		for _, c := range checks {
			wanted = wanted || c == f.Check && f.Severity == finding.SeverityCritical
		}
		if wanted && f.LifecycleStatus != finding.LifecycleResolved && !m.disabled[f.HostName] {
			out = append(out, f)
		}
	}
	return out, nil
}

func (m *memStore) ListAlerts(context.Context) ([]finding.Alert, error) {
	var out []finding.Alert
	for _, f := range m.ordered() {
		if a, ok := m.alerts[f.FindingID]; ok && !a.closed {
			out = append(out, finding.Alert{FindingID: f.FindingID, HostName: f.HostName, HostEnabled: !m.disabled[f.HostName],
				Check: f.Check, Subject: f.Subject, Severity: f.Severity, LifecycleStatus: f.LifecycleStatus, Evidence: f.Evidence,
				ResolvedAt: f.ResolvedAt, Since: a.since, LastSentAt: a.lastSent})
		}
	}
	return out, nil
}

func (m *memStore) LastSent(_ context.Context, since time.Time) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	for id, a := range m.alerts {
		f := m.findings[id]
		if key := finding.HostCheckKey(f.HostName, f.Check); a.lastSent.After(since) && a.lastSent.After(out[key]) {
			out[key] = a.lastSent
		}
	}
	return out, nil
}

func (m *memStore) SaveSent(_ context.Context, since map[string]time.Time, at time.Time) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	for id, start := range since {
		if a, ok := m.alerts[id]; ok && !a.closed {
			start = a.since
		}
		m.alerts[id] = memAlert{since: start, lastSent: at}
	}
	return nil
}

func (m *memStore) CloseAlerts(_ context.Context, ids []string, _ time.Time) error {
	for _, id := range ids {
		a := m.alerts[id]
		a.closed = true
		m.alerts[id] = a
	}
	return nil
}

func newMemStore() *memStore {
	return &memStore{findings: map[string]finding.Finding{}, disabled: map[string]bool{}, alerts: map[string]memAlert{}}
}

type sent struct {
	Title, Priority, Tags, Auth, Path, Body string
}

type fakeNtfy struct {
	*httptest.Server
	mu        sync.Mutex
	msgs      []sent
	status    int
	failAfter int // when above zero, posts past this many fail
	health    int
}

func newFakeNtfy(t *testing.T) *fakeNtfy {
	f := &fakeNtfy{status: 200, health: 200}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == http.MethodGet {
			w.WriteHeader(f.health)
			return
		}
		if f.status >= 300 || f.failAfter > 0 && len(f.msgs) >= f.failAfter {
			w.WriteHeader(503)
			return
		}
		f.msgs = append(f.msgs, sent{r.Header.Get("Title"), r.Header.Get("Priority"), r.Header.Get("Tags"), r.Header.Get("Authorization"), r.URL.Path, string(body)})
	}))
	t.Cleanup(f.Close)
	return f
}

// world is a notifier with a fake phone, a fake database and a clock that
// only moves when told to.
type world struct {
	t     *testing.T
	n     *Notifier
	phone *fakeNtfy
	store *memStore
	clock time.Time
	read  int
}

var chicago = func() *time.Location {
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		panic(err)
	}
	return loc
}()

func newWorld(t *testing.T, change ...func(*Config)) *world {
	phone := newFakeNtfy(t)
	store := newMemStore()
	watched := alerts.Default()
	watched.Timezone = chicago
	watched.Services = []alerts.Service{
		{Name: "Forgejo", Machine: "web1", Containers: []string{"forgejo"}, Alert: true, FirstStep: "Start the container."},
		{Name: "Slow Starter", Machine: "web1", Containers: []string{"slow"}, Alert: true, Wait: 20 * time.Minute},
		{Name: "Muted", Machine: "web1", Containers: []string{"muted"}, Alert: false},
	}
	cfg := Config{Interval: time.Minute, Cooldown: 6 * time.Hour, Alerts: watched,
		Checks: []string{"host_unreachable", "disk_pressure", "oom_kill", "zpool_health", "reboot_required"}}
	for _, c := range change {
		c(&cfg)
	}
	w := &world{t: t, n: New(cfg, Channel{Sender: Ntfy{URL: phone.URL + "/", Topic: "alerts", Token: "s3cret"}, Store: store}, nil, nil), phone: phone, store: store, clock: time.Date(2026, 12, 6, 21, 0, 0, 0, time.UTC)}
	w.n.now = func() time.Time { return w.clock }
	return w
}

// open adds a finding that starts now, seen by one sweep.
func (w *world) open(host, check, subject string) string {
	id := host + "/" + check + "/" + subject
	severity := finding.SeverityCritical
	if subject == finding.UnavailableSubject {
		severity = finding.SeverityWarning
	}
	w.store.findings[id] = finding.Finding{FindingID: id, HostName: host, Check: check, Subject: subject, Severity: severity,
		LifecycleStatus: finding.LifecycleNew, Disposition: finding.DispositionActive, EpisodeStartedAt: w.clock, Evidence: []byte(`{}`)}
	return id
}

func (w *world) change(id string, edit func(*finding.Finding)) {
	f := w.store.findings[id]
	edit(&f)
	w.store.findings[id] = f
}

func (w *world) seenAgain(id string) {
	w.change(id, func(f *finding.Finding) { f.LifecycleStatus = finding.LifecycleOngoing })
}

func (w *world) resolve(id string) {
	at := w.clock
	w.change(id, func(f *finding.Finding) { f.LifecycleStatus, f.ResolvedAt = finding.LifecycleResolved, &at })
}

// cycle moves the clock, runs one cycle and returns the messages it sent.
func (w *world) cycle(after time.Duration) []sent {
	w.t.Helper()
	w.clock = w.clock.Add(after)
	if err := w.n.Cycle(context.Background()); err != nil {
		w.t.Fatal(err)
	}
	return w.fresh()
}

func (w *world) fresh() []sent {
	w.phone.mu.Lock()
	defer w.phone.mu.Unlock()
	out := append([]sent(nil), w.phone.msgs[w.read:]...)
	w.read = len(w.phone.msgs)
	return out
}

func (w *world) wantTitles(got []sent, titles ...string) {
	w.t.Helper()
	have := []string{}
	for _, m := range got {
		have = append(have, m.Title)
	}
	if fmt.Sprintf("%q", have) != fmt.Sprintf("%q", append([]string{}, titles...)) {
		w.t.Fatalf("messages = %q, want %q", have, titles)
	}
}

func TestADeadServiceIsToldOnceThenRemindedThenOver(t *testing.T) {
	w := newWorld(t)
	id := w.open("web1", finding.CheckServiceDown, "Forgejo")
	w.change(id, func(f *finding.Finding) {
		f.Evidence = []byte(`{"problems":[{"look_for":"container forgejo","state":"has stopped (exit code 1)"}]}`)
	})
	w.wantTitles(w.cycle(time.Minute))
	w.seenAgain(id)
	got := w.cycle(4 * time.Minute)
	w.wantTitles(got, "Forgejo is down")
	m := got[0]
	want := "Forgejo has been down since 3:00 PM CST, on the machine web1.\nThe container forgejo has stopped (exit code 1).\nFirst: Start the container."
	if m.Body != want {
		t.Fatalf("body = %q, want %q", m.Body, want)
	}
	if m.Path != "/alerts" || m.Priority != "urgent" || m.Auth != "Bearer s3cret" {
		t.Fatalf("bad request: %+v", m)
	}
	w.wantTitles(w.cycle(time.Hour))
	got = w.cycle(23 * time.Hour)
	w.wantTitles(got, "Still: Forgejo is down")
	if !strings.Contains(got[0].Body, "since 3:00 PM CST on Sun Dec 6") {
		t.Fatalf("a reminder a day later must name the day: %q", got[0].Body)
	}
	w.wantTitles(w.cycle(time.Hour))
	w.resolve(id)
	got = w.cycle(time.Minute)
	w.wantTitles(got, "Forgejo is running again")
	if got[0].Priority != "default" || !strings.Contains(got[0].Body, "It lasted about 25 hours.") {
		t.Fatalf("over message = %+v", got[0])
	}
	w.wantTitles(w.cycle(time.Hour))
}

func TestARestartSendsNothing(t *testing.T) {
	w := newWorld(t)
	id := w.open("web1", finding.CheckServiceDown, "Forgejo")
	host := w.open("nas", finding.CheckHostUnreachable, "nas")
	// Old enough, but seen by one sweep only.
	w.wantTitles(w.cycle(6 * time.Minute))
	w.resolve(id)
	w.resolve(host)
	w.wantTitles(w.cycle(time.Minute))
}

func TestAServiceMayHaveItsOwnWait(t *testing.T) {
	w := newWorld(t)
	w.seenAgain(w.open("web1", finding.CheckServiceDown, "Slow Starter"))
	w.wantTitles(w.cycle(19 * time.Minute))
	got := w.cycle(time.Minute)
	w.wantTitles(got, "Slow Starter is down")
	if !strings.Contains(got[0].Body, "First: Read the end of its log on web1") {
		t.Fatalf("no standard first step: %q", got[0].Body)
	}
}

func TestADeadHostSpeaksForItsServices(t *testing.T) {
	w := newWorld(t)
	service := w.open("web1", finding.CheckServiceDown, "Forgejo")
	w.seenAgain(service)
	host := w.open("web1", finding.CheckHostUnreachable, "web1")
	w.wantTitles(w.cycle(5*time.Minute + time.Second))
	w.seenAgain(host)
	got := w.cycle(time.Minute)
	w.wantTitles(got, "web1 is not answering")
	if !strings.Contains(got[0].Body, "Important on it: Forgejo, Slow Starter.") {
		t.Fatalf("body = %q", got[0].Body)
	}
	// The machine is back and the service is still down: both are said.
	w.resolve(host)
	w.wantTitles(w.cycle(time.Minute), "Forgejo is down", "web1 is answering again")
}

func TestBeingBlindIsSaidAfterAnHour(t *testing.T) {
	w := newWorld(t)
	id := w.open("web1", finding.CheckServiceDown, finding.UnavailableSubject)
	w.change(id, func(f *finding.Finding) {
		f.LifecycleStatus = finding.LifecycleOngoing
		f.Evidence = []byte(`{"reason":"docker timed out","services":["Forgejo","Slow Starter"]}`)
	})
	w.wantTitles(w.cycle(59 * time.Minute))
	got := w.cycle(time.Minute)
	w.wantTitles(got, "Cannot check services on web1")
	for _, want := range []string{"Forgejo, Slow Starter", "They may be fine or down", "docker timed out"} {
		if !strings.Contains(got[0].Body, want) {
			t.Fatalf("body lacks %q: %q", want, got[0].Body)
		}
	}
	w.resolve(id)
	w.wantTitles(w.cycle(time.Minute), "Services on web1 can be checked again")
}

func TestSilencedProblemsWaitAndAreNotLost(t *testing.T) {
	w := newWorld(t)
	until := w.clock.Add(time.Hour)
	suppressed := w.open("web1", finding.CheckServiceDown, "Forgejo")
	w.change(suppressed, func(f *finding.Finding) {
		f.LifecycleStatus, f.Disposition, f.SuppressUntil = finding.LifecycleOngoing, finding.DispositionSuppressed, &until
	})
	acked := w.open("nas", finding.CheckDiskPressure, "/")
	w.change(acked, func(f *finding.Finding) { f.Disposition = finding.DispositionAcked })
	w.wantTitles(w.cycle(30 * time.Minute))
	w.wantTitles(w.cycle(31*time.Minute), "Forgejo is down")
	// Silenced after it was told: no reminders, but the end is still said.
	w.change(suppressed, func(f *finding.Finding) { f.SuppressUntil = nil })
	w.wantTitles(w.cycle(48 * time.Hour))
	w.resolve(suppressed)
	w.wantTitles(w.cycle(time.Minute), "Forgejo is running again")
}

func TestOnlyConfiguredCriticalFindingsAreSent(t *testing.T) {
	w := newWorld(t)
	w.open("nas", "image_cve", "nginx")
	w.change(w.open("nas", finding.CheckDiskPressure, "/"), func(f *finding.Finding) { f.Severity = finding.SeverityWarning })
	w.seenAgain(w.open("web1", finding.CheckServiceDown, "Muted"))
	w.wantTitles(w.cycle(time.Hour))
}

func TestAServiceTakenOffTheListClosesSilently(t *testing.T) {
	w := newWorld(t)
	id := w.open("web1", finding.CheckServiceDown, "Forgejo")
	w.seenAgain(id)
	w.wantTitles(w.cycle(5*time.Minute), "Forgejo is down")
	delete(w.n.services, "Forgejo")
	w.resolve(id)
	w.wantTitles(w.cycle(time.Minute))
	if !w.store.alerts[id].closed {
		t.Fatal("the alert stayed open")
	}
}

func TestARemovedMachineClosesSilently(t *testing.T) {
	w := newWorld(t)
	id := w.open("nas", finding.CheckHostUnreachable, "nas")
	w.seenAgain(id)
	w.wantTitles(w.cycle(5*time.Minute), "nas is not answering")
	w.store.disabled["nas"] = true
	w.wantTitles(w.cycle(48 * time.Hour))
	if !w.store.alerts[id].closed {
		t.Fatal("the alert stayed open")
	}
}

func TestDroppingBelowCriticalIsOver(t *testing.T) {
	w := newWorld(t)
	id := w.open("nas", finding.CheckDiskPressure, "/")
	w.change(id, func(f *finding.Finding) { f.Evidence = []byte(`{"mount":"/","pct":96}`) })
	w.wantTitles(w.cycle(0), "A disk on nas is 96% full")
	w.change(id, func(f *finding.Finding) { f.Severity = finding.SeverityWarning })
	w.wantTitles(w.cycle(time.Minute), "A disk on nas has room again")
}

func TestAStormIsOneMessageAndTheRestFollowsTheCooldown(t *testing.T) {
	w := newWorld(t)
	for i := 0; i < 8; i++ {
		w.open("games", finding.CheckOOMKill, fmt.Sprintf("java@%d", i))
	}
	w.open("nas", finding.CheckOOMKill, "smbd@1")
	got := w.cycle(0)
	w.wantTitles(got, "games ran out of memory", "nas ran out of memory")
	if !strings.Contains(got[0].Body, "There are 7 more like this on games.") {
		t.Fatalf("body = %q", got[0].Body)
	}
	w.clock = w.clock.Add(time.Hour)
	w.open("games", finding.CheckOOMKill, "java@9")
	w.wantTitles(w.cycle(0))
	w.wantTitles(w.cycle(4 * time.Hour))
	w.wantTitles(w.cycle(time.Hour), "games ran out of memory")
	// A program that was already reported is news only when it is killed again.
	java := w.open("games", finding.CheckOOMKill, "dotnet")
	kill := func(count int) {
		w.change(java, func(f *finding.Finding) {
			f.Evidence = []byte(fmt.Sprintf(`{"process":"dotnet","count":%d,"last":%q}`, count, w.clock.Format(time.RFC3339)))
		})
	}
	kill(1)
	w.wantTitles(w.cycle(7*time.Hour), "games ran out of memory")
	w.wantTitles(w.cycle(7 * time.Hour))
	kill(2)
	again := w.cycle(time.Minute)
	w.wantTitles(again, "games ran out of memory")
	if !strings.Contains(again[0].Body, "stopped the program dotnet. That happened 2 times in the last day.") {
		t.Fatalf("body = %q", again[0].Body)
	}
	// A killed process has no "over" and no reminder.
	for id := range w.store.findings {
		w.resolve(id)
	}
	w.wantTitles(w.cycle(48 * time.Hour))
}

func TestTheCooldownNeverHoldsADeadService(t *testing.T) {
	w := newWorld(t)
	id := w.open("web1", finding.CheckServiceDown, "Forgejo")
	for i := 0; i < 2; i++ {
		w.change(id, func(f *finding.Finding) {
			f.LifecycleStatus, f.EpisodeStartedAt = finding.LifecycleOngoing, w.clock
		})
		w.wantTitles(w.cycle(5*time.Minute), "Forgejo is down")
		w.resolve(id)
		w.wantTitles(w.cycle(time.Minute), "Forgejo is running again")
	}
}

func TestManyAtOnceIsOneSummaryBothWays(t *testing.T) {
	w := newWorld(t)
	var ids []string
	for i := 1; i <= 6; i++ {
		ids = append(ids, w.open(fmt.Sprintf("host%d", i), finding.CheckHostUnreachable, fmt.Sprintf("host%d", i)))
		w.seenAgain(ids[i-1])
	}
	got := w.cycle(5 * time.Minute)
	w.wantTitles(got, "6 problems at once")
	if !strings.Contains(got[0].Body, "host6 is not answering") {
		t.Fatalf("body = %q", got[0].Body)
	}
	w.wantTitles(w.cycle(24*time.Hour), "Still open: 6 problems")
	for _, id := range ids {
		w.resolve(id)
	}
	w.wantTitles(w.cycle(time.Minute), "6 problems are over")
}

func TestAnNtfyOutageLosesNothing(t *testing.T) {
	w := newWorld(t)
	w.open("nas", finding.CheckDiskPressure, "/")
	w.open("web1", finding.CheckDiskPressure, "/")
	w.phone.failAfter = 1
	if err := w.n.Cycle(context.Background()); err == nil {
		t.Fatal("want an error when ntfy refuses a message")
	}
	if len(w.fresh()) != 1 {
		t.Fatal("the first message should have gone out")
	}
	w.phone.failAfter = 0
	if got := w.cycle(time.Minute); len(got) != 1 || !strings.Contains(got[0].Title, "web1") {
		t.Fatalf("want only the message that failed, got %+v", got)
	}
}

func TestADatabaseFailureAfterSendingIsReported(t *testing.T) {
	w := newWorld(t)
	w.open("nas", finding.CheckDiskPressure, "/")
	w.store.saveErr = errors.New("db down")
	if err := w.n.Cycle(context.Background()); err == nil {
		t.Fatal("want an error")
	}
}

func TestLastOKStandsStillWhileNtfyIsDown(t *testing.T) {
	w := newWorld(t)
	w.cycle(0)
	good := w.n.LastOK()
	if !good.Equal(w.clock) {
		t.Fatalf("LastOK = %v, want %v", good, w.clock)
	}
	w.phone.health = 503
	w.clock = w.clock.Add(time.Hour)
	if err := w.n.Cycle(context.Background()); err == nil {
		t.Fatal("want an error when ntfy says it is unhealthy")
	}
	if !w.n.LastOK().Equal(good) {
		t.Fatal("LastOK moved although ntfy was down")
	}
	// A server without the health route still delivers.
	w.phone.health = 404
	w.cycle(time.Minute)
	if !w.n.LastOK().Equal(w.clock) {
		t.Fatal("LastOK did not move after ntfy answered")
	}
}

func TestLongOrOddTextStaysWithinLimits(t *testing.T) {
	w := newWorld(t)
	id := w.open("nas", "reboot_required", "vm\u00e9\n1")
	w.change(id, func(f *finding.Finding) { f.Evidence = []byte(`{"x":"` + strings.Repeat("y", 5000) + `"}`) })
	got := w.cycle(0)
	w.wantTitles(got, "nas: reboot required")
	if len(got[0].Body) > 600 {
		t.Fatalf("body too long: %d", len(got[0].Body))
	}
	if headerSafe("a\nb\u00e9") != "a?b?" {
		t.Fatalf("header not cleaned: %q", headerSafe("a\nb\u00e9"))
	}
}

func TestPoolMessagesAreInPlainWords(t *testing.T) {
	w := newWorld(t)
	full := w.open("nas", finding.CheckZpoolHealth, "tank:capacity")
	w.change(full, func(f *finding.Finding) {
		f.Evidence = []byte(`{"pool":"tank","health":"ONLINE","scrub_errors":0,"pct":93}`)
	})
	w.wantTitles(w.cycle(0), "The storage pool tank is 93% full")
	w.change(full, func(f *finding.Finding) { f.Severity = finding.SeverityWarning })
	w.wantTitles(w.cycle(time.Minute), "The storage pool tank has room again")

	w = newWorld(t)
	broken := w.open("nas", finding.CheckZpoolHealth, "tank")
	w.change(broken, func(f *finding.Finding) {
		f.Evidence = []byte(`{"pool":"tank","health":"DEGRADED","scrub_errors":0}`)
	})
	got := w.cycle(0)
	w.wantTitles(got, "The storage pool tank has a problem")
	if !strings.Contains(got[0].Body, "DEGRADED instead of ONLINE") {
		t.Fatalf("body = %q", got[0].Body)
	}
}
