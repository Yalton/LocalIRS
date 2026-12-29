package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWatchRoute(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) func() time.Time { return func() time.Time { return now.Add(-d) } }
	for name, tc := range map[string]struct {
		sweeps  map[string]time.Time
		phone   func() time.Time
		status  int
		phones  string
		problem string
	}{
		"all well":            {map[string]time.Time{"fast": now.Add(-9 * time.Minute)}, ago(time.Minute), 200, "working", ""},
		"phone alerts off":    {map[string]time.Time{"fast": now}, nil, 200, "off", ""},
		"sweep overdue":       {map[string]time.Time{"fast": now.Add(-11 * time.Minute)}, ago(0), 503, "working", "the fast sweep last finished at 2026-12-06T11:49:00Z"},
		"sweep never ran":     {nil, ago(0), 503, "working", "the fast sweep has never finished"},
		"ntfy down":           {map[string]time.Time{"fast": now}, ago(11 * time.Minute), 503, "failing", "messages have not reached the ntfy server"},
		"ntfy restarting now": {map[string]time.Time{"fast": now}, ago(5 * time.Minute), 200, "working", ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHandler(t, fakeHostRepo{}, &fakeSweepRepo{lastReceived: tc.sweeps}, Dependencies{
				SweepIntervals: map[string]time.Duration{"fast": 5 * time.Minute}, StaleFactor: 2,
				PhoneLastOK: tc.phone, Now: func() time.Time { return now },
			})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, WatchPath, nil))
			var got watchResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.status || got.OK != (tc.status == 200) || got.PhoneAlerts != tc.phones {
				t.Fatalf("status %d, body %s", rec.Code, rec.Body)
			}
			if !strings.Contains(strings.Join(got.Problems, "\n"), tc.problem) || (tc.problem == "") != (len(got.Problems) == 0) {
				t.Fatalf("problems = %q, want %q", got.Problems, tc.problem)
			}
			// Watchers match this text.
			if got.OK && !strings.Contains(rec.Body.String(), `"ok": true`) {
				t.Fatalf("body = %s", rec.Body)
			}
		})
	}
}
