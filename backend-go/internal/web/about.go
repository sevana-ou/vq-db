package web

import (
	"encoding/json"
	"html/template"
	"net/http"
	"strings"

	"github.com/sevana-ou/vq-db/internal/api"
)

// aboutDescription is the about page's meta / Open Graph description.
const aboutDescription = "Passive VoIP monitoring: call quality estimation (network MOS, R-factor, " +
	"jitter and packet loss, Sevana MOS from decoded audio), voice-agent and synthetic-speech " +
	"detection, and call investigation with recordings, transcripts, alarms and webhooks."

// aboutDescriptionNoPVQA is the same without the speech-quality claims, for a
// vq-core built without PVQA.
const aboutDescriptionNoPVQA = "Passive VoIP monitoring: call quality estimation (network MOS, R-factor, " +
	"jitter and packet loss), voice-agent detection, and call investigation with recordings, " +
	"transcripts, alarms and webhooks."

// aboutPage is the public capabilities page (/ui/about): static text, no data,
// the one page search engines may index (dashboard.indexing "about").
func (a *App) aboutPage(w http.ResponseWriter, r *http.Request) {
	sevana := a.showSevana()
	desc := aboutDescription
	if !sevana {
		desc = aboutDescriptionNoPVQA
	}
	canonical := ""
	if u := strings.TrimRight(a.deps.PublicURL, "/"); strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		canonical = u + api.AboutPath
	}
	a.render(w, r, "about.html", pageData{
		Title:     "Call quality monitoring and voice-agent detection",
		Indexable: api.AboutIndexable(a.deps.Indexing),
		Data: map[string]any{
			"Description": desc,
			"Canonical":   canonical,
			"JSONLD":      aboutJSONLD(desc, canonical, a.deps.Version, sevana),
		},
	})
}

// aboutJSONLD is the schema.org SoftwareApplication block of the about page.
// json.Marshal escapes <, > and &, so it is safe inside <script>.
func aboutJSONLD(desc, url, version string, sevana bool) template.JS {
	features := []string{
		"Network MOS and R-factor per RTP stream",
		"Jitter, packet loss and DTX/SID silence statistics",
		"Call health: one-way audio, asymmetries, late media, one-sided silence",
		"Voice-agent detection from turn taking, live by SIP Call-ID",
		"Search over streams and SIP calls with a filter language",
		"Call recordings, mono or one party per channel",
		"Transcripts through an OpenAI-compatible speech-to-text service",
		"Threshold alarms, webhooks, CSV export and a REST API",
	}
	if sevana {
		features = append(features[:2:2], append([]string{
			"Sevana MOS (PVQA): speech quality from decoded audio, with per-interval detector reports",
			"Synthetic speech score per decoded stream",
		}, features[2:]...)...)
	}
	doc := map[string]any{
		"@context":               "https://schema.org",
		"@type":                  "SoftwareApplication",
		"name":                   "Sevana VQ monitor",
		"applicationCategory":    "BusinessApplication",
		"applicationSubCategory": "VoIP call quality monitoring",
		"operatingSystem":        "Linux",
		"description":            desc,
		"featureList":            features,
		"publisher":              map[string]any{"@type": "Organization", "name": "Sevana"},
	}
	if url != "" {
		doc["url"] = url
	}
	if version != "" {
		doc["softwareVersion"] = version
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	return template.JS(b)
}
