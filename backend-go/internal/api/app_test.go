package api

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/sevana-ou/vq-db/internal/db"
	"github.com/sevana-ou/vq-db/internal/model"
)

func fptr(v float64) *float64 { return &v }

func seededApp(t *testing.T) *App {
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
	sid := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 5004, DstIP: "10.0.0.2", DstPort: 5060, SSRC: 0x1234, LinkID: "lnk-1"}
	w.OpenStream(sid)
	w.AddInterval(model.StreamReport{StreamID: sid, StartMs: 1000, EndMs: 11000, SevanaMOS: fptr(3.8), NetworkMOS: fptr(4.1), Jitter: 12.0, Codec: "opus", SipCallID: "c1", SipPeerA: "sip:a@h", SipPeerB: "sip:b@h", RTPPacketCounter: 500, LostPacketCounter: 3})
	w.AddFinal(model.StreamReport{StreamID: sid, StartMs: 1000, EndMs: 21000, SevanaMOS: fptr(3.7), NetworkMOS: fptr(4.0), Jitter: 10.0, Codec: "opus", FullReport: true, SipCallID: "c1", SipPeerA: "sip:a@h", SipPeerB: "sip:b@h", RTPPacketCounter: 1000, LostPacketCounter: 5})
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200, Caller: model.SipPeer{Aor: "sip:a@h"}, Callee: model.SipPeer{Aor: "sip:b@h"}})
	w.AddSipCallEnd(model.SipCallEnd{CallID: "c1", Timestamp: 21000, Duration: 20000, ResponseCodes: []uint32{200}})
	w.AddCallHealth(model.CallHealth{CallID: "c1", Timestamp: 45000, StreamCount: 1, Warnings: []model.CallHealthWarning{
		{Code: "one_way_audio", Tag: "One-way audio", Explanation: "Only one RTP stream detected; no return-path media.", StreamIDs: []string{"lnk-1"}}}})

	return NewApp(Deps{
		DB: conn, AgentID: "agent_1", AgentName: "First",
		GoodMosThreshold: 3.6, SilenceRatioThreshold: 0.8, MaxStreams: 50, Version: "2.1.3",
	})
}

func getJSON(t *testing.T, app *App, path string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	app.Handler().ServeHTTP(rec, req)
	var body map[string]any
	if rec.Body.Len() > 0 && rec.Header().Get("Content-Type") == "application/json" {
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal %s: %v (body %q)", path, err, rec.Body.String())
		}
	}
	return rec.Code, body
}

func TestVersionEndpoint(t *testing.T) {
	app := seededApp(t)
	code, body := getJSON(t, app, "/version")
	if code != 200 || body["version"] != "2.1.3" {
		t.Errorf("code=%d body=%v", code, body)
	}
}

func TestInstanceList(t *testing.T) {
	app := seededApp(t)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/instance_list", nil))
	var arr []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &arr); err != nil {
		t.Fatal(err)
	}
	if len(arr) != 1 || arr[0]["id"] != "agent_1" {
		t.Errorf("got %v", arr)
	}
}

func TestServerStats(t *testing.T) {
	app := seededApp(t)
	code, body := getJSON(t, app, "/server_stats")
	if code != 200 || body["id"] != "agent_1" || body["name"] != "First" {
		t.Errorf("code=%d body=%v", code, body)
	}
}

func TestSummary(t *testing.T) {
	app := seededApp(t)
	code, body := getJSON(t, app, "/summary")
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	if _, ok := body["historical"]; !ok {
		t.Error("missing historical")
	}
	if body["core_available"] != false {
		t.Error("core_available should be false without snapshot")
	}
}

func TestStatsFinished(t *testing.T) {
	app := seededApp(t)
	code, body := getJSON(t, app, "/stats?show_finished=true&db_show_count=true")
	if code != 200 {
		t.Fatalf("code %d body %v", code, body)
	}
	if body["available_finished_streams_count"].(float64) != 1 {
		t.Errorf("count = %v", body["available_finished_streams_count"])
	}
	fs := body["finished_streams"].(map[string]any)
	streams := fs["streams"].([]any)
	if len(streams) != 1 {
		t.Fatalf("streams = %v", streams)
	}
	s0 := streams[0].(map[string]any)
	if s0["ref_id"] != "lnk-1" || s0["source"] != "10.0.0.1:5004" {
		t.Errorf("stream = %v", s0)
	}
}

func TestStatsBadFilterReturnsError(t *testing.T) {
	app := seededApp(t)
	// db_filter transport: sort/dir/off/count/<b64 of "bogus_field > 1">
	code, body := getJSON(t, app, "/stats?show_finished=true&db_filter=start_time%2Fdesc%2F0%2F50%2FYm9ndXNfZmllbGQgPiAx")
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	if _, ok := body["error"]; !ok {
		t.Error("expected error field for bad filter")
	}
	if body["available_finished_streams_count"].(float64) != 0 {
		t.Errorf("count = %v", body["available_finished_streams_count"])
	}
}

func TestReportEndpoint(t *testing.T) {
	app := seededApp(t)
	// interval end_timestamp is 11000
	code, body := getJSON(t, app, "/report?stream_id=lnk-1&timestamp=11000.0")
	if code != 200 {
		t.Fatalf("code %d body %v", code, body)
	}
	if body["ssrc"] != "1234" || body["source"] != "10.0.0.1:5004" {
		t.Errorf("body = %v", body)
	}
}

func TestReportMissingParams(t *testing.T) {
	app := seededApp(t)
	code, _ := getJSON(t, app, "/report?stream_id=lnk-1")
	if code != 503 {
		t.Errorf("code = %d", code)
	}
}

func TestStreamHistory(t *testing.T) {
	app := seededApp(t)
	code, body := getJSON(t, app, "/streamhistory?stream_id=lnk-1")
	if code != 200 {
		t.Fatalf("code %d body %v", code, body)
	}
	chunks := body["chunks"].([]any)
	if len(chunks) != 1 {
		t.Errorf("chunks = %v", chunks)
	}
	if body["codec"] != "opus" {
		t.Errorf("codec = %v", body["codec"])
	}
}

func TestStreamHistoryNotFound(t *testing.T) {
	app := seededApp(t)
	code, _ := getJSON(t, app, "/streamhistory?stream_id=nope")
	if code != 404 {
		t.Errorf("code = %d", code)
	}
}

func TestSipCalls(t *testing.T) {
	app := seededApp(t)
	code, body := getJSON(t, app, "/sip_calls")
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	if body["total_calls_count"].(float64) != 1 {
		t.Errorf("count = %v", body["total_calls_count"])
	}
	calls := body["calls"].([]any)
	c0 := calls[0].(map[string]any)
	if c0["call_id"] != "c1" || c0["outcome"] != "established" {
		t.Errorf("call = %v", c0)
	}
}

func TestSipCallsFilter(t *testing.T) {
	app := seededApp(t)
	for expr, want := range map[string]float64{`status == "established"`: 1, `callee ~ "nobody"`: 0} {
		code, body := getJSON(t, app, "/sip_calls?filter="+url.QueryEscape(expr))
		if code != 200 || body["total_calls_count"].(float64) != want || len(body["calls"].([]any)) != int(want) {
			t.Errorf("%s: code %d, body %v", expr, code, body)
		}
	}
	code, body := getJSON(t, app, "/sip_calls?filter="+url.QueryEscape("foo > 1"))
	if code != 200 || body["error"] == nil || len(body["calls"].([]any)) != 0 {
		t.Errorf("bad filter: code %d, body %v", code, body)
	}
}

func TestSipCall(t *testing.T) {
	app := seededApp(t)
	code, body := getJSON(t, app, "/sip_call?call_id=c1")
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	if body["event_count"].(float64) != 2 {
		t.Errorf("event_count = %v", body["event_count"])
	}
}

func TestTrackWithoutControlReturns503(t *testing.T) {
	app := seededApp(t)
	code, _ := getJSON(t, app, "/track")
	if code != 503 {
		t.Errorf("code = %d", code)
	}
}

func TestSipCallsCarryHealth(t *testing.T) {
	app := seededApp(t)
	_, body := getJSON(t, app, "/sip_calls")
	calls := body["calls"].([]any)
	h := calls[0].(map[string]any)["health"].(map[string]any)
	ws := h["warnings"].([]any)
	if len(ws) != 1 || ws[0].(map[string]any)["code"] != "one_way_audio" || h["stream_count"] != 1.0 {
		t.Errorf("health = %v", h)
	}
	_, one := getJSON(t, app, "/sip_call?call_id=c1")
	if one["health"] == nil {
		t.Error("/sip_call missing health")
	}
	_, none := getJSON(t, app, "/sip_call?call_id=unknown")
	if none["health"] != nil {
		t.Errorf("unjudged call health = %v, want null", none["health"])
	}
}

func TestAlarmsEndpoint(t *testing.T) {
	app := seededApp(t)
	_, body := getJSON(t, app, "/alarms")
	if body["configured"] != false || len(body["rules"].([]any)) != 0 {
		t.Errorf("unwired /alarms = %v", body)
	}
	seen := 0
	app.deps.Alarms = func(n int) AlarmView {
		seen = n
		return AlarmView{Configured: true, Rules: []map[string]any{{"name": "x", "state": "ok"}}, Events: []map[string]any{}}
	}
	_, body = getJSON(t, app, "/alarms?limit=7")
	if seen != 7 || body["configured"] != true || body["rules"].([]any)[0].(map[string]any)["state"] != "ok" {
		t.Errorf("/alarms = %v (limit %d)", body, seen)
	}
	if _, has := body["instance"]; !has {
		t.Error("/alarms has no instance envelope")
	}
}

func TestCallAudioEndpoint(t *testing.T) {
	app := seededApp(t)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/call_audio?call_id=c1", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("call without audio: code %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/call_audio", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("no call_id: code %d", rec.Code)
	}

	sid := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 5004, DstIP: "10.0.0.2", DstPort: 5060, SSRC: 0x1234, LinkID: "lnk-1"}
	w := db.NewWriter(app.deps.DB, "agent_1", "First")
	w.OpenStream(sid)
	w.AddInterval(model.StreamReport{StreamID: sid, StartMs: 1000, EndMs: 2000, SipCallID: "c1"})
	if err := w.AddAudio(model.StreamAudio{StreamID: sid, Wav: wavOf(8000, 8000, 77), StartMs: 1000, FinishMs: 2000}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/call_audio?call_id=c1", nil))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "audio/wav" || rec.Body.Len() != 44+16000 {
		t.Errorf("call audio: code %d, type %q, %d bytes", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	// A player seeks with range requests.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/call_audio?call_id=c1&layout=stereo", nil)
	req.Header.Set("Range", "bytes=0-3")
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "RIFF" {
		t.Errorf("range request: code %d, body %q", rec.Code, rec.Body.String())
	}
}

// Rows from older builds hold base64 text; newer ones a BLOB. Every reader
// takes both, in one stream.
func TestAudioReadersAcceptLegacyBase64(t *testing.T) {
	app := seededApp(t)
	sid := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 5004, DstIP: "10.0.0.2", DstPort: 5060, SSRC: 0x1234, LinkID: "lnk-1"}
	w := db.NewWriter(app.deps.DB, "agent_1", "First")
	w.OpenStream(sid)
	w.AddInterval(model.StreamReport{StreamID: sid, StartMs: 1000, EndMs: 3000, SipCallID: "c1"})
	if err := w.AddAudio(model.StreamAudio{StreamID: sid, Wav: wavOf(8000, 8000, 77), StartMs: 2000, FinishMs: 3000}); err != nil {
		t.Fatal(err)
	}
	var streamID int64
	if err := app.deps.DB.QueryRow("select stream_id from rtpmon_audio").Scan(&streamID); err != nil {
		t.Fatal(err)
	}
	legacy := base64.StdEncoding.EncodeToString(wavOf(8000, 8000, 55))
	if _, err := app.deps.DB.Exec("insert into rtpmon_audio (stream_id, start_timestamp, end_timestamp, audio_wav) values (?, 1000, 2000, ?)", streamID, legacy); err != nil {
		t.Fatal(err)
	}

	chunks, err := GetStreamAudioChunks(app.deps.DB, "lnk-1")
	if err != nil || len(chunks) != 2 || len(chunks[0]) != 44+16000 || len(chunks[1]) != 44+16000 {
		t.Fatalf("GetStreamAudioChunks: %d chunks, err %v", len(chunks), err)
	}
	if binary.LittleEndian.Uint16(chunks[0][44:]) != 55 || binary.LittleEndian.Uint16(chunks[1][44:]) != 77 {
		t.Error("chunks out of order or not decoded")
	}
	byID, err := GetStreamAudioByID(app.deps.DB, streamID)
	if err != nil || len(byID) != 2 {
		t.Errorf("GetStreamAudioByID: %d chunks, err %v", len(byID), err)
	}
	call, err := GetCallAudioChunks(app.deps.DB, "c1")
	if err != nil || len(call) != 1 || len(call[0]) != 2 {
		t.Errorf("GetCallAudioChunks: %v, err %v", call, err)
	}
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/audio?link_id=lnk-1", nil))
	if rec.Code != 200 || rec.Body.Len() != 44+32000 {
		t.Errorf("/audio: code %d, %d bytes", rec.Code, rec.Body.Len())
	}
}
