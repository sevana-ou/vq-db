package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

// Transcripts: the speech-to-text of a stream's stored audio, written by
// internal/transcribe into rtpmon_transcripts and read here for the API and
// the dashboard.

// TranscriberSettings is where and how audio is sent for transcription: the
// config file's `transcriber:` block, unless an admin saved others on the
// dashboard (FromUI). Any OpenAI-compatible /v1/audio/transcriptions works:
// OpenAI, vq-transcribe (Parakeet), the Parakeet NIM, Groq, ...
type TranscriberSettings struct {
	Enabled  bool   `json:"enabled"`
	URL      string `json:"url"`
	Model    string `json:"model"`
	Language string `json:"language"`
	APIKey   string `json:"api_key"`
	FromUI   bool   `json:"-"`
}

// Transcriber is the transcription worker as the API and the dashboard see
// it (a *transcribe.Worker). Always set in the daemon, also while disabled, so
// the dashboard can turn it on; nil in tests that do not need it.
type Transcriber interface {
	// Enabled reports whether streams are transcribed at all.
	Enabled() bool
	// Enqueue asks for the given db stream ids to be transcribed (again),
	// whatever the filter; returns how many were queued (none while disabled).
	Enqueue(streamIDs []int64) int
	// Patterns returns the transcription filter (normalized; "*" = all calls).
	Patterns() []string
	// AddPatterns, RemovePattern and ClearPatterns change the filter and store it.
	AddPatterns(patterns []string) error
	RemovePattern(pattern string) error
	ClearPatterns() error
	// Queued reports whether a stream is waiting for, or in, transcription.
	Queued(streamID int64) bool
	// Settings returns the settings in force, API key included: never send
	// the key to a browser.
	Settings() TranscriberSettings
	// SaveSettings stores settings made on the dashboard and applies them.
	SaveSettings(TranscriberSettings) error
	// ResetSettings drops the dashboard's settings: the config file's apply.
	ResetSettings() error
	// Test sends a second of audio with the settings in force and returns
	// what came back.
	Test(ctx context.Context) (string, error)
	// UIEditable reports whether the dashboard may change the settings
	// (transcriber.ui-settings).
	UIEditable() bool
}

// transcriberOn reports whether streams are being transcribed.
func (a *App) transcriberOn() bool {
	return a.deps.Transcriber != nil && a.deps.Transcriber.Enabled()
}

// TranscriptSegment is a piece of a transcript, timed in ms from the
// transcript's StartMs.
type TranscriptSegment struct {
	StartMs int64  `json:"start_ms"`
	EndMs   int64  `json:"end_ms"`
	Text    string `json:"text"`
}

// Transcript statuses.
const (
	TranscriptDone    = "done"    // Text holds what was said (may be empty)
	TranscriptSilent  = "silent"  // the audio is digital silence; not sent
	TranscriptSkipped = "skipped" // too short or too long to send; Error says which
	TranscriptError   = "error"   // the service refused it or stayed unreachable
)

// Transcript is one stream's stored transcript.
type Transcript struct {
	StreamDBID  int64
	LinkID      string
	Source      string // ip:port of the sender
	Destination string
	Status      string
	CreatedMs   int64 // when it was transcribed (wall clock)
	StartMs     int64 // capture time the audio starts at
	DurationMs  int64
	Language    string
	Model       string
	Text        string
	Error       string
	Segments    []TranscriptSegment
}

const transcriptColumns = "rtpmon_transcripts.stream_id as stream_id, rtpmon_streams.link_id as link_id," +
	" rtpmon_streams.src_ip as src_ip, rtpmon_streams.src_port as src_port," +
	" rtpmon_streams.dst_ip as dst_ip, rtpmon_streams.dst_port as dst_port," +
	" rtpmon_transcripts.created_ts as created_ts, status, start_ms, duration_ms, language, model, text, segments, error" +
	" from rtpmon_transcripts inner join rtpmon_streams on rtpmon_streams.stream_id = rtpmon_transcripts.stream_id"

func transcriptFromRow(r Row) Transcript {
	t := Transcript{
		StreamDBID:  getI64(r, "stream_id"),
		LinkID:      getStr(r, "link_id"),
		Source:      endpoint(getStr(r, "src_ip"), r["src_port"]),
		Destination: endpoint(getStr(r, "dst_ip"), r["dst_port"]),
		Status:      getStr(r, "status"),
		CreatedMs:   getI64(r, "created_ts"),
		StartMs:     getI64(r, "start_ms"),
		DurationMs:  getI64(r, "duration_ms"),
		Language:    getStr(r, "language"),
		Model:       getStr(r, "model"),
		Text:        getStr(r, "text"),
		Error:       getStr(r, "error"),
	}
	if err := json.Unmarshal([]byte(getStr(r, "segments")), &t.Segments); err != nil || t.Segments == nil {
		t.Segments = []TranscriptSegment{}
	}
	return t
}

// GetTranscripts returns the transcript of each given stream (link id) that
// has one; for a link id stored as several stream rows, the latest row's.
func GetTranscripts(db *sql.DB, linkIDs []string) (map[string]Transcript, error) {
	out := map[string]Transcript{}
	if len(linkIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(linkIDs))
	for i, id := range linkIDs {
		args[i] = id
	}
	rows, err := queryRows(db, "select "+transcriptColumns+
		" where rtpmon_streams.link_id in (?"+strings.Repeat(",?", len(linkIDs)-1)+")"+
		" order by rtpmon_transcripts.stream_id", args...)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		t := transcriptFromRow(r)
		out[t.LinkID] = t
	}
	return out, nil
}

// GetCallTranscripts returns the transcripts of a SIP call's streams, in the
// order their audio starts.
func GetCallTranscripts(db *sql.DB, callID string) ([]Transcript, error) {
	rows, err := queryRows(db, "select "+transcriptColumns+
		" where rtpmon_streams.sip_callid = ? order by start_ms, rtpmon_transcripts.stream_id", callID)
	if err != nil {
		return nil, err
	}
	out := make([]Transcript, 0, len(rows))
	for _, r := range rows {
		out = append(out, transcriptFromRow(r))
	}
	return out, nil
}

// StreamAudioIDs returns, per link id, the db stream ids that have stored
// audio: what can be transcribed.
func StreamAudioIDs(db *sql.DB, linkIDs []string) (map[string][]int64, error) {
	out := map[string][]int64{}
	if len(linkIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(linkIDs))
	for i, id := range linkIDs {
		args[i] = id
	}
	return audioIDs(db, "rtpmon_streams.link_id in (?"+strings.Repeat(",?", len(linkIDs)-1)+")", args...)
}

// CallAudioIDs is StreamAudioIDs for the streams of a SIP call (those the call
// recording mixes).
func CallAudioIDs(db *sql.DB, callID string) (map[string][]int64, error) {
	return audioIDs(db, "rtpmon_streams.sip_callid = ?", callID)
}

func audioIDs(db *sql.DB, where string, args ...any) (map[string][]int64, error) {
	out := map[string][]int64{}
	rows, err := queryRows(db, "select rtpmon_streams.link_id as link_id, rtpmon_streams.stream_id as stream_id"+
		" from rtpmon_streams where "+where+
		" and exists (select 1 from rtpmon_audio where rtpmon_audio.stream_id = rtpmon_streams.stream_id)"+
		" order by rtpmon_streams.stream_id", args...)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		link := getStr(r, "link_id")
		out[link] = append(out[link], getI64(r, "stream_id"))
	}
	return out, nil
}

// GetStreamAudioByID returns one stream row's stored audio chunks, in capture
// order.
func GetStreamAudioByID(db *sql.DB, streamID int64) ([]AudioChunk, error) {
	rows, err := db.Query("select start_timestamp, end_timestamp, audio_wav from rtpmon_audio"+
		" where stream_id = ? order by end_timestamp, id", streamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AudioChunk
	for rows.Next() {
		var start, end int64
		var encoded sql.NullString
		if err := rows.Scan(&start, &end, &encoded); err != nil {
			return nil, err
		}
		wav, err := base64.StdEncoding.DecodeString(encoded.String)
		if err != nil || len(wav) == 0 {
			continue
		}
		out = append(out, AudioChunk{StartMs: start, EndMs: end, Wav: wav})
	}
	return out, rows.Err()
}

// TranscriptToJSON shapes a transcript for the API.
func TranscriptToJSON(t Transcript) map[string]any {
	return map[string]any{
		"stream_id":   t.LinkID,
		"source":      t.Source,
		"destination": t.Destination,
		"status":      t.Status,
		"created_ms":  t.CreatedMs,
		"start_ms":    t.StartMs,
		"duration_ms": t.DurationMs,
		"language":    t.Language,
		"model":       t.Model,
		"text":        t.Text,
		"error":       t.Error,
		"segments":    t.Segments,
	}
}

// queued reports whether any of the given db stream ids waits for transcription.
func (a *App) queued(ids []int64) bool {
	if a.deps.Transcriber == nil {
		return false
	}
	for _, id := range ids {
		if a.deps.Transcriber.Queued(id) {
			return true
		}
	}
	return false
}

// transcript serves GET /transcript?link_id=: the stream's transcript (null
// when there is none), whether transcription is enabled, and whether the
// stream is queued for it.
func (a *App) transcript(w http.ResponseWriter, r *http.Request) {
	linkID := r.URL.Query().Get("link_id")
	if linkID == "" {
		httpError(w, http.StatusUnprocessableEntity, "link_id is required")
		return
	}
	ts, err := GetTranscripts(a.deps.DB, []string{linkID})
	if err != nil {
		httpError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	ids, err := StreamAudioIDs(a.deps.DB, []string{linkID})
	if err != nil {
		httpError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	body := a.envelope()
	body["stream_id"] = linkID
	body["enabled"] = a.transcriberOn()
	body["has_audio"] = len(ids[linkID]) > 0
	body["queued"] = a.queued(ids[linkID])
	body["transcript"] = nil
	if t, ok := ts[linkID]; ok {
		body["transcript"] = TranscriptToJSON(t)
	}
	writeJSON(w, http.StatusOK, body)
}
