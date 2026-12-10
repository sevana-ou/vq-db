package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serve(app *App, path string, hdr map[string]string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	app.Handler().ServeHTTP(rec, req)
	return rec
}

// Every answer but the about page carries X-Robots-Tag: noindex — JSON,
// unknown paths and the UI alike; the about page only while indexing allows it.
func TestNoIndexHeader(t *testing.T) {
	ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	for _, mode := range []string{"", "about", "off"} {
		app := NewApp(Deps{Version: "1", Indexing: mode, UI: ui})
		for _, path := range []string{"/version", "/agent_detection", "/robots.txt", "/ui/summary", "/ui/admin/login", "/nope", "/"} {
			if got := serve(app, path, nil).Header().Get("X-Robots-Tag"); got != noIndexValue {
				t.Errorf("mode %q %s: X-Robots-Tag = %q", mode, path, got)
			}
		}
		got := serve(app, AboutPath, nil).Header().Get("X-Robots-Tag")
		if want := map[bool]string{true: "", false: noIndexValue}[mode != "off"]; got != want {
			t.Errorf("mode %q about: X-Robots-Tag = %q, want %q", mode, got, want)
		}
	}
}

func TestRobotsTxt(t *testing.T) {
	rec := serve(NewApp(Deps{Indexing: "about"}), "/robots.txt", nil)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("code %d, type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	for _, want := range []string{"User-agent: *\n", "Allow: /ui/about$\n", "Allow: /ui/static/\n", "Disallow: /\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("about robots.txt missing %q:\n%s", want, body)
		}
	}
	body = serve(NewApp(Deps{Indexing: "about"}), "/robots.txt", map[string]string{"X-Forwarded-Prefix": "/vq/"}).Body.String()
	if !strings.Contains(body, "Allow: /vq/ui/about$\n") {
		t.Errorf("prefixed robots.txt:\n%s", body)
	}
	body = serve(NewApp(Deps{Indexing: "off"}), "/robots.txt", nil).Body.String()
	if body != "User-agent: *\nDisallow: /\n" {
		t.Errorf("off robots.txt = %q", body)
	}
}
