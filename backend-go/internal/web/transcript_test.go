package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
	"github.com/sevana-ou/vq-db/internal/db"
	"github.com/sevana-ou/vq-db/internal/model"
)

type fakeTranscriber struct {
	patterns []string
	queued   map[int64]bool
	settings api.TranscriberSettings
	locked   bool
	tested   int
}

func (f *fakeTranscriber) Patterns() []string { return f.patterns }
func (f *fakeTranscriber) AddPatterns(ps []string) error {
	f.patterns = append(f.patterns, ps...)
	return nil
}
func (f *fakeTranscriber) RemovePattern(p string) error {
	var out []string
	for _, q := range f.patterns {
		if q != p {
			out = append(out, q)
		}
	}
	f.patterns = out
	return nil
}
func (f *fakeTranscriber) ClearPatterns() error                 { f.patterns = nil; return nil }
func (f *fakeTranscriber) Enabled() bool                        { return true }
func (f *fakeTranscriber) Settings() api.TranscriberSettings    { return f.settings }
func (f *fakeTranscriber) UIEditable() bool                     { return !f.locked }
func (f *fakeTranscriber) Test(context.Context) (string, error) { f.tested++; return "", nil }
func (f *fakeTranscriber) ResetSettings() error {
	f.settings = api.TranscriberSettings{}
	return nil
}
func (f *fakeTranscriber) SaveSettings(s api.TranscriberSettings) error {
	if f.locked {
		return errors.New("locked")
	}
	s.FromUI = true
	f.settings = s
	return nil
}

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
	app.auth = newAdminAuth(app.deps.DB, "pw")
	admin := map[string]string{"Cookie": adminCookie + "=" + app.auth.sign(time.Now().Add(time.Hour).Unix())}

	// the button is the admin's: it transcribes whatever the filter
	_, body := get(t, app, "/ui/stream/lnk-2", nil)
	if !strings.Contains(body, "Not transcribed yet") || strings.Contains(body, `action="/ui/admin/transcribe"`) {
		t.Fatalf("stream page for a visitor:\n%s", body)
	}
	if rec := post(t, app, "/ui/admin/transcribe", url.Values{"link_id": {"lnk-2"}}); rec.Code != http.StatusUnauthorized || len(fake.queued) != 0 {
		t.Fatalf("visitor POST: %d queued %v", rec.Code, fake.queued)
	}
	_, body = get(t, app, "/ui/stream/lnk-2", admin)
	if !strings.Contains(body, `action="/ui/admin/transcribe"`) ||
		!strings.Contains(body, `name="back" value="/ui/stream/lnk-2"`) || strings.Contains(body, `hx-trigger="every 5s"`) {
		t.Fatalf("stream page for the admin:\n%s", body)
	}
	rec := postWith(t, app, "/ui/admin/transcribe", url.Values{"link_id": {"lnk-2"}, "back": {"/ui/stream/lnk-2"}}, admin)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/ui/stream/lnk-2" || len(fake.queued) != 1 {
		t.Fatalf("POST: %d %q queued %v", rec.Code, rec.Header().Get("Location"), fake.queued)
	}
	_, body = get(t, app, "/ui/stream/lnk-2", admin)
	if !strings.Contains(body, "Transcribing") || !strings.Contains(body, `hx-trigger="every 5s"`) || strings.Contains(body, `action="/ui/admin/transcribe"`) {
		t.Errorf("queued stream page:\n%s", body)
	}
	// the poll gets just the card
	_, part := get(t, app, "/ui/stream/lnk-2", map[string]string{"HX-Request": "true", "HX-Target": "transcript"})
	if !strings.HasPrefix(strings.TrimSpace(part), `<div id="transcript"`) || strings.Contains(part, "Statistics") {
		t.Errorf("poll answer:\n%s", part)
	}
	// the call page shows the queued stream
	if _, body = get(t, app, "/ui/sip-call/c1", nil); !strings.Contains(body, "Transcribing") {
		t.Error("call page does not show the queued stream")
	}
	// no open redirect
	rec = postWith(t, app, "/ui/admin/transcribe", url.Values{"back": {"https://evil.example/"}}, admin)
	if rec.Header().Get("Location") != "/ui/summary" {
		t.Errorf("back not checked: %q", rec.Header().Get("Location"))
	}
}

func getWith(t *testing.T, app *App, path string, hdr map[string]string) (int, string) {
	t.Helper()
	return get(t, app, path, hdr)
}

func postWith(t *testing.T, app *App, path string, form url.Values, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	app.Handler().ServeHTTP(rec, req)
	return rec
}

func TestTranscriberSettingsPage(t *testing.T) {
	app := seededApp(t)
	fake := &fakeTranscriber{queued: map[int64]bool{}, settings: api.TranscriberSettings{Enabled: true,
		URL: "http://127.0.0.1:9000/v1/audio/transcriptions"}}
	app.deps.Transcriber = fake
	app.auth = newAdminAuth(app.deps.DB, "pw")
	cookie := adminCookie + "=" + app.auth.sign(time.Now().Add(time.Hour).Unix())
	get := func(t *testing.T, app *App, path string, _ map[string]string) (int, string) {
		return getWith(t, app, path, map[string]string{"Cookie": cookie})
	}
	postFrom := func(t *testing.T, app *App, path string, form url.Values, hdr map[string]string) *httptest.ResponseRecorder {
		h := map[string]string{"Cookie": cookie}
		for k, v := range hdr {
			h[k] = v
		}
		return postWith(t, app, path, form, h)
	}
	code, body := get(t, app, "/ui/admin/transcriber", nil)
	if code != 200 || !strings.Contains(body, `value="http://127.0.0.1:9000/v1/audio/transcriptions"`) ||
		!strings.Contains(body, "https://api.openai.com/v1/audio/transcriptions") || !strings.Contains(body, `href="/ui/admin/transcriber" class="active"`) {
		t.Fatalf("page: %d\n%s", code, body)
	}

	// OpenAI with a key: saved, never shown again
	form := url.Values{"enabled": {"on"}, "url": {"https://api.openai.com/v1/audio/transcriptions"},
		"model": {"whisper-1"}, "api_key": {"sk-proj-abcdefghijklmnop1234"}}
	rec := postFrom(t, app, "/ui/admin/transcriber/save", form, nil)
	if rec.Code != http.StatusSeeOther || fake.settings.APIKey != "sk-proj-abcdefghijklmnop1234" || !fake.settings.Enabled {
		t.Fatalf("save: %d %+v", rec.Code, fake.settings)
	}
	_, body = get(t, app, "/ui/admin/transcriber?saved=1", nil)
	if strings.Contains(body, "sk-proj-abcdefghijklmnop") || !strings.Contains(body, "ends …1234") || !strings.Contains(body, "Saved") {
		t.Errorf("key leaked or hint missing:\n%s", body)
	}

	// same host, empty key field: the key stays
	form.Del("api_key")
	form.Set("model", "gpt-4o-transcribe")
	postFrom(t, app, "/ui/admin/transcriber/save", form, nil)
	if fake.settings.APIKey != "sk-proj-abcdefghijklmnop1234" || fake.settings.Model != "gpt-4o-transcribe" {
		t.Errorf("key not kept: %+v", fake.settings)
	}
	// another host without a new key: the key is not sent there
	form.Set("url", "https://evil.example/v1/audio/transcriptions")
	rec = postFrom(t, app, "/ui/admin/transcriber/save", form, nil)
	if fake.settings.APIKey != "" || !strings.Contains(rec.Header().Get("Location"), "key_dropped=1") {
		t.Errorf("key followed the URL: %+v %q", fake.settings, rec.Header().Get("Location"))
	}

	// a form posted from another site is refused
	before := fake.settings
	for _, hdr := range []map[string]string{{"Sec-Fetch-Site": "cross-site"}, {"Origin": "https://evil.example"}} {
		if rec := postFrom(t, app, "/ui/admin/transcriber/save", url.Values{"url": {"https://x.example/"}}, hdr); rec.Code != http.StatusForbidden {
			t.Errorf("cross-site %v: %d", hdr, rec.Code)
		}
	}
	if fake.settings != before {
		t.Error("cross-site post changed the settings")
	}
	if rec := postFrom(t, app, "/ui/admin/transcriber/test", nil, map[string]string{"Origin": "http://example.com"}); rec.Code != http.StatusSeeOther || fake.tested != 1 {
		t.Errorf("same-origin test: %d tested %d", rec.Code, fake.tested)
	}

	// locked in the config: read-only, saving refused
	fake.locked = true
	_, body = get(t, app, "/ui/admin/transcriber", nil)
	if strings.Contains(body, ">Save<") || !strings.Contains(body, "ui-settings: false") {
		t.Errorf("locked page:\n%s", body)
	}
	rec = postFrom(t, app, "/ui/admin/transcriber/save", form, nil)
	if !strings.Contains(rec.Header().Get("Location"), "error=") {
		t.Errorf("locked save: %q", rec.Header().Get("Location"))
	}
}
