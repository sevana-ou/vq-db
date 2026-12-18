package translate

import (
	"math"
	"net"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/sevana-ou/vq-db/internal/model"
	pb "github.com/sevana-ou/vq-db/internal/proto"
)

func fillStreamID(msg *pb.StreamId) {
	msg.Src = &pb.IpAddress{Family: pb.IpAddress_IPv4, Ip: net.ParseIP("10.0.0.1").To4(), Port: 5004}
	msg.Dst = &pb.IpAddress{Family: pb.IpAddress_IPv4, Ip: net.ParseIP("10.0.0.2").To4(), Port: 5060}
	msg.Ssrc = 0x1234
	msg.Uuid = "lnk-1"
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-4 }

func TestStreamStartDecodesToMediaStreamId(t *testing.T) {
	e := &pb.Event{Payload: &pb.Event_StreamStart{StreamStart: &pb.StreamStart{StreamId: &pb.StreamId{}}}}
	fillStreamID(e.GetStreamStart().StreamId)
	out := DecodeEvent(e)
	want := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 5004, DstIP: "10.0.0.2", DstPort: 5060, SSRC: 0x1234, LinkID: "lnk-1"}
	if out != want {
		t.Errorf("got %+v want %+v", out, want)
	}
}

func TestIPv6Decoding(t *testing.T) {
	e := &pb.Event{Payload: &pb.Event_StreamStart{StreamStart: &pb.StreamStart{StreamId: &pb.StreamId{
		Src: &pb.IpAddress{Family: pb.IpAddress_IPv6, Ip: net.ParseIP("2001:db8::1"), Port: 5004},
		Dst: &pb.IpAddress{Family: pb.IpAddress_IPv6, Ip: net.ParseIP("2001:db8::2")},
	}}}}
	out := DecodeEvent(e).(model.MediaStreamId)
	if out.SrcIP != "2001:db8::1" || out.DstIP != "2001:db8::2" {
		t.Errorf("got src=%q dst=%q", out.SrcIP, out.DstIP)
	}
}

func TestStreamReportInterval(t *testing.T) {
	s := &pb.Stream{StreamId: &pb.StreamId{}}
	fillStreamID(s.StreamId)
	s.StartTimestamp = 1000
	s.FinishTimestamp = 11000
	s.RtpPacketCounter = 500
	s.RtpLostPacketCounter = 3
	s.MosSevana = &pb.MetricStats{Current: 3.8}
	s.MosNetwork = &pb.MetricStats{Current: 4.1}
	s.SevanaRfactor = 85
	s.Jitter = &pb.MetricStats{Current: 12.5}
	s.Codecname = "opus"
	s.Sip = &pb.Stream_SipInfo{CallId: "call-1", Peer1: "sip:a@h", Peer2: "sip:b@h"}
	s.DtxInfo = &pb.Stream_DtxInfo{CountSid: 4, CountDtx: 30, CountTotal: 50}
	e := &pb.Event{Payload: &pb.Event_StreamReport{StreamReport: s}}

	out, ok := DecodeEvent(e).(model.StreamReport)
	if !ok {
		t.Fatalf("not a StreamReport")
	}
	if out.FullReport {
		t.Error("interval should not be full")
	}
	if out.DtxSid != 4 || out.DtxCount != 30 || out.DtxTotal != 50 {
		t.Errorf("dtx = %d/%d/%d", out.DtxSid, out.DtxCount, out.DtxTotal)
	}
	if !approx(*out.SevanaMOS, 3.8) || !approx(*out.NetworkMOS, 4.1) {
		t.Errorf("mos = %v/%v", *out.SevanaMOS, *out.NetworkMOS)
	}
	if out.SevanaRfactor != 85 || !approx(out.Jitter, 12.5) {
		t.Errorf("rfactor=%d jitter=%v", out.SevanaRfactor, out.Jitter)
	}
	if out.Codec != "opus" || out.SipCallID != "call-1" {
		t.Errorf("codec=%q callid=%q", out.Codec, out.SipCallID)
	}
}

func TestStreamFinishIsFullReport(t *testing.T) {
	s := &pb.Stream{StreamId: &pb.StreamId{}, MosSevana: &pb.MetricStats{Current: 4.0}}
	fillStreamID(s.StreamId)
	e := &pb.Event{Payload: &pb.Event_StreamFinish{StreamFinish: &pb.StreamFinish{Report: s}}}
	out, ok := DecodeEvent(e).(model.StreamReport)
	if !ok || !out.FullReport {
		t.Errorf("expected full report, got %+v %v", out, ok)
	}
}

func TestStreamAudio(t *testing.T) {
	sa := &pb.StreamAudio{StreamId: &pb.StreamId{}, Wav: []byte("RIFFwav"), StartTimestamp: 100, FinishTimestamp: 200}
	fillStreamID(sa.StreamId)
	e := &pb.Event{Payload: &pb.Event_StreamAudio{StreamAudio: sa}}
	out, ok := DecodeEvent(e).(model.StreamAudio)
	if !ok || string(out.Wav) != "RIFFwav" || out.StartMs != 100 || out.FinishMs != 200 {
		t.Errorf("got %+v %v", out, ok)
	}
}

func TestSipCallStart(t *testing.T) {
	e := &pb.Event{Payload: &pb.Event_SipCallStart{SipCallStart: &pb.SipCallStart{
		CallId:          "c1",
		Timestamp:       5000,
		InviteTimestamp: 4000,
		SetupCode:       200,
		Caller: &pb.SipPeer{Aor: "sip:a@h", UserAgent: "UA-A", RtpAddresses: []*pb.IpAddress{
			{Ip: []byte{10, 0, 0, 1}, Port: 4000}}},
		Callee: &pb.SipPeer{Aor: "sip:b@h", RtpAddresses: []*pb.IpAddress{
			{Family: pb.IpAddress_IPv6, Ip: []byte{0x20, 0x01, 0x0d, 0xb8, 15: 1}, Port: 5000}}},
	}}}
	out, ok := DecodeEvent(e).(model.SipCallStart)
	if !ok || out.CallID != "c1" || out.SetupCode != 200 || out.Caller.Aor != "sip:a@h" || out.Caller.UserAgent != "UA-A" {
		t.Errorf("got %+v %v", out, ok)
	}
	if len(out.Caller.RtpAddresses) != 1 || out.Caller.RtpAddresses[0] != "10.0.0.1:4000" ||
		len(out.Callee.RtpAddresses) != 1 || out.Callee.RtpAddresses[0] != "[2001:db8::1]:5000" {
		t.Errorf("rtp addresses: %v %v", out.Caller.RtpAddresses, out.Callee.RtpAddresses)
	}
}

func TestSipCallEndResponseCodes(t *testing.T) {
	e := &pb.Event{Payload: &pb.Event_SipCallEnd{SipCallEnd: &pb.SipCallEnd{CallId: "c1", Timestamp: 9000, Duration: 4000, ResponseCodes: []uint32{100, 180, 200}}}}
	out, ok := DecodeEvent(e).(model.SipCallEnd)
	if !ok || out.Duration != 4000 || len(out.ResponseCodes) != 3 || out.ResponseCodes[2] != 200 {
		t.Errorf("got %+v %v", out, ok)
	}
}

func TestSipReinviteAndFailed(t *testing.T) {
	e := &pb.Event{Payload: &pb.Event_SipReinvite{SipReinvite: &pb.SipReinvite{CallId: "c1", IsRequest: true, UpdatedPeer: &pb.SipPeer{Aor: "sip:a@h"}}}}
	out, ok := DecodeEvent(e).(model.SipReinvite)
	if !ok || !out.IsRequest || out.UpdatedPeer.Aor != "sip:a@h" {
		t.Errorf("got %+v %v", out, ok)
	}
	e2 := &pb.Event{Payload: &pb.Event_SipCallFailed{SipCallFailed: &pb.SipCallFailed{CallId: "c2", ResponseCode: 486, ReasonPhrase: "Busy Here"}}}
	out2, ok := DecodeEvent(e2).(model.SipCallFailed)
	if !ok || out2.ResponseCode != 486 {
		t.Errorf("got %+v %v", out2, ok)
	}
}

func TestInstanceStats(t *testing.T) {
	e := &pb.Event{Payload: &pb.Event_InstanceStats{InstanceStats: &pb.InstanceStatistics{Id: "agent_1", Name: "First", UptimeSeconds: 3600}}}
	out, ok := DecodeEvent(e).(model.InstanceStatistics)
	if !ok || out.ID != "agent_1" || out.UptimeSeconds != 3600 {
		t.Errorf("got %+v %v", out, ok)
	}
}

func TestIgnoredPayloadsReturnNil(t *testing.T) {
	e := &pb.Event{Payload: &pb.Event_CaptureStats{CaptureStats: &pb.CaptureStats{Device: "eth0"}}}
	if DecodeEvent(e) != nil {
		t.Error("capture_stats should be nil")
	}
	e2 := &pb.Event{Payload: &pb.Event_StreamGhost{StreamGhost: &pb.StreamGhost{StreamId: &pb.StreamId{}}}}
	fillStreamID(e2.GetStreamGhost().StreamId)
	if DecodeEvent(e2) != nil {
		t.Error("stream_ghost should be nil")
	}
}

func TestDecodeBytesRoundtrip(t *testing.T) {
	e := &pb.Event{Payload: &pb.Event_StreamStart{StreamStart: &pb.StreamStart{StreamId: &pb.StreamId{}}}}
	fillStreamID(e.GetStreamStart().StreamId)
	data, err := proto.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	out, err := DecodeBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	msid, ok := out.(model.MediaStreamId)
	if !ok || msid.LinkID != "lnk-1" {
		t.Errorf("got %+v %v", out, ok)
	}
}

func TestCallHealth(t *testing.T) {
	e := &pb.Event{Payload: &pb.Event_CallHealth{CallHealth: &pb.CallHealth{
		CallId: "c1", Timestamp: 5000, StreamCount: 2,
		Warnings: []*pb.CallHealth_Warning{{
			Code: pb.CallHealth_CODE_PTIME_ASYM, Tag: "Ptime asym",
			Explanation: "Packetization time differs between legs: 40 ms vs 20 ms.", StreamIds: []string{"a", "b"},
		}},
	}}}
	out, ok := DecodeEvent(e).(model.CallHealth)
	if !ok {
		t.Fatalf("got %T", DecodeEvent(e))
	}
	if out.CallID != "c1" || out.Timestamp != 5000 || out.StreamCount != 2 || len(out.Warnings) != 1 {
		t.Fatalf("got %+v", out)
	}
	w := out.Warnings[0]
	if w.Code != "ptime_asym" || w.Tag != "Ptime asym" || len(w.StreamIDs) != 2 {
		t.Errorf("warning = %+v", w)
	}
	// A healthy call decodes to an empty, non-nil list.
	ok2, _ := DecodeEvent(&pb.Event{Payload: &pb.Event_CallHealth{CallHealth: &pb.CallHealth{CallId: "c2"}}}).(model.CallHealth)
	if ok2.Warnings == nil || len(ok2.Warnings) != 0 {
		t.Errorf("healthy call warnings = %#v", ok2.Warnings)
	}
}

func TestTurnTaking(t *testing.T) {
	e := &pb.Event{Payload: &pb.Event_TurnTaking{TurnTaking: &pb.TurnTaking{
		CallId: "c1", Timestamp: 9000, Final: true,
		Parties: []*pb.TurnTaking_Party{
			{HasScore: true, Score: 0.92, Turns: 12, SpeechMs: 51430, ReplyGapMedianMs: 1507, ReplyGapIqrMs: 340,
				Stream: &pb.StreamId{Src: &pb.IpAddress{Ip: []byte{10, 0, 0, 2}, Port: 5000},
					Dst: &pb.IpAddress{Ip: []byte{10, 0, 0, 1}, Port: 4000}, Ssrc: 0x2222}},
			{NotAnalysable: "continuous audio"},
		},
	}}}
	out, ok := DecodeEvent(e).(model.TurnTaking)
	if !ok {
		t.Fatalf("got %T", DecodeEvent(e))
	}
	if out.CallID != "c1" || out.Timestamp != 9000 || !out.Final || len(out.Parties) != 2 {
		t.Fatalf("got %+v", out)
	}
	p := out.Parties[0]
	if !p.HasScore || p.Score != 0.92 || p.Turns != 12 || p.Source != "10.0.0.2:5000" || p.Destination != "10.0.0.1:4000" || p.SSRC != 0x2222 {
		t.Errorf("party 0 = %+v", p)
	}
	if q := out.Parties[1]; q.HasScore || q.Source != "" || q.NotAnalysable != "continuous audio" {
		t.Errorf("party 1 = %+v", q)
	}
}

func TestSyntheticSpeech(t *testing.T) {
	score := float32(0.18)
	with := streamReport(&pb.Stream{SyntheticSpeech: &pb.Stream_SyntheticSpeech{Score: &score, SpeechSeconds: 24.15}}, false)
	if !with.HasSynthetic || with.SyntheticScore == nil || *with.SyntheticScore != 0.18 || with.SyntheticSpeechS != 24.15 {
		t.Errorf("with score: %+v", with)
	}
	early := streamReport(&pb.Stream{SyntheticSpeech: &pb.Stream_SyntheticSpeech{SpeechSeconds: 3}}, false)
	if !early.HasSynthetic || early.SyntheticScore != nil || early.SyntheticSpeechS != 3 {
		t.Errorf("too little speech: %+v", early)
	}
	prov := float32(0.31)
	p := streamReport(&pb.Stream{SyntheticSpeech: &pb.Stream_SyntheticSpeech{ProvisionalScore: &prov, SpeechSeconds: 12}}, false)
	if p.SyntheticScore != nil || p.SyntheticProvisional == nil || *p.SyntheticProvisional != 0.31 {
		t.Errorf("provisional: %+v", p)
	}
	// The score, once there, is the only value kept.
	both := streamReport(&pb.Stream{SyntheticSpeech: &pb.Stream_SyntheticSpeech{Score: &score, ProvisionalScore: &prov}}, false)
	if both.SyntheticScore == nil || both.SyntheticProvisional != nil {
		t.Errorf("score and provisional: %+v", both)
	}
	if none := streamReport(&pb.Stream{}, false); none.HasSynthetic || none.SyntheticScore != nil {
		t.Errorf("no analysis: %+v", none)
	}
}
