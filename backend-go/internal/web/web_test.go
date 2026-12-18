package web

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/sevana-ou/vq-db/internal/api"
	"github.com/sevana-ou/vq-db/internal/db"
	"github.com/sevana-ou/vq-db/internal/model"
	"github.com/sevana-ou/vq-db/internal/state"
)

func fptr(v float64) *float64 { return &v }

func seededApp(t *testing.T) *App {
	t.Helper()
	conn, err := db.Open("sqlite3", "db=:memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	w := db.NewWriter(conn, "agent_1", "First")
	if err := w.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	sid := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 5004, DstIP: "10.0.0.2", DstPort: 5060, SSRC: 0x1234, LinkID: "lnk-1"}
	w.OpenStream(sid)
	w.AddInterval(model.StreamReport{StreamID: sid, StartMs: 1000, EndMs: 11000, SevanaMOS: fptr(3.8), NetworkMOS: fptr(4.1), Jitter: 12.0, Codec: "opus", SipCallID: "c1", SipPeerA: "sip:a@h", SipPeerB: "sip:b@h", RTPPacketCounter: 500, LostPacketCounter: 3})
	w.AddFinal(model.StreamReport{StreamID: sid, StartMs: 1000, EndMs: 21000, SevanaMOS: fptr(3.7), NetworkMOS: fptr(4.0), Jitter: 10.0, Codec: "opus", FullReport: true, SipCallID: "c1", SipPeerA: "sip:a@h", SipPeerB: "sip:b@h", RTPPacketCounter: 1000, LostPacketCounter: 5})
	w.AddSipCallStart(model.SipCallStart{CallID: "c1", Timestamp: 1000, SetupCode: 200, Caller: model.SipPeer{Aor: "sip:a@h"}, Callee: model.SipPeer{Aor: "sip:b@h"}})
	w.AddSipCallEnd(model.SipCallEnd{CallID: "c1", Timestamp: 21000, Duration: 20000, ResponseCodes: []uint32{200}})
	w.AddCallHealth(model.CallHealth{CallID: "c1", Timestamp: 45000, StreamCount: 1, Warnings: []model.CallHealthWarning{
		{Code: "one_way_audio", Tag: "One-way audio", Explanation: "Only one RTP stream detected; no return-path media.", StreamIDs: []string{"lnk-1"}}}})

	w.AddTurnTaking(model.TurnTaking{CallID: "c1", Timestamp: 21000, Final: true, Parties: []model.TurnTakingParty{
		{Source: "10.0.0.1:5004", HasScore: true, Score: 0.92, Turns: 12, SpeechMs: 51430, ReplyGapMedianMs: 1507, ReplyGapIqrMs: 340},
		{Source: "10.0.0.2:5060", NotAnalysable: "continuous audio"}}})

	return NewApp(api.Deps{
		DB: conn, AgentID: "agent_1", AgentName: "First",
		GoodMosThreshold: 3.6, SilenceRatioThreshold: 0.8, MaxStreams: 50, Version: "2.1.3",
	})
}

func get(t *testing.T, app *App, path string, hdr map[string]string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	app.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestSummaryPageRenders(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/summary", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{"<!doctype html>", "Active streams", "Last 1 hour", "Last 24 hours", "Core offline"} {
		if !strings.Contains(body, want) {
			t.Errorf("summary page missing %q", want)
		}
	}
}

// TestCorePageRendersUint64Fields guards against a regression where toI64/toF64
// had no uint64 case, so every uint64 core field (uptime, memory, counters)
// rendered as 0 even when vq-core reported real values.
func TestCorePageRendersUint64Fields(t *testing.T) {
	snap := state.NewInstanceSnapshot()
	snap.Set(model.InstanceStatistics{
		Version:              "vq-core-test-9",
		UptimeSeconds:        3661, // 1h 1m
		MemAllocatedBytes:    314572800,
		MemHeapSize:          524288000, // 500 MB — gates the tcmalloc row
		ActiveDecoderCounter: 42,
		SipCallCounter:       5,
	})
	app := NewApp(api.Deps{AgentID: "agent_1", AgentName: "First", Version: "test", Snapshot: snap})
	code, body := get(t, app, "/ui/core", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	// uint64 fields must render their real values, not 0 (regression: toI64/toF64
	// lacked a uint64 case). Grouped rows mirror vq-core's loadmonitor.
	for _, want := range []string{"Core status", "Core online", "vq-core-test-9", "1h 1m", "42 / 5", "500 MB"} {
		if !strings.Contains(body, want) {
			t.Errorf("core page missing %q (uint64 field likely rendering as 0)", want)
		}
	}
}

// TestCorePageHidesUnreportedRows verifies the loadmonitor-style conditional
// rows: with no CPU and no tcmalloc heap reported, those rows are omitted.
func TestCorePageHidesUnreportedRows(t *testing.T) {
	snap := state.NewInstanceSnapshot()
	snap.Set(model.InstanceStatistics{Version: "vq-core-idle", UptimeSeconds: 60})
	app := NewApp(api.Deps{AgentID: "agent_1", AgentName: "First", Version: "test", Snapshot: snap})
	code, body := get(t, app, "/ui/core", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, unwanted := range []string{"CPU usage", "tcmalloc"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("core page should omit %q when vq-core does not report it", unwanted)
		}
	}
}

func TestStreamsPageRenders(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/streams", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{"Active Streams : 0", "Finished Streams : 1", "10.0.0.1:5004", "/ui/stream/lnk-1"} {
		if !strings.Contains(body, want) {
			t.Errorf("streams page missing %q", want)
		}
	}
}

func TestStreamsPartialRender(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/streams", map[string]string{"HX-Request": "true", "HX-Target": "tbl-f"})
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	if strings.Contains(body, "<!doctype html>") {
		t.Error("partial render should not include the layout")
	}
	if !strings.Contains(body, "Finished Streams : 1") {
		t.Error("partial render missing finished card body")
	}
	if strings.Contains(body, "Active Streams") {
		t.Error("tbl-f partial should not include the active card")
	}
}

func TestStreamsFilterError(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/streams?f_q="+"bogus_field+%3E+1", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(body, "error-banner") {
		t.Error("bad filter should render an error banner")
	}
}

func TestStreamDetailRenders(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/stream/lnk-1", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{"Statistics", "opus", "10.0.0.1:5004", "Stream chunks", "/audio?link_id=lnk-1", "/ui/sip-call/c1"} {
		if !strings.Contains(body, want) {
			t.Errorf("stream detail missing %q", want)
		}
	}
}

func TestStreamDetailNotFound(t *testing.T) {
	app := seededApp(t)
	code, _ := get(t, app, "/ui/stream/nope", nil)
	if code != 404 {
		t.Errorf("code = %d", code)
	}
}

func TestChunkDetailRenders(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/chunk/lnk-1/11000", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{"Chunk statistics", "1234", "Detectors report"} {
		if !strings.Contains(body, want) {
			t.Errorf("chunk detail missing %q", want)
		}
	}
}

func TestChunkInlinePartial(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/chunk/lnk-1/11000", map[string]string{"HX-Request": "true", "HX-Target": "chunk-inline"})
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	if strings.Contains(body, "<!doctype html>") || strings.Contains(body, "permanent link") {
		t.Error("inline chunk partial should be the card only")
	}
	if !strings.Contains(body, "Chunk statistics") {
		t.Error("inline chunk partial missing card")
	}
}

func TestSipCallsPageRenders(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/sip-calls", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	// the call's stream MOS: Sevana 3.70 and network 4.00 from the final report
	for _, want := range []string{"SIP Calls : 1", "sip:a@h", "/ui/sip-call/c1", "Ok",
		"Sevana MOS", "Network MOS", ">3.70<", ">4.00<", "worst of 1/1 streams: 3.70",
		"⚠ One-way audio", `title="Only one RTP stream detected; no return-path media."`} {
		if !strings.Contains(body, want) {
			t.Errorf("sip calls page missing %q", want)
		}
	}
}

func TestSipCallDetailRenders(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/sip-call/c1", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{"Call summary", "Established", "Event timeline", "RTP streams", "/ui/stream/lnk-1",
		"Call health", "⚠ One-way audio", "no return-path media",
		"turn-taking columns", "🤖 0.92", "1507 ms", "340 ms", "not analysable: continuous audio", "Final result", "Synthetic speech",
		"no stream record", "10.0.0.2:5060"} {
		if !strings.Contains(body, want) {
			t.Errorf("sip call detail missing %q", want)
		}
	}
}

func TestTrackPageUnavailableWithoutControl(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/admin/track", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(body, "control socket unavailable") {
		t.Error("track page should show the unavailable state")
	}
}

func TestStaticAssetsServed(t *testing.T) {
	app := seededApp(t)
	for _, p := range []string{"/ui/static/app.css", "/ui/static/app.js", "/ui/static/htmx.min.js"} {
		code, body := get(t, app, p, nil)
		if code != 200 || len(body) == 0 {
			t.Errorf("%s: code=%d len=%d", p, code, len(body))
		}
	}
}

func TestUIRootRedirects(t *testing.T) {
	app := seededApp(t)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ui/", nil))
	if rec.Code != 302 || rec.Header().Get("Location") != "/ui/summary" {
		t.Errorf("code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestForwardedPrefixInLinks(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/summary", map[string]string{"X-Forwarded-Prefix": "/beta"})
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(body, `href="/beta/ui/streams"`) {
		t.Error("nav links should carry the forwarded prefix")
	}
}

func TestPagerLimitAndOffset(t *testing.T) {
	app := seededApp(t)
	code, body := get(t, app, "/ui/streams?f_limit=10&f_offset=0", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(body, "1–1 of 1") {
		t.Error("pager range text missing")
	}
}

func TestMosView(t *testing.T) {
	if p := mosView(0.0, true); p != nil {
		t.Error("hideZero should suppress zero")
	}
	cases := []struct {
		v    float64
		band string
	}{
		{4.5, "excellent"}, {4.3, "excellent"}, {4.1, "good"}, {3.8, "fair"},
		{3.3, "poor"}, {2.0, "bad"}, {0.0, "bad"},
	}
	for _, c := range cases {
		p := mosView(c.v, false)
		if p == nil || p.Band != c.band {
			t.Errorf("mosView(%v) = %+v, want band %s", c.v, p, c.band)
		}
	}
	if p := mosView(3.85, false); p.Text != "3.85" {
		t.Errorf("Text = %s", p.Text)
	}
}

func TestWorstMos(t *testing.T) {
	if worstMos(nil, 4) != nil {
		t.Error("no values must render no pill")
	}
	p := worstMos([]float64{3.88, 3.77, 4.1}, 4)
	if p.Text != "3.77" || p.Band != "fair" {
		t.Errorf("worstMos = %+v", p)
	}
	if want := "Fair - worst of 3/4 streams: 3.88, 3.77, 4.10"; p.Label != want {
		t.Errorf("label = %q, want %q", p.Label, want)
	}
}

func TestFormatHelpers(t *testing.T) {
	if got := fmtInt(int64(1234567)); got != "1,234,567" {
		t.Errorf("fmtInt = %s", got)
	}
	if got := fmtBytes(int64(1536)); got != "1.5 KB" {
		t.Errorf("fmtBytes = %s", got)
	}
	if got := fmtBytes(0); got != "0 B" {
		t.Errorf("fmtBytes(0) = %s", got)
	}
	if got := fmtUptime(int64(90061)); got != "1d 1h" {
		t.Errorf("fmtUptime = %s", got)
	}
	if got := fmtUptime(int64(303)); got != "5m 3s" {
		t.Errorf("fmtUptime(303) = %s", got)
	}
	if got := sipDur(int64(83000)); got != "1:23" {
		t.Errorf("sipDur = %s", got)
	}
	if got := sipDur(int64(3723000)); got != "1:02:03" {
		t.Errorf("sipDur(h) = %s", got)
	}
	if got := fmtPct(0.5); got != "50.0%" {
		t.Errorf("fmtPct = %s", got)
	}
	if got := fmtPct(0.05); got != "5.00%" {
		t.Errorf("fmtPct small = %s", got)
	}
}

func TestParseDetectorReport(t *testing.T) {
	tbl := parseDetectorReport("Name;Count\nEcho;3\nNoise;1\n")
	if len(tbl.Header) != 2 || tbl.Header[0] != "Name" {
		t.Errorf("header = %v", tbl.Header)
	}
	if len(tbl.Body) != 2 || tbl.Body[0][0] != "Echo" {
		t.Errorf("body = %v", tbl.Body)
	}
}

func TestMapToMarkdownSemicolonTable(t *testing.T) {
	md := mapToMarkdown(map[string]any{
		"codec":  "opus",
		"report": "Name;Count\nEcho;3",
	}, "Title")
	if !strings.Contains(md, "# Title") || !strings.Contains(md, "- **codec**: opus") {
		t.Errorf("md = %s", md)
	}
	if !strings.Contains(md, "| Name | Count |") || !strings.Contains(md, "| --- | --- |") {
		t.Errorf("semicolon table not rendered: %s", md)
	}
}

func TestCopyJSONPrefersJsonReport(t *testing.T) {
	if got := copyJSON(map[string]any{"json_report": "RAW", "x": 1}); got != "RAW" {
		t.Errorf("copyJSON = %q", got)
	}
	got := copyJSON(map[string]any{"x": int64(1)})
	if !strings.Contains(got, `"x": 1`) {
		t.Errorf("copyJSON fallback = %q", got)
	}
}

// sevanaPages are the pages that show Sevana MOS figures when PVQA is present.
var sevanaPages = []string{"/ui/summary", "/ui/streams", "/ui/stream/lnk-1", "/ui/chunk/lnk-1/11000", "/ui/sip-calls", "/ui/sip-call/c1", "/ui/core", "/ui/admin/track"}

// withSnapshot returns the seeded app with vq-core reporting version and the
// dashboard.sevana-mos mode.
func withSnapshot(t *testing.T, version, mode string) *App {
	t.Helper()
	app := seededApp(t)
	snap := state.NewInstanceSnapshot()
	snap.Set(model.InstanceStatistics{Version: version})
	app.deps.Snapshot = snap
	app.deps.SevanaMos = mode
	return app
}

func TestSevanaHiddenForEngineWithoutPvqa(t *testing.T) {
	app := withSnapshot(t, "Server v1.9.1 / build number 13914 / network analysis only (no PVQA)", "auto")
	for _, path := range sevanaPages {
		code, body := get(t, app, path, nil)
		if code != 200 {
			t.Fatalf("%s: code %d", path, code)
		}
		// Labels only: the Copy JSON / Markdown payloads carry the API's fields.
		for _, bad := range []string{"Sevana MOS", "Sevana good", "Sevana Rfactor", "PVQA coverage", "PVQA instances", "Detectors report", "Impairments", "sevana_mos &gt;", "Avg R-factor", "Avg duration"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s shows %q for an engine without PVQA", path, bad)
			}
		}
	}
	// Network MOS stays.
	for _, path := range []string{"/ui/summary", "/ui/streams", "/ui/stream/lnk-1"} {
		if _, body := get(t, app, path, nil); !strings.Contains(body, "Network MOS") && !strings.Contains(body, "Network good") {
			t.Errorf("%s lost its network MOS", path)
		}
	}
}

func TestSevanaShownForPvqaEngineAndByOverride(t *testing.T) {
	cases := []struct{ version, mode string }{
		{"Server v1.9.1 / build number 13914 / PVQA v1.8.2", "auto"},
		{"Server v1.9.1 / build number 13914 / network analysis only (no PVQA)", "on"},
	}
	for _, c := range cases {
		app := withSnapshot(t, c.version, c.mode)
		for _, path := range []string{"/ui/summary", "/ui/streams", "/ui/stream/lnk-1", "/ui/sip-call/c1"} {
			if _, body := get(t, app, path, nil); !strings.Contains(body, "Sevana") {
				t.Errorf("%q/%s: %s does not show Sevana MOS", c.version, c.mode, path)
			}
		}
	}
	// "off" hides it even for a PVQA engine.
	app := withSnapshot(t, "Server v1.9.1 / PVQA v1.8.2", "off")
	if _, body := get(t, app, "/ui/streams", nil); strings.Contains(body, "Sevana MOS") {
		t.Error("sevana-mos: off still shows the Sevana MOS column")
	}
}

func TestSipCallsFilter(t *testing.T) {
	app := seededApp(t) // one call c1: sip:a@h -> sip:b@h, 20 s, 200, Sevana 3.70, network 4.00
	cases := []struct {
		expr string
		hit  bool
	}{
		{`callee ~ "B@H"`, true},
		{`caller ~ "zzz"`, false},
		{`status == "established" && sevana_mos < 3.8`, true},
		{`sevana_mos < 3.6`, false},
		{`sevana_mos == 0`, false}, // analysed by PVQA
		{`sevana_mos > 0`, true},
		{`network_mos >= 4 && code == 200 && duration >= 20000`, true},
		{`status == "failed" || code >= 400`, false},
		{`call_id == "c1"`, true},
		{`agent_score >= 0.7`, true}, // a party scored 0.92
		{`agent_score < 0.5`, false},
		{`synthetic_score >= 0.5`, false}, // no synthetic score: matches nothing
		{`synthetic_score < 0.5`, false},
		{`agent_score >= 0.7 || synthetic_score >= 0.5`, true},
		{`warnings == 1`, true}, // one_way_audio
		{`warnings > 1`, false},
		{problemCallsFilter(true), true}, // by its warning only
		{`network_mos < 3.5 || (sevana_mos > 0 && sevana_mos < 2.5) || code >= 500`, false},
	}
	for _, c := range cases {
		code, body := get(t, app, "/ui/sip-calls?q="+url.QueryEscape(c.expr), nil)
		if code != 200 {
			t.Fatalf("%s: code %d", c.expr, code)
		}
		if got := strings.Contains(body, "/ui/sip-call/c1"); got != c.hit {
			t.Errorf("%s: call listed = %v, want %v", c.expr, got, c.hit)
		}
		if !strings.Contains(body, `value="`+html.EscapeString(c.expr)+`"`) {
			t.Errorf("%s: filter box lost the expression", c.expr)
		}
	}
	_, body := get(t, app, "/ui/sip-calls?q="+url.QueryEscape("foo > 1"), nil)
	if !strings.Contains(body, "error-banner") {
		t.Error("bad SIP calls filter shows no error")
	}
	// a call none of whose streams PVQA analysed has sevana_mos 0, like a stream
	app.deps.DB.Exec(`UPDATE rtpmon_statistics SET sevana_mos = 0`)
	for expr, hit := range map[string]bool{`sevana_mos == 0`: true, `sevana_mos > 0`: false} {
		if _, body := get(t, app, "/ui/sip-calls?q="+url.QueryEscape(expr), nil); strings.Contains(body, "/ui/sip-call/c1") != hit {
			t.Errorf("no PVQA: %s: call listed = %v, want %v", expr, !hit, hit)
		}
	}
	_, body = get(t, app, "/ui/sip-calls?q="+url.QueryEscape("foo > 1"), nil)
	if !strings.Contains(body, "error-banner") || !strings.Contains(body, "unknown filter field") {
		t.Error("bad SIP calls filter shows no error")
	}
	// the pager keeps the filter
	_, body = get(t, app, "/ui/sip-calls?limit=10&q="+url.QueryEscape(`callee ~ "b"`), nil)
	if !strings.Contains(body, "q=callee") {
		t.Error("pager links drop the filter")
	}
}

func TestStreamsFilterContains(t *testing.T) {
	app := seededApp(t)
	_, body := get(t, app, "/ui/streams?f_q="+url.QueryEscape(`sip_dst ~ "B@H"`), nil)
	if !strings.Contains(body, "/ui/stream/lnk-1") {
		t.Error(`sip_dst ~ "B@H" does not list the stream`)
	}
	_, body = get(t, app, "/ui/streams?f_q="+url.QueryEscape(`sip_dst ~ "nobody"`), nil)
	if strings.Contains(body, "/ui/stream/lnk-1") {
		t.Error(`sip_dst ~ "nobody" still lists the stream`)
	}
}

func TestAlarmsPage(t *testing.T) {
	app := seededApp(t)
	// Not wired: the page explains how to configure alarms.
	if code, body := get(t, app, "/ui/alarms", nil); code != 200 || !strings.Contains(body, "No alarms configured") {
		t.Fatalf("unwired page: %d", code)
	}
	app.deps.Alarms = func(n int) api.AlarmView {
		return api.AlarmView{Configured: true,
			Rules: []map[string]any{
				{"name": "low-mos", "counter": "network_mos", "op": "below", "limit": 3.6, "unit": "MOS", "window_s": int64(900),
					"min_samples": int64(5), "filter": `sip_dst ~ "carrier"`, "notify": map[string]any{"command": true, "webhook": true},
					"state": "alarm", "value": 2.4567, "samples": int64(12), "last_change_ms": int64(1_700_000_000_000), "last_check_ms": int64(1_700_000_010_000)},
				{"name": "loss", "counter": "packet_loss", "op": "above", "limit": 5.0, "unit": "%", "window_s": int64(3600),
					"min_samples": int64(1), "notify": map[string]any{"webhook": true}, "state": "no data", "value": 0.0, "samples": int64(0)},
			},
			Events: []map[string]any{{"name": "low-mos", "kind": "alarm", "op": "below", "value": 2.4567, "limit": 3.6,
				"samples": int64(12), "timestamp_ms": int64(1_700_000_000_000)}},
		}
	}
	code, body := get(t, app, "/ui/alarms", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{">Alarms<", "1 active", "low-mos", "network_mos below 3.6 over 15 min, at least 5 samples",
		"sip_dst ~ &#34;carrier&#34;", ">Alarm<", "2.457 (12)", "command, webhook", "packet_loss above 5% over 1 h",
		">No data<", "Recent events", ">Raised<"} {
		if !strings.Contains(body, want) {
			t.Errorf("alarms page missing %q", want)
		}
	}
	if code, nav := get(t, app, "/ui/summary", nil); code != 200 || !strings.Contains(nav, "/ui/alarms") {
		t.Error("navigation has no Alarms entry")
	}
}

func TestAgentChipAndSyntheticScore(t *testing.T) {
	app := seededApp(t)
	if code, body := get(t, app, "/ui/sip-calls", nil); code != 200 || !strings.Contains(body, "🤖 Agent 0.92") {
		t.Errorf("sip calls: code %d, agent chip present: %v", code, strings.Contains(body, "🤖 Agent 0.92"))
	}
	if _, body := get(t, app, "/ui/sip-calls", nil); !strings.Contains(body, "Voice agents</a>") || strings.Contains(body, "🤖 Synthetic voice") {
		t.Error("sip calls: no Voice agents button, or a synthetic chip without a score")
	}
	// The button's link must carry the filter escaped once: html/template
	// escapes a query value itself, so queryEsc there sent "%253E%253D".
	if _, body := get(t, app, "/ui/sip-calls", nil); !strings.Contains(body, "?q=agent_score%20%3e%3d%200.7%20%7c%7c%20synthetic_score%20%3e%3d%200.5") {
		t.Error("sip calls: Voice agents link does not carry the filter escaped once")
	}
	if code, body := get(t, app, "/ui/sip-calls?q=agent_score%20%3e%3d%200.7%20%7c%7c%20synthetic_score%20%3e%3d%200.5", nil); code != 200 || strings.Contains(body, "error-banner") {
		t.Errorf("sip calls: Voice agents filter: code %d, error banner %v", code, strings.Contains(body, "error-banner"))
	}
	// The seeded stream has no synthetic score: no row for it on the stream page.
	if _, body := get(t, app, "/ui/stream/lnk-1", nil); strings.Contains(body, "Synthetic speech score") {
		t.Error("stream page shows a synthetic score the stream does not have")
	}
	if v := syntheticView(nil); v != nil {
		t.Errorf("no score: %+v", v)
	}
	if v := syntheticView(0.61); v == nil || v.Tone != "info" || v.Text != "🤖 0.61" {
		t.Errorf("0.61: %+v", v)
	}
	if v := syntheticView(nil, 0.31); v == nil || v.Text != "~0.31" || !strings.Contains(v.Tone, "provisional") || v.Title == "" {
		t.Errorf("provisional 0.31: %+v", v)
	}
	if v := syntheticView(0.61, 0.31); v == nil || v.Text != "🤖 0.61" {
		t.Errorf("score beside a provisional value: %+v", v)
	}
	if v := syntheticView(nil, nil); v != nil {
		t.Errorf("neither: %+v", v)
	}
	if v := syntheticView(0.03); v == nil || v.Tone != "neutral" || v.Text != "0.03" {
		t.Errorf("0.03: %+v", v)
	}
}

func TestCallStreamRowsJoinPartiesToStreams(t *testing.T) {
	streams := []map[string]any{
		{"stream_id": "aaa", "source": "10.0.0.1:4000", "destination": "10.0.0.2:5000"},
		{"stream_id": api.ZeroStreamID, "source": "10.0.0.2:5000", "destination": "10.0.0.1:4000"},
		{"stream_id": "ccc", "source": "10.0.0.9:1", "destination": "10.0.0.8:2"},
	}
	tt := &turnTakingView{Parties: []turnTakingPartyView{
		// a network-only stream: no usable id, found by its addresses
		{StreamID: api.ZeroStreamID, Source: "10.0.0.2:5000", Destination: "10.0.0.1:4000", Score: "0.90"},
		// a decoded stream: found by id even though the addresses are missing
		{StreamID: "aaa", Score: "0.10"},
	}}
	rows := buildCallStreamRows(streams, tt, map[string]bool{"aaa": true})
	if len(rows) != 3 {
		t.Fatalf("%d rows", len(rows))
	}
	if rows[0].Party == nil || rows[0].Party.Score != "0.10" || !rows[0].HasAudio {
		t.Errorf("row 0: %+v", rows[0])
	}
	if rows[1].Party == nil || rows[1].Party.Score != "0.90" || rows[1].HasAudio {
		t.Errorf("row 1: %+v", rows[1])
	}
	if rows[2].Party != nil {
		t.Errorf("row 2 has a party: %+v", rows[2].Party)
	}

	// A party whose stream has no record gets a row of its own; no result, no extra rows.
	tt.Parties = append(tt.Parties, turnTakingPartyView{Source: "not seen"})
	if rows := buildCallStreamRows(streams, tt, nil); len(rows) != 4 || rows[3].Stream != nil || rows[3].Party == nil {
		t.Errorf("unmatched party: %d rows", len(rows))
	}
	if rows := buildCallStreamRows(streams, nil, nil); len(rows) != 3 || rows[0].Party != nil {
		t.Errorf("no turn taking: %+v", rows)
	}
}

func TestCallPagePlayButton(t *testing.T) {
	app := seededApp(t)
	if _, body := get(t, app, "/ui/sip-call/c1", nil); strings.Contains(body, "data-play-audio") {
		t.Error("Play button for a stream without audio")
	}
	// minimal WAV: 44-byte header + 2 samples
	wav := append([]byte("RIFF\x28\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x04\x00\x00\x00"), 0, 0, 0, 0)
	sid := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 5004, DstIP: "10.0.0.2", DstPort: 5060, SSRC: 0x1234, LinkID: "lnk-1"}
	w := db.NewWriter(app.deps.DB, "agent_1", "First")
	if _, err := w.OpenStream(sid); err != nil {
		t.Fatal(err)
	}
	if err := w.AddAudio(model.StreamAudio{StreamID: sid, Wav: wav, StartMs: 1000, FinishMs: 2000}); err != nil {
		t.Fatal(err)
	}
	if _, body := get(t, app, "/ui/sip-call/c1", nil); !strings.Contains(body, `data-play-audio="/audio?link_id=lnk-1"`) {
		t.Error("no Play button for a stream with audio")
	}
}

func TestCallRecordingPlayer(t *testing.T) {
	app := seededApp(t)
	if _, body := get(t, app, "/ui/sip-call/c1", nil); strings.Contains(body, "Call recording") {
		t.Error("recording card for a call without audio")
	}
	wav := append([]byte("RIFF\x28\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x04\x00\x00\x00"), 1, 0, 2, 0)
	sid := model.MediaStreamId{SrcIP: "10.0.0.1", SrcPort: 5004, DstIP: "10.0.0.2", DstPort: 5060, SSRC: 0x1234, LinkID: "lnk-1"}
	w := db.NewWriter(app.deps.DB, "agent_1", "First")
	w.OpenStream(sid)
	w.AddInterval(model.StreamReport{StreamID: sid, StartMs: 1000, EndMs: 2000, SipCallID: "c1"})
	if err := w.AddAudio(model.StreamAudio{StreamID: sid, Wav: wav, StartMs: 1000, FinishMs: 2000}); err != nil {
		t.Fatal(err)
	}
	_, body := get(t, app, "/ui/sip-call/c1", nil)
	for _, want := range []string{"Call recording", `src="/call_audio?call_id=c1"`, "Download WAV"} {
		if !strings.Contains(body, want) {
			t.Errorf("call page missing %q", want)
		}
	}
}

func TestProblemCallsButton(t *testing.T) {
	app := seededApp(t)
	if _, body := get(t, app, "/ui/sip-calls", nil); !strings.Contains(body, "Problem calls</a>") ||
		!strings.Contains(body, "?q=warnings%20%3e%200%20%7c%7c%20network_mos%20%3c%203.5%20%7c%7c%20%28sevana_mos%20%3e%200%20%26%26%20sevana_mos%20%3c%202.5%29%20%7c%7c%20code%20%3e%3d%20500") {
		t.Error("sip calls: no Problem calls button, or its link is not the filter escaped once")
	}
	if f := problemCallsFilter(false); strings.Contains(f, "sevana_mos") {
		t.Errorf("Sevana hidden, filter still uses it: %s", f)
	}
}

func TestAboutPage(t *testing.T) {
	app := seededApp(t)
	app.deps.PublicURL = "https://vq.example.com/"
	code, body := get(t, app, "/ui/about", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{
		"Voice-agent detection", "Call quality estimation", "Investigation", "Sevana MOS (PVQA)",
		`<meta name="description" content="Passive VoIP monitoring`,
		`<link rel="canonical" href="https://vq.example.com/ui/about">`,
		`<script type="application/ld+json">{"@context":"https://schema.org"`,
		`"@type":"SoftwareApplication"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("about page missing %q", want)
		}
	}
	if strings.Contains(body, `name="robots"`) {
		t.Error("indexable about page carries a robots meta tag")
	}

	app.deps.Indexing = "off"
	app.deps.SevanaMos = "off"
	_, body = get(t, app, "/ui/about", nil)
	if !strings.Contains(body, `<meta name="robots" content="noindex, nofollow, noarchive">`) {
		t.Error("indexing off: about page lacks noindex")
	}
	if strings.Contains(body, "Sevana MOS") || strings.Contains(body, "Synthetic speech") {
		t.Error("no-PVQA about page claims PVQA features")
	}
}

// Every other page says noindex and links the VQ mark (an image with alt
// text) to the about page.
func TestPagesNoIndexAndBrandLink(t *testing.T) {
	app := seededApp(t)
	for _, path := range []string{"/ui/summary", "/ui/streams", "/ui/sip-calls", "/ui/admin/login"} {
		_, body := get(t, app, path, map[string]string{"X-Forwarded-Prefix": "/vq"})
		if !strings.Contains(body, `<meta name="robots" content="noindex, nofollow, noarchive">`) {
			t.Errorf("%s: no robots meta", path)
		}
		if !strings.Contains(body, `<a class="brand" href="/vq/ui/about"`) || !strings.Contains(body, `src="/vq/ui/static/vq-mark.svg"`) || !strings.Contains(body, `alt="Sevana VQ monitor: VoIP call quality estimation`) {
			t.Errorf("%s: brand mark not linked to the about page", path)
		}
	}
	if code, _ := get(t, app, "/ui/static/vq-mark.svg", nil); code != 200 {
		t.Errorf("vq-mark.svg: %d", code)
	}
}

func TestStreamPageEstimatesTimeline(t *testing.T) {
	app := seededApp(t)
	// The seeded stream has no estimates: no chart, no extra columns.
	if _, body := get(t, app, "/ui/stream/lnk-1", nil); strings.Contains(body, `class="timeline"`) || strings.Contains(body, "Agent / human") {
		t.Error("estimates shown for a stream without any")
	}
	w := db.NewWriter(app.deps.DB, "agent_1", "First")
	sid := model.MediaStreamId{SrcIP: "10.0.0.3", SrcPort: 1, DstIP: "10.0.0.4", DstPort: 2, SSRC: 7, LinkID: "lnk-tl"}
	score := 0.61
	prov := 0.3
	w.AddInterval(model.StreamReport{StreamID: sid, StartMs: 1000, EndMs: 11000, HasSynthetic: true, SyntheticProvisional: &prov})
	w.AddTurnTaking(model.TurnTaking{CallID: "c-tl", Timestamp: 11000, Parties: []model.TurnTakingParty{{StreamID: "lnk-tl", HasScore: true, Score: 0.85, Turns: 7}}})
	w.AddInterval(model.StreamReport{StreamID: sid, StartMs: 11000, EndMs: 21000, HasSynthetic: true, SyntheticScore: &score})
	code, body := get(t, app, "/ui/stream/lnk-tl", nil)
	if code != 200 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{`class="timeline"`, "Voice-agent and synthetic-speech estimates", "<polyline", "tl-provisional",
		"Agent score 0.85 at 20 s", "Agent / human", "🤖 agent 0.85", "~0.30", "🤖 0.61"} {
		if !strings.Contains(body, want) {
			t.Errorf("stream page missing %q", want)
		}
	}
	if v := agentView("human", 0.1, int64(9)); v == nil || v.Text != "human 0.10" || v.Tone != "positive" {
		t.Errorf("human: %+v", v)
	}
	if v := agentView("unknown", nil, int64(2)); v == nil || v.Text != "no score yet" {
		t.Errorf("unknown: %+v", v)
	}
	if v := agentView(nil, nil, nil); v != nil {
		t.Errorf("none: %+v", v)
	}
}
