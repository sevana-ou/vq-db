// Command vq-db is the Go daemon entrypoint. It assembles the tested components
// into a running service:
//
//	ZMQ SUB -> IngestPipeline -> Writer (+ active-stream registry)
//	net/http (read API + /track control + static frontend)
//
// Usage: vq-db --config /etc/vq-monitor/vq-monitor.cfg
package main

import (
	"bufio"
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sevana-ou/vq-db/internal/alarm"
	"github.com/sevana-ou/vq-db/internal/api"
	"github.com/sevana-ou/vq-db/internal/bus"
	"github.com/sevana-ou/vq-db/internal/config"
	"github.com/sevana-ou/vq-db/internal/db"
	"github.com/sevana-ou/vq-db/internal/ingest"
	"github.com/sevana-ou/vq-db/internal/model"
	"github.com/sevana-ou/vq-db/internal/pvqa"
	"github.com/sevana-ou/vq-db/internal/state"
	"github.com/sevana-ou/vq-db/internal/support"
	"github.com/sevana-ou/vq-db/internal/transcribe"
	"github.com/sevana-ou/vq-db/internal/web"
	"github.com/sevana-ou/vq-db/internal/webhook"
	"github.com/sevana-ou/vq-db/internal/worker"
)

// version is the vq-db backend's own version. It is a var (not a const) so the
// build can stamp the real version via -ldflags "-X main.version=…" (see
// scripts/build_bundle.py); the version itself is single-sourced from backend-go/VERSION.
var version = "dev"

// commit is the short git commit the binary was built from ("-modified" with
// local changes), stamped like version. A plain `go build` leaves it empty and
// buildCommit falls back to the VCS info Go embeds.
var commit = ""

func buildCommit() string {
	if commit != "" {
		return commit
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	rev, suffix := "", ""
	for _, s := range info.Settings {
		switch {
		case s.Key == "vcs.revision":
			rev = s.Value
		case s.Key == "vcs.modified" && s.Value == "true":
			suffix = "-modified"
		}
	}
	if rev == "" {
		return "unknown"
	}
	return rev[:min(len(rev), 7)] + suffix
}

func main() {
	os.Exit(run())
}

func run() int {
	cfgPath := flag.String("config", "", "path to vq-monitor.cfg (YAML)")
	host := flag.String("host", "", "override dashboard.host from config (default 0.0.0.0)")
	logLevel := flag.String("log-level", "", "override logging.level from config")
	hashPassword := flag.Bool("hash-password", false, "read a password from stdin and print its hash for dashboard.admin-password")
	flag.Parse()

	if *hashPassword {
		return printPasswordHash()
	}

	if *cfgPath == "" {
		fmt.Fprintln(os.Stderr, "error: --config is required")
		return 2
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return 1
	}
	if *host != "" {
		cfg.DashboardHost = *host
	}
	if *logLevel != "" {
		cfg.LogLevel = *logLevel
	}
	configureLogging(cfg)
	slog.Info("vq-db starting", "version", version, "commit", buildCommit())
	writePidfile(cfg.Pidfile)
	loadDetectorThresholds(cfg.PvqaConfig)

	if !cfg.HasDatabase() {
		slog.Error("config error: database engine/connection is required")
		return 1
	}

	dbTarget := db.SafeConnDescription(cfg.DBEngine, cfg.DBConnection)
	slog.Info("connecting to database", "engine", cfg.DBEngine, "target", dbTarget)
	conn, err := db.Open(cfg.DBEngine, cfg.DBConnection)
	if err != nil {
		slog.Error("database connection failed", "engine", cfg.DBEngine, "target", dbTarget, "err", err)
		return 1
	}
	defer conn.Close()

	writer := db.NewWriter(conn, cfg.AgentID, cfg.AgentName)
	if err := writer.Bootstrap(); err != nil {
		slog.Error("database connected but schema bootstrap failed", "engine", cfg.DBEngine, "target", dbTarget, "err", err)
		return 1
	}
	if dbTarget == ":memory:" {
		slog.Info("database connection established (in-memory: volatile, not persisted)", "engine", cfg.DBEngine, "target", dbTarget)
	} else {
		slog.Info("database connection established", "engine", cfg.DBEngine, "target", dbTarget)
	}
	if cfg.Compact {
		convertToIncrementalVacuum(cfg, conn)
	}
	if cfg.RecordsLimit > 0 {
		writer.SetRecordsLimit(cfg.RecordsLimit)
	}
	if len(cfg.StoreSipFilter) > 0 {
		writer.SetStoreSipFilter(cfg.StoreSipFilter)
	}
	if cfg.RecordsLimit > 0 || len(cfg.StoreSipFilter) > 0 {
		slog.Info("bounded retention enabled", "records_limit", cfg.RecordsLimit, "store_sip_filter", cfg.StoreSipFilter)
	}

	control, err := bus.ControlClientForPort(cfg.ZeroMQControlPort, 5*time.Second)
	if err != nil {
		slog.Warn("could not open control socket, will retry", "err", err)
	}
	trackStore := db.NewTrackStore(writer)
	// Built before the pipeline so the instance-statistics callback can report
	// vq-core restarts to it; started with the other workers below.
	var trackSync *worker.TrackSyncWorker
	if control != nil {
		trackSync = worker.NewTrackSyncWorker(trackStore, control, time.Duration(cfg.TrackResyncIntervalS)*time.Second)
	}

	alarms := buildAlarms(cfg, conn)
	// Set up before the bus starts: in auto mode the writer reports each
	// stored final report to it.
	transcriber := buildTranscriber(cfg, conn, writer)

	webhooks := buildWebhooks(cfg, conn)

	registry := state.NewActiveStreamRegistry(cfg.AgentID, cfg.AgentName)
	snapshot := state.NewInstanceSnapshot()
	pipeline := ingest.NewPipeline(writer, registry, func(s model.InstanceStatistics) {
		snapshot.Set(s)
		if trackSync != nil {
			trackSync.NoteUptime(s.UptimeSeconds)
		}
		if alarms != nil {
			alarms.drops.Note(s)
		}
	})
	pipeline.SetEventSink(webhooks)
	turnTaking := state.NewTurnTakingCache()
	pipeline.SetTurnTakingCache(turnTaking)

	// Idle-timeout ghost sweep runs on the bus goroutine (via on_idle) so it can
	// safely drive the single-owner writer.
	var onIdle func()
	if cfg.GhostStreamTimeoutS > 0 {
		sweeper := worker.NewGhostSweeper(ghostFinalizer{writer, webhooks}, registry, int64(cfg.GhostStreamTimeoutS), 0)
		onIdle = sweeper.Tick
	}
	subscriber := bus.SubscriberForPort(cfg.ZeroMQPort, pipeline.OnBytes, onIdle)

	deps := api.Deps{
		DB:                    conn,
		AgentID:               cfg.AgentID,
		AgentName:             cfg.AgentName,
		GoodMosThreshold:      cfg.GoodMosThreshold,
		SilenceRatioThreshold: cfg.SilenceRatioThreshold,
		MaxStreams:            cfg.MaxStreams,
		SevanaMos:             cfg.SevanaMos,
		AdminPassword:         cfg.AdminPassword,
		Indexing:              cfg.Indexing,
		PublicURL:             cfg.PublicURL,
		Version:               version,
		Registry:              registry,
		Snapshot:              snapshot,
		TrackStore:            trackStore,
		Alarms:                func(n int) api.AlarmView { return alarmView(alarms, conn, n) },
	}
	if control != nil {
		deps.Control = control
	}
	deps.Transcriber = transcriber
	deps.Webhooks = webhooks
	deps.TurnTaking = turnTaking
	if cfg.DashboardRoot != "" {
		slog.Info("dashboard.root is deprecated and ignored — the dashboard is embedded in the binary", "root", cfg.DashboardRoot)
	}
	ui := web.NewApp(deps)
	if cfg.Support.Enabled {
		ui.SetSupport(buildSupport(cfg, deps))
	}
	deps.UI = ui.Handler()
	deps.AdminCheck = ui.AdminRequest
	app := api.NewApp(deps)

	// Start the bus + workers.
	if err := subscriber.Start(); err != nil {
		slog.Error("failed to start subscriber", "err", err)
		return 1
	}

	var cleanup *worker.CleanupWorker
	// records-limit evicts on the writer goroutine; the sweep still compacts.
	if cfg.RecordsLifetimeS > 0 || cfg.AudioLifetimeS > 0 || (cfg.Compact && cfg.RecordsLimit > 0) {
		cleanup = worker.NewCleanupWorker(writer, int64(cfg.RecordsLifetimeS), int64(cfg.AudioLifetimeS), 0)
		if cfg.Compact {
			cleanup.SetCompactor(writer)
		}
		cleanup.Start()
	}

	if control != nil {
		worker.RestoreTrackPatterns(trackStore, control)
	}
	if trackSync != nil {
		trackSync.Start()
	}
	if alarms != nil {
		alarms.engine.Start(alarmCheckEvery)
	}
	transcriber.Start()

	server := &http.Server{
		Addr:    net.JoinHostPort(cfg.DashboardHost, strconv.Itoa(cfg.DashboardPort)),
		Handler: app.Handler(),
	}

	slog.Info("vq-db started",
		"sub_port", cfg.ZeroMQPort, "control_port", cfg.ZeroMQControlPort, "dashboard_host", cfg.DashboardHost, "dashboard_port", cfg.DashboardPort)

	// Graceful shutdown on SIGINT/SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	serverErr := make(chan error, 1)
	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serverErr <- err
		}
	}()

	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case err := <-serverErr:
		slog.Error("http server error", "err", err)
	}

	subscriber.Stop(2 * time.Second)
	if cleanup != nil {
		cleanup.Stop()
	}
	if trackSync != nil {
		trackSync.Stop()
	}
	transcriber.Stop()
	webhooks.Close()
	if alarms != nil {
		alarms.engine.Stop()
		alarms.commands.Close()
		alarms.webhooks.Close()
	}
	if control != nil {
		control.Close()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	return 0
}

// printPasswordHash reads one line (the password) from stdin and prints the
// value for dashboard.admin-password.
func printPasswordHash() int {
	fmt.Fprint(os.Stderr, "Admin password: ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	password := strings.TrimRight(line, "\r\n")
	if (err != nil && password == "") || password == "" {
		fmt.Fprintln(os.Stderr, "\nerror: no password given")
		return 2
	}
	hash, err := web.HashPassword(password)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	fmt.Fprintln(os.Stderr)
	fmt.Println(hash)
	return 0
}

var logLevels = map[string]slog.Level{
	"critical": slog.LevelError,
	"error":    slog.LevelError,
	"warning":  slog.LevelWarn,
	"info":     slog.LevelInfo,
	"debug":    slog.LevelDebug,
	"media":    slog.LevelDebug,
}

func configureLogging(cfg *config.Config) {
	level, ok := logLevels[cfg.LogLevel]
	if !ok {
		level = slog.LevelInfo
	}
	var out *os.File = os.Stderr
	if cfg.LogFile != "" {
		if f, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			out = f
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level})))
}

func writePidfile(path string) {
	if path == "" {
		return
	}
	if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		slog.Warn("could not write pidfile", "path", path, "err", err)
	}
}

// loadDetectorThresholds makes the detector counters use pvqa.cfg's IntThresh
// values. Without them (no pvqa.config, or an unreadable file) the counters keep
// the legacy rule, which over-counts PVQA 1.9 reports; that is logged, not fatal.
func loadDetectorThresholds(path string) {
	if path == "" {
		// Normal for a build without PVQA (the free edition): there are no
		// detector reports to count.
		slog.Info("pvqa.config not set: PVQA detector counters, if any arrive, use the legacy rule")
		return
	}
	thresholds, err := config.LoadDetectorThresholds(path)
	if err != nil {
		slog.Warn("detector thresholds not loaded: detector counters use the legacy rule", "pvqa_config", path, "err", err)
		return
	}
	pvqa.SetDefaultThresholds(thresholds)
	slog.Info("detector thresholds loaded", "pvqa_config", path, "detectors", len(thresholds))
}

// buildTranscriber builds the speech-to-text worker. It exists also while
// disabled, so the admin panel can turn it on; it sends nothing until
// enabled. The writer reports every stored final report to it; the worker
// queues the stream only when enabled and the call matches the admin panel's
// transcription filter.
func buildTranscriber(cfg *config.Config, conn *sql.DB, writer *db.Writer) *transcribe.Worker {
	tc := cfg.Transcriber
	file := api.TranscriberSettings{Enabled: tc.Enabled, URL: tc.URL, Model: tc.Model,
		Language: tc.Language, APIKey: tc.APIKey}
	w := transcribe.NewWorker(conn, file, transcribe.Options{
		MinDuration: time.Duration(tc.MinDurationS) * time.Second,
		MaxDuration: time.Duration(tc.MaxDurationS) * time.Second,
		Chunk:       time.Duration(tc.ChunkS) * time.Second,
		Timeout:     time.Duration(tc.TimeoutS) * time.Second,
		Settle:      5 * time.Second,
		Retries:     5,
		UIEditable:  tc.UISettings,
	})
	writer.SetOnFinal(func(id int64, r model.StreamReport) { w.NoteFinal(id, r.SipPeerA, r.SipPeerB, r.SipCallID) })
	return w
}

// buildWebhooks builds the webhook service: the config file's
// `webhooks:` list, or the one saved in the admin panel. It exists also
// without subscriptions, so the admin panel can add them.
func buildWebhooks(cfg *config.Config, conn *sql.DB) *webhook.Service {
	wc := cfg.Webhooks
	var file []api.WebhookSubscription
	for _, c := range wc.Subscriptions {
		file = append(file, api.WebhookSubscription{Name: c.Name, URL: c.URL, Enabled: c.Enabled, Events: c.Events,
			Filter: c.Filter, Secret: c.Secret, Authorization: c.Authorization, MinScoreChange: c.MinScoreChange})
	}
	return webhook.NewService(conn, webhook.Options{
		InstanceID: cfg.AgentID, InstanceName: cfg.AgentName, PublicURL: cfg.PublicURL,
		GoodMos: cfg.GoodMosThreshold, File: file, UIEditable: wc.UISettings,
		UserAgent: "vq-db/" + version, QueueSize: wc.QueueSize, Timeout: time.Duration(wc.TimeoutS) * time.Second,
	})
}

// ghostFinalizer stores a ghost stream's made-up final report and tells the
// webhooks, for the idle sweep (on the bus goroutine).
type ghostFinalizer struct {
	writer   *db.Writer
	webhooks *webhook.Service
}

func (g ghostFinalizer) AddFinal(r model.StreamReport) error {
	err := g.writer.AddFinal(r)
	g.webhooks.ObserveGhost(r)
	return err
}

// alarmCheckEvery is how often the alarm rules are evaluated.
const alarmCheckEvery = 10 * time.Second

// alarmSet is the alarm engine and the workers it notifies.
type alarmSet struct {
	engine   *alarm.Engine
	commands *alarm.CommandNotifier
	webhooks *alarm.WebhookNotifier
	drops    *alarm.DropHistory
}

// buildAlarms validates the configured alarm rules and builds their engine;
// nil when none is configured. An invalid rule is logged and skipped, so one
// typo does not take the dashboard down.
func buildAlarms(cfg *config.Config, conn *sql.DB) *alarmSet {
	var rules []alarm.Rule
	longest := time.Duration(0)
	for _, c := range cfg.Alarms {
		r, err := alarm.NewRule(c)
		if err != nil {
			slog.Error("alarm rule ignored", "err", err)
			continue
		}
		rules = append(rules, r)
		longest = max(longest, r.Window)
	}
	if len(rules) == 0 {
		return nil
	}
	diskPath := ""
	if driver, dsn, err := db.SOCIToDSN(cfg.DBEngine, cfg.DBConnection); err == nil && driver == db.DriverSQLite && dsn != ":memory:" {
		diskPath = filepath.Dir(dsn)
	}
	set := &alarmSet{
		commands: alarm.NewCommandNotifier(time.Minute),
		webhooks: alarm.NewWebhookNotifier("vq-db/" + version),
		drops:    alarm.NewDropHistory(longest + time.Minute),
	}
	set.engine = alarm.NewEngine(rules, &alarm.DBSource{DB: conn, DiskPath: diskPath, Drops: set.drops},
		alarm.Instance{ID: cfg.AgentID, Name: cfg.AgentName},
		alarm.StoreNotifier{DB: conn}, set.commands, set.webhooks)
	slog.Info("alarms configured", "rules", len(rules), "every", alarmCheckEvery)
	return set
}

// convertToIncrementalVacuum switches an SQLite file created without
// auto-vacuum to incremental mode, so the cleanup sweeps can shrink it. The
// VACUUM rewrites the live data under an exclusive lock, so it runs here, once,
// before the bus subscriber starts. A failure is logged and vq-db runs on: the
// database just keeps its size, as before.
func convertToIncrementalVacuum(cfg *config.Config, conn *sql.DB) {
	driver, path, err := db.SOCIToDSN(cfg.DBEngine, cfg.DBConnection)
	if err != nil || driver != db.DriverSQLite || path == ":memory:" {
		return
	}
	if mode, err := db.AutoVacuumMode(conn); err != nil || mode == db.AutoVacuumIncremental {
		return
	}
	slog.Info("compacting database: one-time VACUUM to enable incremental auto-vacuum (ingest starts when it finishes)")
	st, err := db.ConvertToIncrementalVacuum(conn, path)
	switch {
	case err != nil:
		slog.Error("database compaction failed; the file will not shrink", "err", err)
	case st.Skipped != "":
		slog.Warn("database compaction skipped; the file will not shrink until it runs", "reason", st.Skipped)
	default:
		slog.Info("database compacted", "mb_before", st.BytesBefore>>20, "mb_after", st.BytesAfter>>20,
			"took", st.Duration.Round(time.Millisecond))
	}
}

// alarmView renders the engine's state and the latest stored state changes
// for /alarms and the dashboard. Events are shown even when no rule is
// configured any more.
func alarmView(set *alarmSet, conn *sql.DB, events int) api.AlarmView {
	view := api.AlarmView{Rules: []map[string]any{}, Events: []map[string]any{}}
	if set != nil {
		view.Configured = true
		for _, st := range set.engine.Statuses() {
			r := st.Rule
			state := "ok"
			switch {
			case st.Alarm:
				state = "alarm"
			case st.LastCheck.IsZero():
				state = "pending"
			case !st.Measured:
				state = "no data"
			}
			view.Rules = append(view.Rules, map[string]any{
				"name": r.Name, "counter": r.Counter, "op": r.Op.String(), "limit": r.Limit, "unit": r.Unit,
				"window_s": int(r.Window.Seconds()), "min_samples": r.MinSamples, "filter": r.Filter, "code": r.Code, "score": r.Score,
				"notify": map[string]any{"command": r.Command != "", "webhook": r.Webhook != "", "on_clear": r.OnClear},
				"state":  state, "value": st.Value, "samples": st.Samples, "measured": st.Measured,
				"last_check_ms": msOrZero(st.LastCheck), "last_change_ms": msOrZero(st.LastChange), "error": st.LastError,
			})
		}
	}
	evs, err := alarm.RecentEvents(conn, events)
	if err != nil {
		view.Error = err.Error()
	}
	for _, e := range evs {
		view.Events = append(view.Events, map[string]any{
			"name": e.Name, "kind": e.Kind, "counter": e.Counter, "op": e.Op, "value": e.Value,
			"limit": e.Limit, "samples": e.Samples, "timestamp_ms": e.Timestamp,
		})
	}
	return view
}

func msOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// buildSupport sets up the admin panel's "Send to support" (the support:
// block). The manifest records a few settings that explain what the data
// shows; never a password, key, URL or command.
func buildSupport(cfg *config.Config, deps api.Deps) *support.Service {
	src := &support.Source{
		DB:                    deps.DB,
		Registry:              deps.Registry,
		Snapshot:              deps.Snapshot,
		AgentID:               cfg.AgentID,
		AgentName:             cfg.AgentName,
		Version:               version,
		MaxStreams:            cfg.MaxStreams,
		SilenceRatioThreshold: cfg.SilenceRatioThreshold,
		LogFile:               cfg.LogFile,
		Settings: map[string]any{
			"db_engine":               cfg.DBEngine,
			"good_mos_threshold":      cfg.GoodMosThreshold,
			"silence_ratio_threshold": cfg.SilenceRatioThreshold,
			"sevana_mos":              cfg.SevanaMos,
			"records_lifetime_s":      cfg.RecordsLifetimeS,
			"audio_lifetime_s":        cfg.AudioLifetimeS,
			"records_limit":           cfg.RecordsLimit,
			"store_sip_filter":        len(cfg.StoreSipFilter) > 0,
			"ghost_stream_timeout_s":  cfg.GhostStreamTimeoutS,
			"pvqa_config":             cfg.PvqaConfig != "",
			"transcriber_enabled":     cfg.Transcriber.Enabled,
			"alarm_rules":             len(cfg.Alarms),
		},
	}
	return support.NewService(support.Config{
		Enabled:     cfg.Support.Enabled,
		URL:         cfg.Support.URL,
		AppKey:      cfg.Support.AppKey,
		MaxUploadMB: cfg.Support.MaxUploadMB,
		Timeout:     time.Duration(cfg.Support.TimeoutS) * time.Second,
	}, src)
}
