package web

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/sevana-ou/vq-db/internal/bus"
	"github.com/sevana-ou/vq-db/internal/transcribe"
)

// The admin panel, /ui/admin/...: the transcription service, the transcription
// filter, vq-core's track list, the webhooks and Send to support. Every route goes through adminGate, so an
// admin page cannot be added unprotected: with dashboard.admin-password set,
// it takes an admin session (else a GET goes to the login page and anything
// else is refused); without one, pages are read-only and changes are refused.
// Changes must come from this site (sameSite).

const adminPrefix = "/ui/admin/"

// adminRoutes builds the admin panel's mux (absolute patterns).
func (a *App) adminRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ui/admin/{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, basePrefix(r)+adminPrefix+"transcriber", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /ui/admin/login", a.loginPage)
	mux.HandleFunc("POST /ui/admin/login", a.login)
	mux.HandleFunc("POST /ui/admin/logout", a.logout)

	mux.HandleFunc("GET /ui/admin/transcriber", a.transcriberPage)
	mux.HandleFunc("POST /ui/admin/transcriber/save", a.transcriberSave)
	mux.HandleFunc("POST /ui/admin/transcriber/reset", a.transcriberReset)
	mux.HandleFunc("POST /ui/admin/transcriber/test", a.transcriberTest)

	mux.HandleFunc("GET /ui/admin/filter", a.filterPage)
	mux.HandleFunc("POST /ui/admin/filter/add", a.filterAdd)
	mux.HandleFunc("POST /ui/admin/filter/remove", a.filterRemove)
	mux.HandleFunc("POST /ui/admin/filter/clear", a.filterClear)

	mux.HandleFunc("GET /ui/admin/track", a.trackPage)
	mux.HandleFunc("POST /ui/admin/track/add", a.trackAdd)
	mux.HandleFunc("POST /ui/admin/track/remove", a.trackRemove)
	mux.HandleFunc("POST /ui/admin/track/clear", a.trackClear)

	mux.HandleFunc("GET /ui/admin/webhooks", a.webhooksPage)
	mux.HandleFunc("GET /ui/admin/webhooks/edit", a.webhookEditPage)
	mux.HandleFunc("POST /ui/admin/webhooks/save", a.webhookSave)
	mux.HandleFunc("POST /ui/admin/webhooks/delete", a.webhookDelete)
	mux.HandleFunc("POST /ui/admin/webhooks/toggle", a.webhookToggle)
	mux.HandleFunc("POST /ui/admin/webhooks/test", a.webhookTest)
	mux.HandleFunc("POST /ui/admin/webhooks/reset", a.webhooksReset)

	// Send to support (support.go)
	mux.HandleFunc("GET /ui/admin/support", a.supportPage)
	mux.HandleFunc("POST /ui/admin/support/send", a.supportSend)
	mux.HandleFunc("POST /ui/admin/support/download", a.supportDownload)
	mux.HandleFunc("GET /ui/admin/support/job", a.supportJobPage)

	// the stream / call pages' Transcribe button
	mux.HandleFunc("POST /ui/admin/transcribe", a.transcribe)
	return a.adminGate(mux)
}

// adminGate guards every admin route but the login page.
func (a *App) adminGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		login := r.URL.Path == adminPrefix+"login"
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameSite(r) {
			http.Error(w, "forbidden: the form was not posted from this dashboard", http.StatusForbidden)
			return
		}
		switch {
		case login || r.URL.Path == adminPrefix+"logout":
		case !a.auth.configured():
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				http.Error(w, "forbidden: no admin password is configured (dashboard.admin-password)", http.StatusForbidden)
				return
			}
		case !a.auth.isAdmin(r):
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				http.Redirect(w, r, basePrefix(r)+adminPrefix+"login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
				return
			}
			http.Error(w, "admin login required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// legacyRedirect sends an old page's URL to its admin panel place.
func legacyRedirect(to string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, basePrefix(r)+to, http.StatusMovedPermanently)
	}
}

// adminData starts an admin page's data: the tab shown and whether changes
// are possible.
func (a *App) adminData(tab string) map[string]any {
	return map[string]any{"Tab": tab, "NoPassword": !a.auth.configured()}
}

// ----- transcription filter ----- //

type filterPatternView struct {
	Pattern   string
	All       bool // "*"
	Uncovered bool // the track list does not select these calls for decoding
}

func (a *App) filterPage(w http.ResponseWriter, r *http.Request) {
	data := a.adminData("filter")
	t := a.deps.Transcriber
	if t == nil {
		data["Unavailable"] = true
		a.render(w, r, "admin_filter.html", pageData{Nav: "admin", Title: "Transcription filter", Data: data})
		return
	}
	data["Enabled"] = t.Enabled()
	if e := r.URL.Query().Get("error"); e != "" {
		data["Error"] = e
	}
	var track []string
	trackKnown := false
	if a.deps.Control != nil {
		if ack := a.deps.Control.Send(bus.TrackQuery, nil); ack.TransportOK {
			track, trackKnown = ack.Current, true
		}
	}
	data["TrackKnown"] = trackKnown
	data["TrackCount"] = len(track)
	var views []filterPatternView
	for _, p := range t.Patterns() {
		views = append(views, filterPatternView{
			Pattern:   p,
			All:       p == transcribe.AllCalls,
			Uncovered: trackKnown && p != transcribe.AllCalls && !transcribe.Covered(p, track),
		})
	}
	data["Patterns"] = views
	a.render(w, r, "admin_filter.html", pageData{Nav: "admin", Title: "Transcription filter", Data: data})
}

func (a *App) filterMutate(w http.ResponseWriter, r *http.Request, change func() error) {
	params := url.Values{}
	if a.deps.Transcriber == nil {
		params.Set("error", "the transcriber is not available")
	} else if err := change(); err != nil {
		params.Set("error", err.Error())
	}
	target := basePrefix(r) + adminPrefix + "filter"
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (a *App) filterAdd(w http.ResponseWriter, r *http.Request) {
	a.filterMutate(w, r, func() error {
		p := strings.TrimSpace(r.FormValue("pattern"))
		if p == "" {
			return nil
		}
		return a.deps.Transcriber.AddPatterns([]string{p})
	})
}

func (a *App) filterRemove(w http.ResponseWriter, r *http.Request) {
	a.filterMutate(w, r, func() error { return a.deps.Transcriber.RemovePattern(r.FormValue("pattern")) })
}

func (a *App) filterClear(w http.ResponseWriter, r *http.Request) {
	a.filterMutate(w, r, func() error { return a.deps.Transcriber.ClearPatterns() })
}

// AdminRequest reports whether an HTTP request comes from an admin: an admin
// session cookie, or "Authorization: Bearer <admin password>" (for scripts;
// the login lockout applies). The JSON API uses it to guard the /track
// changes.
func (a *App) AdminRequest(r *http.Request) bool {
	if a.auth.isAdmin(r) {
		return true
	}
	auth := r.Header.Get("Authorization")
	if !a.auth.configured() || !strings.HasPrefix(auth, "Bearer ") {
		return false
	}
	addr := clientAddr(r)
	if a.auth.locked(addr) {
		return false
	}
	if checkPassword(a.auth.password, strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))) {
		return true
	}
	a.auth.fail(addr)
	return false
}
