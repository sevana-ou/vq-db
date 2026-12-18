// Package config loads the shared vq-monitor.cfg (YAML) into a typed Config for
// vq-db. vq-db only needs a subset of the file (logging, the agent identity, the
// ZeroMQ ports, the dashboard block, and the database block). Unknown keys are
// ignored so the same file can stay shared with vq-core.
//
// This is a straight port of the Python vq_db/config.py; behavior (defaults,
// duration parsing, tolerant nested lookups) matches it exactly.
package config

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/sevana-ou/vq-db/internal/pvqa"
)

// Defaults mirror the C++ server_settings.h.
const (
	DefaultZeroMQPort        = 9125
	DefaultZeroMQControlPort = 9127
	DefaultDashboardPort     = 9126
)

// Config is the typed vq-db configuration.
type Config struct {
	// Bus
	ZeroMQPort        int
	ZeroMQControlPort int
	// How often to re-apply persisted track patterns to vq-core (recovers from a
	// vq-core restart under a running vq-db). 0 disables the periodic resync.
	TrackResyncIntervalS int
	// An active stream not seen (no interval report) for this long is treated as
	// a ghost and finalized into the DB. 0 disables the idle sweep.
	GhostStreamTimeoutS int

	// Agent identity
	AgentID   string
	AgentName string

	// Dashboard
	DashboardHost         string // bind address; 127.0.0.1 behind a reverse proxy
	DashboardPort         int
	DashboardRoot         string
	MaxStreams            int
	GoodMosThreshold      float64
	SilenceRatioThreshold float64
	// SevanaMos says whether the dashboard shows Sevana MOS (PVQA) figures:
	// "auto" (default: hide them when vq-core reports a build without PVQA),
	// "on" or "off".
	SevanaMos string
	// AdminPassword (dashboard.admin-password) guards the dashboard's admin
	// part (the Transcriber settings): a `vq-db --hash-password` hash, or the
	// password in clear text. Empty: that part is read-only.
	AdminPassword string
	// PvqaConfig is vq-core's pvqa.config: the pvqa.cfg whose detector
	// IntThresh values decide when a detector counts as triggered for an
	// interval (LoadDetectorThresholds). Empty keeps the legacy counting rule.
	PvqaConfig string

	// Database
	DBEngine         string
	DBConnection     string
	RecordsLifetimeS int
	AudioLifetimeS   int
	CSVPath          string
	// Bounded-retention options (opt-in; both default off). Useful especially
	// with an in-memory database (connection: "db=:memory:") to keep only recent
	// and/or SIP-selected calls in RAM without touching permanent storage.
	// RecordsLimit keeps at most N most-recent calls (0 = unlimited).
	RecordsLimit int
	// StoreSipFilter persists only calls whose SIP source/destination matches one
	// of these substrings (case-insensitive); empty = store every call.
	StoreSipFilter []string
	// Compact (database.compact, default true) keeps an SQLite file from
	// holding on to the space of deleted rows: a one-time VACUUM at startup
	// converts an older database to incremental auto-vacuum, and each cleanup
	// sweep then returns the freed pages to the filesystem.
	Compact bool

	// Alarms: the top-level `alarm:` list (see AlarmConfig).
	Alarms []AlarmConfig

	// Transcriber: the optional speech-to-text of stored audio (the top-level
	// `transcriber:` block). Off by default.
	Transcriber TranscriberConfig

	// Webhooks: the top-level `webhooks:` block (see WebhooksConfig).
	Webhooks WebhooksConfig

	// Support: the top-level `support:` block (see SupportConfig).
	Support SupportConfig
	// PublicURL (dashboard.public-url) is the dashboard's address as webhook
	// receivers reach it; payloads then link to the stream and call pages.
	PublicURL string
	// Indexing (dashboard.indexing) is what search engines may index:
	// "about" (default: only the public /ui/about capabilities page) or
	// "off" (nothing). Every other page and API answer always carries
	// X-Robots-Tag: noindex.
	Indexing string

	// Logging
	LogLevel   string
	LogFile    string
	LogConsole bool

	// Ops
	Pidfile string
}

// HasDatabase reports whether both a DB engine and connection are configured.
func (c *Config) HasDatabase() bool {
	return c.DBEngine != "" && c.DBConnection != ""
}

// defaults returns a Config populated with the same defaults as the Python
// VqDbConfig dataclass.
func defaults() Config {
	return Config{
		ZeroMQPort:            DefaultZeroMQPort,
		ZeroMQControlPort:     DefaultZeroMQControlPort,
		TrackResyncIntervalS:  60,
		GhostStreamTimeoutS:   120,
		DashboardHost:         "0.0.0.0",
		DashboardPort:         DefaultDashboardPort,
		MaxStreams:            50,
		GoodMosThreshold:      3.6,
		SilenceRatioThreshold: 0.8,
		SevanaMos:             "auto",
		Indexing:              "about",
		LogLevel:              "info",
		Transcriber: TranscriberConfig{
			URL:          DefaultTranscriberURL,
			TimeoutS:     300,
			MinDurationS: 1,
			MaxDurationS: 7200,
			ChunkS:       300,
			UISettings:   true,
		},
		Webhooks: WebhooksConfig{UISettings: true},
		Support: SupportConfig{
			Enabled:     true,
			URL:         DefaultSupportURL,
			MaxUploadMB: 200,
			TimeoutS:    1800,
		},
	}
}

// DefaultSupportURL is Sevana's support system (feedbackd), where the
// dashboard's "Send to support" uploads its bundles.
const DefaultSupportURL = "https://support.sevana.biz"

// SupportConfig is the `support:` block: the admin panel's "Send to support"
// packs the selected SIP calls and streams (reports, SIP messages and the
// decoded audio) into one zip and uploads it to Sevana's support system.
// Nothing is sent unless an admin does so; `support: false` removes the
// feature from the dashboard.
type SupportConfig struct {
	Enabled bool
	URL     string // the support system's base URL (POST <url>/api/v1/feedback)
	AppKey  string // X-App-Key; empty = the key built into vq-db
	// MaxUploadMB is the largest bundle sent (the support system's limit for
	// vq-db); a larger one can still be downloaded.
	MaxUploadMB int
	TimeoutS    int // one upload
}

// WebhooksConfig is the `webhooks:` block: HTTP endpoints vq-db POSTs call and
// stream events to (internal/webhook). The admin panel's Webhooks page may
// replace the list (see UISettings).
type WebhooksConfig struct {
	Subscriptions []WebhookConfig
	// UISettings (webhooks.ui-settings, default true) lets the admin panel
	// change the list; what it saves replaces the config file's until reset.
	UISettings bool
	QueueSize  int // events queued per subscription; 0 = the default (2000)
	TimeoutS   int // one request; 0 = the default (10 s)
}

// WebhookConfig is one entry of webhooks.subscriptions, as written; the
// webhook package validates it.
type WebhookConfig struct {
	Name           string
	URL            string
	Enabled        bool // default true
	Events         []string
	Filter         []string // empty = every call
	Secret         string
	Authorization  string
	MinScoreChange float64
}

// DefaultTranscriberURL is where vq-db sends audio when transcriber.url is not
// set: an OpenAI-compatible transcription endpoint on the same host (the
// Parakeet NIM's port, and vq-transcribe's default).
const DefaultTranscriberURL = "http://127.0.0.1:9000/v1/audio/transcriptions"

// TranscriberConfig is the `transcriber:` block: vq-db sends the decoded audio
// of finished streams to an external speech-to-text service (an
// OpenAI-compatible POST /v1/audio/transcriptions, e.g. NVIDIA Parakeet) and
// stores the text. Nothing is sent unless Enabled. The dashboard may override
// the service settings (see UISettings).
type TranscriberConfig struct {
	// Enabled: which calls are transcribed is the admin panel's filter (no
	// call until patterns are added there).
	Enabled  bool
	URL      string
	Model    string // sent as the `model` form field; empty = not sent
	Language string // sent as `language`; empty = the service's default
	APIKey   string // sent as "Authorization: Bearer ..."; empty = none
	TimeoutS int    // one request
	// Streams with less audio are not sent (stored as skipped); longer ones
	// are not sent either.
	MinDurationS int
	MaxDurationS int
	// Audio longer than this is sent in pieces, cut at a quiet moment.
	ChunkS int
	// UISettings (transcriber.ui-settings, default true) lets the admin
	// panel change enabled / url / model / language / api-key; what it saves
	// replaces this block until reset there.
	UISettings bool
}

var durationRe = regexp.MustCompile(`(?i)^\s*(\d+)\s*(ms|s|m|h|d)?\s*$`)

var unitSeconds = map[string]float64{
	"ms": 0.001, "s": 1, "m": 60, "h": 3600, "d": 86400,
}

// ParseDurationSeconds parses a duration like "7d" / "1h" / "10200ms" / "0s"
// into whole seconds. Empty / nil / unparseable -> 0. A bare number is seconds.
func ParseDurationSeconds(value any) int {
	switch v := value.(type) {
	case nil:
		return 0
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	m := durationRe.FindStringSubmatch(fmt.Sprintf("%v", value))
	if m == nil {
		return 0
	}
	qty, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	unit := strings.ToLower(m[2])
	if unit == "" {
		unit = "s"
	}
	return int(float64(qty) * unitSeconds[unit])
}

// nestedGet walks nested maps tolerating missing intermediate dicts / nil
// values, mirroring the Python _get helper.
func nestedGet(doc any, keys ...string) any {
	cur := doc
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		v, present := m[k]
		if !present || v == nil {
			return nil
		}
		cur = v
	}
	return cur
}

// asInt coerces a YAML scalar to int, following Python int(...) semantics for
// the value types yaml.v3 produces. Falls back to def on absence/failure.
func asInt(v any, def int) int {
	switch t := v.(type) {
	case nil:
		return def
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(t)); err == nil {
			return n
		}
	}
	return def
}

func asFloat(v any, def float64) float64 {
	switch t := v.(type) {
	case nil:
		return def
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case float64:
		return t
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(t), 64); err == nil {
			return f
		}
	}
	return def
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// sevanaMosMode normalises dashboard.sevana-mos to "auto", "on" or "off".
// YAML booleans and yes/no work too; anything else means "auto".
func sevanaMosMode(v any) string {
	switch strings.ToLower(strings.TrimSpace(asString(v))) {
	case "true", "yes", "on", "show":
		return "on"
	case "false", "no", "off", "hide":
		return "off"
	}
	return "auto"
}

// indexingMode normalises dashboard.indexing to "about" or "off". YAML
// booleans and no/none work too; anything else means "about".
func indexingMode(v any) string {
	switch strings.ToLower(strings.TrimSpace(asString(v))) {
	case "off", "false", "no", "none":
		return "off"
	}
	return "about"
}

func asBool(v any, def bool) bool {
	switch t := v.(type) {
	case nil:
		return def
	case bool:
		return t
	}
	return def
}

// asStringSlice coerces a YAML scalar or sequence into a []string, dropping
// empty entries. A bare scalar becomes a one-element slice.
func asStringSlice(v any) []string {
	switch t := v.(type) {
	case nil:
		return nil
	case string:
		if t == "" {
			return nil
		}
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s := asString(e); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// Load reads and parses a vq-monitor.cfg file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, yamlError(path, data, err)
	}
	return parse(doc), nil
}

// yamlError turns a YAML parse failure into a message a person can act on.
// The usual cause in hand-edited configs is a tab in the indentation, which
// YAML forbids and yaml.v3 reports only as "found character that cannot
// start any token". The scan runs only once parsing has failed, so a valid
// file with a tab inside a quoted value or block scalar is never rejected.
func yamlError(path string, data []byte, err error) error {
	if lines := tabIndentedLines(data); len(lines) > 0 {
		const maxShown = 10
		shown := lines
		more := ""
		if len(shown) > maxShown {
			shown = shown[:maxShown]
			more = fmt.Sprintf(" (and %d more)", len(lines)-maxShown)
		}
		nums := make([]string, len(shown))
		for i, n := range shown {
			nums[i] = strconv.Itoa(n)
		}
		word := "line"
		if len(lines) > 1 {
			word = "lines"
		}
		return fmt.Errorf("%s: tab character in indentation on %s %s%s; YAML allows only spaces for indentation, replace the tabs with spaces",
			path, word, strings.Join(nums, ", "), more)
	}
	return fmt.Errorf("%s: invalid YAML: %w", path, err)
}

// tabIndentedLines returns the 1-based numbers of the lines whose leading
// whitespace contains a tab. Blank lines are skipped; comment lines are not,
// yaml.v3 rejects a tab-indented comment too.
func tabIndentedLines(data []byte) []int {
	var out []int
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		rest := strings.TrimLeft(line, " \t")
		if rest == "" {
			continue
		}
		if strings.Contains(line[:len(line)-len(rest)], "\t") {
			out = append(out, i+1)
		}
	}
	return out
}

// LoadDetectorThresholds reads the Detector list of a pvqa.cfg and returns each
// detector's IntThresh and PVQA-Flag by name. Detectors without IntThresh are
// left out, so they keep the legacy counting rule.
func LoadDetectorThresholds(path string) (pvqa.Thresholds, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Detector []map[string]any `yaml:"Detector"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, yamlError(path, data, err)
	}
	out := pvqa.Thresholds{}
	for _, d := range doc.Detector {
		name := asString(d["Name"])
		v, ok := d["IntThresh"]
		if name == "" || !ok {
			continue
		}
		out[name] = pvqa.Detector{IntThresh: asFloat(v, 0), Flagged: pvqaFlag(d["PVQA-Flag"])}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: no detector IntThresh values found", path)
	}
	return out, nil
}

// pvqaFlag reads a PVQA-Flag value. PVQA requires it on every detector, and
// shipped configs use both yes/no (strings to yaml.v3) and true/false.
func pvqaFlag(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "yes", "true", "on", "1":
			return true
		}
	case int:
		return t != 0
	}
	return false
}

// parse builds a Config from a decoded YAML document (map[string]any tree).
func parse(doc any) *Config {
	cfg := defaults()

	cfg.ZeroMQPort = asInt(nestedGet(doc, "server", "zeromq-port"), DefaultZeroMQPort)
	cfg.ZeroMQControlPort = asInt(nestedGet(doc, "server", "zeromq-control-port"), DefaultZeroMQControlPort)
	cfg.TrackResyncIntervalS = asInt(nestedGet(doc, "server", "track-resync-interval"), cfg.TrackResyncIntervalS)
	if v := nestedGet(doc, "server", "ghost-stream-timeout"); v != nil {
		cfg.GhostStreamTimeoutS = ParseDurationSeconds(v)
	}

	cfg.AgentID = asString(nestedGet(doc, "server", "instance", "id"))
	cfg.AgentName = asString(nestedGet(doc, "server", "instance", "name"))
	cfg.Pidfile = asString(nestedGet(doc, "server", "pidfile-db"))

	if v := asString(nestedGet(doc, "dashboard", "host")); v != "" {
		cfg.DashboardHost = v
	}
	cfg.DashboardPort = asInt(nestedGet(doc, "dashboard", "port"), DefaultDashboardPort)
	cfg.DashboardRoot = asString(nestedGet(doc, "dashboard", "root"))
	cfg.MaxStreams = asInt(nestedGet(doc, "dashboard", "max-streams"), 50)
	cfg.GoodMosThreshold = asFloat(nestedGet(doc, "dashboard", "good-mos-threshold"), 3.6)
	cfg.SilenceRatioThreshold = asFloat(nestedGet(doc, "dashboard", "silence-ratio-threshold"), 0.8)
	cfg.SevanaMos = sevanaMosMode(nestedGet(doc, "dashboard", "sevana-mos"))
	cfg.AdminPassword = asString(nestedGet(doc, "dashboard", "admin-password"))
	cfg.PvqaConfig = asString(nestedGet(doc, "pvqa", "config"))

	cfg.DBEngine = asString(nestedGet(doc, "database", "engine"))
	cfg.DBConnection = asString(nestedGet(doc, "database", "connection"))
	cfg.RecordsLifetimeS = ParseDurationSeconds(nestedGet(doc, "database", "records-lifetime"))
	cfg.AudioLifetimeS = ParseDurationSeconds(nestedGet(doc, "database", "audio-lifetime"))
	cfg.CSVPath = asString(nestedGet(doc, "database", "csv"))
	cfg.RecordsLimit = asInt(nestedGet(doc, "database", "records-limit"), 0)
	cfg.StoreSipFilter = asStringSlice(nestedGet(doc, "database", "store-sip-filter"))
	cfg.Compact = asBool(nestedGet(doc, "database", "compact"), true)
	cfg.Alarms = parseAlarms(nestedGet(doc, "alarm"))
	parseTranscriber(&cfg.Transcriber, nestedGet(doc, "transcriber"))
	parseWebhooks(&cfg.Webhooks, nestedGet(doc, "webhooks"))
	parseSupport(&cfg.Support, nestedGet(doc, "support"))
	cfg.PublicURL = strings.TrimSpace(asString(nestedGet(doc, "dashboard", "public-url")))
	cfg.Indexing = indexingMode(nestedGet(doc, "dashboard", "indexing"))

	if v := nestedGet(doc, "logging", "level"); v != nil {
		cfg.LogLevel = asString(v)
	}
	cfg.LogFile = asString(nestedGet(doc, "logging", "db"))
	cfg.LogConsole = asBool(nestedGet(doc, "logging", "console"), false)

	return &cfg
}

// AlarmConfig is one entry of the top-level `alarm:` list, as written. The
// alarm package validates it and applies the defaults (internal/alarm.NewRule).
// name, counter, limit, interval and command are the keys the C++ vq-db
// documented; the others were added with the Go implementation.
type AlarmConfig struct {
	Name       string
	Counter    string
	Op         string  // "below" | "above"; empty = the counter's default
	Limit      float64 // HasLimit tells a missing limit from 0
	HasLimit   bool
	IntervalS  int // window the counter is measured over, and the repeat period
	MinSamples int
	Filter     string // stream (or call) filter expression, as on the dashboard
	Code       string // call_health: the warning code to count; empty = any
	// agent_calls / synthetic_streams: the score from which a call / stream is
	// counted; 0 = the counter's default
	Score   float64
	Command string
	Webhook string
	OnClear bool // also run the command when the alarm clears
}

// parseAlarms reads the `alarm:` list. Entries that are not mappings are
// skipped; validation happens in the alarm package.
func parseAlarms(v any) []AlarmConfig {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []AlarmConfig
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		a := AlarmConfig{
			Name:       asString(m["name"]),
			Counter:    strings.TrimSpace(asString(m["counter"])),
			Op:         strings.ToLower(strings.TrimSpace(asString(m["op"]))),
			IntervalS:  ParseDurationSeconds(m["interval"]),
			MinSamples: asInt(m["min-samples"], 0),
			Filter:     asString(m["filter"]),
			Code:       strings.TrimSpace(asString(m["code"])),
			Score:      asFloat(m["score"], 0),
			Command:    asString(m["command"]),
			Webhook:    strings.TrimSpace(asString(m["webhook"])),
			OnClear:    asBool(m["on-clear"], false),
		}
		if lv, ok := m["limit"]; ok && lv != nil {
			a.Limit, a.HasLimit = asFloat(lv, 0), true
		}
		out = append(out, a)
	}
	return out
}

// parseWebhooks reads the `webhooks:` block: a map with `subscriptions:`, or
// the list of subscriptions itself.
func parseWebhooks(w *WebhooksConfig, v any) {
	list := v
	if m, ok := v.(map[string]any); ok {
		w.UISettings = asBool(m["ui-settings"], true)
		w.QueueSize = asInt(m["queue"], 0)
		if raw, ok := m["timeout"]; ok && raw != nil {
			w.TimeoutS = ParseDurationSeconds(raw)
		}
		list = m["subscriptions"]
	}
	items, ok := list.([]any)
	if !ok {
		return
	}
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		w.Subscriptions = append(w.Subscriptions, WebhookConfig{
			Name:           strings.TrimSpace(asString(m["name"])),
			URL:            strings.TrimSpace(asString(m["url"])),
			Enabled:        asBool(m["enabled"], true),
			Events:         asStringSlice(m["events"]),
			Filter:         asStringSlice(m["filter"]),
			Secret:         asString(m["secret"]),
			Authorization:  asString(m["authorization"]),
			MinScoreChange: asFloat(m["min-score-change"], 0),
		})
	}
}

// parseTranscriber reads the `transcriber:` block over the defaults. A bare
// `transcriber: true` turns it on with the defaults.
func parseTranscriber(t *TranscriberConfig, v any) {
	if b, ok := v.(bool); ok {
		t.Enabled = b
		return
	}
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	t.Enabled = asBool(m["enabled"], false)
	if u := strings.TrimSpace(asString(m["url"])); u != "" {
		t.URL = u
	}
	t.Model = strings.TrimSpace(asString(m["model"]))
	t.Language = strings.TrimSpace(asString(m["language"]))
	t.APIKey = asString(m["api-key"])
	t.UISettings = asBool(m["ui-settings"], true)
	durations := []struct {
		key string
		dst *int
	}{{"timeout", &t.TimeoutS}, {"min-duration", &t.MinDurationS}, {"max-duration", &t.MaxDurationS}, {"chunk", &t.ChunkS}}
	for _, d := range durations {
		if raw, ok := m[d.key]; ok && raw != nil {
			if n := ParseDurationSeconds(raw); n > 0 {
				*d.dst = n
			}
		}
	}
}

// parseSupport reads the `support:` block over the defaults. A bare
// `support: false` turns the feature off.
func parseSupport(c *SupportConfig, v any) {
	if b, ok := v.(bool); ok {
		c.Enabled = b
		return
	}
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	c.Enabled = asBool(m["enabled"], true)
	if u := strings.TrimRight(strings.TrimSpace(asString(m["url"])), "/"); u != "" {
		c.URL = u
	}
	c.AppKey = strings.TrimSpace(asString(m["app-key"]))
	if n := asInt(m["max-upload-mb"], 0); n > 0 {
		c.MaxUploadMB = n
	}
	if raw, ok := m["timeout"]; ok && raw != nil {
		if n := ParseDurationSeconds(raw); n > 0 {
			c.TimeoutS = n
		}
	}
}
