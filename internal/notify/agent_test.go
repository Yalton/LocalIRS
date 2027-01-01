package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"localirs/internal/alerts"
	"localirs/internal/finding"
)

// fakeMail is an agent's mailbox that can stop working. Like the real one it
// keeps a message with a known reference only once.
type fakeMail struct {
	down bool
	got  []Message
	refs map[string]bool
}

func (f *fakeMail) Send(_ context.Context, m Message) error {
	if f.down {
		return errors.New("mail is down")
	}
	if !f.refs[m.Ref] {
		f.refs[m.Ref] = true
		f.got = append(f.got, m)
	}
	return nil
}

func (f *fakeMail) fresh() []sent {
	var out []sent
	for _, m := range f.got {
		out = append(out, sent{Title: m.Title, Body: m.Body})
	}
	f.got = nil
	return out
}

// newAgentWorld is a world with a mailbox, and with a store of its own for it
// that sees the same findings.
func newAgentWorld(t *testing.T, to alerts.SendTo) (*world, *fakeMail) {
	w := newWorld(t, func(c *Config) { c.Alerts.Services[0].SendTo = to })
	mail := &fakeMail{refs: map[string]bool{}}
	store := newMemStore()
	store.findings, store.disabled = w.store.findings, w.store.disabled
	w.n.agent = &Channel{Sender: mail, Store: store, name: "agent"}
	return w, mail
}

func (w *world) down(service string) string {
	id := w.open("web1", finding.CheckServiceDown, service)
	w.seenAgain(id)
	return id
}

func TestAServiceForAnAgentIsMailedAndNotSentToThePhone(t *testing.T) {
	w, mail := newAgentWorld(t, alerts.SendToAgent)
	for i := 0; i < 2; i++ { // the second outage reads the same and is mailed too
		id := w.down("Forgejo")
		w.wantTitles(w.cycle(4 * time.Minute))
		w.wantTitles(mail.fresh())
		w.wantTitles(w.cycle(time.Minute))
		w.wantTitles(mail.fresh(), "Forgejo is down")
		for day := 0; day < 2; day++ {
			w.wantTitles(w.cycle(24 * time.Hour))
			w.wantTitles(mail.fresh(), "Still: Forgejo is down")
		}
		w.resolve(id)
		w.wantTitles(w.cycle(time.Minute))
		w.wantTitles(mail.fresh(), "Forgejo is running again")
	}
}

func TestOtherProblemsStayOnThePhone(t *testing.T) {
	w, mail := newAgentWorld(t, alerts.SendToAgent)
	w.down("Forgejo")
	w.seenAgain(w.open("web1", finding.CheckHostUnreachable, "web1"))
	blind := w.open("nas", finding.CheckServiceDown, finding.UnavailableSubject)
	w.seenAgain(blind)
	w.open("nas", finding.CheckDiskPressure, "/")
	w.wantTitles(w.cycle(time.Hour), "Cannot check services on nas", "web1 is not answering", "A disk on nas is 0% full")
	w.wantTitles(mail.fresh())
}

func TestBothAreTold(t *testing.T) {
	w, mail := newAgentWorld(t, alerts.SendToBoth)
	id := w.down("Forgejo")
	w.wantTitles(w.cycle(5*time.Minute), "Forgejo is down")
	w.wantTitles(mail.fresh(), "Forgejo is down")
	w.resolve(id)
	w.wantTitles(w.cycle(time.Minute), "Forgejo is running again")
	w.wantTitles(mail.fresh(), "Forgejo is running again")
}

func TestAMessageThatCannotBeMailedGoesToThePhone(t *testing.T) {
	w, mail := newAgentWorld(t, alerts.SendToAgent)
	mail.down = true
	id := w.down("Forgejo")
	got := w.cycle(5 * time.Minute)
	w.wantTitles(got, "Forgejo is down")
	if !strings.Contains(got[0].Body, "its mail could not be sent") {
		t.Fatalf("body = %q", got[0].Body)
	}
	if !w.n.LastOK().Equal(w.clock) {
		t.Fatal("the phone was told, so the notifier works")
	}
	w.wantTitles(w.cycle(time.Minute)) // once, not every minute
	// The agent hears of it when its mail works again, and the phone, which
	// was told that it is down, is told that it is over.
	mail.down = false
	w.wantTitles(w.cycle(time.Minute))
	w.wantTitles(mail.fresh(), "Forgejo is down")
	w.wantTitles(w.cycle(48 * time.Hour)) // the daily reminder is the agent's
	w.wantTitles(mail.fresh(), "Still: Forgejo is down")
	w.resolve(id)
	w.wantTitles(w.cycle(time.Minute), "Forgejo is running again")
	w.wantTitles(mail.fresh(), "Forgejo is running again")
}

func TestWithoutMailSettingsThePhoneIsTold(t *testing.T) {
	w := newWorld(t, func(c *Config) { c.Alerts.Services[0].SendTo = alerts.SendToAgent })
	w.down("Forgejo")
	w.wantTitles(w.cycle(5*time.Minute), "Forgejo is down")
}

func TestAnNtfyOutageDoesNotHoldBackTheAgent(t *testing.T) {
	w, mail := newAgentWorld(t, alerts.SendToBoth)
	w.phone.status = 503
	w.down("Forgejo")
	w.clock = w.clock.Add(5 * time.Minute)
	if err := w.n.Cycle(context.Background()); err == nil {
		t.Fatal("want an error when ntfy refuses a message")
	}
	w.wantTitles(mail.fresh(), "Forgejo is down")
}

func TestVapulaMail(t *testing.T) {
	const ok = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"messageId\":\"m1\"}"}]}}`
	for name, tc := range map[string]struct {
		status  int
		answer  string
		wantErr string
	}{
		"accepted":     {200, ok, ""},
		"event stream": {200, "event: message\ndata: " + ok + "\n\n", ""},
		"refused":      {200, `{"result":{"isError":true,"content":[{"text":"unknown mailbox"}]}}`, "unknown mailbox"},
		"rpc error":    {200, `{"error":{"code":-1,"message":"no such tool"}}`, "no such tool"},
		"no id":        {200, `{"result":{"content":[]}}`, "without a message id"},
		"not json":     {200, `<html>`, "mail service answer"},
		"bad token":    {401, ``, "HTTP 401"},
	} {
		t.Run(name, func(t *testing.T) {
			var auth string
			var in struct {
				Method string
				Params struct {
					Name      string
					Arguments map[string]string
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth = r.Header.Get("Authorization")
				_ = json.NewDecoder(r.Body).Decode(&in)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.answer))
			}))
			defer server.Close()
			err := VapulaMail{URL: server.URL, Mailbox: "desk", Token: "s3cret"}.Send(context.Background(),
				Message{Title: "Forge is down", Body: "Since now.", Priority: "urgent", Ref: "r1"})
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			args := in.Params.Arguments
			if auth != "Bearer s3cret" || in.Method != "tools/call" || in.Params.Name != "send" || args["to"] != "desk" ||
				args["client_ref"] != "r1" || args["priority"] != "urgent" || args["body"] != "LocalIRS: Forge is down\n\nSince now." {
				t.Fatalf("bad request: %q %+v", auth, in)
			}
		})
	}
}
