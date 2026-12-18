package webhook

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
	"github.com/sevana-ou/vq-db/internal/db"
	"github.com/sevana-ou/vq-db/internal/model"
)

// ----- hub (event building), without HTTP ----- //

type capture struct{ events []Event }

func (c *capture) emit(e Event) { c.events = append(c.events, e) }

func (c *capture) types() []string {
	var out []string
	for _, e := range c.events {
		out = append(out, e.Type)
	}
	return out
}

func (c *capture) last(t *testing.T) Event {
	t.Helper()
	if len(c.events) == 0 {
		t.Fatal("no event")
	}
	return c.events[len(c.events)-1]
}

func testHub(conn *db.Writer) (*hub, *capture) {
	c := &capture{}
	var h *hub
	clock := int64(1_700_000_000_000)
	if conn != nil {
		h = newHub(conn.DB(), "https://vq.example/", 3.6, func() int64 { return clock }, c.emit)
	} else {
		h = newHub(nil, "", 3.6, func() int64 { return clock }, c.emit)
	}
	return h, c
}

var sid = model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 4000, DstIP: "10.0.0.2", DstPort: 5000, SSRC: 77, LinkID: "uuid-1"}

func f(v float64) *float64 { return &v }

func report(mos float64, final bool) model.StreamReport {
	return model.StreamReport{StreamID: sid, StartMs: 1000, EndMs: 11000, StartStreamMs: 1000, SevanaMOS: f(mos),
		RTPPacketCounter: 495, LostPacketCounter: 5, Codec: "PCMA", FullReport: final,
		SipCallID: "call-1@pbx", SipPeerA: "sip:bob@pbx", SipPeerB: "sip:alice@pbx"}
}

func callStart() model.SipCallStart {
	return model.SipCallStart{CallID: "call-1@pbx", Timestamp: 5000, InviteTimestamp: 3000, SetupCode: 200,
		Caller: model.SipPeer{Aor: "sip:alice@pbx", UserAgent: "Phone/1"}, Callee: model.SipPeer{Aor: "sip:bob@pbx", UserAgent: "PBX/2"}}
}

func TestCallEventsCarryFromToCallID(t *testing.T) {
	h, c := testHub(nil)
	h.observe(callStart())
	ev := c.last(t)
	if ev.Type != CallStarted || ev.From != "sip:alice@pbx" || ev.To != "sip:bob@pbx" || ev.CallID != "call-1@pbx" {
		t.Fatalf("call.started: %+v", ev)
	}
	sip := ev.Data["sip"].(map[string]any)
	if sip["from"] != "sip:alice@pbx" || sip["to"] != "sip:bob@pbx" || sip["call_id"] != "call-1@pbx" || sip["from_user_agent"] != "Phone/1" {
		t.Errorf("sip block: %v", sip)
	}
	if ev.Data["post_dial_delay_ms"] != int64(2000) {
		t.Errorf("post-dial delay: %v", ev.Data["post_dial_delay_ms"])
	}
	// the end carries only the Call-ID on the bus: From / To come from the start
	h.observe(model.SipCallEnd{CallID: "call-1@pbx", Timestamp: 9000, Duration: 4000, HasBye: true, ByeDirection: 2})
	ev = c.last(t)
	sip = ev.Data["sip"].(map[string]any)
	if ev.Type != CallEnded || sip["from"] != "sip:alice@pbx" || sip["to"] != "sip:bob@pbx" || ev.Data["bye_direction"] != "callee_to_caller" {
		t.Errorf("call.ended: %+v", ev)
	}
	h.observe(model.CallHealth{CallID: "call-1@pbx", StreamCount: 2, Warnings: []model.CallHealthWarning{{Code: "one_way_audio"}}})
	if ev = c.last(t); ev.Type != CallHealth || ev.Data["healthy"] != false || ev.From != "sip:alice@pbx" {
		t.Errorf("call.health: %+v", ev)
	}
	h.observe(model.SipCallFailed{CallID: "call-2", Reason: 1, ResponseCode: 486, Caller: model.SipPeer{Aor: "sip:a@x"}, Callee: model.SipPeer{Aor: "sip:b@x"}})
	if ev = c.last(t); ev.Type != CallFailed || ev.Data["reason"] != "rejected" || ev.To != "sip:b@x" {
		t.Errorf("call.failed: %+v", ev)
	}
}

func TestCallLookupFromDatabase(t *testing.T) {
	w := testWriter(t)
	if err := w.AddSipCallStart(callStart()); err != nil {
		t.Fatal(err)
	}
	h, c := testHub(w) // vq-db restarted: the call started before
	h.observe(model.SipCallEnd{CallID: "call-1@pbx", Timestamp: 9000})
	sip := c.last(t).Data["sip"].(map[string]any)
	if sip["from"] != "sip:alice@pbx" || sip["to"] != "sip:bob@pbx" {
		t.Errorf("sip from the database: %v", sip)
	}
	if l := c.last(t).Data["links"].(map[string]any); l["call"] != "https://vq.example/ui/sip-call/call-1@pbx" {
		t.Errorf("links: %v", l)
	}
}

func TestStreamEvents(t *testing.T) {
	h, c := testHub(nil)
	h.observe(sid)
	if len(c.events) != 0 {
		t.Fatalf("stream.started before the first report: %v", c.types())
	}
	// no call start seen: the report's parties, direction unknown
	h.observe(report(4.1, false))
	if got := c.types(); !reflect.DeepEqual(got, []string{StreamStarted, StreamReport}) {
		t.Fatalf("types: %v", got)
	}
	sip := c.events[0].Data["sip"].(map[string]any)
	if sip["from"] != "sip:bob@pbx" || sip["direction_known"] != false || sip["call_id"] != "call-1@pbx" {
		t.Errorf("stream.started sip: %v", sip)
	}
	if st := c.events[0].Data["stream"].(map[string]any); st["link_id"] != "uuid-1" || st["ssrc"] != uint32(77) {
		t.Errorf("stream block: %v", st)
	}
	m := c.events[1].Data
	if m["packet_loss_percent"] != 1.0 || m["sevana_mos"] != 4.1 || m["codec"] != "PCMA" {
		t.Errorf("report metrics: %v", m)
	}
	// once the call start is known, From / To are the signalling's
	h.observe(callStart())
	h.observe(report(4.0, true))
	ev := c.last(t)
	sip = ev.Data["sip"].(map[string]any)
	if ev.Type != StreamEnded || ev.Data["reason"] != "final" || sip["from"] != "sip:alice@pbx" || sip["direction_known"] != nil {
		t.Errorf("stream.ended: %+v", ev)
	}
	// a ghost final
	h.observe(sid)
	h.observeGhost(report(4.0, false))
	if ev = c.last(t); ev.Type != StreamEnded || ev.Data["reason"] != "ghost" {
		t.Errorf("ghost: %+v", ev)
	}
	// a stream with no SIP
	other := report(4.2, true)
	other.SipCallID, other.SipPeerA, other.SipPeerB = "", "", ""
	h.observe(other)
	if ev = c.last(t); ev.Data["sip"].(map[string]any) != nil {
		t.Errorf("no-SIP stream: %v", ev.Data["sip"])
	}
}

func TestStreamQualityHysteresis(t *testing.T) {
	h, c := testHub(nil)
	var states []string
	for _, mos := range []float64{4.0, 3.5, 3.4, 3.65, 3.71, 3.0} {
		c.events = nil
		h.observe(report(mos, false))
		for _, e := range c.events {
			if e.Type == StreamQuality {
				states = append(states, e.Data["state"].(string))
			}
		}
	}
	if want := []string{"poor", "good", "poor"}; !reflect.DeepEqual(states, want) {
		t.Errorf("quality states %v, want %v", states, want)
	}
}

func TestSyntheticOnEveryChange(t *testing.T) {
	h, c := testHub(nil)
	rep := func(score *float64, speech float64, final bool) {
		r := report(4, final)
		r.HasSynthetic, r.SyntheticScore, r.SyntheticSpeechS = true, score, speech
		h.observe(r)
	}
	count := func() int {
		n := 0
		for _, e := range c.events {
			if e.Type == StreamSynthetic {
				n++
			}
		}
		return n
	}
	rep(nil, 5, false)      // first: sent
	rep(nil, 5, false)      // same: not sent
	rep(nil, 9, false)      // speech grew: sent
	rep(f(0.4), 21, false)  // a score: sent
	rep(f(0.4), 21, false)  // same: not sent
	rep(f(0.42), 31, false) // sent
	rep(f(0.42), 31, true)  // final: always
	if n := count(); n != 5 {
		t.Errorf("synthetic events: %d, want 5 (%v)", n, c.types())
	}
	if ev := c.last(t); ev.Type != StreamEnded {
		t.Errorf("last: %s", ev.Type)
	}
}

func party(stream string, score float64, turns uint32) model.TurnTakingParty {
	return model.TurnTakingParty{StreamID: stream, Source: "10.0.0.1:4000", HasScore: true, Score: score, Turns: turns}
}

func TestAgentDetectionOnEveryChange(t *testing.T) {
	h, c := testHub(nil)
	h.observe(callStart())
	c.events = nil
	tt := func(final bool, parties ...model.TurnTakingParty) {
		h.observe(model.TurnTaking{CallID: "call-1@pbx", Final: final, Parties: parties})
	}
	tt(false, party("a", 0.5, 3), party("b", 0.2, 3))
	tt(false, party("a", 0.5, 3), party("b", 0.2, 3)) // nothing changed
	tt(false, party("a", 0.5, 4), party("b", 0.2, 3)) // turns only
	tt(false, party("a", 0.81, 5), party("b", 0.2, 3))
	tt(true, party("a", 0.81, 5), party("b", 0.2, 3)) // final, unchanged: still sent
	if len(c.events) != 4 {
		t.Fatalf("events: %d, want 4", len(c.events))
	}
	ev := c.events[2]
	if _, ok := ev.Data["changed"]; ok {
		t.Error("the payload carries a changed list")
	}
	p := ev.Data["parties"].([]map[string]any)[0]
	if p["score"] != 0.81 || p["previous_score"] != 0.5 || p["class"] != "agent" {
		t.Errorf("party: %v", p)
	}
	if ev.From != "sip:alice@pbx" || ev.Data["sip"].(map[string]any)["to"] != "sip:bob@pbx" {
		t.Errorf("sip: %+v", ev)
	}
	if !c.events[3].final || c.events[3].Data["final"] != true {
		t.Error("final not marked")
	}
}

func TestMinScoreChange(t *testing.T) {
	r := &runner{lastScores: map[string]map[string]float64{}}
	ev := func(score float64, final bool) Event {
		return Event{Type: CallAgentDetection, CallID: "c", final: final, scores: map[string]float64{"a": score}}
	}
	var got []bool
	for _, e := range []Event{ev(0.5, false), ev(0.52, false), ev(0.54, false), ev(0.56, false), ev(0.56, true)} {
		got = append(got, r.wantsAgentDetection(e, 0.05))
	}
	// 0.5 first; 0.52 and 0.54 are within 0.05 of the last sent; 0.56 is not
	if want := []bool{true, false, false, true, true}; !reflect.DeepEqual(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
}

// ----- delivery ----- //

type receiver struct {
	mu       sync.Mutex
	bodies   []map[string]any
	headers  []http.Header
	failNext int
	srv      *httptest.Server
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.failNext > 0 {
			r.failNext--
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		raw, _ := io.ReadAll(req.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m["_raw"] = string(raw)
		r.bodies = append(r.bodies, m)
		r.headers = append(r.headers, req.Header.Clone())
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) wait(t *testing.T, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		if len(r.bodies) >= n {
			out := append([]map[string]any(nil), r.bodies...)
			r.mu.Unlock()
			return out
		}
		r.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("got %d deliveries, want %d", len(r.bodies), n)
	return nil
}

func testWriter(t *testing.T) *db.Writer {
	t.Helper()
	conn, err := db.Open("sqlite3", "db=:memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	w := db.NewWriter(conn, "agent", "Agent")
	if err := w.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	return w
}

func testService(t *testing.T, w *db.Writer, subs ...api.WebhookSubscription) *Service {
	t.Helper()
	opts := Options{InstanceID: "probe-1", InstanceName: "Probe", GoodMos: 3.6, File: subs, UIEditable: true,
		Backoff: []time.Duration{time.Millisecond, time.Millisecond}, Timeout: 2 * time.Second}
	var s *Service
	if w != nil {
		s = NewService(w.DB(), opts)
	} else {
		s = NewService(nil, opts)
	}
	t.Cleanup(s.Close)
	return s
}

func TestDeliveryFilterAndSignature(t *testing.T) {
	rcv := newReceiver(t)
	s := testService(t, nil,
		api.WebhookSubscription{Name: "crm", URL: rcv.srv.URL + "/hook", Enabled: true, Secret: "s3cret",
			Authorization: "Bearer tok", Events: []string{CallStarted, CallEnded}, Filter: []string{"ALICE"}},
		api.WebhookSubscription{Name: "off", URL: rcv.srv.URL + "/off", Enabled: false, Events: []string{CallStarted}})
	s.Observe(callStart())
	s.Observe(model.SipCallStart{CallID: "other", Caller: model.SipPeer{Aor: "sip:carol@pbx"}, Callee: model.SipPeer{Aor: "sip:dave@pbx"}})
	s.Observe(model.SipReinvite{CallID: "call-1@pbx"}) // not chosen
	s.Observe(model.SipCallEnd{CallID: "call-1@pbx", Timestamp: 9000})
	bodies := rcv.wait(t, 2)
	time.Sleep(20 * time.Millisecond)
	if len(rcv.bodies) != 2 {
		t.Fatalf("deliveries: %d", len(rcv.bodies))
	}
	b := bodies[0]
	if b["type"] != CallStarted || b["seq"] != 1.0 || b["subscription"] != "crm" || b["instance"].(map[string]any)["id"] != "probe-1" {
		t.Errorf("envelope: %v", b)
	}
	if sip := b["data"].(map[string]any)["sip"].(map[string]any); sip["from"] != "sip:alice@pbx" || sip["to"] != "sip:bob@pbx" {
		t.Errorf("sip: %v", sip)
	}
	if bodies[1]["type"] != CallEnded || bodies[1]["seq"] != 2.0 {
		t.Errorf("second: %v", bodies[1])
	}
	h := rcv.headers[0]
	if h.Get("Authorization") != "Bearer tok" || h.Get("X-VQ-Event") != CallStarted || h.Get("X-VQ-Delivery") != b["id"] {
		t.Errorf("headers: %v", h)
	}
	sig := h.Get("X-VQ-Signature")
	ts := strings.TrimPrefix(strings.Split(sig, ",")[0], "t=")
	var tsN int64
	_ = json.Unmarshal([]byte(ts), &tsN)
	if sig != Sign("s3cret", tsN, []byte(b["_raw"].(string))) {
		t.Errorf("signature %q does not verify", sig)
	}
}

func TestRetryAndGiveUp(t *testing.T) {
	rcv := newReceiver(t)
	rcv.failNext = 2 // two 503s, then OK: delivered on the third attempt
	s := testService(t, nil, api.WebhookSubscription{Name: "r", URL: rcv.srv.URL, Enabled: true, Events: []string{CallStarted}})
	s.Observe(callStart())
	rcv.wait(t, 1)
	// the receiver has the body before the sender has recorded the answer
	deadline0 := time.Now().Add(2 * time.Second)
	for s.Stats()["cfg-1"].Delivered == 0 && time.Now().Before(deadline0) {
		time.Sleep(5 * time.Millisecond)
	}
	st := s.Stats()["cfg-1"]
	if st.Delivered != 1 || st.Retries != 2 || st.Failed != 0 || len(st.Recent) != 3 || st.Recent[1].Status != 503 {
		t.Errorf("stats: %+v", st)
	}
	rcv.mu.Lock()
	rcv.failNext = 3 // more than the retries: given up
	rcv.mu.Unlock()
	s.Observe(callStart())
	deadline := time.Now().Add(2 * time.Second)
	for s.Stats()["cfg-1"].Failed == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if st := s.Stats()["cfg-1"]; st.Failed != 1 || st.LastError != "HTTP 503" {
		t.Errorf("give up: %+v", st)
	}
}

func TestQueueFullDrops(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	opts := Options{QueueSize: 1, Timeout: 5 * time.Second, File: []api.WebhookSubscription{{URL: srv.URL, Enabled: true, Events: []string{CallStarted}}}}
	s := NewService(nil, opts)
	defer func() { go s.Close() }()
	for i := 0; i < 5; i++ {
		s.Observe(callStart())
		time.Sleep(10 * time.Millisecond)
	}
	// one in flight, one queued, three dropped
	if st := s.Stats()["cfg-1"]; st.Dropped != 3 {
		t.Errorf("dropped: %+v", st)
	}
}

func TestSaveResetAndValidate(t *testing.T) {
	w := testWriter(t)
	file := api.WebhookSubscription{Name: "from file", URL: "http://a.example/", Enabled: true, Events: []string{CallEnded}}
	s := testService(t, w, file)
	if s.FromUI() || len(s.Subscriptions()) != 1 {
		t.Fatal("config file's list not in force")
	}
	for _, bad := range []api.WebhookSubscription{
		{URL: "ftp://x/", Events: []string{CallEnded}},
		{URL: "http://x/"},
		{URL: "http://x/", Events: []string{"call.nope"}},
		{URL: "http://x/", Events: []string{CallEnded}, MinScoreChange: 2},
		{URL: "http://x/", Events: []string{CallEnded}, Authorization: "a\r\nX-Evil: 1"},
	} {
		if err := s.Save([]api.WebhookSubscription{bad}); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	err := s.Save([]api.WebhookSubscription{{URL: "https://b.example/x", Enabled: true, Events: []string{CallStarted, CallStarted}, Filter: []string{" Bob ", ""}}})
	if err != nil {
		t.Fatal(err)
	}
	got := s.Subscriptions()[0]
	if got.Name != "b.example" || !reflect.DeepEqual(got.Events, []string{CallStarted}) || !reflect.DeepEqual(got.Filter, []string{"bob"}) || got.ID == "" {
		t.Errorf("normalized: %+v", got)
	}
	// a new process reads the saved list
	s2 := testService(t, w, file)
	if !s2.FromUI() || s2.Subscriptions()[0].URL != "https://b.example/x" {
		t.Errorf("not persisted: %+v", s2.Subscriptions())
	}
	if err := s2.Reset(); err != nil || s2.FromUI() || s2.Subscriptions()[0].Name != "from file" {
		t.Errorf("reset: %v %+v", err, s2.Subscriptions())
	}
	// an empty filter means every call
	if v, _ := Validate(api.WebhookSubscription{URL: "http://x/", Events: []string{CallEnded}}); !reflect.DeepEqual(v.Filter, []string{"*"}) {
		t.Errorf("default filter: %v", v.Filter)
	}
}

func TestTestPing(t *testing.T) {
	rcv := newReceiver(t)
	s := testService(t, nil, api.WebhookSubscription{URL: rcv.srv.URL, Enabled: false, Events: []string{CallEnded}})
	res := s.Test(context.Background(), "cfg-1")
	if res.Status != 200 || res.Error != "" {
		t.Errorf("test: %+v", res)
	}
	if b := rcv.wait(t, 1)[0]; b["type"] != Ping || b["seq"] != 0.0 {
		t.Errorf("ping: %v", b)
	}
	if res := s.Test(context.Background(), "nope"); res.Error == "" {
		t.Error("unknown id accepted")
	}
}

func TestNoWorkWithoutSubscribers(t *testing.T) {
	s := testService(t, nil)
	s.Observe(sid)
	s.Observe(report(3.0, false))
	s.Observe(report(3.0, true))
	if len(s.Stats()) != 0 {
		t.Error("stats without subscriptions")
	}
}

// call.agent_detection lists the caller's party first, by the SDP media
// addresses, also for a call that started before vq-db did.
func TestAgentDetectionCallerFirst(t *testing.T) {
	start := callStart()
	start.Caller.RtpAddresses = []string{"10.0.0.1:4000"}
	start.Callee.RtpAddresses = []string{"10.0.0.2:5000"}
	callee := model.TurnTakingParty{StreamID: "b", Source: "10.0.0.2:5000", Destination: "10.0.0.1:4000", HasScore: true, Score: 0.9, Turns: 4}
	caller := model.TurnTakingParty{StreamID: "a", Source: "10.0.0.1:4000", Destination: "10.0.0.2:5000", HasScore: true, Score: 0.1, Turns: 4}
	check := func(name string, h *hub, c *capture) {
		t.Helper()
		h.observe(model.TurnTaking{CallID: "call-1@pbx", Parties: []model.TurnTakingParty{callee, caller}})
		ps := c.last(t).Data["parties"].([]map[string]any)
		if ps[0]["stream_id"] != "a" || ps[0]["role"] != "caller" || ps[1]["stream_id"] != "b" || ps[1]["role"] != "callee" {
			t.Errorf("%s: parties %v", name, ps)
		}
	}
	h, c := testHub(nil)
	h.observe(start)
	check("live", h, c)

	w := testWriter(t)
	if err := w.AddSipCallStart(start); err != nil {
		t.Fatal(err)
	}
	h, c = testHub(w)
	check("from the database", h, c)

	// No SDP: vq-core's order, no role.
	h, c = testHub(nil)
	h.observe(callStart())
	h.observe(model.TurnTaking{CallID: "call-1@pbx", Parties: []model.TurnTakingParty{callee, caller}})
	if ps := c.last(t).Data["parties"].([]map[string]any); ps[0]["stream_id"] != "b" || ps[0]["role"] != nil {
		t.Errorf("no sdp: %v", ps)
	}
}
