package webhook

import (
	"net/url"

	"github.com/sevana-ou/vq-db/internal/api"
	"github.com/sevana-ou/vq-db/internal/model"
)

// Event types. Keep docs/vq_db_api.md "Webhooks" in step.
const (
	CallStarted        = "call.started"
	CallUpdated        = "call.updated"
	CallEnded          = "call.ended"
	CallFailed         = "call.failed"
	CallHealth         = "call.health"
	CallAgentDetection = "call.agent_detection"
	StreamStarted      = "stream.started"
	StreamReport       = "stream.report"
	StreamQuality      = "stream.quality"
	StreamSynthetic    = "stream.synthetic_speech"
	StreamEnded        = "stream.ended"
	// Ping is sent by the admin panel's Test button only; no subscription
	// chooses it.
	Ping = "ping"
)

// EventTypes is the catalogue a subscription chooses from, in display order.
var EventTypes = []api.WebhookEventType{
	{Type: CallStarted, Group: "call", Description: "A SIP call is established: From, To, Call-ID, User-Agents, setup code, post-dial delay."},
	{Type: CallFailed, Group: "call", Description: "A call attempt failed: rejected (4xx-6xx), canceled, timed out."},
	{Type: CallEnded, Group: "call", Description: "A call ended: duration, who hung up, BYE or timeout, response codes."},
	{Type: CallUpdated, Group: "call", Description: "re-INVITE / UPDATE: a party's media was renegotiated (hold, codec change).", HighVolume: false},
	{Type: CallHealth, Group: "call", Description: "vq-core's call-level verdict: one-way audio, codec / ptime asymmetry, late media, one-sided silence."},
	{Type: CallAgentDetection, Group: "call", Description: "Human / voice-agent estimate (turn taking) of each party: sent on every change of the estimate, and at the end of the call.", HighVolume: true},
	{Type: StreamStarted, Group: "stream", Description: "An RTP stream started (sent with its first report, once its SIP call is known)."},
	{Type: StreamReport, Group: "stream", Description: "Interval quality report of every stream (MOS, R-factor, loss, jitter), about every 10 s.", HighVolume: true},
	{Type: StreamQuality, Group: "stream", Description: "A stream's MOS fell below the good-MOS threshold, or recovered."},
	{Type: StreamSynthetic, Group: "stream", Description: "Synthetic speech (TTS / voice agent) score of a decoded stream: sent on every change, and at the end."},
	{Type: StreamEnded, Group: "stream", Description: "A stream ended: its final quality (MOS, R-factor, loss, jitter, silence, synthetic score)."},
}

// KnownType reports whether t is an event type a subscription can choose.
func KnownType(t string) bool {
	for _, e := range EventTypes {
		if e.Type == t {
			return true
		}
	}
	return false
}

// Event is one notification before it is wrapped for a subscription.
type Event struct {
	Type string
	At   int64 // UNIX ms: the bus event's own time, or now
	// the call fields the subscription filter matches
	CallID, From, To string
	Data             map[string]any
	// call.agent_detection: the parties' scores (key -> score, absent when
	// the party has none) for MinScoreChange, and whether it is the last
	final  bool
	scores map[string]float64
}

// sipBlock is the "sip" object of every payload; nil without a call.
func sipBlock(callID, from, to string, directionKnown bool) map[string]any {
	if callID == "" && from == "" && to == "" {
		return nil
	}
	b := map[string]any{"call_id": callID, "from": from, "to": to}
	if !directionKnown {
		b["direction_known"] = false
	}
	return b
}

func streamBlock(id model.MediaStreamId) map[string]any {
	return map[string]any{
		"link_id": id.LinkID, "src_ip": id.SrcIP, "src_port": id.SrcPort,
		"dst_ip": id.DstIP, "dst_port": id.DstPort, "ssrc": id.SSRC,
	}
}

// links adds the dashboard pages of the stream / call when a public URL is
// configured.
func links(base, linkID, callID string) map[string]any {
	if base == "" {
		return nil
	}
	l := map[string]any{}
	if linkID != "" {
		l["stream"] = base + "/ui/stream/" + url.PathEscape(linkID)
	}
	if callID != "" {
		l["call"] = base + "/ui/sip-call/" + url.PathEscape(callID)
	}
	if len(l) == 0 {
		return nil
	}
	return l
}

func optFloat(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// reportMetrics are the quality figures of an interval or final report, named
// as in /stats.
func reportMetrics(r model.StreamReport) map[string]any {
	start := r.StartStreamMs
	if start == 0 {
		start = r.StartMs
	}
	m := map[string]any{
		"start_ms": start, "end_ms": r.EndMs,
		"codec":                  r.Codec,
		"sevana_mos":             optFloat(r.SevanaMOS),
		"network_mos":            optFloat(r.NetworkMOS),
		"sevana_rfactor":         r.SevanaRfactor,
		"jitter":                 r.Jitter,
		"rtt_delay":              r.RTTDelay,
		"rtp_packet_counter":     r.RTPPacketCounter,
		"lost_packet_counter":    r.LostPacketCounter,
		"illegal_packet_counter": r.IllegalPacketCounter,
		"duration_audio":         r.DurationAudio,
		"dtx_sid":                r.DtxSid, "dtx_count": r.DtxCount, "dtx_total": r.DtxTotal,
	}
	if r.EndMs >= start {
		m["duration"] = r.EndMs - start
	}
	if total := r.RTPPacketCounter + r.LostPacketCounter; total > 0 {
		m["packet_loss_percent"] = round4(100 * float64(r.LostPacketCounter) / float64(total))
	}
	if r.DtxTotal > 0 {
		m["silence_ratio"] = round4(float64(r.DtxSid+r.DtxCount) / float64(r.DtxTotal))
	}
	if !r.FullReport {
		m["interval_start_ms"] = r.StartMs
	}
	addSynthetic(m, r)
	return m
}

func addSynthetic(m map[string]any, r model.StreamReport) {
	if !r.HasSynthetic {
		m["synthetic_score"] = nil
		m["synthetic_speech_s"] = nil
		return
	}
	m["synthetic_score"] = optFloat(r.SyntheticScore)
	m["synthetic_speech_s"] = r.SyntheticSpeechS
	if r.SyntheticProvisional != nil {
		m["synthetic_provisional_score"] = *r.SyntheticProvisional
	}
}

func round4(v float64) float64 {
	if v < 0 {
		return -round4(-v)
	}
	return float64(int64(v*10000+0.5)) / 10000
}

func direction(d int) string {
	switch d {
	case 1:
		return "caller_to_callee"
	case 2:
		return "callee_to_caller"
	}
	return "unknown"
}

func failReason(r int) string {
	switch r {
	case 1:
		return "rejected"
	case 2:
		return "canceled"
	case 3:
		return "timeout"
	}
	return "unknown"
}

// agentClass is the human / voice-agent label of a turn-taking score, at the
// dashboard's chip level (0.7).
func agentClass(p model.TurnTakingParty) string {
	switch {
	case !p.HasScore:
		return "unknown"
	case p.Score >= 0.7:
		return "agent"
	case p.Score <= 0.3:
		return "human"
	}
	return "uncertain"
}
