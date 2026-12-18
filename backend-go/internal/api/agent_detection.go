package api

import (
	"database/sql"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sevana-ou/vq-db/internal/model"
)

// TurnTakingLive is the read surface of the live turn-taking cache
// (a *state.TurnTakingCache).
type TurnTakingLive interface {
	Get(callID string) (model.TurnTaking, bool)
	// Changed is closed at the next update of any call.
	Changed() <-chan struct{}
}

// The longest wait= a request may ask for, and how often a waiting request
// looks at the database (a call that ended, an estimate the cache does not
// hold). Variables so that tests can shorten them.
var (
	agentDetectionMaxWait = 60 * time.Second
	agentDetectionPoll    = time.Second
	agentDetectionNow     = func() int64 { return time.Now().UnixMilli() }
)

// Call states of /agent_detection, from the call's SIP events.
const (
	callStateUnknown = "unknown" // no SIP event of the call is stored
	callStateRunning = "running"
	callStateEnded   = "ended"
	callStateFailed  = "failed"
)

// classError is the class of a request that cannot be answered: a bad
// parameter, a database failure, a Call-ID no call is known by, a party_ip no
// party of the call sends from. "unknown" is left for "not measured yet".
const classError = "error"

// agentDetectionQuery is a parsed GET /agent_detection request.
type agentDetectionQuery struct {
	callID   string
	wait     time.Duration
	minTurns uint32
	partyIP  string
	// text (format=text): every party's class, joined by "/" in the order
	// of parties, or the bare class word while no party is known.
	text bool
}

// What a class rests on (class_source).
const (
	sourceTurnTaking           = "turn_taking"
	sourceSynthetic            = "synthetic"             // the party's synthetic speech score
	sourceSyntheticProvisional = "synthetic_provisional" // its early value
)

// agentDetectionResult is one look at a call.
type agentDetectionResult struct {
	callState string
	estimate  model.TurnTaking
	has       bool
	party     int // index into the answered parties; -1 for none
	class     string
	source    string // what the class rests on; "" for none
	// The parties as answered and their voice figures (one per party, in
	// the same order), when this look read them (see answeredParties).
	parties []model.TurnTakingParty
	voice   []map[string]any
	read    bool
	// media tells the caller's party from the callee's; parties are
	// answered caller first.
	media model.CallMedia
}

// decisive: a waiting request may return.
func (r agentDetectionResult) decisive() bool {
	if r.class == model.ClassAgent || r.class == model.ClassHuman {
		return true
	}
	if r.has && r.estimate.Final {
		return true
	}
	return r.callState == callStateEnded || r.callState == callStateFailed
}

// fault tells why the request cannot be answered about this call, "" when it
// can. A call is unknown while neither a SIP event nor an estimate of it is
// stored: a wrong Call-ID, but also a call that is not answered yet.
func (r agentDetectionResult) fault(q agentDetectionQuery) string {
	if !r.has && r.callState == callStateUnknown {
		return "no call is known by this call_id: a wrong Call-ID, a call that is not answered yet, or one vq-core does not capture"
	}
	if q.partyIP != "" && r.party < 0 && len(r.estimate.Parties) >= 2 {
		return "no party of the call sends RTP from party_ip"
	}
	return ""
}

// agentDetection serves GET /agent_detection: the human / voice-agent verdict
// of one SIP call by its Call-ID, from vq-core's turn-taking estimate, live
// while the call runs; until that estimate has a score, a party whose voice
// sounds synthetic already answers "agent". See docs/AGENT_DETECTION_INTEGRATION.md.
func (a *App) agentDetection(w http.ResponseWriter, r *http.Request) {
	q, msg := parseAgentDetectionQuery(r)
	if msg != "" {
		if q.text {
			writeText(w, http.StatusUnprocessableEntity, classError)
			return
		}
		httpError(w, http.StatusUnprocessableEntity, msg)
		return
	}
	res, err := a.lookupAgentDetection(q, true)
	if err == nil && q.wait > 0 && !res.decisive() {
		res, err = a.waitAgentDetection(r, q, res)
	}
	if err != nil {
		if q.text {
			writeText(w, http.StatusServiceUnavailable, classError)
			return
		}
		httpError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	status, fault := http.StatusOK, res.fault(q)
	if fault != "" {
		status, res.class = http.StatusNotFound, classError
	}
	if q.text {
		if fault == "" {
			writeText(w, status, a.partyClassText(q, &res))
			return
		}
		writeText(w, status, res.class)
		return
	}
	body := a.agentDetectionJSON(q, res)
	body["error"] = nil
	if fault != "" {
		body["error"] = fault
	}
	writeJSON(w, status, body)
}

func parseAgentDetectionQuery(r *http.Request) (agentDetectionQuery, string) {
	v := r.URL.Query()
	q := agentDetectionQuery{
		callID:  v.Get("call_id"),
		partyIP: strings.TrimSpace(v.Get("party_ip")),
	}
	switch f := v.Get("format"); f {
	case "", "json":
	case "text":
		q.text = true
	default:
		return q, "format must be json or text"
	}
	if q.callID == "" {
		return q, "call_id is required"
	}
	if s := v.Get("wait"); s != "" {
		secs, err := strconv.ParseFloat(s, 64)
		if err != nil || secs < 0 || secs != secs {
			return q, "wait must be a number of seconds"
		}
		q.wait = min(time.Duration(secs*float64(time.Second)), agentDetectionMaxWait)
	}
	if s := v.Get("min_turns"); s != "" {
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil {
			return q, "min_turns must be a non-negative integer"
		}
		q.minTurns = uint32(n)
	}
	if q.partyIP != "" && partyAddr(q.partyIP) == "" {
		return q, "party_ip must be an IP address, or ip:port"
	}
	return q, ""
}

// lookupAgentDetection looks at a call: the live cache first, then (withDB)
// the stored estimate; withDB also reads the call's state.
func (a *App) lookupAgentDetection(q agentDetectionQuery, withDB bool) (agentDetectionResult, error) {
	res := agentDetectionResult{callState: callStateUnknown, party: -1}
	if a.deps.TurnTaking != nil {
		res.estimate, res.has = a.deps.TurnTaking.Get(q.callID)
	}
	if withDB {
		state, err := getCallState(a.deps.DB, q.callID)
		if err != nil {
			return res, err
		}
		res.callState = state
		if !res.has {
			stored, err := GetTurnTaking(a.deps.DB, []string{q.callID})
			if err != nil {
				return res, err
			}
			if t, ok := stored[q.callID]; ok {
				res.estimate = model.TurnTaking{CallID: q.callID, Timestamp: t.Timestamp, Final: t.Final, Parties: t.Parties}
				res.has = true
			}
		}
	}
	res.media = getCallMedia(a.deps.DB, q.callID)
	res.estimate.Parties = res.media.Order(res.estimate.Parties)
	res.party, res.class = pickAgentParty(res.estimate.Parties, q)
	if res.class != model.ClassUnknown {
		res.source = sourceTurnTaking
	} else if withDB {
		// Turn taking gives no class yet: the voice may.
		a.answeredParties(q, &res)
		if i, source := pickVoiceParty(res.parties, res.voice, q); i >= 0 {
			res.party, res.class, res.source = i, model.ClassAgent, source
		}
	}
	return res, nil
}

// answeredParties reads the parties the answer lists and their voice figures,
// once per look. Before vq-core's first estimate the call's streams stand in
// for the parties, so that their voice figures can be read from the start.
func (a *App) answeredParties(q agentDetectionQuery, res *agentDetectionResult) {
	if res.read {
		return
	}
	res.parties = res.estimate.Parties
	if !res.has {
		res.parties = res.media.Order(a.callStreamParties(q.callID))
	}
	res.voice = a.partySynthetic(q.callID, res.parties)
	res.read = true
}

// waitAgentDetection waits until the verdict is decisive, the wait runs out
// or the client goes away; it then returns the latest look.
func (a *App) waitAgentDetection(r *http.Request, q agentDetectionQuery, res agentDetectionResult) (agentDetectionResult, error) {
	deadline := time.NewTimer(q.wait)
	defer deadline.Stop()
	poll := time.NewTicker(agentDetectionPoll)
	defer poll.Stop()
	for {
		var changed <-chan struct{}
		if a.deps.TurnTaking != nil {
			changed = a.deps.TurnTaking.Changed()
			// An update may have come between the last look and taking the
			// channel: look again now that no further one can be missed.
			next, _ := a.lookupAgentDetection(q, false)
			if next.has {
				next.callState = res.callState
				res = next
			}
			if res.decisive() {
				return res, nil
			}
		}
		select {
		case <-r.Context().Done():
			return res, nil
		case <-deadline.C:
			return res, nil
		case <-changed:
		case <-poll.C:
			next, err := a.lookupAgentDetection(q, true)
			if err != nil {
				return res, err
			}
			res = next
			if res.decisive() {
				return res, nil
			}
		}
	}
}

// pickAgentParty chooses the party the verdict comes from: the one sending
// from party_ip, or else the highest-scoring party with at least min_turns
// turns. A party under min_turns counts as unknown.
func pickAgentParty(parties []model.TurnTakingParty, q agentDetectionQuery) (int, string) {
	counts := func(p model.TurnTakingParty) bool { return p.HasScore && p.Turns >= q.minTurns }
	if q.partyIP != "" {
		want := partyAddr(q.partyIP)
		for i, p := range parties {
			if partyMatches(p.Source, want) {
				if !counts(p) {
					return i, model.ClassUnknown
				}
				return i, p.Class()
			}
		}
		return -1, model.ClassUnknown
	}
	best := -1
	for i, p := range parties {
		if counts(p) && (best < 0 || p.Score > parties[best].Score) {
			best = i
		}
	}
	if best < 0 {
		return -1, model.ClassUnknown
	}
	return best, parties[best].Class()
}

// pickVoiceParty is the fallback while turn taking gives no class: the party
// whose voice sounds synthetic (its synthetic speech score, or while that is
// not there its provisional value, at least model.SyntheticAgentThreshold).
// With party_ip only that party is looked at, otherwise the highest value
// wins. It returns the party's index and the class source, or -1: a voice that
// does not sound synthetic says nothing, since many TTS voices score low.
func pickVoiceParty(parties []model.TurnTakingParty, voice []map[string]any, q agentDetectionQuery) (int, string) {
	best, bestValue, bestSource := -1, 0.0, ""
	want := partyAddr(q.partyIP)
	for i, p := range parties {
		if q.partyIP != "" && !partyMatches(p.Source, want) {
			continue
		}
		if i >= len(voice) {
			break
		}
		value, source, ok := voiceValue(voice[i])
		if !ok || value < model.SyntheticAgentThreshold {
			continue
		}
		if best < 0 || value > bestValue {
			best, bestValue, bestSource = i, value, source
		}
	}
	return best, bestSource
}

// voiceValue is a party's synthetic speech score, or else its provisional
// value, with the class source it makes.
func voiceValue(m map[string]any) (float64, string, bool) {
	if v, ok := anyFloat(m["synthetic_score"]); ok {
		return v, sourceSynthetic, true
	}
	if v, ok := anyFloat(m["synthetic_provisional_score"]); ok {
		return v, sourceSyntheticProvisional, true
	}
	return 0, "", false
}

func anyFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

// partyAddr normalizes party_ip: "ip" or "ip:port" ("[v6]:port" for IPv6) to
// the IP's canonical text, with ":port" when one was given; "" when invalid.
func partyAddr(s string) string {
	if ip := net.ParseIP(strings.Trim(s, "[]")); ip != nil {
		return ip.String()
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return ""
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return ""
	}
	return net.JoinHostPort(ip.String(), port)
}

// partyMatches tells whether a party's source ("ip:port") is the wanted
// address: the IP alone, or the IP and port.
func partyMatches(source, want string) bool {
	host, port, err := net.SplitHostPort(source)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if want == ip.String() {
		return true
	}
	return want == net.JoinHostPort(ip.String(), port)
}

// getCallState reads the call's state from its stored SIP events.
func getCallState(db *sql.DB, callID string) (string, error) {
	rows, err := queryRows(db, "select distinct event_type from rtpmon_sip_events where call_id = ?", callID)
	if err != nil {
		return "", err
	}
	seen := map[int64]bool{}
	for _, r := range rows {
		seen[getI64(r, "event_type")] = true
	}
	switch {
	case seen[2]: // SipCallEnd
		return callStateEnded, nil
	case seen[1]: // SipCallStart
		return callStateRunning, nil
	case seen[4]: // SipCallFailed
		return callStateFailed, nil
	}
	return callStateUnknown, nil
}

func (a *App) agentDetectionJSON(q agentDetectionQuery, res agentDetectionResult) map[string]any {
	body := a.envelope()
	body["call_id"] = q.callID
	body["call_state"] = res.callState
	body["class"] = res.class
	body["class_source"] = nil
	if res.source != "" && res.class != classError {
		body["class_source"] = res.source
	}
	body["min_turns"] = q.minTurns
	body["party_ip"] = nil
	if q.partyIP != "" {
		body["party_ip"] = q.partyIP
	}
	body["status"] = "none"
	body["timestamp"] = nil
	body["age_ms"] = nil
	body["party"] = nil
	body["score"] = nil
	body["turns"] = nil
	parties := []map[string]any{}
	if res.has {
		body["status"] = "live"
		if res.estimate.Final {
			body["status"] = "final"
		}
		body["timestamp"] = res.estimate.Timestamp
		body["age_ms"] = max(agentDetectionNow()-res.estimate.Timestamp, 0)
	}
	a.answeredParties(q, &res)
	list, synth := res.parties, res.voice
	if res.party >= len(list) {
		res.party = -1
	}
	roles := res.media.Roles(list)
	for i, p := range list {
		m := turnTakingPartyJSON(p)
		m["role"] = nil
		if roles[i] != "" {
			m["role"] = roles[i]
		}
		if i < len(synth) {
			for k, v := range synth[i] {
				m[k] = v
			}
		}
		parties = append(parties, m)
	}
	if res.party >= 0 {
		p := list[res.party]
		body["party"] = res.party
		body["turns"] = p.Turns
		if p.HasScore {
			body["score"] = p.Score
		}
	}
	body["classes"] = partyClasses(list, synth, q)
	body["synthetic_score"] = nil
	if res.party >= 0 {
		body["synthetic_score"] = parties[res.party]["synthetic_score"]
	}
	body["parties"] = parties
	return body
}

// partyClass is one party's own verdict, by the rules of the call's: its
// turn-taking class once it has a score and min_turns turns, else "agent"
// when its voice sounds synthetic, else "unknown".
func partyClass(p model.TurnTakingParty, voice map[string]any, q agentDetectionQuery) string {
	if p.HasScore && p.Turns >= q.minTurns {
		return p.Class()
	}
	if v, _, ok := voiceValue(voice); ok && v >= model.SyntheticAgentThreshold {
		return model.ClassAgent
	}
	return model.ClassUnknown
}

// partyClasses lists every party's verdict in the order of parties; with
// party_ip only that party's.
func partyClasses(parties []model.TurnTakingParty, voice []map[string]any, q agentDetectionQuery) []string {
	want := partyAddr(q.partyIP)
	out := []string{}
	for i, p := range parties {
		if q.partyIP != "" && !partyMatches(p.Source, want) {
			continue
		}
		var v map[string]any
		if i < len(voice) {
			v = voice[i]
		}
		out = append(out, partyClass(p, v, q))
	}
	return out
}

// partyClassText is the format=text answer: the parties' classes joined
// by "/" ("human/unknown"), or the call's class while no party is known.
func (a *App) partyClassText(q agentDetectionQuery, res *agentDetectionResult) string {
	a.answeredParties(q, res)
	classes := partyClasses(res.parties, res.voice, q)
	if len(classes) == 0 {
		return res.class
	}
	return strings.Join(classes, "/")
}

// callStreamParties lists the call's stored streams as parties without
// turn-taking figures, in stream order; none when the database fails.
func (a *App) callStreamParties(callID string) []model.TurnTakingParty {
	rows, err := queryRows(a.deps.DB, "select link_id, src_ip, src_port, dst_ip, dst_port, ssrc from rtpmon_streams"+
		" where sip_callid = ? order by stream_id", callID)
	if err != nil {
		return nil
	}
	var out []model.TurnTakingParty
	decoded := map[[2]string]bool{}
	for _, r := range rows {
		p := model.TurnTakingParty{
			StreamID:    getStr(r, "link_id"),
			Source:      net.JoinHostPort(getStr(r, "src_ip"), strconv.FormatInt(getI64(r, "src_port"), 10)),
			Destination: net.JoinHostPort(getStr(r, "dst_ip"), strconv.FormatInt(getI64(r, "dst_port"), 10)),
			SSRC:        uint32(getI64(r, "ssrc")),
		}
		if IsStreamUUID(p.StreamID) {
			decoded[[2]string{p.Source, p.Destination}] = true
		}
		out = append(out, p)
	}
	// A network-only record (zero id) of a flow that also has a decoded stream
	// is the same party twice: keep the decoded one.
	kept := out[:0]
	for _, p := range out {
		if IsStreamUUID(p.StreamID) || !decoded[[2]string{p.Source, p.Destination}] {
			kept = append(kept, p)
		}
	}
	return kept
}

// The voice figures of a party in /agent_detection: PVQA's synthetic speech
// score of its stream. They give the class only while turn taking gives none
// (pickVoiceParty).
var syntheticKeys = map[string]string{
	"synthetic_score":             "synthetic_score",
	"synthetic_speech_s":          "synthetic_speech_s",
	"synthetic_provisional_score": "synthetic_provisional",
}

// partySynthetic reads the synthetic speech figures of the parties' streams,
// one per party: the final report of a finished stream, or else its latest
// interval report. A party without a stream id of its own (a network-only
// stream: the zero id) takes those of the call's decoded stream with the same
// addresses, the only one with a voice score. A stream without a report, and
// any stream when the database fails, has them all nil: they never fail the
// request.
func (a *App) partySynthetic(callID string, parties []model.TurnTakingParty) []map[string]any {
	out := make([]map[string]any, len(parties))
	for i, p := range parties {
		m := map[string]any{}
		for k := range syntheticKeys {
			m[k] = nil
		}
		out[i] = m
		id := p.StreamID
		if !IsStreamUUID(id) {
			id = a.decodedStreamOf(callID, p)
		}
		if id == "" {
			continue
		}
		for _, table := range []string{"rtpmon_statistics", "rtpmon_intervals"} {
			rows, err := queryRows(a.deps.DB, "select synthetic_score, synthetic_speech_s, synthetic_provisional from "+
				table+" where link_id = ? order by end_timestamp desc limit 1", id)
			if err != nil || len(rows) == 0 {
				continue
			}
			for k, col := range syntheticKeys {
				m[k] = rows[0][col]
			}
			break
		}
	}
	return out
}

// decodedStreamOf finds the stream id of the call's decoded stream that has a
// party's addresses, or "".
func (a *App) decodedStreamOf(callID string, p model.TurnTakingParty) string {
	srcIP, srcPort, err1 := net.SplitHostPort(p.Source)
	dstIP, dstPort, err2 := net.SplitHostPort(p.Destination)
	sp, err3 := strconv.Atoi(srcPort)
	dp, err4 := strconv.Atoi(dstPort)
	if callID == "" || err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return ""
	}
	rows, err := queryRows(a.deps.DB, "select link_id from rtpmon_streams where sip_callid = ?"+
		" and src_ip = ? and src_port = ? and dst_ip = ? and dst_port = ? order by stream_id desc",
		callID, srcIP, sp, dstIP, dp)
	if err != nil {
		return ""
	}
	for _, r := range rows {
		if id := getStr(r, "link_id"); IsStreamUUID(id) {
			return id
		}
	}
	return ""
}

func turnTakingPartyJSON(p model.TurnTakingParty) map[string]any {
	m := map[string]any{
		"stream_id": p.StreamID, "source": p.Source, "destination": p.Destination, "ssrc": p.SSRC,
		"has_score": p.HasScore, "score": nil, "class": p.Class(),
		"turns": p.Turns, "speech_ms": p.SpeechMs,
		"reply_gap_median_ms": p.ReplyGapMedianMs, "reply_gap_iqr_ms": p.ReplyGapIqrMs,
		"fast_reply_share": p.FastReplyShare, "overlap_share": p.OverlapShare,
		"backchannels": p.Backchannels, "barge_in_stop_ms": p.BargeInStopMs,
		"not_analysable": p.NotAnalysable,
	}
	if p.HasScore {
		m["score"] = p.Score
	}
	return m
}

// writeText answers a bare word (format=text): no trailing newline, so that
// Asterisk's ${CURL(...)} compares equal to it.
func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
