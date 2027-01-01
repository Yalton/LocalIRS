package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const sendTimeout = 15 * time.Second

// Ntfy sends to a phone through an ntfy server. Token is sent as a Bearer
// credential and is never logged.
type Ntfy struct {
	URL    string
	Topic  string
	Token  string
	Client *http.Client // nil means one with sendTimeout
}

func httpClient(c *http.Client) *http.Client {
	if c == nil {
		return &http.Client{Timeout: sendTimeout}
	}
	return c
}

func (s Ntfy) Send(ctx context.Context, m Message) error {
	url := strings.TrimRight(s.URL, "/") + "/" + strings.Trim(s.Topic, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(truncate(m.Body, maxBodyBytes)))
	if err != nil {
		return fmt.Errorf("build ntfy request: %w", err)
	}
	req.Header.Set("Title", headerSafe(m.Title))
	req.Header.Set("Priority", m.Priority)
	req.Header.Set("Tags", m.Tags)
	if s.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.Token)
	}
	resp, err := httpClient(s.Client).Do(req)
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

// Probe asks ntfy's own health route whether the server is up. Only no answer
// or a server error counts as down: a server without that route still
// delivers.
func (s Ntfy) Probe(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.URL, "/")+"/v1/health", nil)
	if err != nil {
		return fmt.Errorf("build ntfy health request: %w", err)
	}
	resp, err := httpClient(s.Client).Do(req)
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
