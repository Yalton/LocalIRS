package finding

import (
	"encoding/base64"
	"encoding/json"
	"errors"
)

// SeverityRank orders severities most urgent first.
func SeverityRank(value string) int {
	switch value {
	case SeverityCritical:
		return 0
	case SeverityWarning:
		return 1
	default:
		return 2
	}
}

// Cursor is the sort key of the last finding a client has seen. It holds the
// key rather than a position, so a page boundary stays put when findings
// before it resolve or appear between requests.
type Cursor struct {
	Rank      int    `json:"r"`
	Host      string `json:"h"`
	Check     string `json:"c"`
	Subject   string `json:"s"`
	FindingID string `json:"i"`
}

func CursorFor(item Finding) Cursor {
	return Cursor{
		Rank: SeverityRank(item.Severity), Host: item.HostName, Check: item.Check,
		Subject: item.Subject, FindingID: item.FindingID,
	}
}

// Less is the API list order: severity, host, check, subject, finding ID.
func Less(a, b Finding) bool {
	return CursorFor(a).before(CursorFor(b))
}

func (c Cursor) before(other Cursor) bool {
	if c.Rank != other.Rank {
		return c.Rank < other.Rank
	}
	if c.Host != other.Host {
		return c.Host < other.Host
	}
	if c.Check != other.Check {
		return c.Check < other.Check
	}
	if c.Subject != other.Subject {
		return c.Subject < other.Subject
	}
	return c.FindingID < other.FindingID
}

func (c Cursor) Encode() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func ParseCursor(value string) (Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return Cursor{}, errors.New("cursor is not valid base64url")
	}
	var cursor Cursor
	if err := json.Unmarshal(raw, &cursor); err != nil {
		return Cursor{}, errors.New("cursor is not valid JSON")
	}
	if cursor.FindingID == "" {
		return Cursor{}, errors.New("cursor has no finding ID")
	}
	return cursor, nil
}

// Page returns up to limit findings that sort after the cursor (from the
// start when after is nil) and the cursor for the next page, or nil when
// this page reaches the end. items must already be in Less order.
func Page(items []Finding, after *Cursor, limit int) ([]Finding, *Cursor) {
	start := 0
	if after != nil {
		for start < len(items) && !after.before(CursorFor(items[start])) {
			start++
		}
	}
	end := min(start+limit, len(items))
	page := items[start:end]
	if end == len(items) || len(page) == 0 {
		return page, nil
	}
	next := CursorFor(page[len(page)-1])
	return page, &next
}
