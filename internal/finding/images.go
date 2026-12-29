package finding

import (
	"cmp"
	"encoding/json"
	"slices"
	"time"
)

// ImageReport is the image findings gathered per image, so a reader sees one
// line for each image to update instead of one finding for each host and
// check.
type ImageReport struct {
	Images     []ImageSummary   `json:"images"`
	NotChecked []ImageNotLooked `json:"not_checked"`
}

// ImageSummary is one image, on every host that runs it.
type ImageSummary struct {
	Image string   `json:"image"`
	Hosts []string `json:"hosts"`
	// Critical and High count known vulnerabilities; where hosts run
	// different builds of the image, they are the worst build's.
	Critical int `json:"critical"`
	High     int `json:"high"`
	// Capped means the scan listed only part of what it found, so the counts
	// are lower limits.
	Capped bool `json:"capped,omitempty"`
	// Outdated means the registry has a newer build under the same tag, so
	// pulling the image again is an update.
	Outdated bool      `json:"outdated"`
	Since    time.Time `json:"since"`
}

// ImageNotLooked is an image, or a whole host when Image is empty, that a
// check could not look at. It says nothing about the image being in order.
type ImageNotLooked struct {
	Host   string `json:"host"`
	Check  string `json:"check"`
	Image  string `json:"image,omitempty"`
	Reason string `json:"reason"`
}

// SummarizeImages builds the report from open image findings, worst image
// first.
func SummarizeImages(findings []Finding) ImageReport {
	report := ImageReport{Images: []ImageSummary{}, NotChecked: []ImageNotLooked{}}
	byImage := map[string]*ImageSummary{}
	for _, f := range findings {
		var ev struct {
			Reference   string `json:"reference"`
			Critical    int    `json:"critical"`
			High        int    `json:"high"`
			Capped      bool   `json:"capped"`
			Reason      string `json:"reason"`
			Unavailable []struct {
				Reference string `json:"reference"`
				Reason    string `json:"reason"`
			} `json:"unavailable"`
		}
		_ = json.Unmarshal(f.Evidence, &ev)
		if f.Subject == UnavailableSubject {
			if len(ev.Unavailable) == 0 {
				report.NotChecked = append(report.NotChecked, ImageNotLooked{Host: f.HostName, Check: f.Check, Reason: ev.Reason})
			}
			for _, item := range ev.Unavailable {
				report.NotChecked = append(report.NotChecked, ImageNotLooked{Host: f.HostName, Check: f.Check, Image: item.Reference, Reason: item.Reason})
			}
			continue
		}
		name := cmp.Or(ev.Reference, f.Subject)
		image := byImage[name]
		if image == nil {
			image = &ImageSummary{Image: name, Since: f.FirstSeen}
			byImage[name] = image
		}
		if !slices.Contains(image.Hosts, f.HostName) {
			image.Hosts = append(image.Hosts, f.HostName)
		}
		image.Critical, image.High = max(image.Critical, ev.Critical), max(image.High, ev.High)
		image.Capped = image.Capped || ev.Capped
		image.Outdated = image.Outdated || f.Check == CheckImageStale
		if f.FirstSeen.Before(image.Since) {
			image.Since = f.FirstSeen
		}
	}
	for _, image := range byImage {
		slices.Sort(image.Hosts)
		report.Images = append(report.Images, *image)
	}
	slices.SortFunc(report.Images, func(a, b ImageSummary) int {
		return cmp.Or(cmp.Compare(b.Critical, a.Critical), cmp.Compare(b.High, a.High), cmp.Compare(a.Image, b.Image))
	})
	slices.SortFunc(report.NotChecked, func(a, b ImageNotLooked) int {
		return cmp.Or(cmp.Compare(a.Host, b.Host), cmp.Compare(a.Check, b.Check), cmp.Compare(a.Image, b.Image))
	})
	return report
}
