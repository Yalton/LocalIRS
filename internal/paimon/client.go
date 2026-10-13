package paimon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

var ErrUnexpectedStatus = errors.New("unexpected Paimon status")

const errorBodyExcerptBytes = 512

type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

func NewClient(baseURL, token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), token: token, http: httpClient}
}

type Source struct {
	ID            uuid.UUID         `json:"id"`
	Name          string            `json:"name"`
	ConnectorType string            `json:"connector_type"`
	Labels        map[string]string `json:"labels"`
	// LastRunAt and LastStatus describe the source's last scheduled
	// collection ("ok", "unchanged" or "failed"); Paimon omits both before a
	// scheduled source's first run.
	LastRunAt  *time.Time `json:"last_run_at,omitempty"`
	LastStatus *string    `json:"last_status,omitempty"`
}

type CreateSourceInput struct {
	Name            string            `json:"name"`
	ConnectorType   string            `json:"connector_type"`
	Configuration   json.RawMessage   `json:"configuration"`
	IntervalSeconds int               `json:"interval_seconds,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
}

type Subscription struct {
	ID       uuid.UUID  `json:"id"`
	URL      string     `json:"url"`
	Events   []string   `json:"events"`
	SourceID *uuid.UUID `json:"source_id"`
}

type CreateSubscriptionInput struct {
	URL       string   `json:"url"`
	Events    []string `json:"events"`
	SourceID  *string  `json:"source_id,omitempty"`
	SecretEnv string   `json:"secret_env,omitempty"`
}

// do issues one request and decodes a JSON response into out, or returns a
// wrapped ErrUnexpectedStatus. The token is set as a header here and appears
// nowhere else -- not in the URL, not in an error, not in a log field.
func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode > 299 {
		excerpt, _ := io.ReadAll(io.LimitReader(response.Body, errorBodyExcerptBytes))
		return fmt.Errorf("%w: %s %s returned %d: %s", ErrUnexpectedStatus, method, path, response.StatusCode, strings.TrimSpace(string(excerpt)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(response.Body).Decode(out)
}

func (c *Client) CreateSource(ctx context.Context, input CreateSourceInput) (Source, error) {
	var source Source
	err := c.do(ctx, http.MethodPost, "/api/v1/sources", input, &source)
	return source, err
}

// ListSources filters by label. Paimon returns a bare JSON array here, not an
// envelope -- matching its sources and corrections routes.
func (c *Client) ListSources(ctx context.Context, labels map[string]string) ([]Source, error) {
	query := url.Values{}
	for key, value := range labels {
		query.Add("label", key+"="+value)
	}
	path := "/api/v1/sources"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	sources := make([]Source, 0)
	err := c.do(ctx, http.MethodGet, path, nil, &sources)
	return sources, err
}

// GetSource reads one source, including its last scheduled run.
func (c *Client) GetSource(ctx context.Context, id uuid.UUID) (Source, error) {
	var source Source
	err := c.do(ctx, http.MethodGet, "/api/v1/sources/"+id.String(), nil, &source)
	return source, err
}

func (c *Client) CreateSubscription(ctx context.Context, input CreateSubscriptionInput) (Subscription, error) {
	var subscription Subscription
	err := c.do(ctx, http.MethodPost, "/api/v1/subscriptions", input, &subscription)
	return subscription, err
}

func (c *Client) ListSubscriptions(ctx context.Context) ([]Subscription, error) {
	subscriptions := make([]Subscription, 0)
	err := c.do(ctx, http.MethodGet, "/api/v1/subscriptions", nil, &subscriptions)
	return subscriptions, err
}

// DatasetRaw fetches a dataset's original bytes. LocalIRS parses these itself
// and never reads Paimon's discovered structure, so a discovery failure on a
// sweep payload cannot blind the audit.
func (c *Client) DatasetRaw(ctx context.Context, id uuid.UUID) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/datasets/"+id.String()+"/raw", nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)

	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode > 299 {
		excerpt, _ := io.ReadAll(io.LimitReader(response.Body, errorBodyExcerptBytes))
		return nil, fmt.Errorf("%w: dataset raw returned %d: %s", ErrUnexpectedStatus, response.StatusCode, strings.TrimSpace(string(excerpt)))
	}
	return io.ReadAll(response.Body)
}

// DatasetMetadata is the subset of Paimon's dataset fields LocalIRS uses.
// Only id, source_id, and received_at decode -- Paimon's full
// datasetResponse also carries media type, byte length, sha256, and
// discovery status, and decoding fields nothing here reads would create
// silent drift the day Paimon renames one of them for a reason that has
// nothing to do with LocalIRS.
type DatasetMetadata struct {
	ID         uuid.UUID `json:"id"`
	SourceID   uuid.UUID `json:"source_id"`
	ReceivedAt time.Time `json:"received_at"`
}

// DatasetPage is one page of Paimon's source-filtered dataset listing. The
// cursor is intentionally opaque here: Paimon owns its ordering and cursor
// encoding, while LocalIRS only needs to pass the value to the next request.
type DatasetPage struct {
	Items      []DatasetMetadata `json:"items"`
	NextCursor string            `json:"next_cursor"`
}

// ListDatasets lists one source's datasets newest first. Paimon's cursor is
// opaque and stable across pages, so decoding it here would duplicate a
// server-side ordering contract that LocalIRS does not own.
func (c *Client) ListDatasets(ctx context.Context, sourceID uuid.UUID, cursor string, limit int) (DatasetPage, error) {
	if sourceID == uuid.Nil {
		return DatasetPage{}, errors.New("source ID must not be nil")
	}
	if limit < 1 {
		return DatasetPage{}, errors.New("dataset list limit must be positive")
	}

	query := url.Values{}
	query.Set("source_id", sourceID.String())
	query.Set("limit", strconv.Itoa(limit))
	if cursor != "" {
		query.Set("cursor", cursor)
	}

	var page DatasetPage
	err := c.do(ctx, http.MethodGet, "/api/v1/datasets?"+query.Encode(), nil, &page)
	return page, err
}

// DatasetMetadata fetches a dataset's own metadata, notably ReceivedAt --
// Paimon's own record of when it collected the dataset, which is what
// internal/sweep.Service stamps sweeps.collected_at with. Unlike LocalIRS's
// own ingest-time stamp, ReceivedAt survives a delivery Paimon retried after
// an outage: it does not move just because LocalIRS was down when the
// notification first arrived.
func (c *Client) DatasetMetadata(ctx context.Context, id uuid.UUID) (DatasetMetadata, error) {
	var metadata DatasetMetadata
	err := c.do(ctx, http.MethodGet, "/api/v1/datasets/"+id.String(), nil, &metadata)
	return metadata, err
}
