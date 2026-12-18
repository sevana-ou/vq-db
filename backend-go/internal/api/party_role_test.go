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

func TestPartyRoles(t *testing.T) {
	a := model.TurnTakingParty{Source: "10.0.0.1:4000", Destination: "10.0.0.2:5000"}
	b := model.TurnTakingParty{Source: "10.0.0.2:5000", Destination: "10.0.0.1:4000"}
	for _, c := range []struct {
		name  string
		media callMedia
		in    []model.TurnTakingParty
		roles []string
	}{
		{"no sdp", callMedia{}, []model.TurnTakingParty{b, a}, []string{"", ""}},
		{"exact", callMedia{caller: []string{"10.0.0.1:4000"}, callee: []string{"10.0.0.2:5000"}}, []model.TurnTakingParty{b, a}, []string{"callee", "caller"}},
		// The caller behind a NAT: its SDP shows a private address; the
		// callee's address still decides, and the caller's port differs.
		{"nat", callMedia{caller: []string{"192.168.1.5:7000"}, callee: []string{"10.0.0.2:5000"}}, []model.TurnTakingParty{b, a}, []string{"callee", "caller"}},
		{"port only differs", callMedia{caller: []string{"10.0.0.1:9999"}}, []model.TurnTakingParty{a, b}, []string{"caller", "callee"}},
		// Both on one host: the IPs alone cannot tell, the ports do.
		{"one host", callMedia{caller: []string{"10.0.0.1:4000"}, callee: []string{"10.0.0.1:6000"}},
			[]model.TurnTakingParty{{Source: "10.0.0.1:6000", Destination: "10.0.0.1:4000"}, {Source: "10.0.0.1:4000", Destination: "10.0.0.1:6000"}},
			[]string{"callee", "caller"}},
		{"clash", callMedia{caller: []string{"10.0.0.1:4000", "10.0.0.2:5000"}}, []model.TurnTakingParty{a, b}, []string{"", ""}},
	} {
		got := c.media.roles(c.in)
		if len(got) != len(c.roles) || got[0] != c.roles[0] || got[1] != c.roles[1] {
			t.Errorf("%s: roles %v, want %v", c.name, got, c.roles)
		}
		ordered := c.media.order(c.in)
		if c.roles[0] == "callee" && ordered[0] != c.in[1] {
			t.Errorf("%s: not reordered: %v", c.name, ordered)
		}
		if c.roles[0] != "callee" && ordered[0] != c.in[0] {
			t.Errorf("%s: reordered: %v", c.name, ordered)
		}
	}
}
