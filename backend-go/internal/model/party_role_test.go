package model

import "testing"

func TestPartyRoles(t *testing.T) {
	a := TurnTakingParty{Source: "10.0.0.1:4000", Destination: "10.0.0.2:5000"}
	b := TurnTakingParty{Source: "10.0.0.2:5000", Destination: "10.0.0.1:4000"}
	for _, c := range []struct {
		name  string
		media CallMedia
		in    []TurnTakingParty
		roles []string
	}{
		{"no sdp", CallMedia{}, []TurnTakingParty{b, a}, []string{"", ""}},
		{"exact", CallMedia{Caller: []string{"10.0.0.1:4000"}, Callee: []string{"10.0.0.2:5000"}}, []TurnTakingParty{b, a}, []string{"callee", "caller"}},
		// The caller behind a NAT: its SDP shows a private address; the
		// callee's address still decides, and the caller's port differs.
		{"nat", CallMedia{Caller: []string{"192.168.1.5:7000"}, Callee: []string{"10.0.0.2:5000"}}, []TurnTakingParty{b, a}, []string{"callee", "caller"}},
		{"port only differs", CallMedia{Caller: []string{"10.0.0.1:9999"}}, []TurnTakingParty{a, b}, []string{"caller", "callee"}},
		// Both on one host: the IPs alone cannot tell, the ports do.
		{"one host", CallMedia{Caller: []string{"10.0.0.1:4000"}, Callee: []string{"10.0.0.1:6000"}},
			[]TurnTakingParty{{Source: "10.0.0.1:6000", Destination: "10.0.0.1:4000"}, {Source: "10.0.0.1:4000", Destination: "10.0.0.1:6000"}},
			[]string{"callee", "caller"}},
		{"clash", CallMedia{Caller: []string{"10.0.0.1:4000", "10.0.0.2:5000"}}, []TurnTakingParty{a, b}, []string{"", ""}},
	} {
		got := c.media.Roles(c.in)
		if len(got) != len(c.roles) || got[0] != c.roles[0] || got[1] != c.roles[1] {
			t.Errorf("%s: roles %v, want %v", c.name, got, c.roles)
		}
		ordered := c.media.Order(c.in)
		if c.roles[0] == "callee" && ordered[0] != c.in[1] {
			t.Errorf("%s: not reordered: %v", c.name, ordered)
		}
		if c.roles[0] != "callee" && ordered[0] != c.in[0] {
			t.Errorf("%s: reordered: %v", c.name, ordered)
		}
	}
}
