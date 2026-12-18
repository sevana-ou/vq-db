package model

import (
	"net"
	"sort"
)

// Party roles in a SIP call.
const (
	RoleCaller = "caller"
	RoleCallee = "callee"
)

// CallMedia is what tells a call's caller from its callee in RTP: the media
// addresses ("ip:port") each peer advertised in SDP. Shared by the API and the
// webhooks, so that both list a call's parties alike: caller first.
type CallMedia struct{ Caller, Callee []string }

// Known tells whether any SDP address is there to go by.
func (m CallMedia) Known() bool { return len(m.Caller) > 0 || len(m.Callee) > 0 }

// addrIn tells whether addr ("ip:port") is one of list; ipOnly compares the
// IPs alone (a NAT may change the port, rarely the address).
func addrIn(addr string, list []string, ipOnly bool) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, a := range list {
		h, p, err := net.SplitHostPort(a)
		if err != nil {
			continue
		}
		if other := net.ParseIP(h); other != nil && other.Equal(ip) && (ipOnly || p == port) {
			return true
		}
	}
	return false
}

// Role tells whose stream a party sends: the caller's when it comes from the
// caller's SDP address or goes to the callee's, and the other way round;
// the full address first, then the IP alone. "" when that does not decide.
func (m CallMedia) Role(p TurnTakingParty) string {
	for _, ipOnly := range []bool{false, true} {
		asCaller := addrIn(p.Source, m.Caller, ipOnly) || addrIn(p.Destination, m.Callee, ipOnly)
		asCallee := addrIn(p.Source, m.Callee, ipOnly) || addrIn(p.Destination, m.Caller, ipOnly)
		switch {
		case asCaller && !asCallee:
			return RoleCaller
		case asCallee && !asCaller:
			return RoleCallee
		}
	}
	return ""
}

// Roles gives every party its role, in the order of parties. Of two parties
// one known role gives the other its; roles that clash are dropped.
func (m CallMedia) Roles(parties []TurnTakingParty) []string {
	out := make([]string, len(parties))
	if !m.Known() {
		return out
	}
	for i, p := range parties {
		out[i] = m.Role(p)
	}
	if len(out) == 2 {
		other := map[string]string{RoleCaller: RoleCallee, RoleCallee: RoleCaller}
		switch {
		case out[0] != "" && out[0] == out[1]:
			out[0], out[1] = "", ""
		case out[0] == "" && out[1] != "":
			out[0] = other[out[1]]
		case out[1] == "" && out[0] != "":
			out[1] = other[out[0]]
		}
	}
	return out
}

// Order puts the caller's party first and the callee's after it; parties of
// no known role keep their place between them, in vq-core's order. It
// returns a new slice.
func (m CallMedia) Order(parties []TurnTakingParty) []TurnTakingParty {
	roles := m.Roles(parties)
	rank := map[string]int{RoleCaller: 0, "": 1, RoleCallee: 2}
	idx := make([]int, len(parties))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return rank[roles[idx[a]]] < rank[roles[idx[b]]] })
	out := make([]TurnTakingParty, len(parties))
	for i, j := range idx {
		out[i] = parties[j]
	}
	return out
}
