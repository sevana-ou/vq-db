package api

import (
	"net/http"
	"strings"
)

// AboutPath is the dashboard's public capabilities page: with
// dashboard.indexing "about" (the default) it is the only page search engines
// may index.
const AboutPath = "/ui/about"

// AboutIndexable reports whether dashboard.indexing lets search engines index
// the about page ("" counts as the default, "about").
func AboutIndexable(mode string) bool { return mode != "off" }

// noIndexValue is the X-Robots-Tag of everything but the indexable about
// page: the dashboard, the JSON API, audio and CSV. A header (unlike a meta
// tag) covers non-HTML answers too, and works under a reverse-proxy prefix,
// where a robots.txt at the host root is not ours.
const noIndexValue = "noindex, nofollow, noarchive"

// noIndex stamps X-Robots-Tag on every answer except the about page while
// indexing is "about". It keeps out well-behaved crawlers only: it protects
// nothing.
func (a *App) noIndex(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !(AboutIndexable(a.deps.Indexing) && r.URL.Path == AboutPath) {
			w.Header().Set("X-Robots-Tag", noIndexValue)
		}
		next.ServeHTTP(w, r)
	})
}

// robotsTxt answers GET /robots.txt: with indexing "about" only the about page
// (and the assets it renders with) may be crawled, with "off" nothing.
func (a *App) robotsTxt(w http.ResponseWriter, r *http.Request) {
	prefix := strings.TrimRight(r.Header.Get("X-Forwarded-Prefix"), "/")
	if prefix != "" && !safePrefixRe.MatchString(prefix) {
		prefix = ""
	}
	var b strings.Builder
	b.WriteString("User-agent: *\n")
	if AboutIndexable(a.deps.Indexing) {
		b.WriteString("Allow: " + prefix + AboutPath + "$\n")
		b.WriteString("Allow: " + prefix + "/ui/static/\n")
	}
	b.WriteString("Disallow: /\n")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}
