package transcribe

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
	"github.com/sevana-ou/vq-db/internal/db"
	"github.com/sevana-ou/vq-db/internal/model"
)

func TestClientVerboseJSONAndFallback(t *testing.T) {
	var formats []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("multipart: %v", err)
		}
		f := r.FormValue("response_format")
		formats = append(formats, f)
		if r.Header.Get("Authorization") != "Bearer key" || r.FormValue("model") != "m" || r.FormValue("language") != "" {
			t.Errorf("auth %q model %q", r.Header.Get("Authorization"), r.FormValue("model"))
		}
		if file, _, err := r.FormFile("file"); err != nil {
			t.Errorf("no file: %v", err)
		} else {
			file.Close()
		}
		if f == "verbose_json" {
			http.Error(w, `{"detail":"unsupported response_format"}`, http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"text":" hello world "}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "m", "", "key", 5*time.Second)
	for i := 0; i < 2; i++ {
		res, err := c.Transcribe(context.Background(), []byte("RIFF"))
		if err != nil || res.Text != "hello world" {
			t.Fatalf("res %+v err %v", res, err)
		}
	}
	// verbose_json refused once, then json only
	if len(formats) != 3 || formats[0] != "verbose_json" || formats[1] != "json" || formats[2] != "json" {
		t.Errorf("formats = %v", formats)
	}
}

func TestClientSegmentsAndErrors(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			http.Error(w, "busy", status)
			return
		}
		w.Write([]byte(`{"text":"a b","language":"en","segments":[{"start":0.5,"end":1.25,"text":"a b"}]}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "", "", "", 5*time.Second)
	res, err := c.Transcribe(context.Background(), nil)
	if err != nil || len(res.Segments) != 1 || res.Segments[0].End != 1.25 || res.Language != "en" {
		t.Fatalf("res %+v err %v", res, err)
	}
	status = http.StatusServiceUnavailable
	if _, err := c.Transcribe(context.Background(), nil); !Transient(err) {
		t.Errorf("503 should be transient: %v", err)
	}
	status = http.StatusUnauthorized
	if _, err := c.Transcribe(context.Background(), nil); err == nil || Transient(err) {
		t.Errorf("401 should be permanent: %v", err)
	}
	srv.Close()
	if _, err := c.Transcribe(context.Background(), nil); !Transient(err) {
		t.Errorf("unreachable should be transient: %v", err)
	}
}

func TestSplitPointsCutsAtQuietMoment(t *testing.T) {
	rate := 100 // 10 samples a frame
	pcm := make([]int16, 30*rate)
	for i := range pcm {
		pcm[i] = 1000
	}
	for i := 8 * rate; i < 8*rate+20; i++ { // a pause at 8 s, inside the 5 s before the 10 s limit
		pcm[i] = 0
	}
	got := splitPoints(pcm, rate, 10*rate)
	if len(got) < 3 || got[0] < 8*rate || got[0] > 8*rate+20 || got[len(got)-1] != len(pcm) {
		t.Fatalf("split = %v", got)
	}
	for i := 1; i < len(got); i++ {
		if got[i]-got[i-1] > 10*rate || got[i] <= got[i-1] {
			t.Errorf("piece %d too long or empty: %v", i, got)
		}
	}
	if got := splitPoints(pcm[:5*rate], rate, 10*rate); len(got) != 1 || got[0] != 5*rate {
		t.Errorf("short audio split = %v", got)
	}
}

type fakeService struct {
	calls atomic.Int32
	fail  error
}

func (f *fakeService) Transcribe(_ context.Context, wav []byte) (Result, error) {
	f.calls.Add(1)
	if f.fail != nil {
		return Result{}, f.fail
	}
	secs := float64(len(wav)-44) / 2 / Rate
	return Result{Text: "hello", Segments: []Segment{{Start: 0.2, End: secs, Text: " hello "}}}, nil
}

// tone is a 16-bit mono WAV of the given length at 48 kHz.
func tone(seconds float64, amp float64) []byte {
	n := int(seconds * 48000)
	pcm := make([]int16, n)
	for i := range pcm {
		pcm[i] = int16(amp * math.Sin(float64(i)*2*math.Pi*440/48000))
	}
	wav := api.EncodeWav(pcm, 48000)
	binary.LittleEndian.PutUint32(wav[24:28], 48000)
	return wav
}

func setup(t *testing.T, svc Transcriber, opt Options) (*db.Writer, *Worker) {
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
	opt.NewClient = func(api.TranscriberSettings) Transcriber { return svc }
	worker := NewWorker(conn, api.TranscriberSettings{Enabled: true, Model: "parakeet"}, opt)
	w.SetOnFinal(worker.NoteFinal)
	worker.Start()
	t.Cleanup(worker.Stop)
	return w, worker
}

func stream(t *testing.T, w *db.Writer, link string, wavs ...[]byte) {
	t.Helper()
	id := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 4000, DstIP: "10.0.0.2", DstPort: 5000, SSRC: 1, LinkID: link}
	if err := w.AddInterval(model.StreamReport{StreamID: id, StartMs: 1000, EndMs: 2000}); err != nil {
		t.Fatal(err)
	}
	end := int64(1000)
	for _, wav := range wavs {
		end += int64(len(wav)-44) / 2 * 1000 / 48000
		if err := w.AddAudio(model.StreamAudio{StreamID: id, Wav: wav, StartMs: 1000, FinishMs: end}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.AddFinal(model.StreamReport{StreamID: id, StartMs: 1000, EndMs: end, FullReport: true}); err != nil {
		t.Fatal(err)
	}
}

func waitTranscript(t *testing.T, w *db.Writer, link string) api.Transcript {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ts, err := api.GetTranscripts(w.DB(), []string{link})
		if err != nil {
			t.Fatal(err)
		}
		if tr, ok := ts[link]; ok {
			return tr
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no transcript for %s", link)
	return api.Transcript{}
}

func TestWorkerTranscribesFinishedStream(t *testing.T) {
	svc := &fakeService{}
	w, worker := setup(t, svc, Options{MinDuration: time.Second, Chunk: 3 * time.Second})
	stream(t, w, "s1", tone(2, 8000), tone(2.5, 8000))
	tr := waitTranscript(t, w, "s1")
	if tr.Status != api.TranscriptDone || tr.Model != "parakeet" || tr.StartMs != 1000 || tr.DurationMs != 4500 {
		t.Fatalf("transcript %+v", tr)
	}
	// 4.5 s in pieces of at most 3 s: two requests, segments shifted by the piece start
	if svc.calls.Load() != 2 || tr.Text != "hello hello" || len(tr.Segments) != 2 ||
		tr.Segments[0].StartMs != 200 || tr.Segments[1].StartMs <= 1500 || tr.Segments[1].Text != "hello" {
		t.Errorf("calls %d transcript %+v", svc.calls.Load(), tr)
	}
	if worker.Queued(tr.StreamDBID) {
		t.Error("still queued after transcription")
	}
}

func TestWorkerSkipsSilenceShortAndNoAudio(t *testing.T) {
	svc := &fakeService{}
	w, worker := setup(t, svc, Options{MinDuration: time.Second})
	stream(t, w, "quiet", tone(2, 30))
	stream(t, w, "short", tone(0.5, 8000))
	stream(t, w, "none")
	if tr := waitTranscript(t, w, "quiet"); tr.Status != api.TranscriptSilent {
		t.Errorf("quiet: %+v", tr)
	}
	if tr := waitTranscript(t, w, "short"); tr.Status != api.TranscriptSkipped || tr.Error == "" {
		t.Errorf("short: %+v", tr)
	}
	// "none" is queued last: once it is out of the queue, nothing was stored for it
	deadline := time.Now().Add(5 * time.Second)
	for worker.Queued(3) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if ts, _ := api.GetTranscripts(w.DB(), []string{"none"}); len(ts) != 0 {
		t.Errorf("stream without audio got a transcript: %+v", ts)
	}
	if svc.calls.Load() != 0 {
		t.Errorf("service called %d times", svc.calls.Load())
	}
}

func TestWorkerStoresErrorAfterRetries(t *testing.T) {
	svc := &fakeService{fail: errors.New("connection refused")}
	w, worker := setup(t, svc, Options{Retries: 2, RetryPause: time.Millisecond})
	stream(t, w, "s1", tone(2, 8000))
	tr := waitTranscript(t, w, "s1")
	if tr.Status != api.TranscriptError || tr.Error != "connection refused" || svc.calls.Load() != 3 {
		t.Errorf("calls %d transcript %+v", svc.calls.Load(), tr)
	}
	// the dashboard's retry replaces it
	svc.fail = nil
	if n := worker.Enqueue([]int64{tr.StreamDBID}); n != 1 {
		t.Fatalf("re-enqueue: %d", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if tr = waitTranscript(t, w, "s1"); tr.Status == api.TranscriptDone {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("retry not stored: %+v", tr)
}

func TestEnqueueDeduplicates(t *testing.T) {
	svc := &fakeService{}
	newClient := func(api.TranscriberSettings) Transcriber { return svc }
	if n := NewWorker(nil, api.TranscriberSettings{}, Options{NewClient: newClient}).Enqueue([]int64{1}); n != 0 {
		t.Errorf("disabled worker queued %d", n)
	}
	worker := NewWorker(nil, api.TranscriberSettings{Enabled: true}, Options{NewClient: newClient})
	if n := worker.Enqueue([]int64{1, 1, 2}); n != 2 || !worker.Queued(1) || !worker.Queued(2) || worker.Queued(3) {
		t.Errorf("enqueued %d", n)
	}
}

func TestSettingsSavedOnDashboardWinAndReset(t *testing.T) {
	svc := &fakeService{}
	w, worker := setup(t, svc, Options{UIEditable: true})
	if s := worker.Settings(); !s.Enabled || s.FromUI || s.Mode != "auto" {
		t.Fatalf("config settings: %+v", s)
	}
	if err := worker.SaveSettings(api.TranscriberSettings{Enabled: true, URL: "ftp://x"}); err == nil {
		t.Error("ftp URL accepted")
	}
	openai := api.TranscriberSettings{Enabled: true, Mode: "manual", URL: " https://api.openai.com/v1/audio/transcriptions ",
		Model: "whisper-1", APIKey: "sk-test"}
	if err := worker.SaveSettings(openai); err != nil {
		t.Fatal(err)
	}
	if s := worker.Settings(); !s.FromUI || s.URL != "https://api.openai.com/v1/audio/transcriptions" || s.APIKey != "sk-test" || s.Mode != "manual" {
		t.Fatalf("saved: %+v", s)
	}
	// a restart reads them back
	again := NewWorker(w.DB(), api.TranscriberSettings{Enabled: false}, Options{UIEditable: true,
		NewClient: func(api.TranscriberSettings) Transcriber { return svc }})
	if s := again.Settings(); !s.FromUI || s.Model != "whisper-1" || !s.Enabled {
		t.Fatalf("after restart: %+v", s)
	}
	// manual mode: a finished stream is not queued on its own
	stream(t, w, "s1", tone(2, 8000))
	time.Sleep(50 * time.Millisecond)
	if ts, _ := api.GetTranscripts(w.DB(), []string{"s1"}); len(ts) != 0 || svc.calls.Load() != 0 {
		t.Errorf("manual mode transcribed on its own: %v", ts)
	}
	if err := again.ResetSettings(); err != nil {
		t.Fatal(err)
	}
	if s := again.Settings(); s.FromUI || s.Enabled {
		t.Errorf("after reset: %+v", s)
	}
}

func TestSettingsLocked(t *testing.T) {
	_, worker := setup(t, &fakeService{}, Options{})
	if err := worker.SaveSettings(api.TranscriberSettings{}); err != ErrLocked {
		t.Errorf("save: %v", err)
	}
	if err := worker.ResetSettings(); err != ErrLocked {
		t.Errorf("reset: %v", err)
	}
}

func TestTestSendsASecond(t *testing.T) {
	svc := &fakeService{}
	_, worker := setup(t, svc, Options{})
	if text, err := worker.Test(context.Background()); err != nil || text != "hello" || svc.calls.Load() != 1 {
		t.Errorf("test: %q %v", text, err)
	}
}
