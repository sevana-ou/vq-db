package support

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sevana-ou/vq-db/internal/db"
	"github.com/sevana-ou/vq-db/internal/model"
)

func fptr(v float64) *float64 { return &v }

// wavOf builds a mono 16-bit WAV of n samples of value v.
func wavOf(rate, n int, v int16) []byte {
	le32 := func(b []byte, x uint32) []byte { return binary.LittleEndian.AppendUint32(b, x) }
	le16 := func(b []byte, x uint16) []byte { return binary.LittleEndian.AppendUint16(b, x) }
	out := le32([]byte("RIFF"), uint32(36+n*2))
	out = le32(append(out, "WAVEfmt "...), 16)
	out = le16(le16(out, 1), 1)
	out = le32(le32(out, uint32(rate)), uint32(rate*2))
	out = le16(le16(out, 2), 16)
	out = le32(append(out, "data"...), uint32(n*2))
	for i := 0; i < n; i++ {
		out = le16(out, uint16(v))
	}
	return out
}

// seeded returns a source over a database with call "c1@host" (streams
// lnk-a with audio and lnk-b without) and stream lnk-x of no call.
func seeded(t *testing.T) *Source {
	t.Helper()
	conn, err := db.Open("sqlite3", "db=:memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	w := db.NewWriter(conn, "agent_1", "First")
	if err := w.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	stream := func(link, callID string, audio bool) {
		sid := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 5004, DstIP: "10.0.0.2", DstPort: 5060, SSRC: 0x1234, LinkID: link}
		w.OpenStream(sid)
		rep := model.StreamReport{StreamID: sid, StartMs: 1000, EndMs: 11000, SevanaMOS: fptr(3.8), NetworkMOS: fptr(4.1),
			Codec: "pcma", SipCallID: callID, SipPeerA: "sip:a@h", SipPeerB: "sip:b@h", RTPPacketCounter: 500}
		w.AddInterval(rep)
		if audio {
			w.AddAudio(model.StreamAudio{StreamID: sid, Wav: wavOf(8000, 8000, 77), StartMs: 1000, FinishMs: 2000})
		}
		rep.EndMs, rep.FullReport = 21000, true
		w.AddFinal(rep)
	}
	stream("lnk-a", "c1@host", true)
	stream("lnk-b", "c1@host", false)
	stream("lnk/x", "", true)
	w.AddSipCallStart(model.SipCallStart{CallID: "c1@host", Timestamp: 1000, SetupCode: 200,
		Caller: model.SipPeer{Aor: "sip:a@h"}, Callee: model.SipPeer{Aor: "sip:b@h"}})
	w.AddSipCallEnd(model.SipCallEnd{CallID: "c1@host", Timestamp: 21000, Duration: 20000, ResponseCodes: []uint32{200}})

	var n int
	conn.QueryRow("select count(*) from rtpmon_audio").Scan(&n)
	if n != 2 {
		t.Fatalf("seeded %d audio rows, want 2", n)
	}
	return &Source{DB: conn, AgentID: "agent_1", AgentName: "First", Version: "9.9.9", MaxStreams: 50,
		SilenceRatioThreshold: 0.8, Settings: map[string]any{"sevana_mos": "auto"}}
}

func unzip(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name], _ = io.ReadAll(rc)
		rc.Close()
	}
	return out
}

// callStreamIndex hides the order of a call's streams (equal timestamps).
var callStreamIndex = regexp.MustCompile(`(calls/[^/]+/streams/)[0-9]+-`)

func names(files map[string][]byte) []string {
	var out []string
	for n := range files {
		out = append(out, callStreamIndex.ReplaceAllString(n, "${1}N-"))
	}
	sort.Strings(out)
	return out
}

func TestBuildBundle(t *testing.T) {
	src := seeded(t)
	var buf bytes.Buffer
	sel := Selection{Calls: []string{"c1@host", " c1@host"}, Streams: []string{"lnk-a", "lnk/x", "gone", ""}}
	m, err := src.Build(&buf, sel, Options{Audio: true, CallMix: true})
	if err != nil {
		t.Fatal(err)
	}
	files := unzip(t, buf.Bytes())
	want := []string{
		"README.txt",
		"calls/1-c1@host/call_audio.wav",
		"calls/1-c1@host/sip_call.json",
		"calls/1-c1@host/streams.json",
		"calls/1-c1@host/streams/N-lnk-a/audio.wav",
		"calls/1-c1@host/streams/N-lnk-a/streamhistory.json",
		"calls/1-c1@host/streams/N-lnk-b/streamhistory.json",
		"manifest.json",
		"streams/2-lnk_x/audio.wav",
		"streams/2-lnk_x/streamhistory.json",
	}
	if got := names(files); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("files:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var call map[string]any
	json.Unmarshal(files["calls/1-c1@host/sip_call.json"], &call)
	if call["call_id"] != "c1@host" || call["event_count"] != float64(2) {
		t.Errorf("sip_call.json = %v", call)
	}
	var wav []byte
	for n, data := range files {
		if strings.HasSuffix(n, "-lnk-a/audio.wav") {
			wav = data
		}
	}
	if len(wav) != 44+16000 || string(wav[:4]) != "RIFF" {
		t.Errorf("audio.wav: %d bytes", len(wav))
	}
	if len(m.Calls) != 1 || len(m.Calls[0].Streams) != 2 || m.Calls[0].Audio != 1 || m.Calls[0].Events != 2 {
		t.Errorf("manifest calls = %+v", m.Calls)
	}
	// lnk-a is in its call's folder; "gone" is not stored anywhere
	if len(m.Streams) != 2 || m.Streams[0].StreamID != "lnk/x" || !m.Streams[0].Audio || m.Streams[1].Found {
		t.Errorf("manifest streams = %+v", m.Streams)
	}
	if !strings.Contains(strings.Join(m.Notes, "|"), "gone was not found") {
		t.Errorf("notes = %v", m.Notes)
	}
	var man map[string]any
	if err := json.Unmarshal(files["manifest.json"], &man); err != nil || man["vq_db_version"] != "9.9.9" {
		t.Errorf("manifest.json: %v %v", man, err)
	}
	if s := m.Summary(); s["source"] != "vq-db" || len(s["calls"].([]string)) != 1 {
		t.Errorf("summary = %v", s)
	}

	// Without audio no WAV is written.
	buf.Reset()
	if _, err := src.Build(&buf, sel, Options{}); err != nil {
		t.Fatal(err)
	}
	for n := range unzip(t, buf.Bytes()) {
		if strings.HasSuffix(n, ".wav") {
			t.Errorf("%s written without the audio option", n)
		}
	}
}

func TestBuildIncludesLogTail(t *testing.T) {
	src := seeded(t)
	src.LogFile = filepath.Join(t.TempDir(), "vq-db.log")
	os.WriteFile(src.LogFile, []byte(strings.Repeat("old line\n", 10)+"last line\n"), 0o600)
	var buf bytes.Buffer
	if _, err := src.Build(&buf, Selection{Streams: []string{"lnk/x"}}, Options{Log: true}); err != nil {
		t.Fatal(err)
	}
	if log := unzip(t, buf.Bytes())["vq-db.log"]; !strings.HasSuffix(string(log), "last line\n") {
		t.Errorf("log = %q", log)
	}
	tail, _ := readTail(src.LogFile, 15)
	if string(tail) != "last line\n" {
		t.Errorf("tail = %q, want whole lines only", tail)
	}
}

func TestEstimate(t *testing.T) {
	svc := NewService(Config{Enabled: true, URL: "http://x"}, seeded(t))
	e, err := svc.Estimate(Selection{Calls: []string{"c1@host", "nope"}, Streams: []string{"lnk/x"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Calls) != 2 || !e.Calls[0].Found || e.Calls[1].Found || e.Calls[0].Streams != 1 ||
		e.Calls[0].AudioBytes != 44+16000 || e.Calls[0].Caller != "sip:a@h" {
		t.Errorf("calls = %+v", e.Calls)
	}
	if len(e.Streams) != 1 || !e.Streams[0].Found || e.Streams[0].AudioBytes != 44+16000 {
		t.Errorf("streams = %+v", e.Streams)
	}
	if e.AudioBytes != 2*(44+16000) {
		t.Errorf("audio = %d", e.AudioBytes)
	}
	// lnk-a is part of the selected call: listed, not counted twice
	e2, _ := svc.Estimate(Selection{Calls: []string{"c1@host"}, Streams: []string{"lnk-a"}})
	if len(e2.Streams) != 1 || !e2.Streams[0].InCall || e2.AudioBytes != 44+16000 {
		t.Errorf("stream in its call: %+v audio %d", e2.Streams, e2.AudioBytes)
	}
	if e.Size(Options{Audio: true}) <= e.Size(Options{}) {
		t.Error("audio should add to the size")
	}
}

func TestReportValidate(t *testing.T) {
	r, err := Report{Message: " broken \r\n", Email: "Jo <jo@example.com>"}.Validate()
	if err != nil || r.Kind != "bug" || r.Message != "broken" || r.Email != "jo@example.com" {
		t.Errorf("got %+v %v", r, err)
	}
	for _, bad := range []Report{{}, {Message: "x", Kind: "spam"}, {Message: "x", Email: "nope"},
		{Message: strings.Repeat("a", maxMessageBytes+1)}} {
		if _, err := bad.Validate(); err == nil {
			t.Errorf("%+v: want an error", bad)
		}
	}
}

// fakeSupport is feedbackd's submission endpoint.
type fakeSupport struct {
	status  int
	key     string
	fields  map[string]string
	file    []byte
	name    string
	length  int64
	answers atomic.Int64
}

func (f *fakeSupport) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.answers.Add(1)
	if r.URL.Path != "/api/v1/feedback" || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	f.key = r.Header.Get("X-App-Key")
	f.length = r.ContentLength
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		w.WriteHeader(400)
		return
	}
	f.fields = map[string]string{}
	for k, v := range r.MultipartForm.Value {
		f.fields[k] = v[0]
	}
	if fh := r.MultipartForm.File["attachments"]; len(fh) == 1 {
		rc, _ := fh[0].Open()
		f.file, _ = io.ReadAll(rc)
		f.name = fh[0].Filename
		rc.Close()
	}
	w.Header().Set("Content-Type", "application/json")
	if f.status != 0 {
		w.WriteHeader(f.status)
		io.WriteString(w, `{"error":"nope"}`)
		return
	}
	w.WriteHeader(201)
	io.WriteString(w, `{"id": 42}`)
}

func waitJob(t *testing.T, svc *Service, id string) JobView {
	t.Helper()
	for i := 0; i < 500; i++ {
		if v, ok := svc.Job(id); ok && v.Finished {
			return v
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job did not finish")
	return JobView{}
}

func TestSendUploadsTheBundle(t *testing.T) {
	fake := &fakeSupport{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	svc := NewService(Config{Enabled: true, URL: srv.URL + "/"}, seeded(t))

	id, err := svc.Send(Selection{Calls: []string{"c1@host"}}, Options{Audio: true},
		Report{Kind: "question", Message: "Why is MOS low?", Email: "ops@example.com", Name: "Ops"})
	if err != nil {
		t.Fatal(err)
	}
	v := waitJob(t, svc, id)
	if v.State != StateDone || v.Ticket != 42 || v.Sent != fake.length || v.Percent() != 100 {
		t.Fatalf("job = %+v (request %d bytes)", v, fake.length)
	}
	if fake.key != DefaultAppKey || fake.fields["kind"] != "question" || fake.fields["message"] != "Why is MOS low?" ||
		fake.fields["email"] != "ops@example.com" || fake.fields["app_version"] != "9.9.9" ||
		!strings.HasPrefix(fake.name, "vq-db-support-") {
		t.Errorf("request: key %q fields %v name %q", fake.key, fake.fields, fake.name)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(fake.fields["metadata"]), &meta); err != nil || meta["source"] != "vq-db" {
		t.Errorf("metadata = %q", fake.fields["metadata"])
	}
	if files := names(unzip(t, fake.file)); !strings.Contains(strings.Join(files, " "), "streams/N-lnk-a/audio.wav") {
		t.Errorf("uploaded zip lacks the audio: %v", files)
	}
	if jobs := svc.Jobs(); len(jobs) != 1 || jobs[0].ID != id {
		t.Errorf("jobs = %+v", jobs)
	}
	entries, _ := filepath.Glob(filepath.Join(os.TempDir(), "vq-db-support-*.zip"))
	for _, e := range entries {
		if st, err := os.Stat(e); err == nil && time.Since(st.ModTime()) < time.Minute {
			t.Errorf("temporary bundle left behind: %s", e)
		}
	}
}

func TestSendFailures(t *testing.T) {
	fake := &fakeSupport{status: http.StatusRequestEntityTooLarge}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	src := seeded(t)
	svc := NewService(Config{Enabled: true, URL: srv.URL, AppKey: "own"}, src)
	id, _ := svc.Send(Selection{Streams: []string{"lnk/x"}}, Options{}, Report{Message: "x"})
	if v := waitJob(t, svc, id); v.State != StateFailed || !strings.Contains(v.Error, "larger than the support system accepts") {
		t.Errorf("413: %+v", v)
	}
	if fake.key != "own" {
		t.Errorf("key = %q, want support.app-key", fake.key)
	}

	// Over the configured limit: refused before anything is sent.
	before := fake.answers.Load()
	svc = NewService(Config{Enabled: true, URL: srv.URL, MaxUploadMB: 1}, src)
	svc.cfg.MaxUploadMB = 0 // 0 MB: every bundle is too large
	id, _ = svc.Send(Selection{Streams: []string{"lnk/x"}}, Options{}, Report{Message: "x"})
	if v := waitJob(t, svc, id); v.State != StateFailed || !strings.Contains(v.Error, "download the bundle") {
		t.Errorf("too large: %+v", v)
	}
	if fake.answers.Load() != before {
		t.Error("a bundle over the limit was uploaded")
	}

	if _, err := NewService(Config{}, src).Send(Selection{Calls: []string{"c1@host"}}, Options{}, Report{Message: "x"}); err != ErrDisabled {
		t.Errorf("disabled: %v", err)
	}
	if _, err := svc.Send(Selection{}, Options{}, Report{Message: "x"}); err == nil {
		t.Error("empty selection accepted")
	}
	if _, err := svc.Send(Selection{Calls: []string{"c1@host"}}, Options{}, Report{}); err == nil {
		t.Error("empty message accepted")
	}

	// Unreachable.
	srv.Close()
	svc = NewService(Config{Enabled: true, URL: srv.URL}, src)
	id, _ = svc.Send(Selection{Streams: []string{"lnk/x"}}, Options{}, Report{Message: "x"})
	if v := waitJob(t, svc, id); v.State != StateFailed || !strings.Contains(v.Error, "not reachable") {
		t.Errorf("unreachable: %+v", v)
	}
}

func TestSelectionNormalize(t *testing.T) {
	var calls []string
	for i := 0; i < MaxSelection+5; i++ {
		calls = append(calls, string(rune('a'+i%26))+strings.Repeat("x", i))
	}
	s := Selection{Calls: calls, Streams: []string{"s"}}.Normalize()
	if len(s.Calls) != MaxSelection || len(s.Streams) != 0 {
		t.Errorf("calls %d streams %d", len(s.Calls), len(s.Streams))
	}
	if safeName("a/b c@d:e") != "a_b_c@d_e" || safeName("..") != "id" || len(safeName(strings.Repeat("z", 200))) != 60 {
		t.Error("safeName")
	}
}
