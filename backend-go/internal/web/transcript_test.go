package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/sevana-ou/vq-db/internal/db"
	"github.com/sevana-ou/vq-db/internal/model"
)

type fakeTranscriber struct{ queued map[int64]bool }

func (f *fakeTranscriber) Enqueue(ids []int64) int {
	for _, id := range ids {
		f.queued[id] = true
	}
	return len(ids)
}
func (f *fakeTranscriber) Queued(id int64) bool { return f.queued[id] }

func post(t *testing.T, app *App, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	app.Handler().ServeHTTP(rec, req)
	return rec
}

// withCallAudio adds a second party (lnk-2) to call c1 and audio to both.
func withCallAudio(t *testing.T, app *App) {
	t.Helper()
	wav := append([]byte("RIFF\x28\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x04\x00\x00\x00"), 1, 0, 2, 0)
	w := db.NewWriter(app.deps.DB, "agent_1", "First")
	for _, sid := range []model.MediaStreamId{
		{SrcIP: "10.0.0.1", SrcPort: 5004, DstIP: "10.0.0.2", DstPort: 5060, SSRC: 0x1234, LinkID: "lnk-1"},
		{SrcIP: "10.0.0.2", SrcPort: 5060, DstIP: "10.0.0.1", DstPort: 5004, SSRC: 0x5678, LinkID: "lnk-2"},
	} {
		w.AddInterval(model.StreamReport{StreamID: sid, StartMs: 1000, EndMs: 2000, SipCallID: "c1"})
		if err := w.AddAudio(model.StreamAudio{StreamID: sid, Wav: wav, StartMs: 1000, FinishMs: 2000}); err != nil {
			t.Fatal(err)
		}
	}
}

func addTranscript(t *testing.T, app *App, link string, startMs int64, segments string) {
	t.Helper()
	if _, err := app.deps.DB.Exec(`insert into rtpmon_transcripts (stream_id, created_ts, status, start_ms, duration_ms, model, text, segments)
		select stream_id, 1000, 'done', ?, 5000, 'parakeet-test', 'x', ? from rtpmon_streams where link_id = ? and sip_callid = 'c1' limit 1`,
		startMs, segments, link); err != nil {
		t.Fatal(err)
	}
}

func TestTranscriptCardHiddenWhenOffAndNone(t *testing.T) {
	app := seededApp(t)
	withCallAudio(t, app)
	for _, path := range []string{"/ui/stream/lnk-1", "/ui/sip-call/c1"} {
		if _, body := get(t, app, path, nil); strings.Contains(body, `id="transcript"`) {
			t.Errorf("%s: transcript card while the transcriber is off", path)
		}
	}
}

func TestCallTranscriptInterleavesParties(t *testing.T) {
	app := seededApp(t)
	withCallAudio(t, app)
	addTranscript(t, app, "lnk-1", 1000, `[{"start_ms":0,"end_ms":900,"text":"Hello, who is this?"},{"start_ms":4000,"end_ms":4500,"text":"Fine, thanks."}]`)
	addTranscript(t, app, "lnk-2", 1500, `[{"start_ms":500,"end_ms":2000,"text":"It is Bob, how are you?"}]`)
	_, body := get(t, app, "/ui/sip-call/c1", nil)
	a, b, c := strings.Index(body, "Hello, who is this?"), strings.Index(body, "It is Bob"), strings.Index(body, "Fine, thanks.")
	if a < 0 || b < a || c < b {
		t.Fatalf("lines not in call order: %d %d %d\n%s", a, b, c, body)
	}
	for _, want := range []string{"0:01", "0:04", "10.0.0.2:5060 → 10.0.0.1:5004", "model parakeet-test", "transcriber is off"} {
		if !strings.Contains(body, want) {
			t.Errorf("call transcript missing %q", want)
		}
	}
	// the stream page shows its own lines only
	_, body = get(t, app, "/ui/stream/lnk-2", nil)
	if !strings.Contains(body, "It is Bob") || strings.Contains(body, "Hello, who is this?") {
		t.Error("stream transcript shows the wrong lines")
	}
}

func TestTranscribeButtonQueuesAndPolls(t *testing.T) {
	app := seededApp(t)
	withCallAudio(t, app)
	fake := &fakeTranscriber{queued: map[int64]bool{}}
	app.deps.Transcriber = fake

	_, body := get(t, app, "/ui/stream/lnk-2", nil)
	if !strings.Contains(body, "Not transcribed yet") || !strings.Contains(body, `action="/ui/transcribe"`) ||
		!strings.Contains(body, `name="back" value="/ui/stream/lnk-2"`) || strings.Contains(body, `hx-trigger="every 5s"`) {
		t.Fatalf("stream page before transcription:\n%s", body)
	}
	rec := post(t, app, "/ui/transcribe", url.Values{"link_id": {"lnk-2"}, "back": {"/ui/stream/lnk-2"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/ui/stream/lnk-2" || len(fake.queued) != 1 {
		t.Fatalf("POST: %d %q queued %v", rec.Code, rec.Header().Get("Location"), fake.queued)
	}
	_, body = get(t, app, "/ui/stream/lnk-2", nil)
	if !strings.Contains(body, "Transcribing") || !strings.Contains(body, `hx-trigger="every 5s"`) || strings.Contains(body, `action="/ui/transcribe"`) {
		t.Errorf("queued stream page:\n%s", body)
	}
	// the poll gets just the card
	_, part := get(t, app, "/ui/stream/lnk-2", map[string]string{"HX-Request": "true", "HX-Target": "transcript"})
	if !strings.HasPrefix(strings.TrimSpace(part), `<div id="transcript"`) || strings.Contains(part, "Statistics") {
		t.Errorf("poll answer:\n%s", part)
	}
	// the call page offers the stream not yet transcribed or queued
	_, body = get(t, app, "/ui/sip-call/c1", nil)
	if !strings.Contains(body, "Transcribing") {
		t.Error("call page does not show the queued stream")
	}
	// no open redirect
	rec = post(t, app, "/ui/transcribe", url.Values{"back": {"https://evil.example/"}})
	if rec.Header().Get("Location") != "/ui/summary" {
		t.Errorf("back not checked: %q", rec.Header().Get("Location"))
	}
}
