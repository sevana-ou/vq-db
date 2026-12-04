package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sevana-ou/vq-db/internal/api"
	"github.com/sevana-ou/vq-db/internal/webhook"
)

func webhookApp(t *testing.T, password string, uiEditable bool, file ...api.WebhookSubscription) (*App, *webhook.Service) {
	t.Helper()
	app := adminApp(t, password)
	svc := webhook.NewService(app.deps.DB, webhook.Options{UIEditable: uiEditable, File: file})
	t.Cleanup(svc.Close)
	app.deps.Webhooks = svc
	return app, svc
}

func TestWebhooksAdminPage(t *testing.T) {
	var pings atomic.Int32
	rcv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-VQ-Event") == "ping" {
			pings.Add(1)
		}
	}))
	defer rcv.Close()
	app, svc := webhookApp(t, "pw", true)
	admin := loggedIn(t, app)

	if rec := httptestGet(app, "/ui/admin/webhooks"); rec.Code != http.StatusSeeOther {
		t.Errorf("visitor: %d", rec.Code)
	}
	if rec := postWith(t, app, "/ui/admin/webhooks/save", url.Values{"url": {rcv.URL}, "events": {"call.ended"}}, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("visitor save: %d", rec.Code)
	}
	code, body := get(t, app, "/ui/admin/webhooks", admin)
	if code != 200 || !strings.Contains(body, "No webhooks.") || !strings.Contains(body, `class="active">Webhooks`) {
		t.Fatalf("empty page %d:\n%s", code, body)
	}
	if _, body = get(t, app, "/ui/admin/webhooks/edit", admin); !strings.Contains(body, `value="call.agent_detection"`) || !strings.Contains(body, "New webhook") {
		t.Fatalf("new form:\n%s", body)
	}

	// no event type: the form comes back with the error and what was entered
	rec := postWith(t, app, "/ui/admin/webhooks/save", url.Values{"name": {"crm"}, "url": {rcv.URL + "/hook"}}, admin)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "choose at least one event type") ||
		!strings.Contains(rec.Body.String(), `value="crm"`) {
		t.Fatalf("invalid save: %d\n%s", rec.Code, rec.Body.String())
	}

	form := url.Values{"name": {"crm"}, "url": {rcv.URL + "/hook"}, "enabled": {"on"},
		"events": {"call.started", "call.agent_detection"}, "filter": {"alice\nsip:bob@"},
		"min_score_change": {"0.05"}, "secret": {"top-secret-value-123"}, "authorization": {"Bearer token-abcdef-123456"}}
	if rec = postWith(t, app, "/ui/admin/webhooks/save", form, admin); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/ui/admin/webhooks?saved=1" {
		t.Fatalf("save: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	subs := svc.Subscriptions()
	if len(subs) != 1 || subs[0].Name != "crm" || len(subs[0].Events) != 2 || len(subs[0].Filter) != 2 || subs[0].MinScoreChange != 0.05 ||
		subs[0].Secret != "top-secret-value-123" || subs[0].Authorization != "Bearer token-abcdef-123456" || !svc.FromUI() {
		t.Fatalf("saved: %+v", subs)
	}
	id := subs[0].ID
	_, body = get(t, app, "/ui/admin/webhooks", admin)
	if !strings.Contains(body, "call.agent_detection") || !strings.Contains(body, rcv.URL+"/hook") || !strings.Contains(body, "signed") {
		t.Errorf("list:\n%s", body)
	}
	_, edit := get(t, app, "/ui/admin/webhooks/edit?id="+id, admin)
	for _, page := range []string{body, edit} {
		if strings.Contains(page, "top-secret-value") || strings.Contains(page, "token-abcdef") {
			t.Fatal("a secret reached the browser")
		}
	}
	if !strings.Contains(edit, "ends …-123") || !strings.Contains(edit, "alice\nsip:bob@") {
		t.Errorf("edit form:\n%s", edit)
	}

	// saved again without secrets on the same host: kept
	form.Del("secret")
	form.Del("authorization")
	form.Set("id", id)
	postWith(t, app, "/ui/admin/webhooks/save", form, admin)
	if s := svc.Subscriptions()[0]; s.Secret == "" || s.Authorization == "" {
		t.Errorf("secrets not kept: %+v", s)
	}
	// moved to another host: dropped
	form.Set("url", "http://other.example/hook")
	rec = postWith(t, app, "/ui/admin/webhooks/save", form, admin)
	if s := svc.Subscriptions()[0]; s.Secret != "" || s.Authorization != "" || !strings.Contains(rec.Header().Get("Location"), "key_dropped=1") {
		t.Errorf("secrets not dropped: %+v %q", s, rec.Header().Get("Location"))
	}
	form.Set("url", rcv.URL+"/hook")
	postWith(t, app, "/ui/admin/webhooks/save", form, admin)

	// test ping
	rec = postWith(t, app, "/ui/admin/webhooks/test", url.Values{"id": {id}}, admin)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "test_status=200") || pings.Load() != 1 {
		t.Errorf("test: %q pings=%d", loc, pings.Load())
	}
	_, body = get(t, app, rec.Header().Get("Location"), admin)
	if !strings.Contains(body, "Test delivered: HTTP 200") {
		t.Errorf("test result not shown:\n%s", body)
	}

	postWith(t, app, "/ui/admin/webhooks/toggle", url.Values{"id": {id}}, admin)
	if svc.Subscriptions()[0].Enabled {
		t.Error("toggle did not disable")
	}
	if rec := postWith(t, app, "/ui/admin/webhooks/delete", url.Values{"id": {id}}, map[string]string{"Cookie": admin["Cookie"], "Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site delete: %d", rec.Code)
	}
	postWith(t, app, "/ui/admin/webhooks/delete", url.Values{"id": {id}}, admin)
	if len(svc.Subscriptions()) != 0 {
		t.Error("not deleted")
	}
}

func TestWebhooksLockedAndReadOnly(t *testing.T) {
	file := api.WebhookSubscription{Name: "from-file", URL: "http://a.example/", Enabled: true, Events: []string{"call.ended"}, Secret: "file-secret-0123456"}
	app, svc := webhookApp(t, "pw", false, file)
	admin := loggedIn(t, app)
	_, body := get(t, app, "/ui/admin/webhooks", admin)
	if !strings.Contains(body, "from-file") || !strings.Contains(body, "webhooks.ui-settings: false") || strings.Contains(body, "Add webhook") ||
		strings.Contains(body, "file-secret") {
		t.Errorf("locked page:\n%s", body)
	}
	if rec := postWith(t, app, "/ui/admin/webhooks/save", url.Values{"url": {"http://b/"}, "events": {"call.ended"}}, admin); rec.Code != http.StatusForbidden {
		t.Errorf("locked save: %d", rec.Code)
	}
	if rec := postWith(t, app, "/ui/admin/webhooks/delete", url.Values{"id": {"cfg-1"}}, admin); rec.Code != http.StatusForbidden || len(svc.Subscriptions()) != 1 {
		t.Errorf("locked delete: %d", rec.Code)
	}

	ro, _ := webhookApp(t, "", true, file)
	code, body := get(t, ro, "/ui/admin/webhooks", nil)
	if code != 200 || !strings.Contains(body, "Read-only: no admin password") || strings.Contains(body, "Add webhook") {
		t.Errorf("read-only page %d", code)
	}
	for _, path := range []string{"/ui/admin/webhooks/save", "/ui/admin/webhooks/test", "/ui/admin/webhooks/reset"} {
		if rec := postWith(t, ro, path, url.Values{"id": {"cfg-1"}}, nil); rec.Code != http.StatusForbidden {
			t.Errorf("%s without a password: %d", path, rec.Code)
		}
	}
}
