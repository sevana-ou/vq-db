package web

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sevana-ou/vq-db/internal/support"
)

// supportApp is an admin app with "Send to support" pointing at a fake
// support system that answers ticket 7.
func supportApp(t *testing.T) (*App, map[string]string, *int) {
	t.Helper()
	app := adminApp(t, "pw")
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts++
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id": 7}`)
	}))
	t.Cleanup(srv.Close)
	app.SetSupport(support.NewService(support.Config{Enabled: true, URL: srv.URL},
		&support.Source{DB: app.deps.DB, AgentID: "agent_1", Version: "2.1.3", MaxStreams: 50}))
	return app, loggedIn(t, app), &posts
}

func TestSupportSelectionUI(t *testing.T) {
	app, admin, _ := supportApp(t)

	// Visitors see no tick boxes and no button; admins do.
	for _, path := range []string{"/ui/sip-calls", "/ui/streams", "/ui/sip-call/c1", "/ui/stream/lnk-1"} {
		_, body := get(t, app, path, nil)
		if strings.Contains(body, "data-sel") || strings.Contains(body, "Send to support") {
			t.Errorf("%s: support UI shown to a visitor", path)
		}
		_, body = get(t, app, path, admin)
		if !strings.Contains(body, "Send to support") {
			t.Errorf("%s: no Send to support for the admin", path)
		}
	}
	_, body := get(t, app, "/ui/sip-calls", admin)
	if !strings.Contains(body, `data-sel="call" data-sel-id="c1"`) || !strings.Contains(body, `id="sel-bar"`) {
		t.Errorf("sip calls: no tick box for c1")
	}
	_, body = get(t, app, "/ui/streams", admin)
	if !strings.Contains(body, `data-sel="stream" data-sel-id="lnk-1"`) {
		t.Errorf("streams: no tick box for lnk-1")
	}
	_, body = get(t, app, "/ui/sip-call/c1", admin)
	if !strings.Contains(body, `class="btn primary support-btn" href="/ui/admin/support?call=c1"`) ||
		!strings.Contains(body, "Send this call to support") {
		t.Errorf("call page: no Send button")
	}
	_, body = get(t, app, "/ui/stream/lnk-1", admin)
	if !strings.Contains(body, `href="/ui/admin/support?stream=lnk-1"`) || !strings.Contains(body, "Send this stream to support") {
		t.Errorf("stream page: no Send button")
	}
	// The lists' heads carry a Send button, disabled until something is ticked.
	for _, path := range []string{"/ui/sip-calls", "/ui/streams"} {
		_, body = get(t, app, path, admin)
		if !strings.Contains(body, `data-sel-send href="/ui/admin/support" aria-disabled="true"`) {
			t.Errorf("%s: no Send button in the page head", path)
		}
	}

	// Without the service nothing is shown, also to admins.
	app.SetSupport(nil)
	if _, body := get(t, app, "/ui/sip-calls", admin); strings.Contains(body, "data-sel") {
		t.Error("tick boxes shown with support off")
	}
	if _, body := get(t, app, "/ui/admin/support", admin); !strings.Contains(body, "turned off") {
		t.Error("form: no off notice")
	}
}

func TestSupportFormAndSend(t *testing.T) {
	app, admin, posts := supportApp(t)

	if rec := httptestGet(app, "/ui/admin/support?call=c1"); rec.Code != http.StatusSeeOther {
		t.Errorf("visitor: %d, want the login redirect", rec.Code)
	}
	form := url.Values{"call": {"c1"}, "audio": {"on"}, "message": {"Choppy audio"}, "kind": {"bug"}}
	if rec := postWith(t, app, "/ui/admin/support/send", form, nil); rec.Code != http.StatusUnauthorized || *posts != 0 {
		t.Errorf("visitor send: %d", rec.Code)
	}
	if rec := postWith(t, app, "/ui/admin/support/send", form, map[string]string{"Cookie": admin["Cookie"], "Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site send: %d", rec.Code)
	}

	code, body := get(t, app, "/ui/admin/support?call=c1&stream=nope", admin)
	if code != 200 || !strings.Contains(body, `<input type="hidden" name="call" value="c1">`) ||
		!strings.Contains(body, "sip:a@h") || !strings.Contains(body, "not found") ||
		!strings.Contains(body, `class="active">Send to support`) {
		t.Fatalf("form:\n%s", body)
	}
	if _, body := get(t, app, "/ui/admin/support", admin); !strings.Contains(body, "Nothing is selected") ||
		!strings.Contains(body, `href="/ui/sip-calls">Choose SIP calls…</a>`) {
		t.Error("empty form")
	}

	// A missing message comes back to the form, keeping the selection.
	rec := postWith(t, app, "/ui/admin/support/send", url.Values{"call": {"c1"}}, admin)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "the message is required") ||
		!strings.Contains(rec.Body.String(), `name="call" value="c1"`) {
		t.Errorf("no message: %d", rec.Code)
	}

	rec = postWith(t, app, "/ui/admin/support/send", form, admin)
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/ui/admin/support/job?id=") {
		t.Fatalf("send: %d %q", rec.Code, loc)
	}
	var page string
	for i := 0; i < 300; i++ {
		_, page = get(t, app, loc, admin)
		if strings.Contains(page, "ticket <b>#7</b>") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(page, "ticket <b>#7</b>") || strings.Contains(page, `hx-trigger="every 2s"`) || *posts != 1 {
		t.Fatalf("job page (posts %d):\n%s", *posts, page)
	}
	// OK leads back to the form's first screen.
	if !strings.Contains(page, `class="btn primary ok-btn" href="/ui/admin/support" autofocus>OK</a>`) {
		t.Errorf("job page: no OK button:\n%s", page)
	}
	if _, body := get(t, app, "/ui/admin/support", admin); !strings.Contains(body, "#7") {
		t.Error("the send is not listed")
	}
	if _, body := get(t, app, "/ui/admin/support/job?id=zzz", admin); !strings.Contains(body, "not known") {
		t.Error("unknown job")
	}
}

func TestSupportDownload(t *testing.T) {
	app, admin, posts := supportApp(t)
	rec := postWith(t, app, "/ui/admin/support/download", url.Values{"call": {"c1"}}, admin)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/zip" ||
		!strings.Contains(rec.Header().Get("Content-Disposition"), "vq-db-support-") {
		t.Fatalf("download: %d %v", rec.Code, rec.Header())
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range zr.File {
		found = found || f.Name == "calls/1-c1/sip_call.json"
	}
	if !found || *posts != 0 {
		t.Errorf("zip without the call (posts %d)", *posts)
	}
	if rec := postWith(t, app, "/ui/admin/support/download", nil, admin); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("empty download: %d", rec.Code)
	}
}
