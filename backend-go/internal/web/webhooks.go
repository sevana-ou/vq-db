package web

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
)

// The admin panel's Webhooks page: the HTTP endpoints vq-db POSTs call and
// stream events to, each with the event types and calls it chose
// (internal/webhook). The secret and the Authorization header never go back
// to the browser, and are dropped when the URL moves to another host without
// new ones (as the transcriber's API key).

type webhookView struct {
	api.WebhookSubscription
	Stats      api.WebhookStats
	HasStats   bool
	SecretHint string
	AuthHint   string
	AllCalls   bool
}

type eventChoice struct {
	api.WebhookEventType
	Checked bool
}

func (a *App) webhooksEditable() bool {
	w := a.deps.Webhooks
	return w != nil && w.UIEditable() && a.auth.configured()
}

func (a *App) webhooksPage(w http.ResponseWriter, r *http.Request) {
	data := a.adminData("webhooks")
	q := r.URL.Query()
	for _, k := range []string{"saved", "deleted", "reset", "error", "test_id", "test_status", "test_err", "test_ms", "key_dropped"} {
		if v, ok := q[k]; ok {
			data[k] = v[0]
		}
	}
	wh := a.deps.Webhooks
	if wh == nil {
		data["Unavailable"] = true
		a.render(w, r, "admin_webhooks.html", pageData{Nav: "admin", Title: "Webhooks", Data: data})
		return
	}
	data["Editable"] = a.webhooksEditable()
	data["FromUI"] = wh.FromUI()
	data["Locked"] = !wh.UIEditable()
	stats := wh.Stats()
	var views []webhookView
	for _, sub := range wh.Subscriptions() {
		st, ok := stats[sub.ID]
		views = append(views, webhookView{WebhookSubscription: sub, Stats: st, HasStats: ok,
			SecretHint: keyHint(sub.Secret), AuthHint: keyHint(sub.Authorization),
			AllCalls: len(sub.Filter) == 1 && sub.Filter[0] == "*"})
	}
	data["Hooks"] = views
	a.render(w, r, "admin_webhooks.html", pageData{Nav: "admin", Title: "Webhooks", Data: data})
}

// webhookEditPage shows the form of one webhook (?id=), or of a new one.
func (a *App) webhookEditPage(w http.ResponseWriter, r *http.Request) {
	wh := a.deps.Webhooks
	if wh == nil {
		http.Redirect(w, r, basePrefix(r)+adminPrefix+"webhooks", http.StatusSeeOther)
		return
	}
	sub := api.WebhookSubscription{Enabled: true, Filter: []string{"*"}}
	if id := r.URL.Query().Get("id"); id != "" {
		found := false
		for _, s := range wh.Subscriptions() {
			if s.ID == id {
				sub, found = s, true
			}
		}
		if !found {
			http.Redirect(w, r, basePrefix(r)+adminPrefix+"webhooks?error="+url.QueryEscape("no such webhook"), http.StatusSeeOther)
			return
		}
	}
	a.renderWebhookForm(w, r, sub, sub, "")
}

// renderWebhookForm shows the form with the values entered (shown) and the
// stored subscription (for the secret hints).
func (a *App) renderWebhookForm(w http.ResponseWriter, r *http.Request, shown, stored api.WebhookSubscription, errMsg string) {
	data := a.adminData("webhooks")
	data["Editable"] = a.webhooksEditable()
	data["S"] = shown
	data["New"] = shown.ID == ""
	data["FilterText"] = strings.Join(shown.Filter, "\n")
	data["MinScore"] = ""
	if shown.MinScoreChange > 0 {
		data["MinScore"] = strconv.FormatFloat(shown.MinScoreChange, 'f', -1, 64)
	}
	data["SecretHint"] = keyHint(stored.Secret)
	data["AuthHint"] = keyHint(stored.Authorization)
	if errMsg != "" {
		data["Error"] = errMsg
	}
	var call, stream []eventChoice
	for _, t := range a.deps.Webhooks.EventTypes() {
		c := eventChoice{WebhookEventType: t}
		for _, e := range shown.Events {
			c.Checked = c.Checked || e == t.Type
		}
		if t.Group == "call" {
			call = append(call, c)
		} else {
			stream = append(stream, c)
		}
	}
	data["CallEvents"], data["StreamEvents"] = call, stream
	title := "Edit webhook"
	if shown.ID == "" {
		title = "New webhook"
	}
	if errMsg != "" {
		w.WriteHeader(http.StatusUnprocessableEntity)
	}
	a.render(w, r, "admin_webhook_edit.html", pageData{Nav: "admin", Title: title, Data: data})
}

func (a *App) webhooksRedirect(w http.ResponseWriter, r *http.Request, params url.Values) {
	target := basePrefix(r) + adminPrefix + "webhooks"
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// splitPatterns reads the filter field: one pattern a line (commas too).
func splitPatterns(text string) []string {
	var out []string
	for _, line := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' || r == ',' }) {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func (a *App) webhookSave(w http.ResponseWriter, r *http.Request) {
	wh := a.deps.Webhooks
	if !a.webhooksEditable() {
		http.Error(w, "forbidden: webhooks cannot be changed here", http.StatusForbidden)
		return
	}
	list := wh.Subscriptions()
	id := r.FormValue("id")
	idx := -1
	var stored api.WebhookSubscription
	for i, s := range list {
		if s.ID == id && id != "" {
			idx, stored = i, s
		}
	}
	if id != "" && idx < 0 {
		a.webhooksRedirect(w, r, url.Values{"error": {"no such webhook (it was deleted meanwhile?)"}})
		return
	}
	sub := api.WebhookSubscription{
		ID:      stored.ID,
		Name:    strings.TrimSpace(r.FormValue("name")),
		URL:     strings.TrimSpace(r.FormValue("url")),
		Enabled: r.FormValue("enabled") == "on",
		Events:  r.Form["events"],
		Filter:  splitPatterns(r.FormValue("filter")),
	}
	if v := strings.TrimSpace(r.FormValue("min_score_change")); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			a.renderWebhookForm(w, r, sub, stored, "the minimum score change must be a number between 0 and 1")
			return
		}
		sub.MinScoreChange = f
	}
	params := url.Values{}
	sameHost := hostOf(sub.URL) == hostOf(stored.URL)
	keep := func(entered, clear string, cur string) string {
		switch v := r.FormValue(entered); {
		case strings.TrimSpace(v) != "":
			return strings.TrimSpace(v)
		case r.FormValue(clear) == "on":
		case sameHost:
			return cur
		case cur != "":
			// never send a stored secret to a host it was not entered for
			params.Set("key_dropped", "1")
		}
		return ""
	}
	sub.Secret = keep("secret", "clear_secret", stored.Secret)
	sub.Authorization = keep("authorization", "clear_authorization", stored.Authorization)
	if idx >= 0 {
		list[idx] = sub
	} else {
		list = append(list, sub)
	}
	if err := wh.Save(list); err != nil {
		msg := err.Error()
		if i := strings.Index(msg, ": "); i >= 0 && strings.HasPrefix(msg, sub.Name) {
			msg = msg[i+2:]
		}
		a.renderWebhookForm(w, r, sub, stored, msg)
		return
	}
	params.Set("saved", "1")
	a.webhooksRedirect(w, r, params)
}

// webhookChange applies change to the list and saves it.
func (a *App) webhookChange(w http.ResponseWriter, r *http.Request, done string, change func([]api.WebhookSubscription, int) []api.WebhookSubscription) {
	wh := a.deps.Webhooks
	if !a.webhooksEditable() {
		http.Error(w, "forbidden: webhooks cannot be changed here", http.StatusForbidden)
		return
	}
	list := wh.Subscriptions()
	id := r.FormValue("id")
	for i, s := range list {
		if s.ID == id {
			if err := wh.Save(change(list, i)); err != nil {
				a.webhooksRedirect(w, r, url.Values{"error": {err.Error()}})
				return
			}
			a.webhooksRedirect(w, r, url.Values{done: {"1"}})
			return
		}
	}
	a.webhooksRedirect(w, r, url.Values{"error": {"no such webhook"}})
}

func (a *App) webhookDelete(w http.ResponseWriter, r *http.Request) {
	a.webhookChange(w, r, "deleted", func(list []api.WebhookSubscription, i int) []api.WebhookSubscription {
		return append(list[:i:i], list[i+1:]...)
	})
}

func (a *App) webhookToggle(w http.ResponseWriter, r *http.Request) {
	a.webhookChange(w, r, "saved", func(list []api.WebhookSubscription, i int) []api.WebhookSubscription {
		list[i].Enabled = !list[i].Enabled
		return list
	})
}

func (a *App) webhooksReset(w http.ResponseWriter, r *http.Request) {
	if !a.webhooksEditable() {
		http.Error(w, "forbidden: webhooks cannot be changed here", http.StatusForbidden)
		return
	}
	if err := a.deps.Webhooks.Reset(); err != nil {
		a.webhooksRedirect(w, r, url.Values{"error": {err.Error()}})
		return
	}
	a.webhooksRedirect(w, r, url.Values{"reset": {"1"}})
}

// webhookTest sends a "ping" event to one webhook now. It needs an admin
// (adminGate) but works also where the list cannot be changed.
func (a *App) webhookTest(w http.ResponseWriter, r *http.Request) {
	wh := a.deps.Webhooks
	if wh == nil || !a.auth.configured() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	id := r.FormValue("id")
	res := wh.Test(ctx, id)
	params := url.Values{"test_id": {id}, "test_status": {strconv.Itoa(res.Status)}, "test_ms": {strconv.FormatInt(res.DurationMs, 10)}}
	if res.Error != "" {
		msg := res.Error
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		params.Set("test_err", msg)
	}
	a.webhooksRedirect(w, r, params)
}
