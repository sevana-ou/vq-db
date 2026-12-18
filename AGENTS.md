# AGENTS.md

Guidance for coding agents working in this repository. This is the only
AGENTS.md — do not add per-directory ones.

## What this repo is

`vq-db` is the dashboard/persistence component of the Sevana VQ monitor: it
subscribes to `vq-core`'s ZeroMQ bus, persists call-quality data to a
database, and serves a REST API plus an embedded web dashboard:

- `backend-go/` — Go re-implementation of the `vq-db` daemon (module
  `github.com/sevana-ou/vq-db`, binary `vq-db`). A single static, CGo-free binary; it
  replaced the earlier Python (FastAPI) backend, which is gone. The Python
  backend is the **behavioral reference** the port was matched against — its
  reverse-engineering and migration notes live in `docs/`. The dashboard UI
  (server-rendered Go templates + htmx) lives in `backend-go/internal/web`;
  the earlier Flutter Web dashboard it replaced is not part of this repo.
- `docs/` — `vq_db_api.md` is the authoritative REST API reference (endpoints,
  filter grammar, response shapes); read it before touching any API surface.
  `FILTER.md` (filter mini-language) and `STATS.md` (`/stats` endpoint) are
  the design/reverse-engineering docs. `AGENT_DETECTION_INTEGRATION.md` documents `GET /agent_detection` and
  its Asterisk use.
- `scripts/` — all build & deploy scripts. Backend (Go): `build.py` (dev
  binary), `build_bundle.py` (self-contained bundle), `install_bundle.sh` +
  `run_test.sh` (bash, run on the target/inside the bundle), plus
  `vq-db.service` and `vq-db.cfg.sample`. `README.md` covers install
  paths, a reverse-proxy example and the config reference.

## Commands

### Backend (`backend-go/`)

Requires the Go toolchain (`go.mod` pins go 1.25; `GOTOOLCHAIN=auto` fetches it).
Run from `backend-go/`:

```sh
go test ./...                              # run the whole test suite
go vet ./...                               # vet
go build ./cmd/vq-db                       # build the binary (or: ../scripts/build.py)
./vq-db --config /etc/vq-monitor/vq-monitor.cfg    # run the daemon
go run ./cmd/vq-db --config <cfg>          # or run without building
```

The stack is CGo-free: `modernc.org/sqlite` (pure-Go SQLite), pure-Go
`github.com/go-zeromq/zmq4`, and `google.golang.org/protobuf`. Cross-compile
with `GOOS`/`GOARCH` (`CGO_ENABLED=0`) — the binary is the only host-specific
artifact. The protobuf bindings are pre-generated
(`internal/proto/capturemessage.pb.go`); regenerate with
`internal/proto/generate.sh` only if `internal/proto/capturemessage.proto`
changes (needs `protoc` + `protoc-gen-go`).

Each `internal/*` package ports the matching Python test suite, so the two
implementations share one behavioral spec — keep every package tested. The
version string is single-sourced from `backend-go/VERSION` (baked into the
binary via `-ldflags -X main.version`).

Deployment (a single static binary — no venv, no wheels):
- **Bundle (recommended)** — `scripts/build_bundle.py` compiles the binary
  (dashboard embedded via `go:embed`) and packs it with `install.sh` +
  `run_test.sh` + systemd unit + config sample into
  `backend-go/dist/vq-db-<version>-<os>-<arch>.tgz` (and, with `dpkg-deb`,
  `vq-db_<version>_<arch>.deb`). On the target, `scripts/install_bundle.sh`
  (shipped as `install.sh`) unpacks it under `/opt/vq-db` and registers the
  `vq-db` systemd unit (dashboard port **9146**, kept from the side-by-side
  days so existing links keep working). Both take over an install from before
  2.8.2 (`vq-monitor-db-go`, `/opt/vq-monitor-db-go`: config, admin password
  and database moved, paths rewritten) and stop / disable a foreign
  `vq-db.service` (the old C++ build, unit kept as `.cpp-backup`).
- **In-place test** — unpack a bundle and run its `./run_test.sh`: it
  generates a local `run_test.cfg` with a throwaway SQLite DB under
  `./.run_test/`, and serves on `:9156` (override with `DASH_PORT=`). No
  install, no root. `LOG_LEVEL=`, `SUB_PORT=`/`CTRL_PORT=` override the
  obvious bits; delete `.run_test/` to reset.

### Dashboard UI (`backend-go/internal/web/`)

The dashboard is part of the backend: server-rendered `html/template` pages +
vendored htmx (`static/htmx.min.js`), all embedded with `go:embed` and served
at `/ui/` (`/` redirects there; legacy `/#/route` hash links are mapped
client-side). It reuses the `internal/api` query/serialize layer directly —
change API behavior there, presentation in `internal/web`. `go test
./internal/web/` covers rendering; there is no separate frontend build.

The Flutter app this UI replaced (and its `scripts/frontend_*.py` helpers)
is not part of this repo.

## Backend architecture

Runtime wiring is in `cmd/vq-db/main.go`:

```
zmq4 SUB  ->  ingest.Pipeline.OnBytes  ->  translate.DecodeBytes  ->  db.Writer
 internal/bus   internal/ingest            internal/translate        internal/db
net/http (read API + /track* control proxy + embedded htmx dashboard at /ui/)
 internal/api + internal/web
```

The bus SUB goroutine owns the single-writer `db.Writer` and drives the ingest
pipeline; HTTP handlers read concurrently. This mirrors the Python single-owner
contract — **do not add concurrent writers or a writer mutex**; enforce it by
construction (the writer lives on the bus goroutine).

- `internal/filter/` — dependency-free re-implementation of the C++ `Calc`
  filter engine: tokenizer + Pratt parser, **parameterized** SQL emitter
  (`BuildWhere`/`BuildOrderBy`), in-memory predicate (`EvaluateStream`), and
  the `SearchFilter` transport string (`sort/dir/offset/limit[/base64_expr]`).
  The C++ name-map bugs are deliberately **fixed, not reproduced** (see
  `docs/FILTER.md`) — keep the SQL and in-memory paths agreeing. Watch the
  parity traps: `repr(float)`-style numeric inlining, truncating integer
  division, the mixed-type coercion ladder, IP-literal tokenization.
- `internal/stats/` — `/stats` paging + active-list pipeline.
- `internal/db/` — hand-written SQL over `database/sql`: schema + additive
  migrations (`schema.go`), SOCI-style connection-string → driver/DSN
  (`dsn.go`, `SafeConnDescription` for password-free logging), `Open`
  (`open.go`; `db=:memory:` runs fully in RAM), the single-writer `Writer`
  (`writer.go`), lifetime `cleanup.go`, read `queries.go`, and `TrackStore`
  (persists track patterns in `rtpmon_property`). Only SQLite is blank-imported;
  `SOCIToDSN` also emits pg/mysql DSNs but those drivers aren't wired yet.
- `internal/state/` — `ActiveStreamRegistry` (live streams for `/stats` +
  `/summary`, mutex-guarded, with ghost-stream synthesis) and `InstanceSnapshot`
  (vq-core server stats).
- `internal/bus/` — `Subscriber` (zmq4 SUB loop with reconnect + an on-idle
  tick used by the ghost sweep) and `ControlClient` (zmq4 REQ, mutex-serialized,
  recreates the socket on timeout) for the `/track*` proxy to vq-core.
- `internal/ingest/` — `Pipeline` routes decoded events to the writer, the
  registry, and the instance-stats snapshot.
- `internal/api/` — `NewApp(Deps{…}).Handler()` (a `net/http` mux); read
  queries are parameterized in `queries.go`, JSON shaping in `serialize.go`,
  CSV export in `csv.go`, audio concatenation in `wav.go`, the SPA static
  fallback + `X-Forwarded-Prefix` `<base href>` rewrite in `app.go`. Responses
  use `map[string]any`, so JSON field order is alphabetical (the frontend
  parses by key).
- `internal/model/` + `internal/translate/` — domain event types (`model.go`,
  e.g. `MediaStreamId`) decoded from the protobuf bus by
  `translate.DecodeEvent`; all timestamps are UNIX milliseconds, mirroring the
  C++ wire shapes. Stream reports carry AMR/EVS **DTX/SID silence** stats
  (`DtxSid/DtxCount/DtxTotal`) and a `LostPacketCounter`.
- **Decoded audio** arrives in-band on the same bus, not from vq-core's
  filesystem: a `StreamAudio` event (`stream_id`, a complete PCM16 mono WAV,
  start/finish ms) accompanies each interval/final report that produced audio.
  vq-core sends it only when its `server.publish-audio` is on (`true`, or
  `tracked` for tracked calls only) and the stream got an audio decoder (SIP
  track list / `max-streams-audio`) — vq-db has no switch of its own.
  `translate` → `ingest.Pipeline` → `Writer.AddAudio` stores one
  `rtpmon_audio` row per chunk (the raw WAV as a BLOB in `audio_wav`; rows
  written by earlier builds hold base64 text, which the readers still decode
  via `api.storedWav` until `audio-lifetime` purges them), matched by stream
  id, then by endpoint; a chunk for a stream with no row yet, or with an empty
  WAV, is **dropped silently** (no log line). `GET /audio?link_id=` joins the
  chunks with `ConcatWav` (`wav.go`; 404 when nothing is stored) and feeds the
  player on the stream detail page. `database.audio-lifetime` purges chunks
  independently of the records. To check a deployment, count `rtpmon_audio`
  rows — there is no audio counter in the logs or `/summary`.
- `internal/pvqa/` — PVQA detector / R-factor decomposition for `/report`,
  `/streamhistory` and the CSV export. A detector counts for an interval when
  its cell carries " !" or its value is above that detector's `IntThresh` from
  `pvqa.cfg` (loaded at startup via `pvqa.config`, `pvqa.SetDefaultThresholds`),
  whatever the interval's status. Detectors that `pvqa.cfg` runs with
  `PVQA-Flag: no` (Noise, PacketLoss, SilentCall, the v2 frame detectors) only
  feed the MOS model, read high on clean audio, and are left out of the
  counters. Detectors `pvqa.cfg` does not list keep the legacy rule (> 0.001
  in a Poor interval). PVQA 1.9 writes no " !" marks, so without `pvqa.config`
  the legacy rule over-counts every detector. `SilentStream` is the
  stream-level silence alarm: SilentCall at or above its IntThresh in >= 90%
  of at least 8 intervals (clean speech reads ~10-35%, pauses only). It feeds
  `silence_suspected` alongside the DTX ratio (`silence_source`:
  `dtx`/`audio`/`dtx+audio`, `silent_audio_ratio`). Call-level problems
  (one-way audio, asymmetries, late media, one-sided silence) come ready-made
  from vq-core as `CallHealth` events: stored in `rtpmon_call_health` (one row
  per verdict, warnings as JSON), shown as ⚠ chips in the SIP calls list and on
  the call detail page, and returned as `health` by `/sip_calls` and `/sip_call`.
  The voice-agent estimates come ready-made too (`docs/vq_db_api.md`,
  "Voice-agent and synthetic-speech estimates"): `TurnTaking` events are kept
  as the latest row per call in `rtpmon_turn_taking` (`Writer.AddTurnTaking`,
  a running call's at most every 5 s), returned as `turn_taking` and shown as a
  🤖 chip and a per-party table. Their timeline per stream: the writer also
  notes every event's per-party score by the sent stream's uuid
  (`turnTakingByStream`, unthrottled, dropped at the stream's final) and
  writes it into that stream's next report rows (`agent_score` /
  `agent_turns`); `/streamhistory` chunks add `agent_class`, and the stream
  page draws it with the interval synthetic score (`web/timeline.go`).
  `GET /agent_detection?call_id=` (`api/agent_detection.go`,
  docs/AGENT_DETECTION_INTEGRATION.md)
  gives a call's verdict live (`agent`/`human`/`uncertain`/`unknown`, the
  thresholds in `model.TurnTakingParty.Class`, shared with webhooks and web):
  from `state.TurnTakingCache` (fed by `ingest.Pipeline` on every event,
  unthrottled, no DB write), then the DB; `wait=` long-polls on the cache's
  `Changed()` channel, `party_ip=` picks the party by RTP source,
  a request that cannot be answered gives the class `error` (`classError`: unknown
  Call-ID or unmatched `party_ip` 404, bad parameter 422, database 503), so
  `unknown` only means "not measured yet";
  `format=text` returns each party's own class joined by `/` for Asterisk
  `CURL()` (`human/unknown`; JSON `classes`; one word with `party_ip`),
  caller first (the webhooks' `call.agent_detection` too): `model.CallMedia`
  (`model/party_role.go`) matches the parties' RTP addresses against
  the SDP media addresses of the call-start event (`rtpmon_sip_events`
  `caller_rtp` / `callee_rtp`), else vq-core's order; the JSON adds each
  party's `synthetic_score` (from its stream's reports by `link_id`; not part of the class). `Stream.synthetic_speech` lands in the
  `synthetic_score` / `synthetic_speech_s` report columns. Alarm counters
  `agent_calls` and `synthetic_streams` (rule key `score`) measure them.
- `internal/api/mix.go` — the call recording (`GET /call_audio`): the stored audio
  chunks of a call's streams placed on one timeline by their capture timestamps
  (vq-core stores the stream start in every chunk, so a chunk is placed by its
  end), reduced to 16 kHz and mixed, mono or one party per channel. The call
  page plays it; nothing is stored for it.
- `internal/alarm/` — threshold alarms (the `alarm:` list, documented in
  `docs/vq_db_api.md` "Alarms"): `rule.go` validates a rule and holds the
  counters' default direction; `source.go` measures a rule from SQLite every
  10 s (stream KPIs through the dashboard's filter SQL, silent streams via
  `pvqa.SilentStream` cached per stream id, SIP call shares through
  `api.SipCallAggregate`, capture drops from `drops.go`'s history of vq-core's
  instance statistics); `engine.go` is the raise / repeat / clear state machine;
  `command.go` (shell, numbers-only `$placeholders`, the rest as `VQ_ALARM_*`
  env vars), `webhook.go` (JSON POST) and `store.go` (`rtpmon_alarm_events`)
  are the notifiers. `api` reaches it only through `Deps.Alarms` (no import),
  for `/alarms` and the dashboard's Alarms page. Never expose a rule's command
  or webhook URL there.
- `internal/transcribe/` — optional speech-to-text (`transcriber:` block, off
  by default; docs/vq_db_api.md "Transcripts"). vq-db runs no model: `Client`
  posts 16 kHz mono WAV to an OpenAI-compatible `/v1/audio/transcriptions`:
  OpenAI, Groq, the Parakeet NIM, or the sibling repo **vq-transcribe**
  (`git@git.sevana.biz:sevana_ou/vq-transcribe.git`, Parakeet via NeMo, its
  own systemd unit). **Keep the client provider-neutral**: only the OpenAI
  request shape, verbose_json with a fallback to json on 400/422, 5xx/429/408
  retried. `Worker` always exists (also while disabled); its settings
  (`api.TranscriberSettings`: enabled, url, model, language, api-key) come
  from the config file unless saved in the admin panel
  (`web/transcriber.go`, stored as `rtpmon_property` `transcriber.settings`,
  `transcriber.ui-settings: false` locks them). **Which calls** is the
  transcription filter (`transcribe/filter.go`, `rtpmon_property`
  `transcriber.patterns`): vq-core's track-list rule (trim + lower-case,
  substring of caller / callee / Call-ID; empty list = none) plus `*` = all,
  implemented once in `internal/sipfilter` (shared with the webhooks).
  Keep it in step with `vq_core_track_list.cpp`. The panel never renders the API
  key and drops it when the URL's host changes without a new key. The queue is
  fed by `Writer.SetOnFinal` (enabled + filter match on the final report's SIP;
  called on the bus goroutine, never blocks) and by the admin's
  `POST /ui/admin/transcribe` (bypasses the filter); one request at a time, long audio
  split at quiet moments (`splitPoints`). It writes only `rtpmon_transcripts`
  (one row per stream, deleted with the stream by `deleteStreamsByIDs`) through
  its own statements, like the alarm store — not through `db.Writer`. `api`
  reaches it only through `Deps.Transcriber`; reads are in `api/transcript.go`
  (`GET /transcript`, `transcripts` in `/sip_call`), the cards in
  `web/transcript.go` + the `transcript` block of `layout.html`.
- `internal/webhook/` — call / stream event webhooks (docs/vq_db_api.md
  "Webhooks"; separate from the alarm `webhook:`). `ingest.Pipeline` hands every
  event to `Service.Observe` **after** the writer, on the bus goroutine (ghost
  finals via `ObserveGhost`, from the pipeline's restart path and main's
  `ghostFinalizer` for the idle sweep); it must never block there. `hub.go`
  turns bus events into webhook events and keeps the per-call state: From / To
  / User-Agents by Call-ID from `SipCallStart`/`SipCallFailed` (one read of
  `rtpmon_sip_events` for a call that started before vq-db did), the deferred
  `stream.started` (sent with the first report, once SIP is known), the last
  turn-taking estimate per call (`call.agent_detection` on **every** change,
  not only class changes; the writer's 5 s throttle does not apply), the
  synthetic score and the MOS state per stream. Every payload carries `sip`
  `{call_id, from, to}`. Each subscription (`api.WebhookSubscription`: URL,
  chosen event types, `sipfilter` call filter, secret, Authorization,
  min_score_change) has its own `runner` goroutine and bounded queue (full =
  drop + count; retries hold back later events, then give up; `seq` shows
  gaps); best effort, nothing persisted but the list. The list comes from the
  config file's `webhooks:` block unless saved in the admin panel
  (`web/webhooks.go`, `rtpmon_property` `webhooks.subscriptions`,
  `webhooks.ui-settings: false` locks it); the panel never renders a secret or
  Authorization value and drops them when the URL's host changes. `api`
  reaches it only through `Deps.Webhooks`. Fires independently of
  `store-sip-filter`.
- `internal/support/` — "Send to support" (docs/vq_db_api.md "Send to
  support", the `support:` block, on by default): `bundle.go` writes the zip
  of the selected calls / streams through the `api` read functions
  (`api.SipCallBody`, `api.CallStreams`, `/streamhistory`, the audio),
  `client.go` posts it to Sevana's feedbackd (`POST /api/v1/feedback`,
  `X-App-Key` = `DefaultAppKey` unless `support.app-key`; the sibling repo
  `support-system`, which gives vq-db its own body limit with
  `FEEDBACKD_APP_MAX_BODY_MB`), `service.go` runs one send at a time in the
  background (jobs in memory). Admins only: `web/support.go` (`/ui/admin/support`,
  `send`, `download`, `job`), the lists' tick boxes and the selection bar
  (`app.js`, sessionStorage) render only for `.Admin` and `.Support`. The
  manifest's settings must never carry a secret, URL or command.
- **Admin panel** (`web/admin.go`, `/ui/admin/`): transcription service,
  transcription filter, vq-core track list, webhooks, send to support. `adminGate` guards every route
  (except login): `dashboard.admin-password` (`vq-db --hash-password` →
  PBKDF2, or clear text; empty = read-only), session cookie from `web/auth.go`
  (HMAC-signed expiry; session or 30 days "Remember me"; key = DB secret
  `dashboard.session-secret` + password), cross-site POSTs refused. Add admin
  pages to `adminRoutes`, never to the main mux. The JSON API's
  `/track/add|remove|replace` check `Deps.AdminCheck` (`web.App.AdminRequest`:
  session or `Authorization: Bearer <password>`).
- `internal/worker/` — background workers assembled in `main.go`: `CleanupWorker`
  (record/audio lifetime retention, then file compaction), `TrackSyncWorker` (re-applies persisted
  track patterns if vq-core restarts: at once, when the uptime in vq-core's
  instance statistics goes backwards or on the first statistics vq-db hears
  (vq-core may have started after vq-db's restore), plus every `track-resync-interval`), and `GhostSweeper` (finalizes ghosts on
  the bus goroutine via the subscriber's on-idle tick). Workers must never
  panic out of their loop.

Config is the shared `vq-monitor.cfg` YAML (same file vq-core reads); only the
`logging`, `server.instance`, `server.zeromq-*`, `server.track-resync-interval`,
`server.ghost-stream-timeout`, `server.pidfile-db`, `pvqa.config`, `alarm`, `transcriber`, `webhooks`, `support`, `dashboard` (incl. `admin-password`, `public-url`, `indexing`), and `database`
blocks are used (`internal/config/config.go`). Defaults: PUB bus 9125, control
9127, dashboard 9126 (the bundle's sample config uses 9146, the port installs
have always had). The `dashboard` block also carries quality tuning: `good-mos-threshold`
(3.6) and `silence-ratio-threshold` (0.8), and `sevana-mos` (`auto`/`on`/`off`):
`auto` hides every Sevana MOS / PVQA figure in the UI once vq-core reports a
build without PVQA (version "... (no PVQA)"); the JSON API is unaffected. The `database` block supports opt-in
**bounded retention** (both default off): `records-limit` (keep only the N
most-recent calls) and `store-sip-filter` (persist only SIP-matching calls) —
most useful with an in-memory DB (`connection: "db=:memory:"`) to keep bounded
data in RAM without touching disk. `database.compact` (default on) keeps the
SQLite file from growing forever: `Open` gives a new (table-less) file
incremental auto-vacuum once (`initAutoVacuum` in `open.go`), startup converts an older
`auto_vacuum=NONE` file with a one-time `VACUUM` before the subscriber starts,
and each cleanup sweep returns the freed pages in short steps
(`internal/db/vacuum.go`). See `backend-go/README.md`.
Never put `auto_vacuum` (or any pragma that writes) in the file DSN: DSN
pragmas run on every new pooled connection, and a writing pragma makes each
HTTP read wait for the ingest writer's lock and fail past `busy_timeout` with
"database is locked (5) (SQLITE_BUSY)". The DSN keeps only `busy_timeout`,
`journal_mode(WAL)` and `_txlock=immediate`.

API conventions (see `docs/vq_db_api.md`, authoritative): GET-only endpoints,
plain HTTP without auth (TLS termination is the deployer's problem). On failure
handlers return a 4xx/503 with a small JSON error body; a malformed `/stats`
filter degrades to `200` with an `error` field and empty lists rather than
failing. Keep all SQL parameterized — closing the C++ injection hole is a stated
design goal.

## Frontend architecture

The dashboard is the `internal/web` package: server-rendered `html/template`
pages driven by vendored htmx, all embedded with `go:embed` (`render.go`) and
served under `/ui/`. It is not a separate build or SPA — the one binary serves
the whole UI. It reads through the **same `internal/api` query/serialize layer**
as the JSON API, so behavior changes belong in `internal/api`, presentation in
`internal/web`. `go test ./internal/web/` covers rendering.

- **Layout:** `app.go` (the `/ui/...` mux + `X-Forwarded-Prefix` → `<base href>`
  rewrite), `pages.go` (one handler per page), `views.go` (per-page query/view
  models built from the request), `render.go` (template parse + `go:embed` of
  `templates/` and `static/`), `markdown.go` (the `copyJSON` "Copy JSON"
  payload helper). Templates live in `templates/*.html` (`layout.html` is the
  shell); assets in `static/` (`htmx.min.js`, `app.css`, `app.js`).
- **Routes** (all under `/ui/`, `GET` unless noted): `summary` (landing, via
  `/ui/{$}` redirect), `core`, `streams`, `stream/{id}`, `sip-calls`,
  `sip-call/{id}`, `chunk/{id}/{ts}`, `alarms`, `about` (public capabilities
  page, `web/about.go`), and the admin panel
  `admin/` (`transcriber`, `filter`, `track`, `webhooks`, `webhooks/edit`,
  `support`, `support/job`, `login`, with POSTs `transcriber/save|reset|test`,
  `filter/add|remove|clear`, `track/add|remove|clear`,
  `webhooks/save|delete|toggle|test|reset`, `support/send|download`,
  `transcribe`, `login`, `logout`); `track`,
  `transcriber` and `login` redirect there. `/` and `/{$}` redirect to `/ui/summary`; the
  API mux also maps legacy `/#/route` hash links client-side.
- **htmx drives interactivity:** pagination, sorting, filtering, and the ~10 s
  auto-refresh are `hx-get` swaps, not a client framework. The two stream cards
  on `/ui/streams` keep independent list state via `a_`/`f_`-prefixed query
  params (`streamsQuery` in `views.go`) — active vs finished.

- **Search engines** (`api/robots.go`, `dashboard.indexing`: `about` default |
  `off`): the API handler wraps the whole mux so every answer carries
  `X-Robots-Tag: noindex` except `/ui/about` (`api.AboutPath`) while indexing
  is `about`; `GET /robots.txt` follows the same setting; `layout.html` adds a
  robots meta unless `pageData.Indexable`. The VQ mark (`static/vq-mark.svg`,
  descriptive `alt`) links to the about page, whose head (description, Open
  Graph, canonical from `public-url`, JSON-LD) is the `head` block of
  `about.html`. Its wording comes from the docs and drops PVQA claims when
  `showSevana()` is off. **Never vary content by User-Agent** (cloaking): what
  crawlers read must be what people see.

### Gotchas

- SIP endpoints use Unix **milliseconds**; the `/stats` family uses
  **seconds** — don't cross the helpers. Timestamp `0` means "not observed"
  (renders as an em dash).
- When the DB or vq-core control socket is unavailable, the backend answers
  `503`; the UI renders an explicit unavailable state rather than a blank
  page — preserve that.
- vq-core gives every network-only stream (no audio decoder) the **zero
  `LinkId`** `00000000-…`, so it names no stream: look streams up through
  `api.StreamKey` / `streamMatch` (a finished one is `db-<row>`), never by
  `link_id = ?` alone, and never key per-stream data by the raw id.
- `/track*` mutations pass patterns as repeated `?pattern=a&pattern=b` keys.
  Patterns are sent verbatim; vq-core normalizes.
- Backend payloads are loosely typed — stream IDs may contain `/` and SIP
  `call_id`s contain `@`, so path params are URL-decoded and ID/number
  lookups stay defensive (multiple ID keys, tolerant numeric parse). Keep
  that shape when adding parameterized routes.
- In templates, put a value into a URL **query** as plain `{{.X}}` —
  `html/template` escapes it there itself, so `{{queryEsc .X}}` in a query is
  escaped twice (`>=` arrives as `%3E%3D` text and the filter fails to parse).
  `queryEsc` is for path segments (`/ui/stream/{{queryEsc .id}}`) and non-URL
  attributes such as `data-*`.
- The "Copy JSON" button ships the backend's verbatim `json_report` string
  when present (`copyJSON` in `markdown.go`) — don't re-encode it.

## Conventions

- Backend: standard library + the deps in `backend-go/go.mod`; the
  `filter`/`stats`/`pvqa` packages stay dependency-free (stdlib only). Tests
  live beside the code as `internal/**/*_test.go` (run with `go test ./...`)
  and every `internal/*` package is expected to stay tested. Run `gofmt` and
  `go vet` before committing.
- `backend-go/dist/` is build output — never edit it (gitignored).
