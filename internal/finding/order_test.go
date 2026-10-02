package finding

import (
	"testing"
)

func orderedFindings() []Finding {
	return []Finding{
		{FindingID: "a", Severity: SeverityCritical, HostName: "alpha", Check: CheckDiskPressure, Subject: "/"},
		{FindingID: "b", Severity: SeverityCritical, HostName: "beta", Check: CheckDiskPressure, Subject: "/"},
		{FindingID: "c", Severity: SeverityWarning, HostName: "alpha", Check: CheckSystemdFailed, Subject: "x.service"},
		{FindingID: "d", Severity: SeverityWarning, HostName: "alpha", Check: CheckSystemdFailed, Subject: "y.service"},
		{FindingID: "e", Severity: SeverityInfo, HostName: "alpha", Check: CheckOSEOL, Subject: "debian"},
	}
}

func TestPageWalksTheOrderedListWithoutGapsOrRepeats(t *testing.T) {
	items := orderedFindings()
	var seen []string
	var after *Cursor
	for pages := 0; ; pages++ {
		if pages > len(items) {
			t.Fatal("pagination did not terminate")
		}
		page, next := Page(items, after, 2)
		for _, item := range page {
			seen = append(seen, item.FindingID)
		}
		if next == nil {
			break
		}
		after = next
	}
	if got := len(seen); got != len(items) {
		t.Fatalf("seen %v, want every finding once", seen)
	}
	for i, id := range seen {
		if id != items[i].FindingID {
			t.Fatalf("seen %v, want list order", seen)
		}
	}
}

func TestPageResumesAfterTheCursorEvenWhenItsFindingIsGone(t *testing.T) {
	items := orderedFindings()
	cursor := CursorFor(items[2])
	remaining := append(append([]Finding{}, items[:2]...), items[3:]...)
	page, next := Page(remaining, &cursor, 10)
	if len(page) != 2 || page[0].FindingID != "d" || page[1].FindingID != "e" || next != nil {
		t.Fatalf("page = %v, next = %v; want d, e and no next cursor", page, next)
	}
}

func TestCursorRoundTripsThroughItsOpaqueEncoding(t *testing.T) {
	cursor := CursorFor(orderedFindings()[3])
	decoded, err := ParseCursor(cursor.Encode())
	if err != nil {
		t.Fatalf("ParseCursor: %v", err)
	}
	if decoded != cursor {
		t.Fatalf("decoded = %#v, want %#v", decoded, cursor)
	}
	for _, bad := range []string{"", "not base64!", "e30"} {
		if _, err := ParseCursor(bad); err == nil {
			t.Fatalf("ParseCursor(%q) accepted a malformed cursor", bad)
		}
	}
}
