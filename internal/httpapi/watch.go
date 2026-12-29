package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// WatchPath is the health route for a watcher on another machine.
const WatchPath = "/healthz/watch"

// phoneSilence is how long phone alerts may fail before the watch route says
// so. It rides out a restart of the ntfy server.
const phoneSilence = 10 * time.Minute

type watchResponse struct {
	OK bool `json:"ok"`
	// Problems says in plain words what is wrong.
	Problems []string `json:"problems"`
	// PhoneAlerts is working, failing, or off when ntfy is not configured.
	PhoneAlerts string        `json:"phone_alerts"`
	Sweeps      []sweepHealth `json:"sweeps"`
}

// handleWatch answers one question for a simple watcher: is LocalIRS doing its
// job? 200 means yes. 503 means it runs but does not: a sweep is overdue, or
// messages do not reach ntfy. /healthz stays at 200 in that case, because a
// supervisor would otherwise restart a service that a restart cannot help.
//
// Like /healthz it needs no token and shows nothing about the fleet.
func (h *handler) handleWatch(w http.ResponseWriter, r *http.Request) {
	response := watchResponse{Problems: []string{}, PhoneAlerts: "off"}
	sweeps, err := h.sweepHealth(r.Context())
	if err != nil {
		response.Problems = append(response.Problems, "LocalIRS cannot read its database")
	}
	response.Sweeps = sweeps
	for _, item := range sweeps {
		switch {
		case !item.Stale:
		case item.LastReceivedAt == nil:
			response.Problems = append(response.Problems, fmt.Sprintf("the %s sweep has never finished", item.Sweep))
		default:
			response.Problems = append(response.Problems, fmt.Sprintf("the %s sweep last finished at %s, which is too long ago", item.Sweep, item.LastReceivedAt.UTC().Format(time.RFC3339)))
		}
	}
	if h.deps.PhoneLastOK != nil {
		response.PhoneAlerts = "working"
		if last := h.deps.PhoneLastOK(); h.deps.Now().Sub(last) > phoneSilence {
			response.PhoneAlerts = "failing"
			response.Problems = append(response.Problems, fmt.Sprintf("messages have not reached the ntfy server since %s", last.UTC().Format(time.RFC3339)))
		}
	}
	response.OK = len(response.Problems) == 0

	w.Header().Set("Content-Type", "application/json")
	if !response.OK {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	// Indented, so that a watcher matching the text sees "ok": true.
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(response)
}
