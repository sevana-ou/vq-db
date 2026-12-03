package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
)

// The Transcriber page: where the speech-to-text audio goes (any
// OpenAI-compatible /v1/audio/transcriptions), with its API key. Saved
// settings replace the config file's `transcriber:` block until reset; the
// API key never goes back to the browser.

// transcriberPreset fills the URL field's suggestions.
type transcriberPreset struct {
	Name  string
	URL   string
	Model string
}

var transcriberPresets = []transcriberPreset{
	{"vq-transcribe (NVIDIA Parakeet) on this host", "http://127.0.0.1:9000/v1/audio/transcriptions", "nvidia/parakeet-tdt-0.6b-v3"},
	{"OpenAI", "https://api.openai.com/v1/audio/transcriptions", "whisper-1 (timed lines), gpt-4o-transcribe, gpt-4o-mini-transcribe"},
	{"Groq", "https://api.groq.com/openai/v1/audio/transcriptions", "whisper-large-v3-turbo"},
}

// keyHint describes a stored API key without revealing it.
func keyHint(key string) string {
	switch {
	case key == "":
		return ""
	case len(key) >= 16:
		return "set, ends …" + key[len(key)-4:]
	}
	return "set"
}

func (a *App) transcriberPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	data := map[string]any{"Presets": transcriberPresets}
	if t := a.deps.Transcriber; t != nil {
		s := t.Settings()
		data["Available"] = true
		// editing needs the admin password configured (requireAdmin then
		// made sure this is an admin) and ui-settings on
		data["Editable"] = t.UIEditable() && a.auth.configured()
		data["NoPassword"] = !a.auth.configured()
		data["S"] = s
		data["KeyHint"] = keyHint(s.APIKey)
	}
	for _, k := range []string{"saved", "reset", "error", "test_ok", "test_err", "key_dropped"} {
		if v, ok := q[k]; ok {
			data[k] = v[0]
		}
	}
	if _, ok := q["test_ok"]; ok {
		data["Tested"] = true
	}
	a.render(w, r, "transcriber.html", pageData{Nav: "transcriber", Title: "Transcriber", Data: data})
}

// sameSite refuses a form posted from another site (CSRF): the dashboard has
// no login, and these forms decide where call audio and the API key go.
func sameSite(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" || origin == "null" {
		return origin == ""
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return u.Host == r.Host || u.Host == r.Header.Get("X-Forwarded-Host")
}

func (a *App) transcriberRedirect(w http.ResponseWriter, r *http.Request, params url.Values) {
	target := basePrefix(r) + "/ui/transcriber"
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

func (a *App) transcriberSave(w http.ResponseWriter, r *http.Request) {
	t := a.deps.Transcriber
	if t == nil || !sameSite(r) || !a.auth.configured() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	cur := t.Settings()
	s := api.TranscriberSettings{
		Enabled:  r.FormValue("enabled") == "on",
		Mode:     r.FormValue("mode"),
		URL:      strings.TrimSpace(r.FormValue("url")),
		Model:    r.FormValue("model"),
		Language: r.FormValue("language"),
	}
	params := url.Values{}
	switch key := strings.TrimSpace(r.FormValue("api_key")); {
	case key != "":
		s.APIKey = key
	case r.FormValue("clear_key") == "on":
	case hostOf(s.URL) == hostOf(cur.URL):
		s.APIKey = cur.APIKey
	case cur.APIKey != "":
		// never send a stored key to a host it was not entered for
		params.Set("key_dropped", "1")
	}
	if err := t.SaveSettings(s); err != nil {
		a.transcriberRedirect(w, r, url.Values{"error": {err.Error()}})
		return
	}
	params.Set("saved", "1")
	a.transcriberRedirect(w, r, params)
}

func (a *App) transcriberReset(w http.ResponseWriter, r *http.Request) {
	t := a.deps.Transcriber
	if t == nil || !sameSite(r) || !a.auth.configured() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := t.ResetSettings(); err != nil {
		a.transcriberRedirect(w, r, url.Values{"error": {err.Error()}})
		return
	}
	a.transcriberRedirect(w, r, url.Values{"reset": {"1"}})
}

func (a *App) transcriberTest(w http.ResponseWriter, r *http.Request) {
	t := a.deps.Transcriber
	if t == nil || !sameSite(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	text, err := t.Test(ctx)
	if err != nil {
		msg := err.Error()
		if len(msg) > 400 {
			msg = msg[:400] + "…"
		}
		a.transcriberRedirect(w, r, url.Values{"test_err": {msg}})
		return
	}
	if len(text) > 200 {
		text = text[:200] + "…"
	}
	a.transcriberRedirect(w, r, url.Values{"test_ok": {text}})
}
