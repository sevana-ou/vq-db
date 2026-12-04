// Package webhook POSTs call and stream events to the HTTP endpoints the
// admin panel's Webhooks page (or the config file's `webhooks:` block) lists,
// each with the event types and calls it chose (docs/vq_db_api.md
// "Webhooks"). The bus goroutine feeds it (Service.Observe, never blocking);
// each subscription is delivered from its own goroutine. Nothing is written
// through db.Writer: the subscriptions are an rtpmon_property row of their own.
package webhook

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
	"github.com/sevana-ou/vq-db/internal/model"
	"github.com/sevana-ou/vq-db/internal/sipfilter"
)

// settingsProperty is the rtpmon_property row holding the list saved on the
// dashboard.
const settingsProperty = "webhooks.subscriptions"

// MaxSubscriptions caps the list.
const MaxSubscriptions = 50

// Options configure a Service.
type Options struct {
	InstanceID, InstanceName string
	// PublicURL is the dashboard's address as receivers reach it
	// (dashboard.public-url); payloads then carry links to the stream and
	// call pages. Empty: no links.
	PublicURL string
	// GoodMos is the stream.quality threshold (dashboard.good-mos-threshold).
	GoodMos float64
	// File is the config file's list; the one saved on the dashboard
	// replaces it.
	File []api.WebhookSubscription
	// UIEditable (webhooks.ui-settings) lets the dashboard change the list.
	UIEditable bool
	UserAgent  string
	QueueSize  int             // per subscription; default 2000
	Timeout    time.Duration   // one request; default 10 s
	Backoff    []time.Duration // waits before the retries; default 1 s, 5 s, 30 s, 2 min
}

// Service is the webhook dispatcher and its settings.
type Service struct {
	db       *sql.DB
	opts     Options
	instance instance
	client   *http.Client
	now      func() int64
	hub      *hub

	mu      sync.Mutex // Save / Reset
	fromUI  bool
	list    []api.WebhookSubscription
	runners atomic.Pointer[[]*runner]
	wanted  atomic.Pointer[map[string]bool]
}

// NewService loads the saved list (else the config file's) and starts a
// worker per subscription.
func NewService(db *sql.DB, opts Options) *Service {
	if opts.QueueSize <= 0 {
		opts.QueueSize = 2000
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}
	if opts.Backoff == nil {
		opts.Backoff = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 2 * time.Minute}
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "vq-db"
	}
	opts.PublicURL = strings.TrimRight(strings.TrimSpace(opts.PublicURL), "/")
	s := &Service{db: db, opts: opts, instance: instance{ID: opts.InstanceID, Name: opts.InstanceName},
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		now:    func() int64 { return time.Now().UnixMilli() }}
	s.hub = newHub(db, opts.PublicURL, opts.GoodMos, func() int64 { return s.now() }, s.emit)
	s.hub.wants = s.wants
	s.runners.Store(&[]*runner{})
	s.wanted.Store(&map[string]bool{})

	list := s.fileList()
	if saved, ok, err := s.loadSaved(); err != nil {
		slog.Error("webhooks: the saved list could not be read; using the config file's", "err", err)
	} else if ok {
		list, s.fromUI = saved, true
	}
	s.apply(list)
	if n := len(list); n > 0 {
		slog.Info("webhooks configured", "subscriptions", n, "from_dashboard", s.fromUI)
	}
	return s
}

// fileList validates the config file's subscriptions; an invalid one is
// logged and left out.
func (s *Service) fileList() []api.WebhookSubscription {
	var out []api.WebhookSubscription
	for i, sub := range s.opts.File {
		if sub.ID == "" {
			sub.ID = fmt.Sprintf("cfg-%d", i+1)
		}
		v, err := Validate(sub)
		if err != nil {
			slog.Error("webhook ignored", "name", sub.Name, "err", err)
			continue
		}
		out = append(out, v)
	}
	return out
}

func (s *Service) loadSaved() ([]api.WebhookSubscription, bool, error) {
	if s.db == nil {
		return nil, false, nil
	}
	var value string
	err := s.db.QueryRow("SELECT value FROM rtpmon_property WHERE name = ?", settingsProperty).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var list []api.WebhookSubscription
	if err := json.Unmarshal([]byte(value), &list); err != nil {
		return nil, false, err
	}
	return list, true, nil
}

// Validate checks a subscription and normalizes it: the name defaults to the
// URL's host, the event types are the known ones without duplicates, and an
// empty filter is "*" (every call).
func Validate(sub api.WebhookSubscription) (api.WebhookSubscription, error) {
	sub.URL = strings.TrimSpace(sub.URL)
	u, err := url.Parse(sub.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return sub, fmt.Errorf("the URL must be an http:// or https:// address: %q", sub.URL)
	}
	sub.Name = strings.TrimSpace(sub.Name)
	if sub.Name == "" {
		sub.Name = u.Host
	}
	var events []string
	for _, e := range sub.Events {
		e = strings.TrimSpace(e)
		if !KnownType(e) {
			return sub, fmt.Errorf("unknown event type %q", e)
		}
		dup := false
		for _, d := range events {
			dup = dup || d == e
		}
		if !dup {
			events = append(events, e)
		}
	}
	if len(events) == 0 {
		return sub, errors.New("choose at least one event type")
	}
	sub.Events = events
	sub.Filter = sipfilter.Normalize(sub.Filter)
	if len(sub.Filter) == 0 {
		sub.Filter = []string{sipfilter.AllCalls}
	}
	if sub.MinScoreChange < 0 || sub.MinScoreChange > 1 {
		return sub, errors.New("the minimum score change must be between 0 and 1")
	}
	sub.Authorization = strings.TrimSpace(sub.Authorization)
	if strings.ContainsAny(sub.Authorization, "\r\n") || strings.ContainsAny(sub.Secret, "\r\n") {
		return sub, errors.New("the secret and the Authorization header must be one line")
	}
	return sub, nil
}

// apply starts, updates and stops the workers for a (validated) list.
func (s *Service) apply(list []api.WebhookSubscription) {
	old := map[string]*runner{}
	for _, r := range *s.runners.Load() {
		old[r.sub.Load().ID] = r
	}
	runners := make([]*runner, 0, len(list))
	wanted := map[string]bool{}
	for _, sub := range list {
		if r, ok := old[sub.ID]; ok {
			sub := sub
			r.sub.Store(&sub)
			delete(old, sub.ID)
			runners = append(runners, r)
		} else {
			runners = append(runners, newRunner(s, sub))
		}
		if sub.Enabled {
			for _, e := range sub.Events {
				wanted[e] = true
			}
		}
	}
	s.list = list
	s.runners.Store(&runners)
	s.wanted.Store(&wanted)
	for _, r := range old {
		go r.stop()
	}
}

func (s *Service) wants(typ string) bool { return (*s.wanted.Load())[typ] }

// Observe takes a decoded bus event (after the writer stored it). Bus
// goroutine only.
func (s *Service) Observe(event any) {
	defer s.recoverPanic()
	s.hub.observe(event)
}

// ObserveGhost takes a final report vq-db made up for a stream whose end never
// came. Bus goroutine only.
func (s *Service) ObserveGhost(r model.StreamReport) {
	defer s.recoverPanic()
	s.hub.observeGhost(r)
}

func (s *Service) recoverPanic() {
	if p := recover(); p != nil {
		slog.Error("webhook dispatch panicked", "recover", p)
	}
}

// emit hands an event to every enabled subscription that chose its type and
// whose filter matches its call.
func (s *Service) emit(ev Event) {
	if !s.wants(ev.Type) {
		return
	}
	var data json.RawMessage
	id := ""
	for _, r := range *s.runners.Load() {
		sub := r.sub.Load()
		if !sub.Enabled || !hasType(sub.Events, ev.Type) || !sipfilter.Match(sub.Filter, ev.From, ev.To, ev.CallID) {
			continue
		}
		if ev.Type == CallAgentDetection && !r.wantsAgentDetection(ev, sub.MinScoreChange) {
			continue
		}
		if data == nil {
			b, err := json.Marshal(ev.Data)
			if err != nil {
				slog.Error("webhook payload", "type", ev.Type, "err", err)
				return
			}
			data, id = b, newID()
		}
		r.enqueue(item{id: id, typ: ev.Type, at: ev.At, data: data})
	}
}

func hasType(list []string, t string) bool {
	for _, e := range list {
		if e == t {
			return true
		}
	}
	return false
}

// newID is a random UUID (version 4).
func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// ----- the dashboard's side (api.Webhooks) ----- //

// EventTypes lists the event types a subscription can choose.
func (s *Service) EventTypes() []api.WebhookEventType { return EventTypes }

// Subscriptions returns a copy of the list in force, secrets included.
func (s *Service) Subscriptions() []api.WebhookSubscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]api.WebhookSubscription, len(s.list))
	for i, sub := range s.list {
		sub.Events = append([]string(nil), sub.Events...)
		sub.Filter = append([]string(nil), sub.Filter...)
		out[i] = sub
	}
	return out
}

// FromUI reports whether the list was saved on the dashboard.
func (s *Service) FromUI() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fromUI
}

// UIEditable reports webhooks.ui-settings.
func (s *Service) UIEditable() bool { return s.opts.UIEditable }

// Save validates and stores the list, then applies it. Subscriptions without
// an id get a new one.
func (s *Service) Save(list []api.WebhookSubscription) error {
	if len(list) > MaxSubscriptions {
		return fmt.Errorf("at most %d webhooks", MaxSubscriptions)
	}
	out := make([]api.WebhookSubscription, 0, len(list))
	for _, sub := range list {
		if sub.ID == "" {
			sub.ID = newID()[:8]
		}
		v, err := Validate(sub)
		if err != nil {
			return fmt.Errorf("%s: %w", sub.Name, err)
		}
		out = append(out, v)
	}
	js, err := json.Marshal(out)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		if _, err := s.db.Exec("INSERT OR REPLACE INTO rtpmon_property (name, value) VALUES (?, ?)", settingsProperty, string(js)); err != nil {
			return err
		}
	}
	s.fromUI = true
	s.apply(out)
	return nil
}

// Reset forgets the list saved on the dashboard: the config file's applies.
func (s *Service) Reset() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		if _, err := s.db.Exec("DELETE FROM rtpmon_property WHERE name = ?", settingsProperty); err != nil {
			return err
		}
	}
	s.fromUI = false
	s.apply(s.fileList())
	return nil
}

// Stats returns the delivery counters by subscription id.
func (s *Service) Stats() map[string]api.WebhookStats {
	out := map[string]api.WebhookStats{}
	for _, r := range *s.runners.Load() {
		out[r.sub.Load().ID] = r.snapshot()
	}
	return out
}

// Test POSTs a "ping" event to a subscription now, outside its queue.
func (s *Service) Test(ctx context.Context, id string) api.WebhookTestResult {
	for _, r := range *s.runners.Load() {
		sub := r.sub.Load()
		if sub.ID != id {
			continue
		}
		data, _ := json.Marshal(map[string]any{"message": "test event from vq-db", "events": sub.Events, "filter": sub.Filter})
		it := item{id: newID(), typ: Ping, at: s.now(), data: data}
		status, err, took := s.post(ctx, sub, it, s.body(it, sub.Name))
		res := api.WebhookTestResult{Status: status, DurationMs: took.Milliseconds()}
		if err != nil {
			res.Error = err.Error()
		}
		return res
	}
	return api.WebhookTestResult{Error: "no such webhook"}
}

// Close stops the workers; queued events are dropped.
func (s *Service) Close() {
	for _, r := range *s.runners.Load() {
		r.stop()
	}
	s.runners.Store(&[]*runner{})
}
