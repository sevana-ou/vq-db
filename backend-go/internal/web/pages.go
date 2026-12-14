package web

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sevana-ou/vq-db/internal/api"
	"github.com/sevana-ou/vq-db/internal/bus"
	"github.com/sevana-ou/vq-db/internal/filter"
	"github.com/sevana-ou/vq-db/internal/model"
	"github.com/sevana-ou/vq-db/internal/stats"
)

const farFutureSeconds = int64(1) << 40

// ----- summary ----- //

type rateView struct {
	Label string
	Text  string
	Ratio float64
}

type histView struct {
	Title        string
	Threshold    string
	StreamCount  string
	Sevana       rateView
	Network      rateView
	AvgSevana    *mosPill
	AvgNetwork   *mosPill
	AvgRfactor   string
	AvgDuration  string
	CoverageText string
	ShowSevana   bool
}

func buildHistView(title string, w map[string]any, threshold float64, sevana bool) histView {
	streams := toI64(w["stream_count"])
	goodSevana := toI64(w["good_sevana_count"])
	goodNetwork := toI64(w["good_network_count"])
	withSevana := toI64(w["with_sevana_mos"])
	avg, _ := w["avg"].(map[string]any)

	ratio := func(count, total int64) float64 {
		if total <= 0 {
			return 0
		}
		return float64(count) / float64(total)
	}
	rate := func(label string, count, total int64) rateView {
		r := ratio(count, total)
		w := r * 100
		if w > 100 {
			w = 100
		}
		return rateView{
			Label: label,
			Text:  fmtPct(r) + "  (" + fmtInt(count) + " / " + fmtInt(total) + ")",
			Ratio: w, // bar width in percent
		}
	}
	coverage := ratio(withSevana, streams)
	return histView{
		Title:        title,
		Threshold:    "≥ " + strconv.FormatFloat(threshold, 'f', 2, 64),
		StreamCount:  fmtInt(streams),
		Sevana:       rate("Sevana good", goodSevana, withSevana),
		Network:      rate("Network good", goodNetwork, streams),
		AvgSevana:    mosView(avg["sevana_mos"], true),
		AvgNetwork:   mosView(avg["network_mos"], false),
		AvgRfactor:   fmtFixed(2)(avg["rfactor"]),
		AvgDuration:  fmtFixed(1)(avg["duration"]),
		CoverageText: "PVQA coverage: " + fmtPct(coverage) + " (" + fmtInt(withSevana) + " / " + fmtInt(streams) + ")",
		ShowSevana:   sevana,
	}
}

func (a *App) summaryPage(w http.ResponseWriter, r *http.Request) {
	data := map[string]any{}
	sevana := a.showSevana()
	if a.deps.Snapshot != nil {
		if s, ok := a.deps.Snapshot.Get(); ok {
			core := api.CoreStatsToJSON(s)
			data["Core"] = core
			if caps, ok := core["capturers"].([]map[string]any); ok {
				data["Capturers"] = caps
			}
		}
	}
	if a.deps.Registry != nil {
		data["ActiveStreams"] = fmtInt(a.deps.Registry.ActiveCount())
		data["SessionStarted"] = fmtInt(a.deps.Registry.SessionStarted())
		data["SessionFinished"] = fmtInt(a.deps.Registry.SessionFinished())
	} else {
		data["ActiveStreams"] = "0"
		data["SessionStarted"] = "0"
		data["SessionFinished"] = "0"
	}
	if h1, err := api.FindWidgetStats(a.deps.DB, 3600, a.deps.GoodMosThreshold, 0); err == nil {
		data["H1"] = buildHistView("Last 1 hour", api.WidgetStatsToJSON(h1), a.deps.GoodMosThreshold, sevana)
	}
	if h24, err := api.FindWidgetStats(a.deps.DB, 86400, a.deps.GoodMosThreshold, 0); err == nil {
		data["H24"] = buildHistView("Last 24 hours", api.WidgetStatsToJSON(h24), a.deps.GoodMosThreshold, sevana)
	}
	a.render(w, r, "summary.html", pageData{Nav: "summary", Title: "Summary", Data: data})
}

// ----- core status ----- //

// coreRow is one label/value line in the Core details list.
type coreRow struct{ Label, Value string }

// corePage renders vq-core's instance-statistics snapshot (capturers + core
// details) on its own tab. Same data source as the summary chip; auto-refreshes
// every 10s via the #core-body poll region.
func (a *App) corePage(w http.ResponseWriter, r *http.Request) {
	data := map[string]any{}
	if a.deps.Snapshot != nil {
		if s, ok := a.deps.Snapshot.Get(); ok {
			data["Core"] = true
			data["CoreRows"] = coreDetailRows(s, a.showSevana())
			core := api.CoreStatsToJSON(s)
			if caps, ok := core["capturers"].([]map[string]any); ok {
				data["Capturers"] = caps
			}
		}
	}
	a.render(w, r, "core.html", pageData{Nav: "core", Title: "Core status", Data: data})
}

// coreDetailRows builds the Core details list, adapting vq-core's loadmonitor
// (scripts/loadtest/monitor/web.go): related counters are grouped into single
// "a / b" rows, and the CPU and tcmalloc rows appear only when vq-core actually
// reports them. Version, uptime and server time are kept as identity rows (the
// loadmonitor shows them in its header, not the metric list).
func coreDetailRows(s model.InstanceStatistics, sevana bool) []coreRow {
	rows := []coreRow{
		{"Version", s.Version},
		{"Uptime", fmtUptime(s.UptimeSeconds)},
	}
	if s.ServerTime != "" {
		rows = append(rows, coreRow{"Server time", s.ServerTime})
	}
	rows = append(rows,
		coreRow{"Live decoders / calls", fmt.Sprintf("%s / %s", fmtInt(s.ActiveDecoderCounter), fmtInt(s.SipCallCounter))},
		coreRow{"Audio / active decoders", fmt.Sprintf("%s / %s", fmtInt(s.ActiveAudioDecoderCounter), fmtInt(s.ActiveDecoderCounter))},
		coreRow{"Total decoders", fmtInt(s.TotalDecoderCounter)},
	)
	if sevana {
		rows = append(rows, coreRow{"PVQA instances / processed", fmt.Sprintf("%s / %ss", fmtInt(s.PvqaInstanceCounter), fmtInt(s.PvqaProcessedSeconds))})
	}
	rows = append(rows,
		coreRow{"reSIProcate msgs (all / sip)", fmt.Sprintf("%s / %s", fmtInt(s.ResipMessageCounter), fmtInt(s.ResipSipMessageCounter))},
	)
	// CPU: only when vq-core reports process CPU (loadmonitor condition).
	if s.CpuUserSeconds > 0 || s.CpuSystemSeconds > 0 || s.CpuUsagePercent > 0 {
		rows = append(rows, coreRow{"CPU usage (1 core=100%)",
			fmt.Sprintf("%.1f%%  (user %.1fs / sys %.1fs)", s.CpuUsagePercent, s.CpuUserSeconds, s.CpuSystemSeconds)})
	}
	// tcmalloc memory: only on a tcmalloc build (heap size reported).
	if s.MemHeapSize > 0 {
		rows = append(rows, coreRow{"tcmalloc live / heap / free",
			fmt.Sprintf("%s / %s / %s", fmtBytes(s.MemAllocatedBytes), fmtBytes(s.MemHeapSize), fmtBytes(s.MemPageheapFreeBytes))})
	}
	// tcmalloc alloc/free: only when allocation tracking is enabled in vq-core.
	if s.MemAllocCount > 0 || s.MemAllocsPerSec > 0 {
		rows = append(rows, coreRow{"tcmalloc alloc / free /s",
			fmt.Sprintf("%.0f / %.0f  (net %+.0f/s, total %s / %s)",
				s.MemAllocsPerSec, s.MemFreesPerSec, s.MemAllocsPerSec-s.MemFreesPerSec,
				fmtInt(s.MemAllocCount), fmtInt(s.MemFreeCount))})
	}
	return rows
}

// ----- streams ----- //

func (a *App) streamsPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	base := basePrefix(r)
	aq := readStreamsQuery(q, "a")
	fq := readStreamsQuery(q, "f")

	// "New since page open" baseline for the active card. Links drop it, the
	// poll URL keeps it, so any user action resets the baseline.
	sevana := a.showSevana()
	since := int64(intParam(q.Get("a_since"), 0))
	if since == 0 {
		since = time.Now().Unix()
	}

	// Active card.
	var records []map[string]any
	if a.deps.Registry != nil {
		records = a.deps.Registry.SnapshotRecords()
	}
	pageRecs, totalActive := stats.PaginateActive(records, aq.searchFilter())
	activeRows := make([]map[string]any, 0, len(pageRecs))
	for _, rec := range pageRecs {
		activeRows = append(activeRows, api.ActiveRecordToJSON(rec, a.deps.SilenceRatioThreshold))
	}
	sinceFilter := filter.NewSearchFilter()
	sinceFilter.MaxCount = 1
	sinceFilter.DateInterval = &filter.DateInterval{StartSeconds: since, EndSeconds: farFutureSeconds}
	_, newCount := stats.PaginateActive(records, sinceFilter)

	activeCard := buildCardView(base, aq, "a", fq, "f", "Active Streams", activeRows, totalActive, "", sevana)
	activeCard.NewCount = newCount

	// Finished card.
	var finishedRows []map[string]any
	var totalFinished int
	var finishedErr string
	if count, err := api.GetFinishedStreamCount(a.deps.DB, fq.searchFilter()); err != nil {
		finishedErr = err.Error()
	} else if rows, err := api.GetFinishedStreams(a.deps.DB, fq.searchFilter()); err != nil {
		finishedErr = err.Error()
	} else {
		totalFinished = count
		for _, row := range rows {
			finishedRows = append(finishedRows, api.FinishedStreamRowToJSON(row, a.deps.SilenceRatioThreshold))
		}
	}
	finishedCard := buildCardView(base, fq, "f", aq, "a", "Finished Streams", finishedRows, totalFinished, finishedErr, sevana)

	// The poll URL carries the baseline; both cards poll the same URL and
	// each swaps only its own block.
	vals := url.Values{}
	aq.params(vals, "a")
	fq.params(vals, "f")
	vals.Set("a_since", strconv.FormatInt(since, 10))
	pollURL := base + "/ui/streams?" + vals.Encode()

	a.render(w, r, "streams.html", pageData{
		Nav: "streams", Title: "Streams",
		Data: map[string]any{"Active": activeCard, "Finished": finishedCard, "PollURL": pollURL},
	})
}

// ----- stream detail ----- //

type chunkView struct {
	Label      string
	TS         string // stream_end_time, the /report key
	SevanaMos  *mosPill
	NetworkMos *mosPill
	Synthetic  *syntheticChip
	Agent      *agentChip
	CopyJSON   string
	CopyMD     string
}

func (a *App) streamDetailPage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rows, err := api.GetStreamHistory(a.deps.DB, id)
	if err != nil {
		a.renderError(w, r, "stream_detail.html", http.StatusServiceUnavailable, err.Error())
		return
	}
	final, err := api.GetStreamFinal(a.deps.DB, id)
	if err != nil {
		a.renderError(w, r, "stream_detail.html", http.StatusServiceUnavailable, err.Error())
		return
	}
	if len(rows) == 0 && final == nil {
		a.renderError(w, r, "stream_detail.html", http.StatusNotFound, "Stream not found.")
		return
	}
	d := api.StreamHistoryToJSON(rows, a.deps.AgentID, a.deps.AgentName, final, a.deps.SilenceRatioThreshold)

	data := map[string]any{
		"LinkID":    id,
		"D":         d,
		"CopyJSON":  copyJSON(d),
		"CopyMD":    mapToMarkdown(d, "Stream "+id),
		"AudioPath": "/audio?link_id=" + url.QueryEscape(id),
	}
	if v := a.streamTranscriptView(id, "/ui/stream/"+url.PathEscape(id), a.auth.isAdmin(r)); v != nil {
		data["Transcript"] = v
	}
	// Sevana R-factor is meaningless without a Sevana MOS.
	if toF64(d["sevana_mos"]) != 0 {
		data["Rfactor"] = rawString(d["sevana_rfactor"])
	}
	if toI64(d["dtx_total"]) > 0 {
		data["DtxText"] = rawString(d["dtx_count"]) + " / " + rawString(d["dtx_sid"]) + " / " + rawString(d["dtx_total"])
		data["SilencePct"] = pct0(d["silence_ratio"])
		data["SilenceSuspected"] = strings.HasPrefix(rawString(d["silence_source"]), "dtx")
	}
	if toF64(d["sevana_mos"]) != 0 {
		data["SilentAudioPct"] = pct0(d["silent_audio_ratio"])
		data["SilentAudio"] = strings.HasSuffix(rawString(d["silence_source"]), "audio")
	}
	if list, ok := d["detectors"].([]map[string]any); ok && len(list) > 0 {
		data["HasDetectors"] = true
		data["Detectors"] = triggeredDetectors(d["detectors"])
	}
	if chunks, ok := d["chunks"].([]map[string]any); ok {
		views := make([]chunkView, 0, len(chunks))
		for _, c := range chunks {
			label := fmtFixed(3)(c["start_time"]) + " - " + fmtFixed(3)(c["end_time"])
			views = append(views, chunkView{
				Label:      label,
				TS:         strconv.FormatInt(toI64(c["stream_end_time"]), 10),
				SevanaMos:  mosView(c["sevana_mos"], true),
				NetworkMos: mosView(c["network_mos"], false),
				Synthetic:  syntheticView(c["synthetic_score"], c["synthetic_provisional_score"]),
				Agent:      agentView(c["agent_class"], c["agent_score"], c["agent_turns"]),
				CopyJSON:   copyJSON(c),
				CopyMD:     mapToMarkdown(c, "Chunk "+label),
			})
		}
		data["Chunks"] = views
		if tl := buildTimeline(chunks); tl != nil {
			data["Timeline"] = tl
			for _, v := range views {
				data["HasSyntheticCol"] = data["HasSyntheticCol"] == true || v.Synthetic != nil
				data["HasAgentCol"] = data["HasAgentCol"] == true || v.Agent != nil
			}
		}
	}
	a.render(w, r, "stream_detail.html", pageData{Nav: "streams", Title: "Stream " + id, Data: data})
}

// ----- chunk detail ----- //

func (a *App) chunkDetailPage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ts, _ := strconv.ParseFloat(r.PathValue("ts"), 64)
	row, err := api.GetReport(a.deps.DB, id, int64(ts))
	if err != nil {
		a.renderError(w, r, "chunk_detail.html", http.StatusServiceUnavailable, err.Error())
		return
	}
	if row == nil {
		a.renderError(w, r, "chunk_detail.html", http.StatusNotFound, "Report not found.")
		return
	}
	d := api.ReportRowToJSON(row)
	a.render(w, r, "chunk_detail.html", pageData{
		Nav: "streams", Title: "Chunk report",
		Data: map[string]any{
			"LinkID":    id,
			"D":         d,
			"CopyJSON":  copyJSON(d),
			"CopyMD":    mapToMarkdown(d, "Chunk report (stream "+id+")"),
			"Detectors": parseDetectorReport(rawString(d["detectors_report"])),
		},
	})
}

// ----- SIP calls ----- //

func (a *App) sipCallsPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	base := basePrefix(r)
	offset := intParam(q.Get("offset"), 0)
	limit := intParam(q.Get("limit"), 25)
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 || limit > 500 {
		limit = 25
	}
	expr := strings.TrimSpace(q.Get("q"))
	data := map[string]any{"Filter": expr, "Sevana": a.showSevana(),
		"AgentFilter":   fmt.Sprintf("agent_score >= %g || synthetic_score >= %g", agentChipScore, syntheticChipScore),
		"ProblemFilter": problemCallsFilter(a.showSevana())}
	count, err := api.GetSipCallCount(a.deps.DB, nil, nil, "", expr)
	if err != nil {
		data["Error"] = err.Error()
	} else if list, err := api.GetSipCallList(a.deps.DB, nil, nil, limit, offset, "", expr); err != nil {
		data["Error"] = err.Error()
	} else {
		rows := make([]map[string]any, 0, len(list))
		ids := make([]string, 0, len(list))
		for _, s := range list {
			row := api.SipCallSummaryToJSON(s)
			rows = append(rows, row)
			ids = append(ids, rawString(row["call_id"]))
		}
		// MOS of each call's RTP streams (finished ones), shown as the worst stream.
		if mos, err := api.GetSipCallStreamMos(a.deps.DB, ids); err != nil {
			data["Error"] = err.Error()
		} else {
			for _, row := range rows {
				streams := mos[rawString(row["call_id"])]
				sevana := make([]float64, 0, len(streams))
				network := make([]float64, 0, len(streams))
				synthetic := 0.0
				for _, m := range streams {
					synthetic = max(synthetic, m.SyntheticScore)
					if m.SevanaMos > 0 {
						sevana = append(sevana, m.SevanaMos)
					}
					network = append(network, m.NetworkMos)
				}
				row["sevana_mos"] = worstMos(sevana, len(streams))
				row["network_mos"] = worstMos(network, len(streams))
				// a chip when a party's voice sounds synthetic to PVQA
				if synthetic >= syntheticChipScore {
					row["synthetic"] = fmt.Sprintf("%.2f", synthetic)
				}
			}
		}
		// vq-core's call-level warnings (one-way audio, asymmetries, late media,
		// one-sided silence), shown as chips next to the call status.
		if health, err := api.GetCallHealth(a.deps.DB, ids); err != nil {
			data["Error"] = err.Error()
		} else {
			for _, row := range rows {
				if h, ok := health[rawString(row["call_id"])]; ok {
					row["health"] = h.Warnings
				}
			}
		}
		// vq-core's turn-taking estimate: a chip when a party replies like an
		// automated voice agent.
		if turns, err := api.GetTurnTaking(a.deps.DB, ids); err != nil {
			data["Error"] = err.Error()
		} else {
			for _, row := range rows {
				if t, ok := turns[rawString(row["call_id"])]; ok {
					if score, scored := t.AgentScore(); scored && score >= agentChipScore {
						row["agent"] = fmt.Sprintf("%.2f", score)
					}
				}
			}
		}
		data["Rows"] = rows
		data["Total"] = count
		mk := func(o, l int) string {
			vals := url.Values{}
			if o != 0 {
				vals.Set("offset", strconv.Itoa(o))
			}
			if l != 25 {
				vals.Set("limit", strconv.Itoa(l))
			}
			if expr != "" {
				vals.Set("q", expr)
			}
			u := base + "/ui/sip-calls"
			if enc := vals.Encode(); enc != "" {
				u += "?" + enc
			}
			return u
		}
		data["Offset"] = offset
		data["Pager"] = buildPager(offset, limit, len(rows), count, mk)
	}
	a.render(w, r, "sip_calls.html", pageData{Nav: "sip-calls", Title: "SIP calls", Data: data})
}

// worstMos is the MOS pill of a call: its worst stream, with every stream's
// value in the tooltip. streams counts all of the call's streams, including
// ones without a value (not analysed by PVQA). Nil when there is no value.
func worstMos(vals []float64, streams int) *mosPill {
	if len(vals) == 0 {
		return nil
	}
	worst := vals[0]
	parts := make([]string, len(vals))
	for i, v := range vals {
		worst = min(worst, v)
		parts[i] = strconv.FormatFloat(v, 'f', 2, 64)
	}
	p := mosView(worst, false)
	p.Label = fmt.Sprintf("%s - worst of %d/%d streams: %s", p.Label, len(vals), streams, strings.Join(parts, ", "))
	return p
}

// sipCode mirrors the Flutter _codeText: setup code, else "code (reason)".
func sipCode(row map[string]any) string {
	if v, ok := row["setup_code"]; ok {
		return rawString(v)
	}
	if v, ok := row["response_code"]; ok {
		if label, ok := row["reason_label"].(string); ok && label != "" {
			return rawString(v) + " (" + label + ")"
		}
		return rawString(v)
	}
	return ""
}

func (a *App) sipCallDetailPage(w http.ResponseWriter, r *http.Request) {
	callID := r.PathValue("id")
	events, err := api.GetSipCallEvents(a.deps.DB, callID)
	if err != nil {
		a.renderError(w, r, "sip_call_detail.html", http.StatusServiceUnavailable, err.Error())
		return
	}
	evs := make([]map[string]any, 0, len(events))
	for _, e := range events {
		evs = append(evs, api.SipEventRowToJSON(e))
	}

	// Call summary: caller/callee from the start (or failed) event.
	outcome := "unknown"
	var origin map[string]any
	for _, e := range evs {
		if toI64(e["event_type"]) == 1 {
			origin = e
			outcome = "established"
			break
		}
	}
	if origin == nil {
		for _, e := range evs {
			if toI64(e["event_type"]) == 4 {
				origin = e
				outcome = "failed"
				break
			}
		}
	}

	// Streams correlated by SIP Call-ID: active first, then finished — same
	// lookup the JSON /stats?sip_callid=… does.
	f := filter.NewSearchFilter()
	f.SIPCallID = callID
	f.MaxCount = a.deps.MaxStreams
	var streams []map[string]any
	if a.deps.Registry != nil {
		page, _ := stats.PaginateActive(a.deps.Registry.SnapshotRecords(), f)
		for _, rec := range page {
			s := api.ActiveRecordToJSON(rec, a.deps.SilenceRatioThreshold)
			s["active"] = true
			streams = append(streams, s)
		}
	}
	if rows, err := api.GetFinishedStreams(a.deps.DB, f); err == nil {
		for _, row := range rows {
			streams = append(streams, api.FinishedStreamRowToJSON(row, a.deps.SilenceRatioThreshold))
		}
	}

	var health any
	if h, err := api.GetCallHealth(a.deps.DB, []string{callID}); err == nil {
		if v, ok := h[callID]; ok {
			health = v
		}
	}

	var turnTaking *turnTakingView
	if t, err := api.GetTurnTaking(a.deps.DB, []string{callID}); err == nil {
		if v, ok := t[callID]; ok {
			view := buildTurnTakingView(v)
			turnTaking = &view
		}
	}
	linkIDs := make([]string, 0, len(streams))
	for _, s := range streams {
		if id := rawString(s["stream_id"]); id != "" {
			linkIDs = append(linkIDs, id)
		}
	}
	withAudio, _ := api.StreamsWithAudio(a.deps.DB, linkIDs)
	rows := buildCallStreamRows(streams, turnTaking, withAudio)
	recorded := 0
	for _, has := range withAudio {
		if has {
			recorded++
		}
	}

	data := map[string]any{
		"TurnTaking": turnTaking,
		"Rows":       rows,
		// streams with stored audio: the call recording mixes them
		"Recorded":   recorded,
		"CallAudio":  "/call_audio?call_id=" + url.QueryEscape(callID),
		"Health":     health,
		"CallID":     callID,
		"Events":     buildEventViews(evs),
		"EventCount": len(evs),
		"Outcome":    outcome,
		"Streams":    streams,
	}
	if v := a.callTranscriptView(callID, "/ui/sip-call/"+url.PathEscape(callID), a.auth.isAdmin(r)); v != nil {
		data["Transcript"] = v
	}
	if origin != nil {
		data["Caller"] = rawString(origin["caller"])
		data["Callee"] = rawString(origin["callee"])
	}
	a.render(w, r, "sip_call_detail.html", pageData{Nav: "sip-calls", Title: "SIP call " + callID, Data: data})
}

// ----- track ----- //

func (a *App) trackPage(w http.ResponseWriter, r *http.Request) {
	data := a.adminData("track")
	if affected := intParam(r.URL.Query().Get("affected"), 0); affected > 0 {
		data["Affected"] = affected
	}
	if a.deps.Control == nil {
		data["Unavailable"] = true
	} else {
		ack := a.deps.Control.Send(bus.TrackQuery, nil)
		if !ack.TransportOK {
			data["Unavailable"] = true
		} else {
			data["Patterns"] = ack.Current
			data["Count"] = len(ack.Current)
			if ack.Error != "" {
				data["Error"] = ack.Error
			}
		}
	}
	a.render(w, r, "admin_track.html", pageData{Nav: "admin", Title: "Track list", Data: data})
}

func (a *App) trackAdd(w http.ResponseWriter, r *http.Request) {
	var patterns []string
	if p := r.FormValue("pattern"); p != "" {
		patterns = []string{p}
	}
	a.trackMutate(w, r, bus.TrackAdd, patterns, true)
}

func (a *App) trackRemove(w http.ResponseWriter, r *http.Request) {
	var patterns []string
	if p := r.FormValue("pattern"); p != "" {
		patterns = []string{p}
	}
	a.trackMutate(w, r, bus.TrackRemove, patterns, true)
}

func (a *App) trackClear(w http.ResponseWriter, r *http.Request) {
	a.trackMutate(w, r, bus.TrackReplace, nil, false)
}

func (a *App) trackMutate(w http.ResponseWriter, r *http.Request, op bus.TrackOp, patterns []string, require bool) {
	target := basePrefix(r) + adminPrefix + "track"
	if a.deps.Control != nil && (!require || len(patterns) > 0) {
		ack := a.deps.Control.Send(op, patterns)
		if ack.TransportOK && ack.OK {
			if a.deps.TrackStore != nil {
				_ = a.deps.TrackStore.Save(ack.Current)
			}
			if ack.AffectedStreams > 0 {
				target += "?affected=" + strconv.FormatUint(uint64(ack.AffectedStreams), 10)
			}
		}
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func intParam(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// alarmsPage shows the alarm rules' state and the latest state changes.
func (a *App) alarmsPage(w http.ResponseWriter, r *http.Request) {
	data := map[string]any{}
	view := api.AlarmView{}
	if a.deps.Alarms != nil {
		view = a.deps.Alarms(50)
	}
	data["Configured"] = view.Configured
	data["Error"] = view.Error
	var rules []map[string]any
	active := 0
	for _, rule := range view.Rules {
		state := rawString(rule["state"])
		if state == "alarm" {
			active++
		}
		unit := rawString(rule["unit"])
		cond := fmt.Sprintf("%s %s %s%s over %s", rawString(rule["counter"]), rawString(rule["op"]),
			alarmNum(rule["limit"]), unitSuffix(unit), windowText(toI64(rule["window_s"])))
		if c := rawString(rule["code"]); c != "" {
			cond = strings.Replace(cond, "call_health", "call_health["+c+"]", 1)
		}
		if sc := toF64(rule["score"]); sc > 0 {
			name := rawString(rule["counter"])
			cond = strings.Replace(cond, name, fmt.Sprintf("%s[score ≥ %s]", name, alarmNum(sc)), 1)
		}
		if n := toI64(rule["min_samples"]); n > 1 {
			cond += fmt.Sprintf(", at least %d samples", n)
		}
		var notify []string
		if nm, ok := rule["notify"].(map[string]any); ok {
			if nm["command"] == true {
				notify = append(notify, "command")
			}
			if nm["webhook"] == true {
				notify = append(notify, "webhook")
			}
		}
		value := "—"
		if state != "pending" {
			value = alarmNum(rule["value"]) + unitSuffix(unit) + fmt.Sprintf(" (%d)", toI64(rule["samples"]))
		}
		rules = append(rules, map[string]any{
			"Name": rawString(rule["name"]), "Condition": cond, "Filter": rawString(rule["filter"]),
			"State": state, "Value": value, "Since": sipTime(rule["last_change_ms"]),
			"Checked": sipTime(rule["last_check_ms"]), "Notify": strings.Join(notify, ", "), "Error": rawString(rule["error"]),
		})
	}
	data["Rules"], data["Active"] = rules, active
	var events []map[string]any
	for _, e := range view.Events {
		events = append(events, map[string]any{
			"Time": sipTime(e["timestamp_ms"]), "Name": rawString(e["name"]), "Kind": rawString(e["kind"]),
			"Value": alarmNum(e["value"]), "Limit": rawString(e["op"]) + " " + alarmNum(e["limit"]), "Samples": toI64(e["samples"]),
		})
	}
	data["Events"] = events
	a.render(w, r, "alarms.html", pageData{Nav: "alarms", Title: "Alarms", Data: data})
}

// alarmNum prints a counter value without noise: 3 significant decimals at most.
func alarmNum(v any) string {
	return strconv.FormatFloat(math.Round(toF64(v)*1000)/1000, 'f', -1, 64)
}

func unitSuffix(unit string) string {
	switch unit {
	case "%":
		return "%"
	case "ms", "s", "packets":
		return " " + unit
	}
	return "" // MOS, R and shares of 1 need no unit
}

// windowText renders a window in seconds as "15 min", "1 h", "7 d".
func windowText(s int64) string {
	switch {
	case s%86400 == 0:
		return fmt.Sprintf("%d d", s/86400)
	case s%3600 == 0:
		return fmt.Sprintf("%d h", s/3600)
	case s%60 == 0:
		return fmt.Sprintf("%d min", s/60)
	}
	return fmt.Sprintf("%d s", s)
}

// A party scoring at least this much on turn taking is shown as a likely
// voice agent; the same default the agent_calls alarm counter uses.
const agentChipScore = model.AgentScoreThreshold

// A stream scoring at least this much on PVQA's synthetic speech score is
// shown as likely synthetic; the synthetic_streams alarm counter's default.
const syntheticChipScore = 0.5

// The "Problem calls" button's thresholds: a call is a problem below these MOS
// values (worst finished stream), with any call-health warning, or when it
// failed with a server-side SIP error.
const (
	problemSevanaMos  = 2.5
	problemNetworkMos = 3.5
	problemSipCode    = 500
)

// problemCallsFilter is the "Problem calls" button's filter. The Sevana MOS
// term counts only calls PVQA analysed (sevana_mos 0 means not analysed), and
// is left out when the dashboard hides Sevana MOS.
func problemCallsFilter(sevana bool) string {
	terms := []string{"warnings > 0", fmt.Sprintf("network_mos < %g", problemNetworkMos)}
	if sevana {
		terms = append(terms, fmt.Sprintf("(sevana_mos > 0 && sevana_mos < %g)", problemSevanaMos))
	}
	terms = append(terms, fmt.Sprintf("code >= %d", problemSipCode))
	return strings.Join(terms, " || ")
}

type turnTakingPartyView struct {
	StreamID      string
	Destination   string
	Source        string
	HasScore      bool
	Score         string
	Agent         bool
	Turns         uint32
	Speech        string
	GapMedian     string
	GapIqr        string
	FastShare     string
	OverlapShare  string
	Backchannels  uint32
	NotAnalysable string
}

type turnTakingView struct {
	Final   bool
	Time    string
	Parties []turnTakingPartyView
}

func buildTurnTakingView(t api.TurnTaking) turnTakingView {
	v := turnTakingView{Final: t.Final, Time: time.UnixMilli(t.Timestamp).UTC().Format("2006-01-02 15:04:05")}
	pct := func(x float64) string { return fmt.Sprintf("%.0f%%", 100*x) }
	for _, p := range t.Parties {
		source := p.Source
		if source == "" {
			source = "not seen"
		}
		pv := turnTakingPartyView{
			StreamID: p.StreamID, Destination: p.Destination,
			Source: source, HasScore: p.HasScore, Turns: p.Turns,
			Speech:       fmt.Sprintf("%.1f s", float64(p.SpeechMs)/1000),
			Backchannels: p.Backchannels, NotAnalysable: p.NotAnalysable,
		}
		if p.HasScore {
			pv.Score = fmt.Sprintf("%.2f", p.Score)
			pv.Agent = p.Score >= agentChipScore
		}
		if p.Turns > 0 {
			pv.GapMedian = fmt.Sprintf("%.0f ms", p.ReplyGapMedianMs)
			pv.FastShare, pv.OverlapShare = pct(p.FastReplyShare), pct(p.OverlapShare)
		}
		if p.Turns >= 4 {
			pv.GapIqr = fmt.Sprintf("%.0f ms", p.ReplyGapIqrMs)
		}
		v.Parties = append(v.Parties, pv)
	}
	return v
}

// callStreamRow is one line of the call page's stream table: an RTP stream of
// the call with the turn-taking figures of the party that sends it. Stream is
// nil for a party whose stream has no record here; Party is nil for a stream
// the turn-taking result does not cover.
type callStreamRow struct {
	Stream   map[string]any
	Party    *turnTakingPartyView
	HasAudio bool
}

const zeroLinkID = "00000000-0000-0000-0000-000000000000"

// buildCallStreamRows joins the call's streams with the turn-taking parties:
// by stream id when the party has a real one (decoded streams), otherwise by
// the stream's addresses.
func buildCallStreamRows(streams []map[string]any, t *turnTakingView, withAudio map[string]bool) []callStreamRow {
	rows := make([]callStreamRow, 0, len(streams)+2)
	used := map[int]bool{}
	for _, s := range streams {
		id := rawString(s["stream_id"])
		row := callStreamRow{Stream: s, HasAudio: withAudio[id]}
		if t != nil {
			match := -1
			for i := range t.Parties {
				p := &t.Parties[i]
				if used[i] {
					continue
				}
				if p.StreamID != "" && p.StreamID != zeroLinkID && p.StreamID == id {
					match = i
					break
				}
				if match < 0 && p.Source == rawString(s["source"]) && p.Destination == rawString(s["destination"]) &&
					(p.StreamID == "" || p.StreamID == zeroLinkID || id == zeroLinkID) {
					match = i
				}
			}
			if match >= 0 {
				used[match] = true
				row.Party = &t.Parties[match]
			}
		}
		rows = append(rows, row)
	}
	if t != nil {
		for i := range t.Parties {
			if !used[i] {
				rows = append(rows, callStreamRow{Party: &t.Parties[i]})
			}
		}
	}
	return rows
}
