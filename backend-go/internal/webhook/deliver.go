package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
)

// item is one event queued for one subscription.
type item struct {
	id   string
	typ  string
	at   int64
	seq  uint64
	data json.RawMessage
}

// envelope is the JSON body of every webhook request.
type envelope struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Seq          uint64          `json:"seq"`
	Time         string          `json:"time"`
	TimestampMs  int64           `json:"timestamp_ms"`
	Instance     instance        `json:"instance"`
	Subscription string          `json:"subscription"`
	Data         json.RawMessage `json:"data"`
}

type instance struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// runner delivers one subscription's events in order, from its own
// goroutine, so a slow receiver holds up only itself. A failed delivery is
// retried (holding back the events behind it, to keep their order) and then
// given up; a full queue drops new events. seq counts every event given to the
// subscription, so a receiver sees a gap for each one it did not get.
type runner struct {
	svc    *Service
	sub    atomic.Pointer[api.WebhookSubscription]
	queue  chan item
	seq    atomic.Uint64
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	// bus goroutine only: the scores last sent per call, for MinScoreChange
	lastScores map[string]map[string]float64

	mu    sync.Mutex
	stats api.WebhookStats
}

const recentAttempts = 50

func newRunner(svc *Service, sub api.WebhookSubscription) *runner {
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{svc: svc, queue: make(chan item, svc.opts.QueueSize), ctx: ctx, cancel: cancel,
		done: make(chan struct{}), lastScores: map[string]map[string]float64{}}
	r.sub.Store(&sub)
	go r.loop()
	return r
}

// stop ends the worker; queued events are dropped.
func (r *runner) stop() {
	r.cancel()
	<-r.done
}

// enqueue is called on the bus goroutine; it never blocks.
func (r *runner) enqueue(it item) {
	it.seq = r.seq.Add(1)
	select {
	case r.queue <- it:
	default:
		r.mu.Lock()
		r.stats.Dropped++
		n := r.stats.Dropped
		r.mu.Unlock()
		if n == 1 || n%1000 == 0 {
			slog.Warn("webhook queue full; events dropped", "webhook", r.sub.Load().Name, "dropped", n)
		}
	}
}

func (r *runner) loop() {
	defer close(r.done)
	defer func() {
		if p := recover(); p != nil {
			slog.Error("webhook worker panicked", "recover", p)
		}
	}()
	for {
		select {
		case <-r.ctx.Done():
			return
		case it := <-r.queue:
			r.deliver(it)
		}
	}
}

func (r *runner) deliver(it item) {
	sub := r.sub.Load()
	body := r.svc.body(it, sub.Name)
	backoff := r.svc.opts.Backoff
	for attempt := 1; ; attempt++ {
		sub = r.sub.Load() // the URL / secret in force now
		status, err, took := r.svc.post(r.ctx, sub, it, body)
		r.record(it, attempt, status, err, took)
		if err == nil {
			return
		}
		if r.ctx.Err() != nil {
			return // stopped: the subscription went away, or vq-db is shutting down
		}
		if attempt > len(backoff) {
			r.mu.Lock()
			r.stats.Failed++
			r.mu.Unlock()
			slog.Warn("webhook delivery failed", "webhook", sub.Name, "type", it.typ, "seq", it.seq, "attempts", attempt, "err", err)
			return
		}
		select {
		case <-r.ctx.Done():
			return
		case <-time.After(backoff[attempt-1]):
		}
	}
}

func (r *runner) record(it item, attempt, status int, err error, took time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.svc.now()
	a := api.WebhookAttempt{AtMs: now, Type: it.typ, Seq: it.seq, Attempt: attempt, Status: status, DurationMs: took.Milliseconds()}
	r.stats.LastStatus = status
	if attempt > 1 {
		r.stats.Retries++
	}
	if err != nil {
		a.Error = err.Error()
		r.stats.LastError = a.Error
		r.stats.LastFailMs = now
	} else {
		r.stats.Delivered++
		r.stats.LastOkMs = now
	}
	r.stats.Recent = append([]api.WebhookAttempt{a}, r.stats.Recent...)
	if len(r.stats.Recent) > recentAttempts {
		r.stats.Recent = r.stats.Recent[:recentAttempts]
	}
}

func (r *runner) snapshot() api.WebhookStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.stats
	s.Recent = append([]api.WebhookAttempt(nil), s.Recent...)
	s.Queued = len(r.queue)
	return s
}

// wantsAgentDetection applies MinScoreChange to a call.agent_detection event
// (bus goroutine).
func (r *runner) wantsAgentDetection(ev Event, min float64) bool {
	last, seen := r.lastScores[ev.CallID]
	if ev.final {
		delete(r.lastScores, ev.CallID)
		return true
	}
	send := !seen || min <= 0 || len(last) != len(ev.scores)
	if !send {
		for k, v := range ev.scores {
			old, ok := last[k]
			if !ok || abs(v-old) >= min-1e-9 {
				send = true
				break
			}
		}
	}
	if send {
		if len(r.lastScores) > maxEntries/10 {
			r.lastScores = map[string]map[string]float64{}
		}
		r.lastScores[ev.CallID] = ev.scores
	}
	return send
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// body wraps an event for a subscription.
func (s *Service) body(it item, subName string) []byte {
	at := time.UnixMilli(it.at).UTC()
	b, _ := json.Marshal(envelope{ID: it.id, Type: it.typ, Seq: it.seq, Time: at.Format(time.RFC3339Nano),
		TimestampMs: it.at, Instance: s.instance, Subscription: subName, Data: it.data})
	return b
}

// Sign returns the X-VQ-Signature value of a body: t=<unix seconds>,
// v1=<hex HMAC-SHA256 of "<t>.<body>" with the subscription's secret>.
func Sign(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	t := strconv.FormatInt(ts, 10)
	mac.Write([]byte(t))
	mac.Write([]byte("."))
	mac.Write(body)
	return "t=" + t + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

// post sends one request. Any answer but 2xx is a failure; redirects are not
// followed.
func (s *Service) post(ctx context.Context, sub *api.WebhookSubscription, it item, body []byte) (int, error, time.Duration) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err, time.Since(start)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", s.opts.UserAgent)
	req.Header.Set("X-VQ-Event", it.typ)
	req.Header.Set("X-VQ-Delivery", it.id)
	if sub.Secret != "" {
		req.Header.Set("X-VQ-Signature", Sign(sub.Secret, time.Now().Unix(), body))
	}
	if sub.Authorization != "" {
		req.Header.Set("Authorization", sub.Authorization)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err, time.Since(start)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode), time.Since(start)
	}
	return resp.StatusCode, nil, time.Since(start)
}
