package api

import (
	"context"
	"errors"
	"testing"

	"github.com/sevana-ou/vq-db/internal/db"
	"github.com/sevana-ou/vq-db/internal/model"
)

type fakeTranscriber struct {
	queued   map[int64]bool
	settings TranscriberSettings
	locked   bool
	tested   int
}

func (f *fakeTranscriber) Enabled() bool                        { return true }
func (f *fakeTranscriber) Settings() TranscriberSettings        { return f.settings }
func (f *fakeTranscriber) UIEditable() bool                     { return !f.locked }
func (f *fakeTranscriber) Test(context.Context) (string, error) { f.tested++; return "", nil }
func (f *fakeTranscriber) ResetSettings() error {
	f.settings = TranscriberSettings{}
	return nil
}
func (f *fakeTranscriber) SaveSettings(s TranscriberSettings) error {
	if f.locked {
		return errors.New("locked")
	}
	s.FromUI = true
	f.settings = s
	return nil
}

func (f *fakeTranscriber) Enqueue(ids []int64) int {
	for _, id := range ids {
		f.queued[id] = true
	}
	return len(ids)
}
func (f *fakeTranscriber) Queued(id int64) bool { return f.queued[id] }

func TestTranscriptEndpoint(t *testing.T) {
	app := seededApp(t)
	code, body := getJSON(t, app, "/transcript?link_id=lnk-1")
	if code != 200 || body["enabled"] != false || body["transcript"] != nil || body["has_audio"] != false {
		t.Fatalf("no transcript: %d %v", code, body)
	}
	if code, _ := getJSON(t, app, "/transcript"); code != 422 {
		t.Errorf("missing link_id: %d", code)
	}

	var id int64
	app.deps.DB.QueryRow("select stream_id from rtpmon_streams where link_id = 'lnk-1'").Scan(&id)
	sid := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 5004, DstIP: "10.0.0.2", DstPort: 5060, SSRC: 0x1234, LinkID: "lnk-1"}
	w := db.NewWriter(app.deps.DB, "agent_1", "First")
	w.OpenStream(sid)
	w.AddAudio(model.StreamAudio{StreamID: sid, Wav: wavOf(8000, 8000, 77), StartMs: 1000, FinishMs: 2000})
	if _, err := app.deps.DB.Exec(`insert into rtpmon_transcripts (stream_id, created_ts, status, start_ms, duration_ms, model, text, segments)
		values (?, 5, 'done', 1000, 20000, 'parakeet', 'hello there', '[{"start_ms":0,"end_ms":900,"text":"hello there"}]')`, id); err != nil {
		t.Fatal(err)
	}
	var audioID int64 // the test writer stored the audio under a second row of lnk-1
	app.deps.DB.QueryRow("select stream_id from rtpmon_audio").Scan(&audioID)
	fake := &fakeTranscriber{queued: map[int64]bool{audioID: true}}
	app.deps.Transcriber = fake

	_, body = getJSON(t, app, "/transcript?link_id=lnk-1")
	tr, _ := body["transcript"].(map[string]any)
	if body["enabled"] != true || body["queued"] != true || body["has_audio"] != true || tr == nil ||
		tr["text"] != "hello there" || tr["source"] != "10.0.0.1:5004" || len(tr["segments"].([]any)) != 1 {
		t.Fatalf("transcript: %v", body)
	}

	_, body = getJSON(t, app, "/sip_call?call_id=c1")
	list, _ := body["transcripts"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["stream_id"] != "lnk-1" {
		t.Errorf("sip_call transcripts: %v", body["transcripts"])
	}
}

func TestStreamPCMAndEncodeWav(t *testing.T) {
	chunks := []AudioChunk{{StartMs: 1000, EndMs: 2000, Wav: wavOf(48000, 48000, 300)}}
	pcm, start, ok := StreamPCM(chunks, 16000)
	if !ok || len(pcm) != 16000 || start != 1000 || pcm[0] != 300 {
		t.Fatalf("StreamPCM: ok=%v len=%d start=%d", ok, len(pcm), start)
	}
	wav := EncodeWav(pcm, 16000)
	back, _, ok := StreamPCM([]AudioChunk{{EndMs: 1000, Wav: wav}}, 16000)
	if !ok || len(back) != 16000 || back[5] != 300 || len(wav) != 44+32000 {
		t.Errorf("EncodeWav round trip: ok=%v len=%d", ok, len(back))
	}
	if _, _, ok := StreamPCM(nil, 16000); ok {
		t.Error("no chunks should give no audio")
	}
}
