package api

import "context"

// WebhookSubscription is one webhook of the admin panel's Webhooks page: where
// vq-db POSTs the call and stream events the subscriber chose
// (internal/webhook; docs/vq_db_api.md "Webhooks"). Secret and Authorization
// never go back to a browser.
type WebhookSubscription struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	URL     string   `json:"url"`
	Enabled bool     `json:"enabled"`
	Events  []string `json:"events"`
	// Filter: the calls whose events are sent, like the transcription filter
	// (substring of caller / callee / Call-ID, "*" = every call, also streams
	// without SIP).
	Filter []string `json:"filter"`
	// Secret signs each request (X-VQ-Signature, HMAC-SHA256); empty = unsigned.
	Secret string `json:"secret,omitempty"`
	// Authorization is sent as the Authorization header; empty = none.
	Authorization string `json:"authorization,omitempty"`
	// MinScoreChange: call.agent_detection is sent only when a party's score
	// moved at least this much since the last one sent to this webhook (or its
	// score appeared or went away); 0 = on every change. The final one is
	// always sent.
	MinScoreChange float64 `json:"min_score_change,omitempty"`
}

// WebhookEventType describes one event type for the admin panel.
type WebhookEventType struct {
	Type        string
	Group       string // "call" or "stream"
	Description string
	HighVolume  bool
}

// WebhookAttempt is one delivery attempt, for the admin panel's log.
type WebhookAttempt struct {
	AtMs       int64
	Type       string
	Seq        uint64
	Attempt    int
	Status     int // HTTP status; 0 when no answer came
	Error      string
	DurationMs int64
}

// WebhookStats is a webhook's delivery counters since vq-db started.
type WebhookStats struct {
	Delivered  uint64
	Failed     uint64 // events given up after the retries
	Dropped    uint64 // events dropped because the queue was full
	Retries    uint64
	Queued     int
	LastStatus int
	LastError  string
	LastOkMs   int64
	LastFailMs int64
	Recent     []WebhookAttempt // newest first
}

// WebhookTestResult is the answer to a test (ping) delivery.
type WebhookTestResult struct {
	Status     int
	Error      string
	DurationMs int64
}

// Webhooks is the webhook service as the dashboard sees it (a
// *webhook.Service). Always set in the daemon; nil in tests that do not need
// it.
type Webhooks interface {
	// EventTypes lists the event types a subscription can choose.
	EventTypes() []WebhookEventType
	// Subscriptions returns the subscriptions in force, secrets included:
	// never send those to a browser.
	Subscriptions() []WebhookSubscription
	// Save validates the list, stores it (it then replaces the config file's
	// `webhooks:` list) and applies it.
	Save([]WebhookSubscription) error
	// Reset drops the list saved on the dashboard: the config file's apply.
	Reset() error
	// FromUI reports whether the list in force was saved on the dashboard.
	FromUI() bool
	// UIEditable reports whether the dashboard may change the list
	// (webhooks.ui-settings).
	UIEditable() bool
	// Stats returns the delivery counters by subscription id.
	Stats() map[string]WebhookStats
	// Test POSTs a "ping" event to the subscription now.
	Test(ctx context.Context, id string) WebhookTestResult
}
