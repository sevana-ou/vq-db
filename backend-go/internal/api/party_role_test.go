package api

import (
	"testing"

	"github.com/sevana-ou/vq-db/internal/model"
)

// The parties come caller first, whatever vq-core's order, by the media
// addresses the peers advertised in SDP.
func TestAgentDetectionCallerFirst(t *testing.T) {
	app, w, cache := agentDetectionApp(t)
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200,
		Caller: model.SipPeer{Aor: "sip:alice@x", RtpAddresses: []string{"10.0.0.1:4000"}},
		Callee: model.SipPeer{Aor: "sip:bot@x", RtpAddresses: []string{"10.0.0.2:5000"}}})
	// vq-core lists the callee first (it spoke first); it sounds human, the
	// caller has no score yet.
	parties := ttParties(0, 0.1, 3)
	parties[0], parties[1] = parties[1], parties[0]
	parties[1].HasScore = false
	cache.Update(model.TurnTaking{CallID: "c1", Timestamp: 20000, Parties: parties})

	if _, body := getText(t, app, "/agent_detection?call_id=c1&format=text"); body != "unknown/human" {
		t.Errorf("text: %q", body)
	}
	_, body := getJSON(t, app, "/agent_detection?call_id=c1")
	ps := body["parties"].([]any)
	p0, p1 := ps[0].(map[string]any), ps[1].(map[string]any)
	if p0["role"] != "caller" || p0["source"] != "10.0.0.1:4000" || p1["role"] != "callee" || body["party"] != 1.0 || body["class"] != "human" {
		t.Errorf("json: %v", body)
	}
}
