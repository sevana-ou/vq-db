package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
)

func TestPasswordHashAndCheck(t *testing.T) {
	hash, err := HashPassword("s3cret pass")
	if err != nil || !strings.HasPrefix(hash, "pbkdf2-sha256$600000$") {
		t.Fatalf("hash %q %v", hash, err)
	}
	if !checkPassword(hash, "s3cret pass") || checkPassword(hash, "s3cret") || checkPassword(hash, "") {
		t.Error("hash check wrong")
	}
	if !checkPassword("plain", "plain") || checkPassword("plain", "Plain") || checkPassword("", "") {
		t.Error("clear-text check wrong")
	}
	if checkPassword("pbkdf2-sha256$x$zz$yy", "x") {
		t.Error("broken hash accepted")
	}
}

func adminApp(t *testing.T, password string) *App {
	t.Helper()
	app := seededApp(t)
	app.deps.Transcriber = &fakeTranscriber{queued: map[int64]bool{}, settings: api.TranscriberSettings{URL: "http://127.0.0.1:9000/v1/audio/transcriptions"}}
	app.auth = newAdminAuth(app.deps.DB, password)
	app.auth.failDelay = 0
	return app
}

func cookieOf(rec interface{ Result() *http.Response }) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == adminCookie {
			return c
		}
	}
	return nil
}

func TestAdminPartNeedsLogin(t *testing.T) {
	app := adminApp(t, "pw")
	rec := postWith(t, app, "/ui/admin/transcriber/save", url.Values{"url": {"https://evil.example/"}}, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("save without login: %d", rec.Code)
	}
	rec2 := httptestGet(app, "/ui/admin/transcriber")
	if rec2.Code != http.StatusSeeOther || rec2.Header().Get("Location") != "/ui/admin/login?next=%2Fui%2Fadmin%2Ftranscriber" {
		t.Errorf("page without login: %d %q", rec2.Code, rec2.Header().Get("Location"))
	}
	r := postWith(t, app, "/ui/admin/login", url.Values{"password": {"wrong"}, "next": {"/ui/admin/transcriber"}}, nil)
	if cookieOf(r) != nil || !strings.Contains(r.Header().Get("Location"), "error=Wrong") {
		t.Fatalf("wrong password: %q", r.Header().Get("Location"))
	}

	// a browser-session login
	r = postWith(t, app, "/ui/admin/login", url.Values{"password": {"pw"}, "next": {"/ui/admin/transcriber"}}, nil)
	c := cookieOf(r)
	if c == nil || c.MaxAge != 0 || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || r.Header().Get("Location") != "/ui/admin/transcriber" {
		t.Fatalf("login: %+v %q", c, r.Header().Get("Location"))
	}
	hdr := map[string]string{"Cookie": c.Name + "=" + c.Value}
	if code, body := get(t, app, "/ui/admin/transcriber", hdr); code != 200 || !strings.Contains(body, ">Save<") || !strings.Contains(body, "Log out") {
		t.Errorf("page after login: %d", code)
	}

	// remember me: 30 days, Secure behind an HTTPS proxy
	r = postWith(t, app, "/ui/admin/login", url.Values{"password": {"pw"}, "remember": {"on"}}, map[string]string{"X-Forwarded-Proto": "https"})
	if c := cookieOf(r); c == nil || c.MaxAge != 30*24*3600 || !c.Secure {
		t.Errorf("remember me: %+v", c)
	}

	// expired, tampered, or signed for another password: refused
	for _, v := range []string{
		app.auth.sign(time.Now().Add(-time.Minute).Unix()),
		strings.Replace(c.Value, "v1.", "v1.9", 1),
		newAdminAuth(app.deps.DB, "other").sign(time.Now().Add(time.Hour).Unix()),
	} {
		if code, _ := get(t, app, "/ui/admin/transcriber", map[string]string{"Cookie": adminCookie + "=" + v}); code != http.StatusSeeOther {
			t.Errorf("cookie %q accepted: %d", v, code)
		}
	}
	// a restart keeps the session (the secret is in the database)
	if !newAdminAuth(app.deps.DB, "pw").isAdmin(httpReq(hdr)) {
		t.Error("session lost on restart")
	}
	// log out
	if r := postWith(t, app, "/ui/admin/logout", nil, hdr); cookieOf(r) == nil || cookieOf(r).MaxAge >= 0 {
		t.Error("logout did not clear the cookie")
	}
}

func httptestGet(app *App, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func httpReq(hdr map[string]string) *http.Request {
	r, _ := http.NewRequest(http.MethodGet, "/ui/admin/transcriber", nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	return r
}

func TestLoginLockoutAndSafeNext(t *testing.T) {
	app := adminApp(t, "pw")
	for i := 0; i < loginMaxFails; i++ {
		postWith(t, app, "/ui/admin/login", url.Values{"password": {"x"}}, nil)
	}
	r := postWith(t, app, "/ui/admin/login", url.Values{"password": {"pw"}}, nil)
	if cookieOf(r) != nil || !strings.Contains(r.Header().Get("Location"), "Too+many") {
		t.Errorf("not locked out: %q", r.Header().Get("Location"))
	}
	app.auth.now = func() time.Time { return time.Now().Add(loginLockWindow + time.Minute) }
	r = postWith(t, app, "/ui/admin/login", url.Values{"password": {"pw"}, "next": {"https://evil.example/"}}, nil)
	if cookieOf(r) == nil || r.Header().Get("Location") != "/ui/summary" {
		t.Errorf("after the lockout / open redirect: %q", r.Header().Get("Location"))
	}
	if r := postWith(t, app, "/ui/admin/login", url.Values{"password": {"pw"}}, map[string]string{"Origin": "https://evil.example"}); r.Code != http.StatusForbidden {
		t.Errorf("cross-site login: %d", r.Code)
	}
}

func TestNoPasswordMeansReadOnly(t *testing.T) {
	app := adminApp(t, "")
	code, body := get(t, app, "/ui/admin/transcriber", nil)
	if code != 200 || strings.Contains(body, ">Save<") || !strings.Contains(body, "dashboard.admin-password") {
		t.Errorf("no password: %d", code)
	}
	if r := postWith(t, app, "/ui/admin/transcriber/save", url.Values{"url": {"https://evil.example/"}}, nil); r.Code != http.StatusForbidden {
		t.Errorf("save without a password configured: %d", r.Code)
	}
	if r := postWith(t, app, "/ui/admin/login", url.Values{"password": {""}}, nil); cookieOf(r) != nil {
		t.Error("login without a password configured")
	}
}
