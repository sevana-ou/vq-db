package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
	"github.com/sevana-ou/vq-db/internal/bus"
)

type fakeControl struct{ track []string }

func (f *fakeControl) Send(op bus.TrackOp, patterns []string) bus.TrackAck {
	switch op {
	case bus.TrackAdd:
		f.track = append(f.track, patterns...)
	case bus.TrackReplace:
		f.track = append([]string{}, patterns...)
	}
	return bus.TrackAck{TransportOK: true, OK: true, Current: f.track}
}

func loggedIn(t *testing.T, app *App) map[string]string {
	t.Helper()
	return map[string]string{"Cookie": adminCookie + "=" + app.auth.sign(time.Now().Add(time.Hour).Unix())}
}

func TestFilterPage(t *testing.T) {
	app := adminApp(t, "pw")
	fake := app.deps.Transcriber.(*fakeTranscriber)
	app.deps.Control = &fakeControl{track: []string{"alice"}}
	admin := loggedIn(t, app)

	if rec := httptestGet(app, "/ui/admin/filter"); rec.Code != http.StatusSeeOther {
		t.Errorf("visitor: %d", rec.Code)
	}
	if rec := postWith(t, app, "/ui/admin/filter/add", url.Values{"pattern": {"*"}}, nil); rec.Code != http.StatusUnauthorized || len(fake.patterns) != 0 {
		t.Errorf("visitor add: %d %v", rec.Code, fake.patterns)
	}
	_, body := get(t, app, "/ui/admin/filter", admin)
	if !strings.Contains(body, "No patterns: no call is transcribed") ||
		!strings.Contains(body, `class="active">Transcription filter`) {
		t.Fatalf("empty filter page:\n%s", body)
	}
	for _, p := range []string{"sip:alice@pbx", "bob", "*"} {
		if rec := postWith(t, app, "/ui/admin/filter/add", url.Values{"pattern": {p}}, admin); rec.Code != http.StatusSeeOther ||
			rec.Header().Get("Location") != "/ui/admin/filter" {
			t.Fatalf("add %q: %d %q", p, rec.Code, rec.Header().Get("Location"))
		}
	}
	_, body = get(t, app, "/ui/admin/filter", admin)
	// "bob" is not decoded by vq-core (track list: alice): warned; alice is covered; * is every call
	if strings.Count(body, "not covered by the track list") != 1 || !strings.Contains(body, "every call") || !strings.Contains(body, "# bob") {
		t.Errorf("filter page:\n%s", body)
	}
	postWith(t, app, "/ui/admin/filter/remove", url.Values{"pattern": {"bob"}}, admin)
	if len(fake.patterns) != 2 {
		t.Errorf("remove: %v", fake.patterns)
	}
	postWith(t, app, "/ui/admin/filter/clear", nil, admin)
	if len(fake.patterns) != 0 {
		t.Errorf("clear: %v", fake.patterns)
	}
	if rec := postWith(t, app, "/ui/admin/filter/add", url.Values{"pattern": {"x"}}, map[string]string{"Cookie": admin["Cookie"], "Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site add: %d", rec.Code)
	}
}

func TestAdminPanelWithoutPasswordIsReadOnly(t *testing.T) {
	app := adminApp(t, "")
	app.deps.Control = &fakeControl{track: []string{"alice"}}
	for _, path := range []string{"/ui/admin/filter", "/ui/admin/track", "/ui/admin/transcriber"} {
		code, body := get(t, app, path, nil)
		if code != 200 || !strings.Contains(body, "Read-only: no admin password") || strings.Contains(body, `/add"`) {
			t.Errorf("%s: %d", path, code)
		}
	}
	for _, path := range []string{"/ui/admin/filter/add", "/ui/admin/track/add", "/ui/admin/track/clear", "/ui/admin/transcribe"} {
		if rec := postWith(t, app, path, url.Values{"pattern": {"x"}}, nil); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	if got := app.deps.Control.(*fakeControl).track; len(got) != 1 {
		t.Errorf("track list changed: %v", got)
	}
}

func TestTrackListInAdminPanel(t *testing.T) {
	app := adminApp(t, "pw")
	ctl := &fakeControl{}
	app.deps.Control = ctl
	if rec := postWith(t, app, "/ui/admin/track/add", url.Values{"pattern": {"alice"}}, nil); rec.Code != http.StatusUnauthorized || len(ctl.track) != 0 {
		t.Errorf("visitor add: %d", rec.Code)
	}
	rec := postWith(t, app, "/ui/admin/track/add", url.Values{"pattern": {"alice"}}, loggedIn(t, app))
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/ui/admin/track") || len(ctl.track) != 1 {
		t.Errorf("admin add: %d %q %v", rec.Code, rec.Header().Get("Location"), ctl.track)
	}
	// the old addresses lead to the admin panel
	for from, to := range map[string]string{"/ui/track": "/ui/admin/track", "/ui/transcriber": "/ui/admin/transcriber", "/ui/login": "/ui/admin/login"} {
		if rec := httptestGet(app, from); rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != to {
			t.Errorf("%s: %d %q", from, rec.Code, rec.Header().Get("Location"))
		}
	}
	if _, body := get(t, app, "/ui/summary", nil); !strings.Contains(body, `href="/ui/admin/"`) || strings.Contains(body, `href="/ui/track"`) {
		t.Error("sidebar has no Admin link")
	}
}

func TestAdminRequestForTheAPI(t *testing.T) {
	app := adminApp(t, "pw")
	req := func(hdr map[string]string) *http.Request { return httpReq(hdr) }
	if app.AdminRequest(req(nil)) || app.AdminRequest(req(map[string]string{"Authorization": "Bearer nope"})) {
		t.Error("no or a wrong password accepted")
	}
	if !app.AdminRequest(req(map[string]string{"Authorization": "Bearer pw"})) || !app.AdminRequest(req(loggedIn(t, app))) {
		t.Error("password or session refused")
	}
	for i := 0; i < loginMaxFails; i++ {
		app.AdminRequest(req(map[string]string{"Authorization": "Bearer nope"}))
	}
	if app.AdminRequest(req(map[string]string{"Authorization": "Bearer pw"})) {
		t.Error("no lockout for the API")
	}
	if adminApp(t, "").AdminRequest(req(map[string]string{"Authorization": "Bearer "})) {
		t.Error("accepted without a configured password")
	}
	_ = api.TranscriberSettings{}
}
