package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sevana-ou/vq-db/internal/db"
	"github.com/sevana-ou/vq-db/internal/model"
	"github.com/sevana-ou/vq-db/internal/state"
)

// Two parties: the caller 10.0.0.1 sounds human, the callee 10.0.0.2 like an
// agent.
func ttParties(callerScore, calleeScore float64, turns uint32) []model.TurnTakingParty {
	return []model.TurnTakingParty{
		{StreamID: "s-caller", Source: "10.0.0.1:4000", Destination: "10.0.0.2:5000", HasScore: true, Score: callerScore, Turns: turns},
		{StreamID: "s-callee", Source: "10.0.0.2:5000", Destination: "10.0.0.1:4000", HasScore: true, Score: calleeScore, Turns: turns},
	}
}

// textOf is what format=text answers for a JSON answer: its classes joined
// by "/", or its class while there are none.
func textOf(body map[string]any) string {
	cl, _ := body["classes"].([]any)
	if len(cl) == 0 {
		return fmt.Sprint(body["class"])
	}
	out := ""
	for i, c := range cl {
		if i > 0 {
			out += "/"
		}
		out += fmt.Sprint(c)
	}
	return out
}

func agentDetectionApp(t *testing.T) (*App, *db.Writer, *state.TurnTakingCache) {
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
	cache := state.NewTurnTakingCache()
	app := NewApp(Deps{DB: conn, AgentID: "agent_1", AgentName: "First", MaxStreams: 50, TurnTaking: cache})
	return app, w, cache
}

func getText(t *testing.T, app *App, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestAgentDetectionValidation(t *testing.T) {
	app, _, _ := agentDetectionApp(t)
	for _, path := range []string{
		"/agent_detection",
		"/agent_detection?call_id=c1&wait=x",
		"/agent_detection?call_id=c1&wait=-1",
		"/agent_detection?call_id=c1&min_turns=-2",
		"/agent_detection?call_id=c1&party_ip=host.example",
		"/agent_detection?call_id=c1&format=xml",
	} {
		if code, _ := getJSON(t, app, path); code != http.StatusUnprocessableEntity {
			t.Errorf("%s: code %d", path, code)
		}
	}
	if code, body := getText(t, app, "/agent_detection?format=text"); code != 422 || body != "error" {
		t.Errorf("text error: %d %q", code, body)
	}
}

func TestAgentDetectionUnknownCall(t *testing.T) {
	app, _, _ := agentDetectionApp(t)
	code, body := getJSON(t, app, "/agent_detection?call_id=nope")
	if code != 404 || body["call_state"] != "unknown" || body["status"] != "none" || body["class"] != "error" ||
		body["error"] == nil || body["party"] != nil || body["score"] != nil || len(body["parties"].([]any)) != 0 {
		t.Errorf("code=%d body=%v", code, body)
	}
	if code, body := getText(t, app, "/agent_detection?call_id=nope&format=text"); code != 404 || body != "error" {
		t.Errorf("text: %d %q", code, body)
	}
}

func TestAgentDetectionRunningCallWithoutEstimate(t *testing.T) {
	app, w, _ := agentDetectionApp(t)
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200})
	_, body := getJSON(t, app, "/agent_detection?call_id=c1")
	if body["call_state"] != "running" || body["status"] != "none" || body["class"] != "unknown" || body["error"] != nil {
		t.Errorf("body=%v", body)
	}
}

func TestAgentDetectionLiveFromCache(t *testing.T) {
	app, w, cache := agentDetectionApp(t)
	w.AddSipCallStart(model.SipCallStart{CallID: "c1@h", Timestamp: 1000, SetupCode: 200})
	cache.Update(model.TurnTaking{CallID: "c1@h", Timestamp: 5000, Parties: ttParties(0.1, 0.92, 4)})
	_, body := getJSON(t, app, "/agent_detection?call_id=c1%40h")
	if body["status"] != "live" || body["class"] != "agent" || body["party"] != 1.0 || body["score"] != 0.92 || body["turns"] != 4.0 {
		t.Fatalf("body=%v", body)
	}
	parties := body["parties"].([]any)
	if len(parties) != 2 || parties[0].(map[string]any)["class"] != "human" || parties[1].(map[string]any)["class"] != "agent" {
		t.Errorf("parties=%v", parties)
	}
	if body["timestamp"] != 5000.0 || body["age_ms"] == nil || body["instance"] == nil {
		t.Errorf("timestamp/age/envelope: %v", body)
	}
	// The cache wins over the (older, throttled) database copy.
	w.AddTurnTaking(model.TurnTaking{CallID: "c1@h", Timestamp: 3000, Parties: ttParties(0.1, 0.1, 2)})
	if _, body := getJSON(t, app, "/agent_detection?call_id=c1%40h"); body["class"] != "agent" {
		t.Errorf("database preferred over cache: %v", body)
	}
}

func TestAgentDetectionPartyIP(t *testing.T) {
	app, _, cache := agentDetectionApp(t)
	cache.Update(model.TurnTaking{CallID: "c1", Timestamp: 5000, Parties: ttParties(0.1, 0.92, 4)})
	cases := map[string]struct {
		class string
		party any
	}{
		"10.0.0.1":      {"human", 0.0},
		"10.0.0.2":      {"agent", 1.0},
		"10.0.0.2:5000": {"agent", 1.0},
		"10.0.0.2:5001": {"error", nil},
		"10.9.9.9":      {"error", nil},
	}
	for ip, want := range cases {
		_, body := getJSON(t, app, "/agent_detection?call_id=c1&party_ip="+ip)
		if body["class"] != want.class || body["party"] != want.party || body["party_ip"] != ip {
			t.Errorf("party_ip=%s: class=%v party=%v", ip, body["class"], body["party"])
		}
	}
}

func TestAgentDetectionPartyIPv6(t *testing.T) {
	app, _, cache := agentDetectionApp(t)
	cache.Update(model.TurnTaking{CallID: "c1", Parties: []model.TurnTakingParty{
		{Source: "[2001:db8::1]:4000", HasScore: true, Score: 0.2, Turns: 3},
		{Source: "[2001:db8::2]:5000", HasScore: true, Score: 0.8, Turns: 3},
	}})
	for _, ip := range []string{"2001:db8:0::2", "[2001:db8::2]", "[2001:db8::2]:5000"} {
		if _, body := getText(t, app, "/agent_detection?format=text&call_id=c1&party_ip="+ip); body != "agent" {
			t.Errorf("party_ip=%s: %q", ip, body)
		}
	}
}

func TestAgentDetectionMinTurnsAndUncertain(t *testing.T) {
	app, _, cache := agentDetectionApp(t)
	cache.Update(model.TurnTaking{CallID: "c1", Parties: ttParties(0.1, 0.92, 2)})
	if _, body := getJSON(t, app, "/agent_detection?call_id=c1&min_turns=3"); body["class"] != "unknown" || body["party"] != nil {
		t.Errorf("min_turns: %v", body)
	}
	if _, body := getJSON(t, app, "/agent_detection?call_id=c1&min_turns=3&party_ip=10.0.0.2"); body["class"] != "unknown" || body["party"] != 1.0 {
		t.Errorf("min_turns with party_ip: %v", body)
	}
	cache.Update(model.TurnTaking{CallID: "c2", Parties: ttParties(0.4, 0.5, 5)})
	if _, body := getText(t, app, "/agent_detection?call_id=c2&format=text"); body != "uncertain/uncertain" {
		t.Errorf("uncertain: %q", body)
	}
	cache.Update(model.TurnTaking{CallID: "c3", Parties: []model.TurnTakingParty{{Source: "10.0.0.1:1", Turns: 9, NotAnalysable: "music"}}})
	if _, body := getJSON(t, app, "/agent_detection?call_id=c3"); body["class"] != "unknown" || body["status"] != "live" {
		t.Errorf("no score: %v", body)
	}
}

func TestAgentDetectionDatabaseFallback(t *testing.T) {
	app, w, _ := agentDetectionApp(t)
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200})
	w.AddSipCallEnd(model.SipCallEnd{CallID: "c1", Timestamp: 9000, HasBye: true})
	w.AddTurnTaking(model.TurnTaking{CallID: "c1", Timestamp: 9000, Final: true, Parties: ttParties(0.1, 0.2, 6)})
	_, body := getJSON(t, app, "/agent_detection?call_id=c1")
	if body["call_state"] != "ended" || body["status"] != "final" || body["class"] != "human" {
		t.Errorf("body=%v", body)
	}
	// Without a cache at all.
	app.deps.TurnTaking = nil
	if _, body := getJSON(t, app, "/agent_detection?call_id=c1"); body["class"] != "human" {
		t.Errorf("no cache: %v", body)
	}
}

func TestAgentDetectionFailedCall(t *testing.T) {
	app, w, _ := agentDetectionApp(t)
	w.AddSipCallFailed(model.SipCallFailed{CallID: "c1", Timestamp: 1000, ResponseCode: 486})
	start := time.Now()
	_, body := getJSON(t, app, "/agent_detection?call_id=c1&wait=5")
	if body["call_state"] != "failed" || time.Since(start) > 2*time.Second {
		t.Errorf("failed call waited or wrong: %v", body)
	}
}

func TestAgentDetectionTextFormat(t *testing.T) {
	app, _, cache := agentDetectionApp(t)
	cache.Update(model.TurnTaking{CallID: "c1", Parties: ttParties(0.1, 0.92, 4)})
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agent_detection?call_id=c1&format=text", nil))
	if rec.Code != 200 || rec.Body.String() != "human/agent" || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Errorf("code=%d body=%q type=%q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
}

func TestAgentDetectionWaitWakesOnUpdate(t *testing.T) {
	app, w, cache := agentDetectionApp(t)
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200})
	cache.Update(model.TurnTaking{CallID: "c1", Parties: ttParties(0.4, 0.5, 1)}) // uncertain
	go func() {
		time.Sleep(100 * time.Millisecond)
		cache.Update(model.TurnTaking{CallID: "other", Parties: ttParties(0.9, 0.9, 5)}) // another call: keeps waiting
		time.Sleep(100 * time.Millisecond)
		cache.Update(model.TurnTaking{CallID: "c1", Parties: ttParties(0.1, 0.95, 4)})
	}()
	start := time.Now()
	code, body := getText(t, app, "/agent_detection?call_id=c1&wait=10&format=text")
	if code != 200 || body != "human/agent" {
		t.Errorf("code=%d body=%q", code, body)
	}
	if d := time.Since(start); d < 150*time.Millisecond || d > 3*time.Second {
		t.Errorf("returned after %v", d)
	}
}

func TestAgentDetectionWaitTimesOut(t *testing.T) {
	app, w, cache := agentDetectionApp(t)
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200})
	cache.Update(model.TurnTaking{CallID: "c1", Parties: ttParties(0.4, 0.5, 1)})
	start := time.Now()
	_, body := getJSON(t, app, "/agent_detection?call_id=c1&wait=0.3")
	if d := time.Since(start); d < 250*time.Millisecond || d > 2*time.Second {
		t.Errorf("returned after %v", d)
	}
	if body["class"] != "uncertain" || body["status"] != "live" {
		t.Errorf("body=%v", body)
	}
}

func TestAgentDetectionWaitSeesCallEnd(t *testing.T) {
	old := agentDetectionPoll
	agentDetectionPoll = 50 * time.Millisecond
	t.Cleanup(func() { agentDetectionPoll = old })
	app, w, _ := agentDetectionApp(t)
	app.deps.TurnTaking = nil // database only: woken by the poll
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200})
	done := make(chan map[string]any)
	go func() {
		_, body := getJSON(t, app, "/agent_detection?call_id=c1&wait=10")
		done <- body
	}()
	time.Sleep(100 * time.Millisecond)
	w.AddSipCallEnd(model.SipCallEnd{CallID: "c1", Timestamp: 9000, HasBye: true})
	select {
	case body := <-done:
		if body["call_state"] != "ended" || body["class"] != "unknown" {
			t.Errorf("body=%v", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("wait did not notice the call end")
	}
}

func TestAgentDetectionWaitCapAndClientGone(t *testing.T) {
	old := agentDetectionMaxWait
	agentDetectionMaxWait = 200 * time.Millisecond
	t.Cleanup(func() { agentDetectionMaxWait = old })
	app, _, _ := agentDetectionApp(t)
	start := time.Now()
	getJSON(t, app, "/agent_detection?call_id=c1&wait=3600")
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("wait not capped: %v", d)
	}

	agentDetectionMaxWait = old
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/agent_detection?call_id=c1&wait=30", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	start = time.Now()
	app.Handler().ServeHTTP(rec, req)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("request outlived its client: %v", d)
	}
}

func TestAgentDetectionSyntheticScore(t *testing.T) {
	app, w, cache := agentDetectionApp(t)
	cache.Update(model.TurnTaking{CallID: "c1", Timestamp: 5000, Parties: ttParties(0.1, 0.92, 4)})
	party := func(body map[string]any, i int) map[string]any { return body["parties"].([]any)[i].(map[string]any) }

	// No report of either stream yet: the keys are there, null.
	_, body := getJSON(t, app, "/agent_detection?call_id=c1")
	if v, ok := body["synthetic_score"]; !ok || v != nil {
		t.Errorf("top level without reports: %v", body)
	}
	if v, ok := party(body, 1)["synthetic_score"]; !ok || v != nil || party(body, 1)["synthetic_speech_s"] != nil {
		t.Errorf("party without reports: %v", party(body, 1))
	}

	callee := model.MediaStreamId{SrcIP: "10.0.0.2", SrcPort: 5000, DstIP: "10.0.0.1", DstPort: 4000, SSRC: 2, LinkID: "s-callee"}
	caller := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 4000, DstIP: "10.0.0.2", DstPort: 5000, SSRC: 1, LinkID: "s-caller"}
	early, later, final, provisional := 0.4, 0.7, 0.65, 0.3
	w.AddInterval(model.StreamReport{StreamID: callee, EndMs: 10000, HasSynthetic: true, SyntheticScore: &early, SyntheticSpeechS: 21})
	w.AddInterval(model.StreamReport{StreamID: callee, EndMs: 20000, HasSynthetic: true, SyntheticScore: &later, SyntheticSpeechS: 30})
	w.AddInterval(model.StreamReport{StreamID: caller, EndMs: 20000, HasSynthetic: true, SyntheticProvisional: &provisional, SyntheticSpeechS: 12})

	// The latest interval report of each stream; the class is still the
	// turn-taking one.
	_, body = getJSON(t, app, "/agent_detection?call_id=c1")
	if body["class"] != "agent" || body["synthetic_score"] != 0.7 {
		t.Errorf("live: %v", body)
	}
	if p := party(body, 1); p["synthetic_score"] != 0.7 || p["synthetic_speech_s"] != 30.0 || p["synthetic_provisional_score"] != nil {
		t.Errorf("callee live: %v", p)
	}
	if p := party(body, 0); p["synthetic_score"] != nil || p["synthetic_speech_s"] != 12.0 || p["synthetic_provisional_score"] != 0.3 {
		t.Errorf("caller live: %v", p)
	}
	// With party_ip the top-level score is that party's.
	if _, body := getJSON(t, app, "/agent_detection?call_id=c1&party_ip=10.0.0.1"); body["class"] != "human" || body["synthetic_score"] != nil {
		t.Errorf("party_ip: %v", body)
	}

	// A finished stream answers its final report.
	w.AddFinal(model.StreamReport{StreamID: callee, EndMs: 30000, FullReport: true, HasSynthetic: true, SyntheticScore: &final, SyntheticSpeechS: 41})
	_, body = getJSON(t, app, "/agent_detection?call_id=c1")
	if p := party(body, 1); p["synthetic_score"] != 0.65 || p["synthetic_speech_s"] != 41.0 {
		t.Errorf("callee final: %v", p)
	}
}

func TestAgentDetectionStreamsBeforeEstimate(t *testing.T) {
	app, w, cache := agentDetectionApp(t)
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200})
	callee := model.MediaStreamId{SrcIP: "10.0.0.2", SrcPort: 5000, DstIP: "10.0.0.1", DstPort: 4000, SSRC: 2, LinkID: "s-callee"}
	provisional := 0.8
	w.AddInterval(model.StreamReport{StreamID: callee, EndMs: 10000, SipCallID: "c1", HasSynthetic: true, SyntheticProvisional: &provisional, SyntheticSpeechS: 11})

	// No estimate yet: the stream is listed with its voice figures, and its
	// synthetic-sounding voice already gives the class.
	_, body := getJSON(t, app, "/agent_detection?call_id=c1")
	parties := body["parties"].([]any)
	if body["status"] != "none" || body["class"] != "agent" || body["class_source"] != "synthetic_provisional" ||
		body["party"] != 0.0 || body["score"] != nil || body["turns"] != 0.0 || len(parties) != 1 {
		t.Fatalf("body=%v", body)
	}
	p := parties[0].(map[string]any)
	if p["stream_id"] != "s-callee" || p["source"] != "10.0.0.2:5000" || p["has_score"] != false || p["class"] != "unknown" ||
		p["synthetic_provisional_score"] != 0.8 || p["synthetic_speech_s"] != 11.0 || p["synthetic_score"] != nil {
		t.Errorf("party=%v", p)
	}
	// The estimate's parties replace it.
	cache.Update(model.TurnTaking{CallID: "c1", Timestamp: 5000, Parties: ttParties(0.1, 0.92, 4)})
	if _, body := getJSON(t, app, "/agent_detection?call_id=c1"); len(body["parties"].([]any)) != 2 || body["status"] != "live" {
		t.Errorf("with estimate: %v", body)
	}
}

// While turn taking has no score, a synthetic-sounding voice answers "agent";
// any other voice says nothing, and a turn-taking score takes over.
func TestAgentDetectionClassFromVoice(t *testing.T) {
	app, w, cache := agentDetectionApp(t)
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200})
	callee := model.MediaStreamId{SrcIP: "10.0.0.2", SrcPort: 5000, DstIP: "10.0.0.1", DstPort: 4000, SSRC: 2, LinkID: "s-callee"}
	caller := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 4000, DstIP: "10.0.0.2", DstPort: 5000, SSRC: 1, LinkID: "s-caller"}
	get := func(query string) (map[string]any, string) {
		t.Helper()
		_, body := getJSON(t, app, "/agent_detection?call_id=c1"+query)
		_, text := getText(t, app, "/agent_detection?call_id=c1&format=text"+query)
		if want := textOf(body); want != text {
			t.Errorf("%q: json classes %v, text %q", query, body["classes"], text)
		}
		return body, text
	}

	// Speech, but no value yet; then a provisional value that reads human.
	w.AddInterval(model.StreamReport{StreamID: caller, EndMs: 10000, SipCallID: "c1", HasSynthetic: true, SyntheticSpeechS: 5})
	w.AddInterval(model.StreamReport{StreamID: callee, EndMs: 10000, SipCallID: "c1", HasSynthetic: true, SyntheticSpeechS: 5})
	if body, _ := get(""); body["class"] != "unknown" || body["class_source"] != nil || body["party"] != nil {
		t.Errorf("no value: %v", body)
	}
	low, high, score := 0.05, 0.75, 0.66
	w.AddInterval(model.StreamReport{StreamID: caller, EndMs: 20000, SipCallID: "c1", HasSynthetic: true, SyntheticProvisional: &low, SyntheticSpeechS: 11})
	if body, _ := get(""); body["class"] != "unknown" || body["class_source"] != nil {
		t.Errorf("low provisional: %v", body)
	}

	// The callee's provisional value sounds synthetic.
	w.AddInterval(model.StreamReport{StreamID: callee, EndMs: 20000, SipCallID: "c1", HasSynthetic: true, SyntheticProvisional: &high, SyntheticSpeechS: 11})
	body, text := get("")
	if text != "unknown/agent" || body["class_source"] != "synthetic_provisional" || body["party"] != 1.0 ||
		body["score"] != nil || body["synthetic_score"] != nil || body["status"] != "none" {
		t.Errorf("provisional: %v", body)
	}
	if body, _ := get("&party_ip=10.0.0.1"); body["class"] != "unknown" || body["party"] != nil {
		t.Errorf("party_ip of the human-sounding party: %v", body)
	}
	if body, _ := get("&party_ip=10.0.0.2"); body["class"] != "agent" || body["party"] != 1.0 {
		t.Errorf("party_ip of the synthetic-sounding party: %v", body)
	}
	// A waiting request returns on it.
	started := time.Now()
	if body, _ := get("&wait=5"); body["class"] != "agent" || time.Since(started) > 2*time.Second {
		t.Errorf("wait: %v after %v", body, time.Since(started))
	}

	// An estimate without a score keeps the voice class; the party index is
	// then that of the estimate's party.
	noScore := []model.TurnTakingParty{
		{StreamID: "s-callee", Source: "10.0.0.2:5000", Destination: "10.0.0.1:4000", Turns: 2},
		{StreamID: "s-caller", Source: "10.0.0.1:4000", Destination: "10.0.0.2:5000", Turns: 2},
	}
	cache.Update(model.TurnTaking{CallID: "c1", Timestamp: 21000, Parties: noScore})
	if body, _ := get(""); body["class"] != "agent" || body["party"] != 0.0 || body["turns"] != 2.0 || body["status"] != "live" {
		t.Errorf("estimate without a score: %v", body)
	}

	// The full score replaces the provisional value.
	w.AddInterval(model.StreamReport{StreamID: callee, EndMs: 30000, SipCallID: "c1", HasSynthetic: true, SyntheticScore: &score, SyntheticSpeechS: 21})
	if body, _ := get(""); body["class"] != "agent" || body["class_source"] != "synthetic" || body["synthetic_score"] != 0.66 {
		t.Errorf("full score: %v", body)
	}

	// A turn-taking score takes over, whatever it says; under min_turns the
	// voice answers again.
	cache.Update(model.TurnTaking{CallID: "c1", Timestamp: 31000, Parties: ttParties(0.1, 0.2, 3)})
	if body, _ := get(""); body["class"] != "human" || body["class_source"] != "turn_taking" {
		t.Errorf("turn taking: %v", body)
	}
	if body, _ := get("&min_turns=5"); body["class"] != "agent" || body["class_source"] != "synthetic" || body["party"] != 1.0 {
		t.Errorf("under min_turns: %v", body)
	}
}

// format=text answers every party's own class, joined by "/".
func TestAgentDetectionPartiesFormat(t *testing.T) {
	app, w, cache := agentDetectionApp(t)
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200})
	text := func(query string) (int, string) {
		t.Helper()
		return getText(t, app, "/agent_detection?call_id=c1&format=text"+query)
	}

	// Call known, no party yet: the call's class.
	if code, body := text(""); code != 200 || body != "unknown" {
		t.Errorf("no parties: %d %q", code, body)
	}

	// One party scored human, the other has no score.
	parties := ttParties(0.1, 0, 3)
	parties[1].HasScore = false
	cache.Update(model.TurnTaking{CallID: "c1", Timestamp: 20000, Parties: parties})
	if _, body := text(""); body != "human/unknown" {
		t.Errorf("one scored: %q", body)
	}
	_, js := getJSON(t, app, "/agent_detection?call_id=c1")
	if cl, _ := js["classes"].([]any); len(cl) != 2 || cl[0] != "human" || cl[1] != "unknown" {
		t.Errorf("json classes: %v", js["classes"])
	}

	// min_turns applies per party; party_ip picks one.
	cache.Update(model.TurnTaking{CallID: "c1", Timestamp: 30000, Parties: ttParties(0.1, 0.9, 3)})
	if _, body := text(""); body != "human/agent" {
		t.Errorf("both scored: %q", body)
	}
	if _, body := text("&min_turns=4"); body != "unknown/unknown" {
		t.Errorf("under min_turns: %q", body)
	}
	if _, body := text("&party_ip=10.0.0.2"); body != "agent" {
		t.Errorf("party_ip: %q", body)
	}
	if code, body := text("&party_ip=10.9.9.9"); code != 404 || body != "error" {
		t.Errorf("unmatched party_ip: %d %q", code, body)
	}
	if code, body := getText(t, app, "/agent_detection?call_id=nope&format=text"); code != 404 || body != "error" {
		t.Errorf("unknown call: %d %q", code, body)
	}
}
