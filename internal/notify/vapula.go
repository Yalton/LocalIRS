package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// VapulaMail sends to an agent's mailbox through the send tool of Vapula's
// mail service, one request a message. Token belongs to a client that may only
// send mail, and is never logged.
type VapulaMail struct {
	URL     string // the service's MCP address, such as http://host:8800/mail-mcp
	Mailbox string // the mailbox that receives the messages
	Token   string
	Client  *http.Client // nil means one with sendTimeout
}

func (s VapulaMail) Send(ctx context.Context, m Message) error {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
		"name": "send", "arguments": map[string]any{
			"to": s.Mailbox, "priority": mailPriority(m.Priority),
			"body": truncate("LocalIRS: "+m.Title+"\n\n"+m.Body, maxBodyBytes),
			// A second send with the same reference is not a second message.
			"client_ref": m.Ref,
		}}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build mail request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := httpClient(s.Client).Do(req)
	if err != nil {
		return fmt.Errorf("send mail: %w", err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read the mail service's answer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("mail service returned HTTP %d", resp.StatusCode)
	}
	return mailAccepted(answer)
}

func mailPriority(ntfy string) string {
	if ntfy == priorityOver {
		return "normal"
	}
	return "urgent"
}

// mailAccepted reads the tool's answer: a refused message is HTTP 200 as well,
// and the answer may come as an event stream.
func mailAccepted(data []byte) error {
	for _, line := range strings.Split(string(data), "\n") {
		if d, ok := strings.CutPrefix(line, "data:"); ok {
			data = []byte(d)
		}
	}
	var out struct {
		Error  *struct{ Message string }
		Result *struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return fmt.Errorf("mail service answer: %w", err)
	}
	switch {
	case out.Error != nil:
		return fmt.Errorf("mail service refused the message: %s", truncateRunes(out.Error.Message, maxEvidenceRunes))
	case out.Result == nil:
		return errors.New("mail service answered without a result")
	case out.Result.IsError:
		text := ""
		if len(out.Result.Content) > 0 {
			text = out.Result.Content[0].Text
		}
		return fmt.Errorf("mail service refused the message: %s", truncateRunes(text, maxEvidenceRunes))
	case !bytes.Contains(data, []byte("messageId")):
		return errors.New("mail service answered without a message id")
	}
	return nil
}
