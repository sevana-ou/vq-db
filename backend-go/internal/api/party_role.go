package api

import (
	"database/sql"
	"net"
	"sort"
	"strings"

	"github.com/sevana-ou/vq-db/internal/model"
)

// Party roles in a SIP call.
const (
	roleCaller = "caller"
	roleCallee = "callee"
)

// callMedia is what tells a call's caller from its callee in RTP: the media
// addresses each peer advertised in SDP, from the call's latest call-start
// event. Empty when none is stored or the database fails.
type callMedia struct{ caller, callee []string }

func getCallMedia(db *sql.DB, callID string) callMedia {
	if db == nil {
		return callMedia{}
	}
	rows, err := queryRows(db, "select caller_rtp, callee_rtp from rtpmon_sip_events"+
		" where call_id = ? and event_type = 1 order by event_timestamp desc, id desc limit 1", callID)
	if err != nil || len(rows) == 0 {
		return callMedia{}
	}
	split := func(s string) []string {
		var out []string
		for _, a := range strings.Split(s, ",") {
			if a = strings.TrimSpace(a); a != "" {
				out = append(out, a)
			}
		}
		return out
	}
	return callMedia{caller: split(getStr(rows[0], "caller_rtp")), callee: split(getStr(rows[0], "callee_rtp"))}
}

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

// role tells whose stream a party sends: the caller's when it comes from the
// caller's SDP address or goes to the callee's, and the other way round;
// the full address first, then the IP alone. "" when that does not decide.
func (m callMedia) role(p model.TurnTakingParty) string {
	for _, ipOnly := range []bool{false, true} {
		asCaller := addrIn(p.Source, m.caller, ipOnly) || addrIn(p.Destination, m.callee, ipOnly)
		asCallee := addrIn(p.Source, m.callee, ipOnly) || addrIn(p.Destination, m.caller, ipOnly)
		switch {
		case asCaller && !asCallee:
			return roleCaller
		case asCallee && !asCaller:
			return roleCallee
		}
	}
	return ""
}

// roles gives every party its role, in the order of parties. Of two parties
// one known role gives the other its; roles that clash are dropped.
func (m callMedia) roles(parties []model.TurnTakingParty) []string {
	out := make([]string, len(parties))
	if len(m.caller) == 0 && len(m.callee) == 0 {
		return out
	}
	for i, p := range parties {
		out[i] = m.role(p)
	}
	if len(out) == 2 {
		other := map[string]string{roleCaller: roleCallee, roleCallee: roleCaller}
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

// order puts the caller's party first and the callee's after it; parties of
// no known role keep their place between them, in vq-core's order. It
// returns a new slice.
func (m callMedia) order(parties []model.TurnTakingParty) []model.TurnTakingParty {
	roles := m.roles(parties)
	rank := map[string]int{roleCaller: 0, "": 1, roleCallee: 2}
	idx := make([]int, len(parties))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return rank[roles[idx[a]]] < rank[roles[idx[b]]] })
	out := make([]model.TurnTakingParty, len(parties))
	for i, j := range idx {
		out[i] = parties[j]
	}
	return out
}
