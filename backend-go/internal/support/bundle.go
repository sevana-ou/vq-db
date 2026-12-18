// Package support sends Sevana's support what it needs to look into a
// customer's calls: the admin panel's "Send to support" packs the selected
// SIP calls and RTP streams (their SIP messages, reports, interval history,
// transcripts and the decoded audio) into one zip and uploads it to the
// support system (feedbackd: POST <url>/api/v1/feedback), or hands the zip to
// the admin as a download.
package support

import (
	"archive/zip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
)

// Selection is what the admin picked: SIP Call-IDs and stream link ids.
type Selection struct {
	Calls   []string
	Streams []string
}

// MaxSelection caps the calls plus streams of one bundle.
const MaxSelection = 100

// Normalize trims, drops empty and repeated ids and caps the selection.
func (s Selection) Normalize() Selection {
	clean := func(in []string) []string {
		seen := map[string]bool{}
		var out []string
		for _, v := range in {
			v = strings.TrimSpace(v)
			if v == "" || seen[v] {
				continue
			}
			seen[v] = true
			out = append(out, v)
		}
		return out
	}
	out := Selection{Calls: clean(s.Calls), Streams: clean(s.Streams)}
	if len(out.Calls) > MaxSelection {
		out.Calls = out.Calls[:MaxSelection]
	}
	if n := MaxSelection - len(out.Calls); len(out.Streams) > n {
		out.Streams = out.Streams[:n]
	}
	return out
}

// Empty reports whether nothing is selected.
func (s Selection) Empty() bool { return len(s.Calls) == 0 && len(s.Streams) == 0 }

// Options say what goes into the bundle besides the reports.
type Options struct {
	Audio   bool // each stream's decoded audio (audio.wav)
	CallMix bool // each call's recording, one party per channel (call_audio.wav)
	Log     bool // the end of vq-db's log file (logging.db)
}

// Source is what the bundle is read from: the daemon's database and live
// state, as the API reads them.
type Source struct {
	DB                    *sql.DB
	Registry              api.Registry // may be nil
	Snapshot              api.Snapshot // may be nil
	AgentID               string
	AgentName             string
	Version               string
	MaxStreams            int
	SilenceRatioThreshold float64
	LogFile               string // logging.db; empty = no log file
	// Settings are a few non-secret settings recorded in the manifest.
	Settings map[string]any
}

// maxLogTail is how much of the end of the log file is included.
const maxLogTail = 2 << 20

// Manifest describes a bundle; it is the zip's manifest.json, and its
// Summary goes along with the upload as the report's metadata.
type Manifest struct {
	Created   time.Time      `json:"created"`
	VqDb      string         `json:"vq_db_version"`
	VqCore    string         `json:"vq_core_version,omitempty"`
	AgentID   string         `json:"agent_id,omitempty"`
	AgentName string         `json:"agent_name,omitempty"`
	OS        string         `json:"os"`
	Options   Options        `json:"options"`
	Calls     []CallEntry    `json:"calls"`
	Streams   []StreamEntry  `json:"streams"`
	Settings  map[string]any `json:"settings,omitempty"`
	Core      map[string]any `json:"vq_core,omitempty"`
	Files     []FileEntry    `json:"files"`
	Notes     []string       `json:"notes,omitempty"`
}

// CallEntry is one selected SIP call in the manifest.
type CallEntry struct {
	CallID  string   `json:"call_id"`
	Dir     string   `json:"dir"`
	Events  int      `json:"sip_events"`
	Streams []string `json:"streams"`
	Audio   int      `json:"streams_with_audio"`
}

// StreamEntry is one stream selected on its own (not through its call).
type StreamEntry struct {
	StreamID string `json:"stream_id"`
	Dir      string `json:"dir"`
	CallID   string `json:"sip_callid,omitempty"`
	Found    bool   `json:"found"`
	Audio    bool   `json:"audio"`
}

// FileEntry is one file of the zip.
type FileEntry struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// Summary is the manifest without the file list and settings: the metadata
// sent with an upload (the support system keeps at most 64 KB of it).
func (m *Manifest) Summary() map[string]any {
	calls := make([]string, 0, len(m.Calls))
	for _, c := range m.Calls {
		calls = append(calls, c.CallID)
	}
	streams := make([]string, 0, len(m.Streams))
	for _, s := range m.Streams {
		streams = append(streams, s.StreamID)
	}
	out := map[string]any{
		"source":        "vq-db",
		"vq_db_version": m.VqDb,
		"agent_id":      m.AgentID,
		"agent_name":    m.AgentName,
		"options":       m.Options,
		"calls":         calls,
		"streams":       streams,
		"files":         len(m.Files),
	}
	if m.VqCore != "" {
		out["vq_core_version"] = m.VqCore
	}
	if len(m.Notes) > 0 {
		out["notes"] = m.Notes
	}
	return out
}

// Build writes the bundle of sel as a zip to w and returns its manifest.
func (src *Source) Build(w io.Writer, sel Selection, opts Options) (*Manifest, error) {
	sel = sel.Normalize()
	m := &Manifest{
		Created:   time.Now().UTC().Truncate(time.Second),
		VqDb:      src.Version,
		AgentID:   src.AgentID,
		AgentName: src.AgentName,
		OS:        runtime.GOOS + "/" + runtime.GOARCH,
		Options:   opts,
		Calls:     []CallEntry{},
		Streams:   []StreamEntry{},
		Settings:  src.Settings,
	}
	if src.Snapshot != nil {
		if s, ok := src.Snapshot.Get(); ok {
			m.VqCore = s.Version
			m.Core = api.CoreStatsToJSON(s)
		}
	}
	zw := zip.NewWriter(w)
	b := &bundle{src: src, zw: zw, m: m, opts: opts}

	inCall := map[string]bool{} // streams already in a selected call's folder
	for i, callID := range sel.Calls {
		if err := b.addCall(i+1, callID, inCall); err != nil {
			return nil, err
		}
	}
	for i, linkID := range sel.Streams {
		if inCall[linkID] {
			m.Notes = append(m.Notes, "stream "+linkID+" is in its call's folder")
			continue
		}
		if err := b.addStream(i+1, linkID); err != nil {
			return nil, err
		}
	}
	if opts.Log {
		if err := b.addLog(); err != nil {
			return nil, err
		}
	}
	if err := b.writeFile("README.txt", []byte(readme), true); err != nil {
		return nil, err
	}
	// manifest.json lists the files written before it
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := b.writeFile("manifest.json", data, true); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return m, nil
}

const readme = `Support bundle written by vq-db (Sevana VQ monitor).

manifest.json        what was selected, versions, the vq-core statistics, the file list
calls/<n>-<Call-ID>/ one folder per selected SIP call:
  sip_call.json        the SIP messages, call health, turn-taking estimate, transcripts (GET /sip_call)
  streams.json         the call's RTP streams as the call page lists them
  call_audio.wav       the call recording, one party per channel (if chosen)
  streams/<m>-<id>/    one folder per RTP stream:
    streamhistory.json   the stream's summary, interval chunks and PVQA detectors (GET /streamhistory)
    audio.wav            the decoded audio as vq-core sent it (if chosen and stored)
streams/<m>-<id>/    streams selected on their own: as above, plus sip_call.json of their call
vq-db.log            the end of vq-db's log file (if chosen and logging.db is set)

The JSON shapes are described in vq-db's docs/vq_db_api.md.
`

type bundle struct {
	src  *Source
	zw   *zip.Writer
	m    *Manifest
	opts Options
}

// writeFile adds one file; compress=false stores it (audio barely shrinks).
func (b *bundle) writeFile(name string, data []byte, compress bool) error {
	method := zip.Store
	if compress {
		method = zip.Deflate
	}
	f, err := b.zw.CreateHeader(&zip.FileHeader{Name: name, Method: method, Modified: b.m.Created})
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	b.m.Files = append(b.m.Files, FileEntry{Name: name, Size: int64(len(data))})
	return nil
}

func (b *bundle) writeJSON(name string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return b.writeFile(name, data, true)
}

func (b *bundle) addCall(n int, callID string, inCall map[string]bool) error {
	dir := fmt.Sprintf("calls/%d-%s/", n, safeName(callID))
	entry := CallEntry{CallID: callID, Dir: dir, Streams: []string{}}
	call, err := api.SipCallBody(b.src.DB, callID)
	if err != nil {
		return err
	}
	if evs, ok := call["events"].([]map[string]any); ok {
		entry.Events = len(evs)
	}
	if err := b.writeJSON(dir+"sip_call.json", call); err != nil {
		return err
	}
	streams, err := api.CallStreams(b.src.DB, b.src.Registry, callID, b.src.maxStreams(), b.src.SilenceRatioThreshold)
	if err != nil {
		return err
	}
	if streams == nil {
		streams = []map[string]any{}
	}
	if err := b.writeJSON(dir+"streams.json", streams); err != nil {
		return err
	}
	for i, s := range streams {
		linkID, _ := s["stream_id"].(string)
		if linkID == "" {
			continue
		}
		inCall[linkID] = true
		entry.Streams = append(entry.Streams, linkID)
		_, _, audio, err := b.writeStream(fmt.Sprintf("%sstreams/%d-%s/", dir, i+1, safeName(linkID)), linkID)
		if err != nil {
			return err
		}
		if audio {
			entry.Audio++
		}
	}
	if b.opts.CallMix && entry.Audio > 0 {
		chunks, err := api.GetCallAudioChunks(b.src.DB, callID)
		if err != nil {
			return err
		}
		wav, err := api.MixCallAudio(chunks, true)
		switch {
		case errors.Is(err, api.ErrMixTooLong):
			b.m.Notes = append(b.m.Notes, "call "+callID+" is too long to mix; its streams' audio is included")
		case err != nil:
			return err
		case len(wav) > 0:
			if err := b.writeFile(dir+"call_audio.wav", wav, false); err != nil {
				return err
			}
		}
	}
	b.m.Calls = append(b.m.Calls, entry)
	return nil
}

func (b *bundle) addStream(n int, linkID string) error {
	dir := fmt.Sprintf("streams/%d-%s/", n, safeName(linkID))
	callID, found, audio, err := b.writeStream(dir, linkID)
	if err != nil {
		return err
	}
	entry := StreamEntry{StreamID: linkID, Dir: dir, CallID: callID, Found: found, Audio: audio}
	if callID != "" {
		call, err := api.SipCallBody(b.src.DB, callID)
		if err != nil {
			return err
		}
		if err := b.writeJSON(dir+"sip_call.json", call); err != nil {
			return err
		}
	}
	if !entry.Found {
		b.m.Notes = append(b.m.Notes, "stream "+linkID+" was not found")
	}
	b.m.Streams = append(b.m.Streams, entry)
	return nil
}

// writeStream adds a stream's history, transcript and audio under dir and
// returns its SIP Call-ID, whether it was found and whether audio was
// written. A stream that is not found leaves no files.
func (b *bundle) writeStream(dir, linkID string) (callID string, found, audio bool, err error) {
	rows, err := api.GetStreamHistory(b.src.DB, linkID)
	if err != nil {
		return "", false, false, err
	}
	final, err := api.GetStreamFinal(b.src.DB, linkID)
	if err != nil {
		return "", false, false, err
	}
	if len(rows) == 0 && final == nil {
		return "", false, false, nil
	}
	hist := api.StreamHistoryToJSON(rows, b.src.AgentID, b.src.AgentName, final, b.src.SilenceRatioThreshold)
	callID, _ = hist["sip_callid"].(string)
	if err := b.writeJSON(dir+"streamhistory.json", hist); err != nil {
		return "", false, false, err
	}
	if trs, err := api.GetTranscripts(b.src.DB, []string{linkID}); err != nil {
		return "", false, false, err
	} else if t, ok := trs[linkID]; ok {
		if err := b.writeJSON(dir+"transcript.json", api.TranscriptToJSON(t)); err != nil {
			return "", false, false, err
		}
	}
	if b.opts.Audio {
		chunks, err := api.GetStreamAudioChunks(b.src.DB, linkID)
		if err != nil {
			return "", false, false, err
		}
		if wav := api.ConcatWav(chunks); len(wav) > 0 {
			if err := b.writeFile(dir+"audio.wav", wav, false); err != nil {
				return "", false, false, err
			}
			audio = true
		}
	}
	return callID, true, audio, nil
}

func (b *bundle) addLog() error {
	if b.src.LogFile == "" {
		b.m.Notes = append(b.m.Notes, "no log file: vq-db logs to the console / journal (logging.db is not set)")
		return nil
	}
	tail, err := readTail(b.src.LogFile, maxLogTail)
	if err != nil {
		b.m.Notes = append(b.m.Notes, "log file not readable: "+err.Error())
		return nil
	}
	return b.writeFile("vq-db.log", tail, true)
}

// readTail returns the last max bytes of a file, from the first full line.
func readTail(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	off := int64(0)
	if st.Size() > max {
		off = st.Size() - max
	}
	data := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(data, off); err != nil && err != io.EOF {
		return nil, err
	}
	if off > 0 {
		if i := strings.IndexByte(string(data), '\n'); i >= 0 {
			data = data[i+1:]
		}
	}
	return data, nil
}

func (src *Source) maxStreams() int {
	if src.MaxStreams > 0 {
		return src.MaxStreams
	}
	return 50
}

// safeName makes an id (Call-IDs carry @, stream ids /) one path segment of
// at most 60 characters.
func safeName(id string) string {
	var sb strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_', r == '@':
			sb.WriteRune(r)
		default:
			sb.WriteByte('_')
		}
		if sb.Len() >= 60 {
			break
		}
	}
	s := strings.Trim(sb.String(), ".")
	if s == "" {
		return "id"
	}
	return s
}
