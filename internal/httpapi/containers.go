package httpapi

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"

	"localirs/internal/finding"
)

// ContainerLister is the container inventory as the API reads it.
type ContainerLister interface {
	ListContainers(context.Context) ([]finding.Container, error)
}

type containerResponse struct {
	Host              string    `json:"host"`
	HostID            uuid.UUID `json:"host_id"`
	Name              string    `json:"name"`
	State             string    `json:"state"`
	Image             string    `json:"image"`
	ImageID           string    `json:"image_id"`
	ComposeProject    string    `json:"compose_project"`
	ComposeWorkingDir string    `json:"compose_working_dir"`
	ComposeService    string    `json:"compose_service"`
	DatasetID         uuid.UUID `json:"dataset_id"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type containersResponse struct {
	Items []containerResponse `json:"items"`
	AsOf  time.Time           `json:"as_of"`
}

// handleContainersList serves the latest container inventory. Like the
// findings list it accepts the reader token: it is read-only fleet data.
func (h *handler) handleContainersList(w http.ResponseWriter, r *http.Request) {
	if !h.readerAuthorized(w, r) {
		return
	}
	if h.deps.Containers == nil {
		h.writeRepositoryFailure(w, "container inventory is not configured", nil)
		return
	}
	items, err := h.deps.Containers.ListContainers(r.Context())
	if err != nil {
		h.writeRepositoryFailure(w, "list containers", err)
		return
	}
	response := containersResponse{Items: make([]containerResponse, 0, len(items)), AsOf: h.deps.Now().UTC()}
	for _, c := range items {
		response.Items = append(response.Items, containerResponse{
			Host: c.HostName, HostID: c.HostID, Name: c.Name, State: c.State, Image: c.Image, ImageID: c.ImageID,
			ComposeProject: c.ComposeProject, ComposeWorkingDir: c.ComposeWorkingDir, ComposeService: c.ComposeService,
			DatasetID: c.DatasetID, UpdatedAt: c.UpdatedAt,
		})
	}
	writeJSON(w, http.StatusOK, response)
}
