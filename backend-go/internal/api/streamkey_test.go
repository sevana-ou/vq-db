package api

import (
	"net/url"
	"testing"

	"github.com/sevana-ou/vq-db/internal/model"
)

// Network-only streams all carry the zero id: each is still its own stream,
// named by its database row, and the zero id names none of them.
func TestZeroIDStreamsKeptApart(t *testing.T) {
	app, w, _ := agentDetectionApp(t)
	a := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 4000, DstIP: "10.0.0.2", DstPort: 5000, SSRC: 1, LinkID: ZeroStreamID}
	b := model.MediaStreamId{SrcIP: "10.0.0.3", SrcPort: 6000, DstIP: "10.0.0.4", DstPort: 7000, SSRC: 2, LinkID: ZeroStreamID}
	w.AddInterval(model.StreamReport{StreamID: a, StartMs: 1000, EndMs: 11000, Codec: "PCMA", SipCallID: "ca"})
	w.AddFinal(model.StreamReport{StreamID: a, StartMs: 1000, EndMs: 21000, Codec: "PCMA", SipCallID: "ca", FullReport: true})
	w.AddInterval(model.StreamReport{StreamID: b, StartMs: 5000, EndMs: 15000, Codec: "PCMU", SipCallID: "cb"})
	w.AddInterval(model.StreamReport{StreamID: b, StartMs: 5000, EndMs: 25000, Codec: "PCMU", SipCallID: "cb"})
	w.AddFinal(model.StreamReport{StreamID: b, StartMs: 5000, EndMs: 30000, Codec: "PCMU", SipCallID: "cb", FullReport: true})

	keys := map[string]string{}
	for call, src := range map[string]string{"ca": "10.0.0.1:4000", "cb": "10.0.0.3:6000"} {
		streams, err := CallStreams(app.deps.DB, nil, call, 50, 0.8)
		if err != nil || len(streams) != 1 {
			t.Fatalf("%s: %v %v", call, streams, err)
		}
		s := streams[0]
		key, _ := s["stream_id"].(string)
		if key == ZeroStreamID || key == "" || s["ref_id"] != ZeroStreamID || s["source"] != src {
			t.Fatalf("%s: stream %v", call, s)
		}
		keys[call] = key
	}
	if keys["ca"] == keys["cb"] {
		t.Fatalf("one key for two streams: %v", keys)
	}

	code, body := getJSON(t, app, "/streamhistory?stream_id="+url.QueryEscape(keys["cb"]))
	if code != 200 || len(body["chunks"].([]any)) != 2 || body["codec"] != "PCMU" || body["source"] != "10.0.0.3:6000" {
		t.Fatalf("history of cb: %d %v", code, body)
	}
	if c0 := body["chunks"].([]any)[0].(map[string]any); c0["link_id"] != keys["cb"] {
		t.Errorf("chunk link: %v", c0["link_id"])
	}
	if code, body := getJSON(t, app, "/streamhistory?stream_id="+keys["ca"]); code != 200 || len(body["chunks"].([]any)) != 1 || body["codec"] != "PCMA" {
		t.Errorf("history of ca: %d %v", code, body)
	}
	if code, _ := getJSON(t, app, "/streamhistory?stream_id="+ZeroStreamID); code != 404 {
		t.Errorf("zero id: %d, want 404", code)
	}
	if code, _ := getJSON(t, app, "/streamhistory?stream_id=db-999"); code != 404 {
		t.Errorf("unknown row: %d", code)
	}
}

// Parties of a turn-taking estimate with the zero id (vq-core's network-only
// streams) take the voice of their own call's decoded stream with the same
// addresses, each its own.
func TestAgentDetectionZeroIDParties(t *testing.T) {
	app, w, cache := agentDetectionApp(t)
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200})
	high, low := 0.8, 0.05
	for _, s := range []struct {
		id    model.MediaStreamId
		score *float64
	}{
		{model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 4000, DstIP: "10.0.0.2", DstPort: 5000, SSRC: 1, LinkID: "dec-a"}, &low},
		{model.MediaStreamId{SrcIP: "10.0.0.2", SrcPort: 5000, DstIP: "10.0.0.1", DstPort: 4000, SSRC: 2, LinkID: "dec-b"}, &high},
		{model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 4000, DstIP: "10.0.0.2", DstPort: 5000, SSRC: 1, LinkID: ZeroStreamID}, nil},
		{model.MediaStreamId{SrcIP: "10.0.0.2", SrcPort: 5000, DstIP: "10.0.0.1", DstPort: 4000, SSRC: 2, LinkID: ZeroStreamID}, nil},
	} {
		w.AddFinal(model.StreamReport{StreamID: s.id, StartMs: 1000, EndMs: 30000, SipCallID: "c1", FullReport: true,
			HasSynthetic: s.score != nil, SyntheticScore: s.score, SyntheticSpeechS: 21})
	}
	// Another call's network-only stream must not lend its figures.
	other := model.MediaStreamId{SrcIP: "10.9.9.9", SrcPort: 1, DstIP: "10.9.9.8", DstPort: 2, SSRC: 3, LinkID: ZeroStreamID}
	w.AddFinal(model.StreamReport{StreamID: other, StartMs: 1000, EndMs: 40000, SipCallID: "c2", FullReport: true})

	cache.Update(model.TurnTaking{CallID: "c1", Timestamp: 30000, Final: true, Parties: []model.TurnTakingParty{
		{StreamID: ZeroStreamID, Source: "10.0.0.1:4000", Destination: "10.0.0.2:5000", Turns: 2},
		{StreamID: ZeroStreamID, Source: "10.0.0.2:5000", Destination: "10.0.0.1:4000", Turns: 2},
	}})
	_, body := getJSON(t, app, "/agent_detection?call_id=c1")
	parties := body["parties"].([]any)
	if len(parties) != 2 || parties[0].(map[string]any)["synthetic_score"] != 0.05 || parties[1].(map[string]any)["synthetic_score"] != 0.8 {
		t.Fatalf("parties: %v", parties)
	}
	if body["class"] != "agent" || body["party"] != 1.0 || body["class_source"] != "synthetic" {
		t.Errorf("class from the second party's voice: %v", body)
	}
	if _, body := getJSON(t, app, "/agent_detection?call_id=c1&party_ip=10.0.0.1"); body["class"] != "unknown" {
		t.Errorf("first party: %v", body)
	}
}

// Before the first estimate the call's streams stand in for the parties; a
// network-only record of a flow that also has a decoded stream is left out.
func TestCallStreamPartiesSkipZeroTwins(t *testing.T) {
	app, w, _ := agentDetectionApp(t)
	dec := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 4000, DstIP: "10.0.0.2", DstPort: 5000, SSRC: 1, LinkID: "dec-a"}
	twin := dec
	twin.LinkID = ZeroStreamID
	lone := model.MediaStreamId{SrcIP: "10.0.0.2", SrcPort: 5000, DstIP: "10.0.0.1", DstPort: 4000, SSRC: 2, LinkID: ZeroStreamID}
	for _, id := range []model.MediaStreamId{twin, dec, lone} {
		w.AddInterval(model.StreamReport{StreamID: id, StartMs: 1000, EndMs: 11000, SipCallID: "c1"})
	}
	got := app.callStreamParties("c1")
	if len(got) != 2 || got[0].StreamID != "dec-a" || got[1].Source != "10.0.0.2:5000" {
		t.Errorf("parties: %+v", got)
	}
}
