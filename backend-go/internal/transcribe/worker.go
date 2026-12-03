package transcribe

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
)

// Rate is the sample rate audio is sent at: what Parakeet (and most speech
// models) expect.
const Rate = 16000

// silencePeak: audio whose loudest sample stays under this is digital
// silence (comfort noise, a muted party) and is not sent.
const silencePeak = 100

// queueSize bounds the streams waiting; a stream finishing while it is full is
// not transcribed (logged).
const queueSize = 1024

// Options tune a Worker. Where audio goes is in api.TranscriberSettings,
// which can change while the worker runs.
type Options struct {
	MinDuration time.Duration // less audio is stored as skipped
	MaxDuration time.Duration // more audio is stored as skipped
	Chunk       time.Duration // longer audio is sent in pieces of about this length
	// Settle is how long after a stream's final report its transcription
	// starts, so its last audio chunk is stored first.
	Settle time.Duration
	// Retries of a stream while the service is unreachable or failing, with
	// a growing pause from RetryPause on, before it is stored as an error.
	Retries    int
	RetryPause time.Duration
	// Timeout of one request.
	Timeout time.Duration
	// NewClient builds the client for a set of settings; nil = NewClient.
	NewClient func(api.TranscriberSettings) Transcriber
	// UIEditable lets the dashboard change the settings.
	UIEditable bool
}

// Transcriber is the service the audio goes to (a *Client).
type Transcriber interface {
	Transcribe(ctx context.Context, wav []byte) (Result, error)
}

type item struct {
	id  int64
	due time.Time
}

// Worker transcribes streams one at a time from a queue fed by the writer
// (NoteFinal, on each stored final report) and by the dashboard (Enqueue). It
// writes only rtpmon_transcripts, through its own statements: never through
// the ingest db.Writer, whose single owner is the bus goroutine.
type Worker struct {
	db  *sql.DB
	opt Options
	now func() time.Time

	// settings in force, the config file's, and the client built for them
	smu      sync.Mutex
	settings api.TranscriberSettings
	file     api.TranscriberSettings
	client   Transcriber
	patterns []string // the transcription filter (filter.go)

	queue  chan item
	mu     sync.Mutex
	queued map[int64]bool

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// NewWorker builds a Worker with the config file's settings (file); settings
// saved on the dashboard earlier, in rtpmon_property, take their place. Start
// runs it.
func NewWorker(db *sql.DB, file api.TranscriberSettings, opt Options) *Worker {
	if opt.Chunk <= 0 {
		opt.Chunk = 5 * time.Minute
	}
	if opt.RetryPause <= 0 {
		opt.RetryPause = 5 * time.Second
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 5 * time.Minute
	}
	if opt.NewClient == nil {
		timeout := opt.Timeout
		opt.NewClient = func(s api.TranscriberSettings) Transcriber {
			return NewClient(s.URL, s.Model, s.Language, s.APIKey, timeout)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &Worker{
		db: db, opt: opt, now: time.Now, file: normalize(file),
		queue: make(chan item, queueSize), queued: map[int64]bool{},
		ctx: ctx, cancel: cancel, done: make(chan struct{}),
	}
	s := w.file
	saved, ok, err := loadSettings(db)
	if err != nil {
		slog.Error("transcriber settings saved on the dashboard not read; using the config file's", "err", err)
	} else if ok {
		s = saved
	}
	w.apply(s)
	if w.patterns, err = loadPatterns(db); err != nil {
		slog.Error("transcription filter not read: no call is transcribed until it is set again", "err", err)
		w.patterns = []string{}
	}
	slog.Info("transcription filter", "patterns", w.patterns)
	return w
}

// settingsProperty is the rtpmon_property row holding the dashboard's settings.
const settingsProperty = "transcriber.settings"

func normalize(s api.TranscriberSettings) api.TranscriberSettings {
	s.URL = strings.TrimSpace(s.URL)
	s.Model = strings.TrimSpace(s.Model)
	s.Language = strings.TrimSpace(s.Language)
	s.APIKey = strings.TrimSpace(s.APIKey)
	return s
}

func loadSettings(db *sql.DB) (api.TranscriberSettings, bool, error) {
	var s api.TranscriberSettings
	if db == nil {
		return s, false, nil
	}
	var value string
	err := db.QueryRow("SELECT value FROM rtpmon_property WHERE name = ?", settingsProperty).Scan(&value)
	if err == sql.ErrNoRows {
		return s, false, nil
	}
	if err != nil {
		return s, false, err
	}
	if err := json.Unmarshal([]byte(value), &s); err != nil {
		return s, false, err
	}
	s = normalize(s)
	s.FromUI = true
	return s, true, nil
}

// apply puts settings in force with a new client (which also forgets that an
// earlier service refused verbose_json).
func (w *Worker) apply(s api.TranscriberSettings) {
	client := w.opt.NewClient(s)
	w.smu.Lock()
	w.settings, w.client = s, client
	w.smu.Unlock()
	state := "disabled"
	if s.Enabled {
		state = "enabled"
	}
	source := "config file"
	if s.FromUI {
		source = "dashboard"
	}
	slog.Info("transcriber "+state, "settings_from", source, "url", s.URL, "model", s.Model,
		"language", s.Language, "api_key", s.APIKey != "")
}

// Settings returns the settings in force (API key included).
func (w *Worker) Settings() api.TranscriberSettings {
	w.smu.Lock()
	defer w.smu.Unlock()
	return w.settings
}

func (w *Worker) current() (api.TranscriberSettings, Transcriber) {
	w.smu.Lock()
	defer w.smu.Unlock()
	return w.settings, w.client
}

// Enabled reports whether streams are transcribed.
func (w *Worker) Enabled() bool { return w.Settings().Enabled }

// UIEditable reports whether the dashboard may change the settings.
func (w *Worker) UIEditable() bool { return w.opt.UIEditable }

// ErrLocked is returned for a settings change while transcriber.ui-settings
// is off.
var ErrLocked = errors.New("the transcriber settings are locked in the config file (transcriber.ui-settings: false)")

// SaveSettings stores settings made on the dashboard and applies them.
func (w *Worker) SaveSettings(s api.TranscriberSettings) error {
	if !w.opt.UIEditable {
		return ErrLocked
	}
	s = normalize(s)
	if err := ValidateURL(s.URL); err != nil && (s.Enabled || s.URL != "") {
		return err
	}
	js, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if _, err := w.db.Exec("INSERT OR REPLACE INTO rtpmon_property (name, value) VALUES (?, ?)", settingsProperty, string(js)); err != nil {
		return err
	}
	s.FromUI = true
	w.apply(s)
	return nil
}

// ResetSettings forgets the dashboard's settings: the config file's apply.
func (w *Worker) ResetSettings() error {
	if !w.opt.UIEditable {
		return ErrLocked
	}
	if _, err := w.db.Exec("DELETE FROM rtpmon_property WHERE name = ?", settingsProperty); err != nil {
		return err
	}
	w.apply(w.file)
	return nil
}

// ValidateURL checks a transcription endpoint URL: http(s) with a host.
func ValidateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("the URL must be http:// or https:// with a host, e.g. https://api.openai.com/v1/audio/transcriptions")
	}
	return nil
}

// Test sends one second of a quiet tone with the settings in force and
// returns what the service heard (usually nothing).
func (w *Worker) Test(ctx context.Context) (string, error) {
	_, client := w.current()
	pcm := make([]int16, Rate)
	for i := range pcm {
		pcm[i] = int16(800 * math.Sin(float64(i)*2*math.Pi*440/Rate))
	}
	res, err := client.Transcribe(ctx, api.EncodeWav(pcm, Rate))
	return res.Text, err
}

// NoteFinal queues a stream whose final report was just stored, when the
// transcriber is on and the stream's call matches the filter (its SIP peers
// and Call-ID as the final report carries them). Called on the ingest
// goroutine: never blocks.
func (w *Worker) NoteFinal(streamID int64, caller, callee, callID string) {
	w.smu.Lock()
	on, match := w.settings.Enabled, MatchPatterns(w.patterns, caller, callee, callID)
	w.smu.Unlock()
	if on && match {
		w.add(streamID, w.now().Add(w.opt.Settle))
	}
}

// Patterns returns the transcription filter.
func (w *Worker) Patterns() []string {
	w.smu.Lock()
	defer w.smu.Unlock()
	return append([]string{}, w.patterns...)
}

// setPatterns stores a new filter and puts it in force.
func (w *Worker) setPatterns(change func([]string) []string) error {
	w.smu.Lock()
	defer w.smu.Unlock()
	next := change(w.patterns)
	if err := savePatterns(w.db, next); err != nil {
		return err
	}
	w.patterns = next
	slog.Info("transcription filter changed", "patterns", next)
	return nil
}

// AddPatterns adds patterns to the filter ("*" = every call).
func (w *Worker) AddPatterns(ps []string) error {
	return w.setPatterns(func(cur []string) []string { return addPatterns(cur, ps) })
}

// RemovePattern removes a pattern from the filter.
func (w *Worker) RemovePattern(p string) error {
	p = NormalizePattern(p)
	return w.setPatterns(func(cur []string) []string {
		out := []string{}
		for _, q := range cur {
			if q != p {
				out = append(out, q)
			}
		}
		return out
	})
}

// ClearPatterns empties the filter: no call is transcribed on its own.
func (w *Worker) ClearPatterns() error {
	return w.setPatterns(func([]string) []string { return []string{} })
}

// Enqueue queues streams at once (the dashboard's Transcribe button); returns
// how many were queued. A stream already queued is not queued twice. Nothing
// is queued while the transcriber is disabled.
func (w *Worker) Enqueue(ids []int64) int {
	if !w.Enabled() {
		return 0
	}
	n := 0
	for _, id := range ids {
		if w.add(id, w.now()) {
			n++
		}
	}
	return n
}

// Queued reports whether a stream waits for, or is in, transcription.
func (w *Worker) Queued(id int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.queued[id]
}

func (w *Worker) add(id int64, due time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.queued[id] {
		return false
	}
	select {
	case w.queue <- item{id: id, due: due}:
		w.queued[id] = true
		return true
	default:
		slog.Warn("transcriber queue full: stream not transcribed", "stream", id, "queued", len(w.queue))
		return false
	}
}

// Start runs the worker until Stop.
func (w *Worker) Start() {
	go func() {
		defer close(w.done)
		for {
			select {
			case <-w.ctx.Done():
				return
			case it := <-w.queue:
				if !w.sleep(it.due.Sub(w.now())) {
					return
				}
				w.run(it.id)
				w.mu.Lock()
				delete(w.queued, it.id)
				w.mu.Unlock()
			}
		}
	}()
}

// Stop ends the worker, abandoning a request in flight.
func (w *Worker) Stop() {
	w.cancel()
	<-w.done
}

// sleep waits d; false when the worker is stopped meanwhile.
func (w *Worker) sleep(d time.Duration) bool {
	if d <= 0 {
		return w.ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-w.ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (w *Worker) run(id int64) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("transcription panicked", "stream", id, "recover", r)
		}
	}()
	if !w.Enabled() {
		return // turned off while the stream waited
	}
	started := time.Now()
	tr, err := w.transcribe(id)
	if err != nil {
		if w.ctx.Err() == nil {
			slog.Error("transcription failed", "stream", id, "err", err)
		}
		return
	}
	if tr == nil {
		return // no audio: nothing stored
	}
	if err := w.save(id, tr); err != nil {
		slog.Error("transcript not stored", "stream", id, "err", err)
		return
	}
	slog.Debug("stream transcribed", "stream", id, "status", tr.Status, "audio_s", tr.DurationMs/1000,
		"chars", len(tr.Text), "took", time.Since(started).Round(time.Millisecond))
}

// transcribe builds a stream's transcript; nil (and no error) when the stream
// has no stored audio. An error means nothing should be stored.
func (w *Worker) transcribe(id int64) (*api.Transcript, error) {
	chunks, err := api.GetStreamAudioByID(w.db, id)
	if err != nil {
		return nil, err
	}
	pcm, startMs, ok := api.StreamPCM(chunks, Rate)
	if !ok {
		return nil, nil
	}
	settings, client := w.current()
	dur := time.Duration(len(pcm)) * time.Second / Rate
	tr := &api.Transcript{StreamDBID: id, StartMs: startMs, DurationMs: dur.Milliseconds(), Model: settings.Model,
		Segments: []api.TranscriptSegment{}}
	switch {
	case dur < w.opt.MinDuration:
		tr.Status, tr.Error = api.TranscriptSkipped, fmt.Sprintf("audio shorter than %s", w.opt.MinDuration)
		return tr, nil
	case w.opt.MaxDuration > 0 && dur > w.opt.MaxDuration:
		tr.Status, tr.Error = api.TranscriptSkipped, fmt.Sprintf("audio longer than %s", w.opt.MaxDuration)
		return tr, nil
	case peak(pcm) < silencePeak:
		tr.Status = api.TranscriptSilent
		return tr, nil
	}

	var texts []string
	bounds := splitPoints(pcm, Rate, int(w.opt.Chunk.Seconds()*Rate))
	from := 0
	for _, to := range bounds {
		res, err := w.send(client, api.EncodeWav(pcm[from:to], Rate))
		if err != nil {
			if w.ctx.Err() != nil {
				return nil, err
			}
			tr.Status, tr.Error, tr.Text, tr.Segments = api.TranscriptError, err.Error(), "", []api.TranscriptSegment{}
			return tr, nil
		}
		offsetMs := int64(from) * 1000 / Rate
		pieceMs := int64(to-from) * 1000 / Rate
		if res.Text != "" {
			texts = append(texts, res.Text)
		}
		if tr.Language == "" {
			tr.Language = res.Language
		}
		if len(res.Segments) == 0 && res.Text != "" {
			// a service without timestamps: the piece is one segment
			res.Segments = []Segment{{Start: 0, End: float64(pieceMs) / 1000, Text: res.Text}}
		}
		for _, s := range res.Segments {
			text := strings.TrimSpace(s.Text)
			if text == "" {
				continue
			}
			tr.Segments = append(tr.Segments, api.TranscriptSegment{
				StartMs: offsetMs + int64(math.Round(s.Start*1000)),
				EndMs:   offsetMs + int64(math.Round(s.End*1000)),
				Text:    text,
			})
		}
		from = to
	}
	tr.Status, tr.Text = api.TranscriptDone, strings.Join(texts, " ")
	return tr, nil
}

// send transcribes one piece, retrying while the service is unreachable or
// failing.
func (w *Worker) send(client Transcriber, wav []byte) (Result, error) {
	pause := w.opt.RetryPause
	for attempt := 0; ; attempt++ {
		res, err := client.Transcribe(w.ctx, wav)
		if err == nil || !Transient(err) || attempt >= w.opt.Retries || w.ctx.Err() != nil {
			return res, err
		}
		slog.Warn("transcription service unavailable, will retry", "err", err, "in", pause)
		if !w.sleep(pause) {
			return res, w.ctx.Err()
		}
		pause = min(pause*3, 5*time.Minute)
	}
}

// save stores a transcript, replacing an earlier one; not when the stream was
// deleted meanwhile (cleanup, records-limit).
func (w *Worker) save(id int64, tr *api.Transcript) error {
	segments, err := json.Marshal(tr.Segments)
	if err != nil {
		return err
	}
	_, err = w.db.Exec(`INSERT OR REPLACE INTO rtpmon_transcripts
		(stream_id, created_ts, status, start_ms, duration_ms, language, model, text, segments, error)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM rtpmon_streams WHERE stream_id = ?)`,
		id, w.now().UnixMilli(), tr.Status, tr.StartMs, tr.DurationMs, tr.Language, tr.Model, tr.Text, string(segments), tr.Error, id)
	return err
}

func peak(pcm []int16) int {
	p := 0
	for _, v := range pcm {
		a := int(v)
		if a < 0 {
			a = -a
		}
		p = max(p, a)
	}
	return p
}

// splitPoints returns the ends of the pieces audio is sent in: pieces of at
// most maxLen samples, each cut at the quietest 100 ms of the 5 s before its
// limit (never in its first half; the later one of equally quiet moments), so
// a word is rarely cut in two. The last end is len(pcm).
func splitPoints(pcm []int16, rate, maxLen int) []int {
	n := len(pcm)
	if maxLen <= 0 || n <= maxLen {
		return []int{n}
	}
	frame := rate / 10
	var out []int
	start := 0
	for n-start > maxLen {
		limit := start + maxLen
		cut := limit
		best := math.MaxFloat64
		for p := max(start+maxLen/2, limit-5*rate); p+frame <= limit; p += max(frame/2, 1) {
			var e float64
			for _, v := range pcm[p : p+frame] {
				e += float64(v) * float64(v)
			}
			if e <= best {
				best, cut = e, p+frame/2
			}
		}
		out = append(out, cut)
		start = cut
	}
	return append(out, n)
}
