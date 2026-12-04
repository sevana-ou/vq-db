package webhook

import (
	"database/sql"
	"log/slog"
	"strings"

	"github.com/sevana-ou/vq-db/internal/model"
)

// hub turns the decoded bus events into webhook events. It runs on the bus
// goroutine (Service.Observe), never blocks on a delivery and keeps only small
// per-call / per-stream maps, trimmed when calls and streams end.
type hub struct {
	db            *sql.DB // for From / To of calls that started before vq-db did; may be nil
	publicURL     string
	goodMos       float64
	now           func() int64
	emit          func(Event)
	wants         func(typ string) bool // a subscription chose this type
	calls         map[string]*callInfo
	pendingStarts map[model.MediaStreamId]int64 // detected, stream.started not sent yet
	streams       map[model.MediaStreamId]*streamState
	turns         map[string]turnState // last estimate per call
	lastSweep     int64
}

type callInfo struct {
	from, to, fromUA, toUA string
	known                  bool  // From / To came from signalling
	endedAt                int64 // ms; 0 while running
}

type turnState struct {
	parties []model.TurnTakingParty
	seenAt  int64
}

type streamState struct {
	poor        bool
	synthSent   bool
	synthScore  *float64
	synthProv   *float64
	synthSpeech float64
	seenAt      int64
}

// qualityMargin keeps stream.quality from flapping: a poor stream recovers
// only at the good-MOS threshold plus this.
const qualityMargin = 0.1

const (
	callKeepMs   = 10 * 60 * 1000 // From / To of an ended call kept for late events
	streamKeepMs = 60 * 60 * 1000 // a stream with no report for this long is forgotten
	sweepEveryMs = 60 * 1000
	maxEntries   = 200000
)

func newHub(db *sql.DB, publicURL string, goodMos float64, now func() int64, emit func(Event)) *hub {
	return &hub{db: db, publicURL: strings.TrimRight(strings.TrimSpace(publicURL), "/"), goodMos: goodMos, now: now, emit: emit,
		calls: map[string]*callInfo{}, pendingStarts: map[model.MediaStreamId]int64{},
		streams: map[model.MediaStreamId]*streamState{}, turns: map[string]turnState{}}
}

func (h *hub) observe(event any) {
	now := h.now()
	h.sweep(now)
	switch e := event.(type) {
	case model.MediaStreamId:
		if _, ok := h.pendingStarts[e]; !ok {
			h.pendingStarts[e] = now
		}
	case model.StreamReport:
		h.onReport(e, false, now)
	case model.SipCallStart:
		h.calls[e.CallID] = &callInfo{from: e.Caller.Aor, to: e.Callee.Aor, fromUA: e.Caller.UserAgent, toUA: e.Callee.UserAgent, known: true}
		d := map[string]any{
			"sip": h.callSip(e.CallID), "timestamp_ms": e.Timestamp, "invite_timestamp_ms": e.InviteTimestamp,
			"setup_code": e.SetupCode, "from_codecs": e.Caller.Codecs, "to_codecs": e.Callee.Codecs,
		}
		if e.InviteTimestamp > 0 && e.Timestamp >= e.InviteTimestamp {
			d["post_dial_delay_ms"] = e.Timestamp - e.InviteTimestamp
		}
		h.callEvent(CallStarted, e.CallID, e.Timestamp, d)
	case model.SipCallFailed:
		h.calls[e.CallID] = &callInfo{from: e.Caller.Aor, to: e.Callee.Aor, fromUA: e.Caller.UserAgent, toUA: e.Callee.UserAgent, known: true, endedAt: now}
		h.callEvent(CallFailed, e.CallID, e.Timestamp, map[string]any{
			"sip": h.callSip(e.CallID), "timestamp_ms": e.Timestamp, "invite_timestamp_ms": e.InviteTimestamp,
			"reason": failReason(e.Reason), "response_code": e.ResponseCode, "reason_phrase": e.ReasonPhrase,
		})
	case model.SipCallEnd:
		codes := e.ResponseCodes
		if codes == nil {
			codes = []uint32{}
		}
		h.callEvent(CallEnded, e.CallID, e.Timestamp, map[string]any{
			"sip": h.callSip(e.CallID), "timestamp_ms": e.Timestamp, "duration_ms": e.Duration,
			"has_bye": e.HasBye, "bye_direction": direction(e.ByeDirection), "response_codes": codes,
		})
		if c := h.lookupCall(e.CallID); c != nil {
			c.endedAt = now
		}
	case model.SipReinvite:
		h.callEvent(CallUpdated, e.CallID, e.Timestamp, map[string]any{
			"sip": h.callSip(e.CallID), "timestamp_ms": e.Timestamp, "is_request": e.IsRequest,
			"direction":    direction(e.Direction),
			"updated_peer": map[string]any{"aor": e.UpdatedPeer.Aor, "user_agent": e.UpdatedPeer.UserAgent, "codecs": e.UpdatedPeer.Codecs},
		})
	case model.CallHealth:
		warnings := e.Warnings
		if warnings == nil {
			warnings = []model.CallHealthWarning{}
		}
		h.callEvent(CallHealth, e.CallID, e.Timestamp, map[string]any{
			"sip": h.callSip(e.CallID), "timestamp_ms": e.Timestamp, "stream_count": e.StreamCount,
			"healthy": len(warnings) == 0, "warnings": warnings,
		})
	case model.TurnTaking:
		h.onTurnTaking(e, now)
	}
}

// observeGhost is a final report vq-db made up for a stream whose end never
// came (idle timeout, or vq-core restarted).
func (h *hub) observeGhost(r model.StreamReport) { h.onReport(r, true, h.now()) }

func (h *hub) callEvent(typ, callID string, at int64, data map[string]any) {
	c := h.lookupCall(callID)
	ev := Event{Type: typ, At: at, CallID: callID, Data: data}
	if c != nil {
		ev.From, ev.To = c.from, c.to
	}
	if l := links(h.publicURL, "", callID); l != nil {
		data["links"] = l
	}
	if ev.At == 0 {
		ev.At = h.now()
	}
	h.emit(ev)
}

// callSip is the sip block of a call event: From / To from the call's start
// (or its failure), with the User-Agents when known.
func (h *hub) callSip(callID string) map[string]any {
	c := h.lookupCall(callID)
	if c == nil {
		return sipBlock(callID, "", "", true)
	}
	b := sipBlock(callID, c.from, c.to, true)
	if c.fromUA != "" || c.toUA != "" {
		b["from_user_agent"], b["to_user_agent"] = c.fromUA, c.toUA
	}
	return b
}

// lookupCall returns what is known of a call, asking the database once for a
// call that started before vq-db did.
func (h *hub) lookupCall(callID string) *callInfo {
	if callID == "" {
		return nil
	}
	if c, ok := h.calls[callID]; ok {
		if !c.known {
			return nil
		}
		return c
	}
	c := &callInfo{}
	if h.db != nil {
		var from, to, fromUA, toUA sql.NullString
		err := h.db.QueryRow(`SELECT caller, callee, caller_ua, callee_ua FROM rtpmon_sip_events
			WHERE call_id = ? AND COALESCE(caller, '') <> '' ORDER BY id LIMIT 1`, callID).Scan(&from, &to, &fromUA, &toUA)
		switch {
		case err == nil:
			*c = callInfo{from: from.String, to: to.String, fromUA: fromUA.String, toUA: toUA.String, known: true}
		case err != sql.ErrNoRows:
			slog.Debug("webhook: call lookup failed", "call_id", callID, "err", err)
		}
	}
	h.calls[callID] = c // also a miss, so it is asked once
	if !c.known {
		return nil
	}
	return c
}

// streamSip is the sip block of a stream event. The report names the call and
// both parties, but not which is From: that comes from the call's start; when
// it is unknown, the report's parties are given with direction_known false.
func (h *hub) streamSip(r model.StreamReport) (block map[string]any, from, to string) {
	if c := h.lookupCall(r.SipCallID); c != nil {
		return sipBlock(r.SipCallID, c.from, c.to, true), c.from, c.to
	}
	return sipBlock(r.SipCallID, r.SipPeerA, r.SipPeerB, false), r.SipPeerA, r.SipPeerB
}

func (h *hub) streamEvent(typ string, r model.StreamReport, at int64, data map[string]any) {
	sip, from, to := h.streamSip(r)
	data["sip"] = sip
	data["stream"] = streamBlock(r.StreamID)
	if l := links(h.publicURL, r.StreamID.LinkID, r.SipCallID); l != nil {
		data["links"] = l
	}
	if at == 0 {
		at = h.now()
	}
	h.emit(Event{Type: typ, At: at, CallID: r.SipCallID, From: from, To: to, Data: data})
}

func (h *hub) onReport(r model.StreamReport, ghost bool, now int64) {
	final := r.FullReport || ghost
	id := r.StreamID
	if detected, ok := h.pendingStarts[id]; ok {
		delete(h.pendingStarts, id)
		h.streamEvent(StreamStarted, r, detected, map[string]any{"timestamp_ms": detected})
	}
	st := h.streams[id]
	if st == nil {
		st = &streamState{}
		h.streams[id] = st
	}
	st.seenAt = now

	if !final {
		if h.wants == nil || h.wants(StreamReport) {
			h.streamEvent(StreamReport, r, r.EndMs, reportMetrics(r))
		}
		h.quality(r, st)
	}
	h.synthetic(r, st, final)
	if final {
		m := reportMetrics(r)
		m["reason"] = "final"
		if ghost {
			m["reason"] = "ghost"
		}
		h.streamEvent(StreamEnded, r, r.EndMs, m)
		delete(h.streams, id)
	}
}

// quality sends stream.quality when an interval's MOS crosses the good-MOS
// threshold (down at it, up at it plus qualityMargin). Sevana MOS when the
// stream is decoded, else network MOS.
func (h *hub) quality(r model.StreamReport, st *streamState) {
	mos, source := 0.0, ""
	switch {
	case r.SevanaMOS != nil && *r.SevanaMOS > 0:
		mos, source = *r.SevanaMOS, "sevana_mos"
	case r.NetworkMOS != nil && *r.NetworkMOS > 0:
		mos, source = *r.NetworkMOS, "network_mos"
	default:
		return
	}
	switch {
	case !st.poor && mos < h.goodMos:
		st.poor = true
	case st.poor && mos >= h.goodMos+qualityMargin:
		st.poor = false
	default:
		return
	}
	state := "good"
	if st.poor {
		state = "poor"
	}
	h.streamEvent(StreamQuality, r, r.EndMs, map[string]any{
		"state": state, "mos": mos, "mos_source": source, "threshold": h.goodMos,
		"metrics": reportMetrics(r),
	})
}

// synthetic sends stream.synthetic_speech whenever the score, the
// provisional score or the speech it rests on changed, and with the final
// report of a stream that had the analysis.
func (h *hub) synthetic(r model.StreamReport, st *streamState, final bool) {
	if !r.HasSynthetic {
		return
	}
	same := st.synthSent && eqFloatPtr(st.synthScore, r.SyntheticScore) &&
		eqFloatPtr(st.synthProv, r.SyntheticProvisional) && st.synthSpeech == r.SyntheticSpeechS
	if same && !final {
		return
	}
	data := map[string]any{"final": final}
	addSynthetic(data, r)
	if st.synthSent {
		data["previous_score"] = optFloat(st.synthScore)
	}
	st.synthSent, st.synthScore, st.synthProv, st.synthSpeech = true, r.SyntheticScore, r.SyntheticProvisional, r.SyntheticSpeechS
	h.streamEvent(StreamSynthetic, r, r.EndMs, data)
}

func eqFloatPtr(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// partyKey identifies a party across turn-taking events.
func partyKey(p model.TurnTakingParty) string {
	if p.StreamID != "" {
		return p.StreamID
	}
	return p.Source + ">" + p.Destination
}

// onTurnTaking sends call.agent_detection whenever anything in a party's
// estimate changed since the call's previous event, and always the final one.
func (h *hub) onTurnTaking(e model.TurnTaking, now int64) {
	last, seen := h.turns[e.CallID]
	prev := last.parties
	changed := turnChanges(prev, e.Parties, seen)
	if len(changed) == 0 && !e.Final {
		return
	}
	if e.Final {
		delete(h.turns, e.CallID)
	} else {
		h.turns[e.CallID] = turnState{parties: append([]model.TurnTakingParty(nil), e.Parties...), seenAt: now}
	}
	prevScore := map[string]model.TurnTakingParty{}
	for _, p := range prev {
		prevScore[partyKey(p)] = p
	}
	parties := make([]map[string]any, 0, len(e.Parties))
	scores := map[string]float64{}
	for _, p := range e.Parties {
		m := map[string]any{
			"stream_id": p.StreamID, "source": p.Source, "destination": p.Destination, "ssrc": p.SSRC,
			"has_score": p.HasScore, "score": nil, "class": agentClass(p),
			"turns": p.Turns, "speech_ms": p.SpeechMs,
			"reply_gap_median_ms": p.ReplyGapMedianMs, "reply_gap_iqr_ms": p.ReplyGapIqrMs,
			"fast_reply_share": p.FastReplyShare, "overlap_share": p.OverlapShare,
			"backchannels": p.Backchannels, "barge_in_stop_ms": p.BargeInStopMs,
			"not_analysable": p.NotAnalysable, "previous_score": nil,
		}
		if p.HasScore {
			m["score"] = p.Score
			scores[partyKey(p)] = p.Score
		}
		if q, ok := prevScore[partyKey(p)]; ok && q.HasScore {
			m["previous_score"] = q.Score
		}
		parties = append(parties, m)
	}
	if changed == nil {
		changed = []string{}
	}
	at := e.Timestamp
	if at == 0 {
		at = h.now()
	}
	c := h.lookupCall(e.CallID)
	ev := Event{Type: CallAgentDetection, At: at, CallID: e.CallID, final: e.Final, scores: scores,
		Data: map[string]any{"sip": h.callSip(e.CallID), "timestamp_ms": at, "final": e.Final,
			"parties": parties, "changed": changed}}
	if c != nil {
		ev.From, ev.To = c.from, c.to
	}
	if l := links(h.publicURL, "", e.CallID); l != nil {
		ev.Data["links"] = l
	}
	h.emit(ev)
}

// turnChanges names what differs between two estimates of a call: the
// estimate fields that changed in any party, or "parties" when a party came
// or went. The first estimate of a call is all "parties".
func turnChanges(prev, cur []model.TurnTakingParty, seen bool) []string {
	if !seen {
		return []string{"parties"}
	}
	old := map[string]model.TurnTakingParty{}
	for _, p := range prev {
		old[partyKey(p)] = p
	}
	var out []string
	add := func(name string) {
		for _, n := range out {
			if n == name {
				return
			}
		}
		out = append(out, name)
	}
	if len(prev) != len(cur) {
		add("parties")
	}
	for _, p := range cur {
		q, ok := old[partyKey(p)]
		if !ok {
			add("parties")
			continue
		}
		if p.HasScore != q.HasScore || p.Score != q.Score {
			add("score")
		}
		if p.Turns != q.Turns {
			add("turns")
		}
		if p.SpeechMs != q.SpeechMs {
			add("speech_ms")
		}
		if p.ReplyGapMedianMs != q.ReplyGapMedianMs {
			add("reply_gap_median_ms")
		}
		if p.ReplyGapIqrMs != q.ReplyGapIqrMs {
			add("reply_gap_iqr_ms")
		}
		if p.FastReplyShare != q.FastReplyShare {
			add("fast_reply_share")
		}
		if p.OverlapShare != q.OverlapShare {
			add("overlap_share")
		}
		if p.Backchannels != q.Backchannels {
			add("backchannels")
		}
		if p.BargeInStopMs != q.BargeInStopMs {
			add("barge_in_stop_ms")
		}
		if p.NotAnalysable != q.NotAnalysable {
			add("not_analysable")
		}
		if p.Source != q.Source || p.Destination != q.Destination || p.SSRC != q.SSRC {
			add("stream")
		}
	}
	return out
}

// sweep forgets ended calls and silent streams, at most once a minute.
func (h *hub) sweep(now int64) {
	if now-h.lastSweep < sweepEveryMs && now >= h.lastSweep {
		return
	}
	h.lastSweep = now
	for id, c := range h.calls {
		// a lookup miss (not known) is retried after a while too
		if (c.endedAt > 0 && now-c.endedAt > callKeepMs) || (!c.known && c.endedAt == 0) {
			delete(h.calls, id)
		}
	}
	for id, at := range h.pendingStarts {
		if now-at > streamKeepMs {
			delete(h.pendingStarts, id)
		}
	}
	for id, st := range h.streams {
		if now-st.seenAt > streamKeepMs {
			delete(h.streams, id)
		}
	}
	// calls whose final estimate never came
	for id, t := range h.turns {
		if now-t.seenAt > streamKeepMs {
			delete(h.turns, id)
		}
	}
	if len(h.calls) > maxEntries {
		h.calls = map[string]*callInfo{}
	}
}
