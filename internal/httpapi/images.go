package httpapi

import (
	"net/http"
	"strings"
	"time"

	"localirs/internal/finding"
)

type imageReportResponse struct {
	finding.ImageReport
	AsOf time.Time `json:"as_of"`
}

// handleImageReport serves what the slow sweep knows about container images:
// known vulnerabilities and newer builds. These findings are left out of the
// findings list unless it is asked for one of the checks by name.
func (h *handler) handleImageReport(w http.ResponseWriter, r *http.Request) {
	if !h.readerAuthorized(w, r) {
		return
	}
	if h.deps.Findings == nil {
		h.writeRepositoryFailure(w, "findings repository is not configured", nil)
		return
	}
	now := h.deps.Now().UTC()
	open := strings.Join([]string{string(finding.LifecycleNew), string(finding.LifecycleOngoing)}, ",")
	var items []finding.Finding
	for _, check := range finding.ImageChecks {
		found, err := h.deps.Findings.ListFindings(r.Context(), finding.Query{Check: check, Status: open}, now)
		if err != nil {
			h.writeRepositoryFailure(w, "list image findings", err)
			return
		}
		items = append(items, found...)
	}
	writeJSON(w, http.StatusOK, imageReportResponse{ImageReport: finding.SummarizeImages(items), AsOf: now})
}
