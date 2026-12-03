package web

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
)

// Transcripts on the stream and SIP call pages, and the Transcribe button.

// transcriptLine is one timed line of a transcript.
type transcriptLine struct {
	Time  string // m:ss from the start of the stream (or call)
	Party string // call page: "A", "B", ...
	Tone  string // chip tone of the party
	Text  string
}

// transcriptNote is a stream whose transcript holds no text, and why.
type transcriptNote struct {
	Party string
	Tone  string
	Text  string
	Error bool
}

// transcriptView is a transcript card: lines, notes about streams without
// text, and the state of the queue.
type transcriptView struct {
	On        bool // transcriber.enabled
	Queued    bool // waiting for, or in, transcription: the card polls
	HasAudio  bool
	Done      bool // at least one transcript stored
	Lines     []transcriptLine
	Notes     []transcriptNote
	Parties   []transcriptNote // call page: the legend, Text = sender address
	Meta      string
	CopyText  string
	LinkIDs   []string // streams the Transcribe button sends
	Back      string   // the page to return to after the button
	ButtonTxt string
}

var partyTones = []string{"info", "positive", "warning", "neutral"}

func mmss(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	s := ms / 1000
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// transcriptNoteText says why a stored transcript holds no lines.
func transcriptNoteText(t api.Transcript) (string, bool) {
	switch t.Status {
	case api.TranscriptDone:
		return "no speech recognised", false
	case api.TranscriptSilent:
		return "🔇 the audio is silent", false
	case api.TranscriptSkipped:
		return "not transcribed: " + t.Error, false
	}
	return "transcription failed: " + t.Error, true
}

func transcriptMeta(ts []api.Transcript) string {
	var last api.Transcript
	for _, t := range ts {
		if t.CreatedMs > last.CreatedMs {
			last = t
		}
	}
	if last.CreatedMs == 0 {
		return ""
	}
	parts := []string{"Transcribed " + time.UnixMilli(last.CreatedMs).UTC().Format("2006-01-02 15:04:05") + " UTC"}
	if last.Model != "" {
		parts = append(parts, "model "+last.Model)
	}
	if last.Language != "" {
		parts = append(parts, "language "+last.Language)
	}
	return strings.Join(parts, " · ")
}

// transcriberOn reports whether streams are being transcribed.
func (a *App) transcriberOn() bool {
	return a.deps.Transcriber != nil && a.deps.Transcriber.Enabled()
}

// streamTranscriptView builds the stream page's transcript card; nil when the
// transcriber is off and the stream has no transcript.
func (a *App) streamTranscriptView(linkID, back string, admin bool) *transcriptView {
	ts, err := api.GetTranscripts(a.deps.DB, []string{linkID})
	if err != nil {
		return nil
	}
	ids, _ := api.StreamAudioIDs(a.deps.DB, []string{linkID})
	t, has := ts[linkID]
	v := &transcriptView{On: a.transcriberOn(), HasAudio: len(ids[linkID]) > 0, Back: back}
	if !v.On && !has {
		return nil
	}
	for _, id := range ids[linkID] {
		v.Queued = v.Queued || (a.deps.Transcriber != nil && a.deps.Transcriber.Queued(id))
	}
	if has {
		v.Done = true
		for _, s := range t.Segments {
			v.Lines = append(v.Lines, transcriptLine{Time: mmss(s.StartMs), Text: s.Text})
		}
		if len(v.Lines) == 0 {
			text, isErr := transcriptNoteText(t)
			v.Notes = append(v.Notes, transcriptNote{Text: text, Error: isErr})
		}
		v.CopyText = t.Text
		v.Meta = transcriptMeta([]api.Transcript{t})
	}
	if admin && v.On && v.HasAudio && !v.Queued {
		v.LinkIDs = []string{linkID}
		v.ButtonTxt = "📝 Transcribe"
		if has {
			v.ButtonTxt = "↻ Transcribe again"
		}
	}
	return v
}

// callTranscriptView builds the call page's transcript card: every party's
// lines on the call's timeline. nil when there is nothing to show.
func (a *App) callTranscriptView(callID, back string, admin bool) *transcriptView {
	ts, err := api.GetCallTranscripts(a.deps.DB, callID)
	if err != nil {
		return nil
	}
	ids, _ := api.CallAudioIDs(a.deps.DB, callID)
	linkIDs := make([]string, 0, len(ids))
	for link := range ids {
		linkIDs = append(linkIDs, link)
	}
	sort.Strings(linkIDs)
	v := &transcriptView{On: a.transcriberOn(), HasAudio: len(ids) > 0, Done: len(ts) > 0, Back: back}
	if len(ts) == 0 && (!v.On || !v.HasAudio) {
		return nil
	}
	base := int64(0)
	for i, t := range ts {
		if i == 0 || t.StartMs < base {
			base = t.StartMs
		}
	}
	type timed struct {
		at   int64
		line transcriptLine
	}
	var lines []timed
	var copyLines []string
	done := map[string]bool{}
	for i, t := range ts {
		party := string(rune('A' + i%26))
		tone := partyTones[i%len(partyTones)]
		done[t.LinkID] = true
		v.Parties = append(v.Parties, transcriptNote{Party: party, Tone: tone, Text: t.Source + " → " + t.Destination})
		for _, s := range t.Segments {
			at := t.StartMs + s.StartMs - base
			lines = append(lines, timed{at, transcriptLine{Time: mmss(at), Party: party, Tone: tone, Text: s.Text}})
		}
		if len(t.Segments) == 0 {
			text, isErr := transcriptNoteText(t)
			v.Notes = append(v.Notes, transcriptNote{Party: party, Tone: tone, Text: text, Error: isErr})
		}
	}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].at < lines[j].at })
	for _, l := range lines {
		v.Lines = append(v.Lines, l.line)
		copyLines = append(copyLines, "["+l.line.Time+"] "+l.line.Party+": "+l.line.Text)
	}
	v.CopyText = strings.Join(copyLines, "\n")
	v.Meta = transcriptMeta(ts)

	var missing, all []string
	for _, link := range linkIDs {
		if len(ids[link]) == 0 {
			continue
		}
		all = append(all, link)
		if !done[link] {
			missing = append(missing, link)
		}
		for _, id := range ids[link] {
			v.Queued = v.Queued || (a.deps.Transcriber != nil && a.deps.Transcriber.Queued(id))
		}
	}
	if admin && v.On && !v.Queued {
		switch {
		case len(missing) > 0:
			v.LinkIDs, v.ButtonTxt = missing, "📝 Transcribe the call"
			if len(ts) > 0 {
				v.ButtonTxt = fmt.Sprintf("📝 Transcribe the other %d stream(s)", len(missing))
			}
		case len(all) > 0:
			v.LinkIDs, v.ButtonTxt = all, "↻ Transcribe again"
		}
	}
	return v
}

// transcribe handles POST /ui/admin/transcribe (the admin's Transcribe button):
// queue the posted streams (link_id, repeated), whatever the filter, and go
// back to the page that asked (back, a /ui/ path).
func (a *App) transcribe(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	back := r.FormValue("back")
	if !strings.HasPrefix(back, "/ui/") || strings.ContainsAny(back, "\\\r\n") {
		back = "/ui/summary"
	}
	if a.transcriberOn() {
		if ids, err := api.StreamAudioIDs(a.deps.DB, r.Form["link_id"]); err == nil {
			var all []int64
			for _, l := range ids {
				all = append(all, l...)
			}
			a.deps.Transcriber.Enqueue(all)
		}
	}
	http.Redirect(w, r, basePrefix(r)+back, http.StatusSeeOther)
}
