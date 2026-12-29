package finding

import (
	"reflect"
	"testing"
	"time"
)

func TestSummarizeImagesGathersEachImageOnce(t *testing.T) {
	day := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	got := SummarizeImages([]Finding{
		{HostName: "web2", Check: CheckImageCVE, Subject: "sha256:a", FirstSeen: day.Add(time.Hour), Evidence: []byte(`{"reference":"app:1","critical":1,"high":9}`)},
		{HostName: "web1", Check: CheckImageCVE, Subject: "sha256:b", FirstSeen: day, Evidence: []byte(`{"reference":"app:1","critical":3,"high":2,"capped":true}`)},
		{HostName: "web1", Check: CheckImageStale, Subject: "app:1", FirstSeen: day.Add(time.Hour), Evidence: []byte(`{"reference":"app:1","stale":true}`)},
		{HostName: "web1", Check: CheckImageCVE, Subject: "sha256:c", FirstSeen: day, Evidence: []byte(`{"reference":"db:2","critical":5,"high":0}`)},
		{HostName: "web1", Check: CheckImageCVE, Subject: UnavailableSubject, Evidence: []byte(`{"unavailable":[{"reference":"own:1","reason":"scan failed"}]}`)},
		{HostName: "nas", Check: CheckImageStale, Subject: UnavailableSubject, Evidence: []byte(`{"reason":"check missing from sweep"}`)},
	})
	want := ImageReport{
		Images: []ImageSummary{
			{Image: "db:2", Hosts: []string{"web1"}, Critical: 5, Since: day},
			{Image: "app:1", Hosts: []string{"web1", "web2"}, Critical: 3, High: 9, Capped: true, Outdated: true, Since: day},
		},
		NotChecked: []ImageNotLooked{
			{Host: "nas", Check: CheckImageStale, Reason: "check missing from sweep"},
			{Host: "web1", Check: CheckImageCVE, Image: "own:1", Reason: "scan failed"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("report = %+v\nwant     %+v", got, want)
	}
}
