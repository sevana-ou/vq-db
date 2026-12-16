# vq-db REST API

The `vq-db` process exposes a small JSON HTTP API used by the bundled web dashboard and by any third-party tool that needs to query the call-quality data collected from one or more `vq-core` probes.

## Overview

- **Transport:** plain HTTP/1.1 (no TLS, no authentication — terminate with nginx/HAProxy in front for production).
- **Listening port:** configured by `dashboard.port` in the YAML config (default **9126**).
- **Methods:** every endpoint listed below accepts `GET` only; any other method returns `501 Not Implemented`.
- **Encoding:** responses are pretty-printed JSON (`Content-Type: application/json`) except for the explicit CSV download mode on `/stats`, which returns `text/csv` plus a `Content-Disposition: attachment; filename=…` header.
- **Errors:** on application errors the server returns HTTP `503` with a JSON body of the form `{ "error": "<message>" }`. Required-parameter violations are reported the same way. Unknown paths fall through to the static-file handler (if `dashboard.root` is configured) and otherwise return `404`.
- **Agent metadata:** most endpoints include an `instance` object identifying the agent this `vq-db` is reporting for (`server.instance.id` / `.name` in the YAML config).

```
{
  "instance": { "id": "agent_1", "name": "First instance" }
}
```

## Common types and parameters

### Stream identifier

`stream_id` (alias `ref_id` in some responses) is a stringified `LinkId` that uniquely names a stream regardless of whether it currently lives in memory (active) or in the database (finished). It is opaque — clients should treat it as a token returned by the server and pass it back verbatim.

### Search filter

Several endpoints accept a filter expression for either the in-memory list (`mem_filter`) or the database list (`db_filter`). The on-the-wire form is the URL-encoded representation of a `SearchFilter`:

```
<sort_field>/<sort_dir>/<page_offset>/<max_count>[/<hex_expression>]
```

| Field            | Meaning                                                                                                                                                                        |
| ---------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `sort_field`     | Column to sort by. Allowed: `start_time` (default), `end_time`, `duration`, `sevana_mos`, `sevana_rfactor`, `network_mos`, `jitter`, `src_ip`, `dst_ip`, `sip_src`, `sip_dst`. |
| `sort_dir`       | `asc` or `desc`. Default `desc`.                                                                                                                                               |
| `page_offset`    | Zero-based row offset for paging.                                                                                                                                              |
| `max_count`      | Page size. Defaults to `dashboard.max-streams` from the YAML config (40).                                                                                                      |
| `hex_expression` | Optional: a hex-encoded text filter expression (see *Filter expression grammar*).                                                                                              |

Slashes inside the filter are escaped as `%2F`. The whole string is then URL-encoded as the `mem_filter` / `db_filter` query value.

### Filter expression grammar

The optional `hex_expression` payload is a simple boolean/arithmetic expression evaluated per stream. Available variables (for in-memory rows; the database list maps the same names to SQL columns):

| Variable             | Meaning                                                             |
| -------------------- | ------------------------------------------------------------------- |
| `start_time`         | Stream start (Unix seconds).                                        |
| `sevana_mos`         | Sevana MOS for the latest reported chunk.                           |
| `network_mos`        | Network MOS (G.107 E-model).                                        |
| `sevana_rfactor`     | Sevana R-factor (0–100).                                            |
| `jitter`             | Last interval jitter (seconds).                                     |
| `rtt_delay`          | Round-trip delay (seconds).                                         |
| `duration`           | Stream duration so far (ms).                                        |
| `src_ip`, `dst_ip`   | Network endpoints.                                                  |
| `sip_src`, `sip_dst` | SIP user@host strings (empty if SIP correlation was not available). |

Supported operators: arithmetic (`+ - * /`), comparison (`= != < <= > >=`), boolean (`and or not`), parentheses. Example:

```
sevana_mos < 3.5 and jitter > 0.020
```

### Date interval

Both the in-memory and database lists accept an optional `[start, end]` time window. Provide one or both of `mem_start_timestamp` / `mem_end_timestamp` (and the `db_*` counterparts), each as a Unix-seconds integer. Streams whose start time falls outside the window are dropped from the result.

### Paging actions

To page through the lists without recomputing offsets client-side, pass an `action` query parameter:

| `action`      | Effect on the in-memory list (`mem_*`) | Effect on the database list (`db_*`) |
| ------------- | -------------------------------------- | ------------------------------------ |
| `mem_first`   | jump to offset 0                       | —                                    |
| `mem_last`    | jump to the last page                  | —                                    |
| `mem_next`    | advance by one page                    | —                                    |
| `mem_prev`    | go back one page                       | —                                    |
| `mem_refresh` | re-fetch the current page              | —                                    |
| `db_first`    | —                                      | jump to offset 0                     |
| `db_last`     | —                                      | jump to the last page                |
| `db_next`     | —                                      | advance by one page                  |
| `db_prev`     | —                                      | go back one page                     |
| `db_refresh`  | —                                      | re-fetch the current page            |

If `action` is omitted the offsets from the filter strings are honored as-is.

## Endpoints

### `GET /stats` — list active and finished streams

The main listing endpoint. The same path serves three behaviors based on the query parameters: a JSON listing (default), a CSV download of the database, or a CSV download of the active stream list.

#### Query parameters

| Parameter             | Type   | Default | Description                                                          |
| --------------------- | ------ | ------- | -------------------------------------------------------------------- |
| `mem_filter`          | string | `""`    | URL-encoded `SearchFilter` for the in-memory list.                   |
| `db_filter`           | string | `""`    | URL-encoded `SearchFilter` for the database list.                    |
| `mem_start_timestamp` | int    | —       | Unix seconds; lower bound of the in-memory date window.              |
| `mem_end_timestamp`   | int    | now     | Unix seconds; upper bound of the in-memory date window.              |
| `db_start_timestamp`  | int    | —       | Unix seconds; lower bound of the database date window.               |
| `db_end_timestamp`    | int    | now     | Unix seconds; upper bound of the database date window.               |
| `sip_callid`          | string | —       | Restrict **both** lists to the streams correlated with this SIP Call-ID (exact match). See *Navigating between calls and streams*. |
| `action`              | string | —       | See *Paging actions*.                                                |
| `show_active`         | bool   | `false` | Include the in-memory list (`active_streams`) in the JSON response.  |
| `show_finished`       | bool   | `false` | Include the database list (`finished_streams`) in the JSON response. |
| `mem_show_count`      | bool   | `false` | Include the in-memory total count without the list body.             |
| `db_show_count`       | bool   | `false` | Include the database total count without the list body.              |
| `download_db`         | bool   | `false` | Stream the database list as CSV (overrides JSON mode).               |
| `download_active`     | bool   | `false` | Stream the active list as CSV.                                       |
| `show_detectors`      | bool   | `false` | Include PVQA detector columns in CSV exports.                        |

If `download_db` is requested but the database is disabled (`database.engine` is empty), the server responds with HTTP `503` and `Database is not active; cannot export finished streams as CSV.`

#### JSON response

```json
{
  "instance": { "id": "agent_1", "name": "First instance" },

  "total_active_streams_count":     12,
  "available_active_streams_count": 12,
  "active_streams": {
    "streams": [
      {
        "stream_id":      "…opaque…",
        "ref_id":         "…opaque…",
        "instance":       { "id": "agent_1", "name": "First instance" },
        "start_time":     "2026-05-25 09:13:42.001",
        "duration":       42.5,
        "duration_audio": 41.8,
        "sevana_mos":     4.1,
        "network_mos":    4.3,
        "sevana_rfactor": 92,
        "jitter":         0.0023,
        "source":         "192.168.1.10:30002",
        "destination":    "192.168.1.20:30000",
        "sip_src":        "alice@pbx.example",
        "sip_dst":        "bob@pbx.example",
        "sip_callid":     "9f6e@pbx.example"
      }
    ]
  },

  "total_finished_streams_count":     1734,
  "available_finished_streams_count": 1734,
  "finished_streams": {
    "streams": [ … same row shape … ]
  }
}
```

Keys that depend on the request:

- `active_streams` / `total_active_streams_count` / `available_active_streams_count` appear only when `show_active=true`.
- `finished_streams` / `total_finished_streams_count` / `available_finished_streams_count` appear only when `show_finished=true` (and the database is enabled).
- `available_active_streams_count` (alone) appears when `mem_show_count=true`.
- `available_finished_streams_count` (alone) appears when `db_show_count=true`.
- Setting both `show_active=true` and `show_finished=true` returns both lists in a single call (this is what the bundled dashboard does on load).

#### CSV download

When `download_db=true` or `download_active=true`, the response is `text/csv` with a `Content-Disposition: attachment; filename=vq-db-finished.csv` (or `vq-db-active.csv`) header. The header row of the CSV depends on `show_detectors`:

- without it: a basic row per stream (timestamps, endpoints, MOS, jitter, codec, ...);
- with it: the basic row plus one column per PVQA detector counter.

For `download_db` the `db_filter` is applied; for `download_active` the entire in-memory list is exported with the detector columns.

### `GET /streamhistory` — single-stream history

Returns the per-chunk timeline plus an aggregated summary for one stream.

#### Query parameters

| Parameter   | Required | Description                               |
| ----------- | -------- | ----------------------------------------- |
| `stream_id` | yes      | Stream identifier obtained from `/stats`. |

If `stream_id` is missing the server returns HTTP `503` with `{"error":"Param stream_id is required."}`. If the ID does not match anything in memory or in the database, the response contains `{"error":"bad ref id"}` (also HTTP 503).

#### Response

```json
{
  "instance": { "id": "agent_1", "name": "First instance" },

  "chunks": [
    {
      "link_id":         "…opaque…",
      "stream_end_time": 1716625984123,
      "start_time":      0.000,
      "end_time":        10.200,
      "sevana_mos":      4.2,
      "network_mos":     4.3,
      "jitter":          0.0019,
      "sevana_rfactor":  95,
      "synthetic_score":             0.61,
      "synthetic_provisional_score": null,
      "agent_score":                 0.82,
      "agent_turns":                 6,
      "agent_class":                 "agent"
    }
  ],

  "sevana_mos":           4.1,
  "network_mos":          4.3,
  "jitter":               0.0021,
  "rtt_delay":            0.018,
  "decoded_filename":     "agent_1/2026-05-25/…wav",
  "codec":                "PCMA",
  "rtp_packet_counter":   2150,
  "lost_packet_counter":  3,
  "amr_nb_switch_counter": 0,
  "amr_wb_switch_counter": 0,

  "source":               "192.168.1.10:30002",
  "destination":          "192.168.1.20:30000",
  "ssrc":                 "5a3f7e10",
  "sip_src":              "alice@pbx.example",
  "sip_dst":              "bob@pbx.example",
  "sip_callid":           "9f6e@pbx.example",

  "sevana_rfactor":       93,

  "Dead_Air":             4,
  "Click":                1,
  "SNR":                  0,
  "_… one key per PVQA detector …_": 0,

  "json_report":          "{ … verbose internal JSON … }"
}
```

Top-level fields describe the whole stream; `chunks[]` lists the per-interval reports in chronological order. Each chunk also carries the stream's voice-agent and synthetic-speech estimates as they stood at the chunk's end — their timeline (see [Voice-agent and synthetic-speech estimates](#voice-agent-and-synthetic-speech-estimates)). Detector counters (`Dead_Air`, `Click`, `SNR`, …) are flat keys at the top level — the field name is the detector name with spaces replaced by underscores, the value is the number of intervals that triggered the detector: its value was above the detector's `IntThresh` in the `pvqa.cfg` named by `pvqa.config` (or the cell was marked " !"). Only detectors with `PVQA-Flag: yes` in that file are listed; the others only feed the MOS model. Without `pvqa.config`, every detector is listed and counts in each Poor interval where its value is non-zero. `json_report` carries the full internal report and is intended for debugging — most clients can ignore it.

### `GET /report` — single interval report

Returns the per-interval report for one specific chunk of a stream.

#### Query parameters

| Parameter   | Required | Description                                                               |
| ----------- | -------- | ------------------------------------------------------------------------- |
| `stream_id` | yes      | Stream identifier.                                                        |
| `timestamp` | yes      | `stream_end_time` of the desired chunk (as returned by `/streamhistory`). |

#### Response

```json
{
  "source":                 "192.168.1.10:30002",
  "destination":            "192.168.1.20:30000",
  "ssrc":                   "5a3f7e10",
  "stream_id":              "…opaque…",
  "codec":                  "PCMA",
  "sevana_mos":             4.1,
  "network_mos":            4.3,
  "jitter":                 0.0019,
  "rtt_delay":              0.018,
  "duration":               10.200,
  "rtp_packet_counter":     510,
  "lost_packet_counter":    0,
  "illegal_packet_counter": 0,
  "detectors_report":       "<text/CSV-style detector dump>",
  "amr_nb_switch_counter":  0,
  "amr_wb_switch_counter":  0,
  "sevana_rfactor":         95,
  "synthetic_score":        0.61,
  "agent_score":            0.82,
  "agent_turns":            6,
  "agent_class":            "agent",
  "json_report":            "{ … verbose internal JSON … }"
}
```

If the timestamp does not match any stored interval, the response is HTTP 503 with `{"error":"Report not found"}`.

## SIP call lifecycle endpoints

In addition to the per-stream RTP quality data, `vq-db` records the SIP signalling lifecycle of each call (decoded from the protobuf bus by `vq-core`) into the `rtpmon_sip_events` table. Three endpoints expose it: an aggregated per-call list (`/sip_calls`), the full event timeline for one call (`/sip_call`), and a flat cross-call event log (`/sip_events`).

> **Timestamps are UNIX milliseconds.** Unlike the `/stats` family (which uses Unix *seconds*), every timestamp accepted or returned by the SIP endpoints — `start_timestamp`, `end_timestamp`, `timestamp`, `invite_timestamp`, `duration` — is in **milliseconds** since epoch, matching the protobuf wire format.

All three endpoints require the database to be enabled. If `database.engine` is empty the server returns HTTP `503` with the body `Database is not active.`.

### Event types and enum labels

`event_type` identifies the kind of SIP event; the endpoints also emit a human-readable `*_label` alongside each numeric enum:

| `event_type` | `event_type_label` | Meaning |
| ------------ | ------------------ | ------- |
| `1` | `start`    | Call established (a 2xx answered the INVITE). |
| `2` | `end`      | Call terminated normally (BYE). |
| `3` | `reinvite` | Mid-call re-INVITE / UPDATE (media renegotiation). |
| `4` | `failed`   | Call never established (rejected, canceled, or timed out). |

| `direction` | `direction_label` (also `bye_direction_label`) |
| ----------- | ----------------------------------------------- |
| `1` | `caller_to_callee` |
| `2` | `callee_to_caller` |
| other | `unknown` |

| `reason` | `reason_label` |
| -------- | -------------- |
| `1` | `rejected` |
| `2` | `canceled` |
| `3` | `timeout` |
| other | `unknown` |

### Event object shape

Both `/sip_call` and `/sip_events` return SIP events using the same JSON shape. Common keys are always present; the remaining keys depend on `event_type`:

```json
{
  "id":               1234,
  "event_type":       1,
  "event_type_label": "start",
  "call_id":          "9f6e@pbx.example",
  "timestamp":        1716625984123
}
```

| `event_type` | Additional keys |
| ------------ | --------------- |
| `1` start    | `invite_timestamp`, `setup_code`, `caller`, `callee`, `caller_ua`, `callee_ua`, `caller_codecs`, `callee_codecs` |
| `2` end      | `duration` (ms), `bye_direction`, `bye_direction_label`, `response_codes` (CSV string) |
| `3` reinvite | `direction`, `direction_label`, `is_request` (bool), `peer`, `peer_ua`, `peer_codecs` (the renegotiated side) |
| `4` failed   | `invite_timestamp`, `reason`, `reason_label`, `response_code`, `reason_phrase`, `caller`, `callee` |

### `GET /sip_calls` — aggregated call list

Folds the raw events into one summary row per `call_id`, most-recently-active first (ordered by the call's latest event timestamp).

#### Query parameters

| Parameter         | Type   | Default                              | Description |
| ----------------- | ------ | ------------------------------------ | ----------- |
| `start_timestamp` | int    | —                                    | Lower bound (Unix **ms**) on event timestamps. |
| `end_timestamp`   | int    | —                                    | Upper bound (Unix **ms**) on event timestamps. |
| `call_id`         | string | —                                    | Restrict the result to a single SIP Call-ID (exact match). URL-encode it; the server URI-decodes the value. Handy to fetch the summary of one specific call. |
| `limit`           | int    | `dashboard.max-streams` (40)         | Page size; values `<= 0` fall back to `50`. |
| `offset`          | int    | `0`                                  | Zero-based row offset; negatives are clamped to `0`. |
| `filter`          | string | —                                    | Filter expression over the per-call row (see [FILTER.md §9](FILTER.md#9-go-port-additions-substring-match-and-sip-calls-filter)), e.g. `callee ~ "9070000205" && sevana_mos < 3.8`. A bad expression returns `200` with an `error` field, `total_calls_count: 0` and no calls. |

A call is included if any of its events falls within the `[start_timestamp, end_timestamp]` window. When `call_id` is given, `total_calls_count` is `1` if the call exists and `0` otherwise.

#### Response

```json
{
  "instance": { "id": "agent_1", "name": "First instance" },
  "total_calls_count": 152,
  "calls": [
    {
      "call_id":         "9f6e@pbx.example",
      "caller":          "alice@pbx.example",
      "callee":          "bob@pbx.example",
      "start_timestamp": 1716625984123,
      "end_timestamp":   1716626042777,
      "duration":        58654,
      "reinvite_count":  1,
      "outcome":         "established",
      "setup_code":      200
    }
  ]
}
```

- `total_calls_count` is the number of distinct `call_id`s matching the window (independent of `limit`/`offset`), for paging.
- `outcome` is `established`, `failed`, or `unknown`.
- `setup_code` is present only when the call was established; `response_code`, `reason`, and `reason_label` are present only when the call `failed`.
- A timestamp of `0` means the corresponding event was not observed (e.g. `start_timestamp == 0` for a call seen only via a re-INVITE or failure).

### `GET /sip_call` — full event timeline for one call

Returns every recorded event for a single `call_id`, in chronological order.

#### Query parameters

| Parameter | Required | Description |
| --------- | -------- | ----------- |
| `call_id` | yes      | The SIP Call-ID. URL-encode it; the server URI-decodes the value. |

If `call_id` is missing the server returns HTTP `503` with `{"error":"Param call_id is required."}`. An unknown `call_id` is not an error — it yields an empty `events` array with `event_count: 0`.

#### Response

```json
{
  "instance":    { "id": "agent_1", "name": "First instance" },
  "call_id":     "9f6e@pbx.example",
  "event_count": 3,
  "events": [
    { "id": 1234, "event_type": 1, "event_type_label": "start", "call_id": "9f6e@pbx.example",
      "timestamp": 1716625984123, "invite_timestamp": 1716625983900, "setup_code": 200,
      "caller": "alice@pbx.example", "callee": "bob@pbx.example",
      "caller_ua": "…", "callee_ua": "…", "caller_codecs": "PCMA", "callee_codecs": "PCMA" },
    { "id": 1240, "event_type": 3, "event_type_label": "reinvite", "call_id": "9f6e@pbx.example",
      "timestamp": 1716626001500, "direction": 1, "direction_label": "caller_to_callee",
      "is_request": true, "peer": "alice@pbx.example", "peer_ua": "…", "peer_codecs": "PCMU" },
    { "id": 1255, "event_type": 2, "event_type_label": "end", "call_id": "9f6e@pbx.example",
      "timestamp": 1716626042777, "duration": 58654, "bye_direction": 2,
      "bye_direction_label": "callee_to_caller", "response_codes": "200" }
  ],
  "transcripts": []
}
```

`transcripts` lists the stored transcripts of the call's streams, in the order their audio starts (each shaped as in [`GET /transcript`](#get-transcript--a-streams-transcript)); empty when there is none.

### `GET /sip_events` — flat event log

Returns individual SIP events across all calls, most-recent first (ordered by `event_timestamp desc`), optionally filtered by type and time window.

#### Query parameters

| Parameter         | Type | Default                      | Description |
| ----------------- | ---- | ---------------------------- | ----------- |
| `type`            | int  | — (all types)                | Restrict to one `event_type` (`1`..`4`). |
| `start_timestamp` | int  | —                            | Lower bound (Unix **ms**). |
| `end_timestamp`   | int  | —                            | Upper bound (Unix **ms**). |
| `limit`           | int  | `dashboard.max-streams` (40) | Page size; values `<= 0` fall back to `50`. |
| `offset`          | int  | `0`                          | Zero-based row offset; negatives are clamped to `0`. |

#### Response

```json
{
  "instance": { "id": "agent_1", "name": "First instance" },
  "total_events_count": 4123,
  "events": [ … event objects, see *Event object shape* … ]
}
```

`total_events_count` reflects the same `type`/time filters but ignores `limit`/`offset`, for paging.

### Navigating between calls and streams

The SIP Call-ID is the join key between the signalling view (`/sip_calls`, `/sip_call`) and the media view (`/stats`). Each RTP stream row carries the `sip_callid` it was correlated with, and both listing endpoints accept an exact-match Call-ID filter, so a dashboard can move in either direction:

- **From a call to its streams:** take the `call_id` from a `/sip_calls` row and request `GET /stats?show_active=true&show_finished=true&sip_callid=<call_id>` to list just the RTP streams of that call.
- **From a stream to its call:** take the `sip_callid` shown on a `/stats` row and request `GET /sip_call?call_id=<call_id>` for the full signalling timeline, or `GET /sip_calls?call_id=<call_id>` for the folded summary.

The `sip_callid` filter on `/stats` applies to both the active and finished lists and combines with the other filters (date window, `db_filter`/`mem_filter` expression). Correlation is best-effort: a stream that was never matched to SIP signalling has an empty `sip_callid` and will not appear under any Call-ID filter.

### `GET /instance_list` — agent enumeration

Lists every probe agent that has ever published into this `vq-db`. Useful for multi-probe dashboards.

#### Response

```json
[
  { "id": "agent_1", "name": "First instance" },
  { "id": "agent_2", "name": "Second instance" }
]
```

The list is read directly from the database (`getAgentList`). If the database is disabled the array is empty.

### `GET /server_stats` — server runtime statistics

Returns a snapshot of process-level state for the `vq-db` instance itself.

#### Response

```json
{
  "instance":   { "id": "agent_1", "name": "First instance" },

  "capturers":  [ ],
  "hep":        { "device": "", "src_port_range": "", "dst_port_range": "",
                  "packets_total": 0, "packets_rtp": 0, "packets_sip": 0,
                  "packets_truncated": 0 },
  "decoder_pool": {
      "workers": [ ],
      "packets_received": 0,
      "packets_distributed": 0
  },

  "server_time": "2026-05-25 09:13:42.001",

  "pvqa_instance_counter":  0,
  "pvqa_processed_seconds": 0,

  "active_decoder_counter": 0,
  "total_decoder_counter":  0,
  "uptime":  86342,
  "version": "Server v1.8.4 , build number 13191"
}
```

In `vq-db` the capturer / decoder / PVQA fields are zero — those metrics are populated only by `vq-core`. The interesting fields here are `server_time`, `uptime` (seconds since process start), `version`, and `instance`.

### `GET /dashboard/summary` — combined live + historical summary

Returns a single JSON envelope that merges (a) the most recent `instance_statistics` snapshot received from `vq-core` over the ZeroMQ bus and (b) two historical aggregates (`1h` / `24h`) computed from the local database. Designed for a single dashboard "overview" widget.

#### Request

No parameters. Only `GET` is accepted.

#### Response

```json
{
  "instance": { "id": "agent_1", "name": "First instance" },

  "core_available": true,
  "core": {
      "instance": { "id": "agent_1", "name": "First instance" },
      "capturers": [
          { "device": "eth0", "src_port_range": "", "dst_port_range": "",
            "packets_total": 1284321, "packets_rtp": 1240005,
            "packets_sip": 21345, "packets_truncated": 0,
            "packets_dropped_hw": 0, "packets_erroneous": 0, "mbuf_alloc_failed": 0 }
      ],
      "hep": { "device": "", "packets_total": 0, "packets_rtp": 0,
               "packets_sip": 0, "packets_truncated": 0 },
      "decoder_pool": { "workers": [], "packets_received": 0, "packets_distributed": 0 },
      "server_time": "2026-05-26 10:15:00.123",
      "pvqa_instance_counter": 4,
      "pvqa_processed_seconds": 18432,
      "active_decoder_counter": 12,
      "active_audio_decoder_counter": 8,
      "total_decoder_counter":  9871,
      "sip_call_counter": 37,
      "resip_message_counter": 1840,
      "resip_sip_message_counter": 920,
      "mem_allocated_bytes": 268435456,
      "mem_heap_size": 314572800,
      "mem_pageheap_free_bytes": 8388608,
      "mem_alloc_count": 4821334,
      "mem_free_count": 4802901,
      "mem_allocs_per_sec": 1250.0,
      "mem_frees_per_sec": 1243.5,
      "cpu_user_seconds": 1832.4,
      "cpu_system_seconds": 412.7,
      "cpu_usage_percent": 23.5,
      "uptime":  86342,
      "version": "Server v1.8.16 , build number 14302"
  },

  "live": {
      "active_streams":   42,
      "session_started":  1287,
      "session_finished": 1245
  },

  "historical": {
      "good_mos_threshold": 3.6,
      "1h":  { "stream_count": 120,  "good_sevana_count": 110,  "good_network_count": 115,  "with_sevana_mos":  95,
               "avg": { "sevana_mos": 4.10, "network_mos": 4.30, "rfactor": 0.08, "duration": 38.2 } },
      "24h": { "stream_count": 2880, "good_sevana_count": 2710, "good_network_count": 2790, "with_sevana_mos": 2310,
               "avg": { "sevana_mos": 4.00, "network_mos": 4.20, "rfactor": 0.10, "duration": 41.7 } }
  }
}
```

#### Field reference

| Path | Meaning |
| ---- | ------- |
| `core_available` | `false` until the first `instance_statistics` message has been received from `vq-core` (e.g. the bus is down or the probe has just started). When `false` the `core` object is empty. |
| `core.capturers[]` | One entry per capture device on `vq-core`. The packet counters (`packets_total`, `packets_rtp`, `packets_sip`, `packets_truncated`) are cumulative since the `vq-core` process started. The NIC-level capture-loss counters (`packets_dropped_hw` — dropped by NIC HW when RX queues are full, `packets_erroneous` — erroneous packets/ierrors, `mbuf_alloc_failed` — RX mbuf allocation failures) are populated only on the DPDK capture path and stay `0` on libpcap/HEP. |
| `core.hep` | Same shape as a `capturers[]` entry, populated when a HEP listener is configured on `vq-core`. |
| `core.active_decoder_counter` | Decoder slots currently busy in `vq-core`. |
| `core.active_audio_decoder_counter` | Audio decoder slots currently busy in `vq-core` (subset of `active_decoder_counter`). |
| `core.total_decoder_counter` | Decoder slots used in total since the `vq-core` process started. Resets when `vq-core` restarts. |
| `core.pvqa_instance_counter` | Number of PVQA analyser instances currently running in `vq-core`. Present only when `vq-core` is built with PVQA support. |
| `core.pvqa_processed_seconds` | Total seconds of audio decoded and fed to PVQA since `vq-core` started. |
| `core.sip_call_counter` | Live `SipManager` Call objects in `vq-core` right now. A value that keeps climbing while decoders stay flat flags Call objects that are never released (e.g. calls with no BYE). |
| `core.resip_message_counter` / `core.resip_sip_message_counter` | Live reSIProcate object counts (leak indicators); the second is the SIP-specific subset. |
| `core.mem_allocated_bytes` / `core.mem_heap_size` / `core.mem_pageheap_free_bytes` | tcmalloc memory figures in bytes (live usage / total mapped / free-but-retained). All `0` when `vq-core` is not built against tcmalloc. |
| `core.mem_alloc_count` / `core.mem_free_count` | Cumulative tcmalloc allocation / free call counts since `vq-core` started; a widening gap indicates live objects (and possible leaks). Both `0` unless `vq-core` is built against tcmalloc **and** running with allocation tracking (`track-allocations`) enabled. |
| `core.mem_allocs_per_sec` / `core.mem_frees_per_sec` | Allocator load: tcmalloc allocation / free rate over the last sampling interval. Same gating as `mem_alloc_count` — `0` unless `track-allocations` is enabled. |
| `core.cpu_user_seconds` / `core.cpu_system_seconds` | Cumulative CPU time (user / kernel) consumed by the `vq-core` process, in seconds. |
| `core.cpu_usage_percent` | `vq-core` CPU utilisation over the last sampling interval (100% = one fully-busy core). |
| `core.uptime` | Seconds since `vq-core` started. |
| `live.active_streams` | Streams currently held in `vq-db`'s in-memory map (i.e. seen `stream_start` but no `stream_finish` yet). |
| `live.session_started` / `session_finished` | Streams observed by **`vq-db`** since `vq-db` itself started. Resets when `vq-db` restarts; not necessarily equal to `core.total_decoder_counter` (different reset point and different observer). |
| `historical.good_mos_threshold` | The configured threshold applied to **both** `good_sevana_count` and `good_network_count` (see `dashboard.good-mos-threshold` in the YAML — default `3.6`). Echoed so clients can label charts without re-reading config. |
| `historical.1h` / `24h` | Aggregates over the matching trailing window from `rtpmon_statistics`. `stream_count` is the row count; `good_sevana_count` is rows with `sevana_mos >= good_mos_threshold`; `good_network_count` is rows with `network_mos >= good_mos_threshold`; `with_sevana_mos` is rows with a non-null `sevana_mos` (i.e. PVQA actually ran). `avg.duration` is in seconds. The two `good_*` counts can differ — Sevana MOS reflects measured audio quality from PVQA, while Network MOS is the G.107 E-model estimate from transport metrics. |

#### Configuration

```yaml
dashboard:
  port: 9126
  good-mos-threshold: 3.6   # streams at or above this MOS count as "good"
```

## Call recording

`GET /call_audio?call_id=<Call-ID>[&layout=stereo]` returns the call as one WAV: the stored audio of every RTP stream of the call (`rtpmon_audio`, so only streams vq-core decoded and published audio for), each laid on the call's timeline by its capture timestamps, and mixed.

| Parameter | Notes |
| --------- | ----- |
| `call_id` | required; the SIP Call-ID, as in `/sip_calls` |
| `layout`  | `mono` (default): all streams summed. `stereo`: the stream that starts first on the left channel, the second on the right, further ones alternating |

16-bit PCM at 16 kHz when the stored audio is at a multiple of it (vq-core stores 48 kHz), otherwise at the lowest stored rate. Served with HTTP range support, so a player can seek. `404` when no stream of the call has audio; `413` for a call longer than 4 hours. For a call in progress it holds what has arrived so far. A stretch a stream has no audio for (a gap of more than 0.3 s between its stored pieces) is silence. The streams are aligned by vq-core's capture clock, to within the few tens of milliseconds its decoder runs behind the wire; it is what a recorder at the probe would have heard, not what either party heard.

The dashboard's call page plays it in a "Call recording" card (with downloads, mono and stereo) whenever a stream of the call has audio; the per-stream Play buttons remain.

## Transcripts

vq-db can turn the stored audio of a stream into text. It does not run a speech model itself: it sends the audio to an external speech-to-text service through the OpenAI-compatible `POST /v1/audio/transcriptions` (multipart `file`, `response_format`, optional `model` / `language`, optional bearer key). Providers that serve it:

| Provider | `url` | `model` | Notes |
| -------- | ----- | ------- | ----- |
| vq-transcribe (self-hosted NVIDIA Parakeet; repo `sevana_ou/vq-transcribe`) | `http://127.0.0.1:9000/v1/audio/transcriptions` | ignored | audio stays on your hosts; timed lines |
| OpenAI | `https://api.openai.com/v1/audio/transcriptions` | `whisper-1`, `gpt-4o-transcribe`, `gpt-4o-mini-transcribe` | `api-key` required; `whisper-1` gives timed lines, the gpt-4o models one line per piece (they refuse `verbose_json`, vq-db falls back to `json`) |
| Groq | `https://api.groq.com/openai/v1/audio/transcriptions` | `whisper-large-v3-turbo` | `api-key` required |
| NVIDIA Parakeet NIM | the container's `/v1/audio/transcriptions` | | |

**Off by default**: nothing leaves vq-db unless the transcriber is enabled. Sending audio to an external provider sends call content out of your network.

```yaml
transcriber:
    enabled:      false
    url:          http://127.0.0.1:9000/v1/audio/transcriptions
    model:        nvidia/parakeet-tdt-0.6b-v3   # sent as `model`; empty = not sent
    language:     ''       # sent as `language`; empty = the service's default
    api-key:      ''       # sent as "Authorization: Bearer ..."
    timeout:      300s     # one request
    min-duration: 1s       # less audio is not sent (stored as skipped)
    max-duration: 2h       # nor more
    chunk:        300s     # longer audio goes in pieces of about this, cut at a quiet moment
    ui-settings:  true     # false: the admin panel shows these settings read-only
```

**Which calls are transcribed** is the admin panel's transcription filter (see [Admin panel](#admin-panel)), a list of patterns that works like vq-core's track list: patterns are trimmed and lower-cased, and a call is transcribed when a pattern is part of its caller or callee SIP address or its Call-ID, as the stream's final report carries them. An empty list, the default, transcribes no call; the pattern `*` transcribes every call, with or without SIP. The filter is stored in `rtpmon_property` (`transcriber.patterns`). An admin's Transcribe button on the stream and call pages transcribes a stream whatever the filter.

The service settings (`enabled`, `url`, `model`, `language`, `api-key`) can also be set in the admin panel. Settings saved there are stored in the database (`rtpmon_property` row `transcriber.settings`, the API key in clear text) and replace the config file's block, also after a restart, until "Use the config file's settings" is pressed. The page never shows the stored key, only its last four characters. A URL with another host than the key was entered for drops the key, and "Test the service" sends a one-second test tone. `transcriber.ui-settings: false` makes these settings read-only in the panel.

Only streams with audio in `rtpmon_audio` can be transcribed, that is the streams vq-core decoded and published audio for (`server.publish-audio`, see the AGENTS.md "Decoded audio" note). A stream of a selected call is transcribed once, about 5 s after its final report is stored, from all its stored chunks laid on its timeline and converted to 16 kHz mono WAV; a call in progress has no transcript yet. One request runs at a time. Digital silence is not sent (`silent`). While the service is unreachable or answers 5xx / 429 a stream is retried five times over about 8 minutes, then stored as `error`; an admin's Transcribe button sends it again. vq-db asks for `verbose_json` (timed segments) and falls back to `json` for good when the service refuses it; without timestamps a piece of audio is one segment. A stream finishing while 1024 streams wait is not queued (log line `transcriber queue full`).

Transcripts are stored in `rtpmon_transcripts`, one row per stream, and deleted with the stream (`records-lifetime`, `records-limit`). `audio-lifetime` does not remove them.

The dashboard shows a "Transcript" card on the stream page, and on the SIP call page all parties' lines on the call's timeline, each party a letter (A, B, …) with its sender address. For a logged-in admin both pages have a Transcribe button while the transcriber is on and the stream has audio. The card updates itself while a stream is queued.

### `GET /transcript` — a stream's transcript

| Parameter | Required | Description |
| --------- | -------- | ----------- |
| `link_id` | yes      | The stream id (`stream_id` in `/stats`). |

```json
{
  "instance":  { "id": "agent_1", "name": "First instance" },
  "stream_id": "5f0c…",
  "enabled":   true,
  "has_audio": true,
  "queued":    false,
  "transcript": {
    "stream_id": "5f0c…", "source": "10.0.0.1:4000", "destination": "10.0.0.2:5000",
    "status": "done", "created_ms": 1764770000000, "start_ms": 1764769940000, "duration_ms": 58000,
    "language": "", "model": "nvidia/parakeet-tdt-0.6b-v3", "error": "",
    "text": "Hello, this is Alice. …",
    "segments": [ { "start_ms": 320, "end_ms": 2480, "text": "Hello, this is Alice." } ]
  }
}
```

`enabled` is whether streams are transcribed now. `transcript` is `null` until the stream is transcribed. `status`: `done` (`text` may be empty when no speech was recognised), `silent`, `skipped` (`error` says why), `error` (`error` holds the service's answer). `start_ms` is the capture time (UNIX ms) the audio starts at; segment times are ms from it. `422` without `link_id`.

## Admin panel

The dashboard's admin panel, `/ui/admin/`, holds what changes the monitoring: **Transcription service** (where audio is sent, see [Transcripts](#transcripts)), **Transcription filter** (which calls are transcribed), vq-core's **Track list** (which calls are decoded) and the **[Webhooks](#webhooks)** (where call and stream events are POSTed). It is guarded by one password, `dashboard.admin-password`: the output of `vq-db --hash-password` (PBKDF2-SHA256), or the password in clear text. Without it the panel is read-only. A fresh `install.sh` sets a random password and leaves it in `etc/admin-password.txt`.

- **Login** (`/ui/admin/login`) sets an HttpOnly, SameSite=Lax cookie, Secure over HTTPS (also behind a proxy sending `X-Forwarded-Proto: https`). It lasts the browser session (at most 12 hours), or 30 days with "Remember me for 30 days". The cookie carries only an expiry and an HMAC. Its key is a secret stored in `rtpmon_property` (`dashboard.session-secret`) combined with the password, so logins survive restarts and changing the password ends them all.
- **Lockout:** five wrong passwords from one address lock that address out for 15 minutes.
- **Forms** refuse cross-site posts.
- **Old addresses** `/ui/track`, `/ui/transcriber` and `/ui/login` redirect into the panel.
- **JSON API:** the track-list changes, `GET /track/add`, `/track/remove` and `/track/replace`, need an admin too: the dashboard's session cookie, or `Authorization: Bearer <admin password>` for scripts, with the same lockout. Without a configured password they answer `401`. `GET /track` stays open.

The rest of the dashboard has no login. Serve it over HTTPS (reverse proxy), so the password and the cookie are not sent in clear text.

## Voice-agent and synthetic-speech estimates

Two estimates come ready-made from vq-core and are stored, returned and shown as they are; vq-db computes neither. **Both are unvalidated cues for trends, alarms and triage, not verdicts on a single call.** Design and limits: `TURN_TAKING.md`, and vq-core's `docs/synthetic-speech/README.md`.

**Turn taking** (vq-core `TurnTaking` events, `server.turn-taking.enabled` in vq-core): during a SIP call, how each party replies to the other and how likely it is an automated voice agent. vq-db keeps the latest result per call in `rtpmon_turn_taking` (a running call's at most every 5 s, the final one always) and returns it as `turn_taking` in every `/sip_calls` row and in `/sip_call`; `null` when the call has none. For a verdict by Call-ID while the call runs, see [`GET /agent_detection`](AGENT_DETECTION_INTEGRATION.md).

```json
"turn_taking": {
  "timestamp": 1700000154325,          // capture time of the evaluation, ms
  "final": true,                        // false while the call runs
  "parties": [                          // two: one per direction
    {
      "stream_id": "b291868b-…",       // the stream this party sends; all zeros for a network-only stream
      "source": "10.0.0.2:5000", "destination": "10.0.0.1:4000", "ssrc": 8738,   // the same stream; "" when never seen
      "has_score": true,
      "score": 0.92,                    // 0 = person .. 1 = automated agent
      "turns": 12,                      // replies by this party
      "speech_ms": 51430,
      "reply_gap_median_ms": 1507, "reply_gap_iqr_ms": 340,
      "fast_reply_share": 0, "overlap_share": 0,
      "backchannels": 0, "barge_in_stop_ms": 222,
      "not_analysable": ""              // or "continuous audio", "music", "no speech"
    },
    { … }
  ]
}
```

The dashboard shows a `🤖 Agent 0.92` chip in the SIP calls list when a party scores 0.7 or more. On the call page the figures are columns of the RTP streams table, each party's on the row of the stream it sends (matched by `stream_id`, or by the addresses for a network-only stream), beside a Play button for streams with stored audio.

**Synthetic speech score** (PVQA, per decoded stream; needs the `Synthetic Speech` section in vq-core's PVQA config): `/stats` rows (active and finished), `/streamhistory` and `/report` carry

| Field                | Notes                                                                                   |
| -------------------- | --------------------------------------------------------------------------------------- |
| `synthetic_score`    | 0..1, likelihood that the stream's speech is synthetic; `null` until it holds about 20 s of speech, and when vq-core did not run the analysis |
| `synthetic_speech_s` | seconds of speech the score rests on; `null` when vq-core did not run the analysis      |
| `synthetic_provisional_score` | an early value of the same score, from about 10 s of speech, clearly less reliable; set only while `synthetic_score` is `null`, and only when vq-core's PVQA config asks for it (`ProvisionalSpeechS`) |

stored in the `synthetic_score` / `synthetic_speech_s` / `synthetic_provisional` columns of `rtpmon_intervals` and `rtpmon_statistics`. The dashboard shows the score on the stream page and in the call page's stream table, as a `🤖` chip from 0.5; a provisional value is shown as `~0.31`, muted, never as a `🤖` chip.

**Timeline per stream.** Both estimates are running values ("so far"), and every interval report keeps the values of its moment, so a stream's history shows how they developed. The synthetic score is the interval row's own; the turn-taking figures of the party **sending** the stream (matched by its `stream_id`; a network-only stream with an all-zero id gets none) are the latest vq-core had sent when the interval report was written, taken from every `TurnTaking` event (not only the ones kept in `rtpmon_turn_taking`), stored in the `agent_score` / `agent_turns` columns of `rtpmon_intervals` and `rtpmon_statistics`. `/streamhistory` chunks and `/report` carry

| Field         | Notes |
| ------------- | ----- |
| `agent_score` | 0..1, the sender's turn-taking score at that moment; `null` while the party has too few turns, and when there was no estimate yet |
| `agent_turns` | the sender's replies counted so far; `null` when there was no estimate yet |
| `agent_class` | `agent` (score >= 0.7), `human` (<= 0.3), `uncertain`, `unknown` (turns but no score yet), or `null` (no estimate) — the same labels as `/agent_detection` |

Interval rows written by earlier builds have both columns `null`. The stream page draws the two scores as a chart over the stream's time and lists them per chunk in the chunk table.

### `GET /agent_detection` — human / voice-agent verdict by Call-ID

`GET /agent_detection?call_id=<Call-ID>[&wait=<s>][&min_turns=<n>][&party_ip=<ip[:port]>][&format=json|text]`: the turn-taking verdict of one SIP call (`agent` / `human` / `uncertain` / `unknown`, or `error` for a Call-ID no call is known by or a bad parameter), live while the call runs, optionally waiting (at most 60 s) for a clear one. The JSON answer also gives each party's synthetic speech (voice) score, which takes no part in the verdict. Parameters, response, errors and an Asterisk dialplan: [`AGENT_DETECTION_INTEGRATION.md`](AGENT_DETECTION_INTEGRATION.md).

## Webhooks

vq-db can POST call and stream events to HTTP endpoints, for systems that work with REST hooks rather than the ZeroMQ bus. Each **subscription** has a URL, the **event types** it wants (usually only a few), and a **call filter**. Subscriptions are managed on the admin panel's **Webhooks** page (`/ui/admin/webhooks`), or listed in the config file:

```yaml
dashboard:
  public-url: https://vq.example.com      # optional: payloads then link to the stream / call pages
webhooks:
  ui-settings: true                       # false: the admin panel shows this list read-only
  queue:       2000                       # events queued per subscription (default 2000)
  timeout:     10s                        # one request (default 10 s)
  subscriptions:
    - name:          crm
      url:           https://crm.example.com/hooks/vq
      events:        [call.started, call.ended, call.agent_detection]
      filter:        ["sip:support@", "1001"]   # empty or "*": every call
      secret:        s3cret               # optional: signs each request
      authorization: Bearer abc           # optional: sent as the Authorization header
      min-score-change: 0                 # optional, call.agent_detection only (below)
      enabled:       true                 # default true
```

A list saved on the admin panel replaces the config file's (stored in `rtpmon_property` `webhooks.subscriptions`, secrets included) until "Use the config file's webhooks" is pressed there. The panel never shows a stored secret or Authorization header, and drops them when the URL moves to another host without new ones. Webhooks fire for every call vq-core reports, also those `database.store-sip-filter` keeps out of the database. These are independent of the [alarm](#alarms) `webhook:`, which keeps its own payload.

**Call filter.** The same rule as the track list and the transcription filter: a call's events are sent when a pattern (trimmed, case-insensitive) is part of its From or To SIP address or its Call-ID. `*` (also an empty filter) selects every call, and the streams that belong to no SIP call; any other pattern selects only streams of matching calls.

### Event types

| `type`                    | When                                                                  | Volume |
| ------------------------- | --------------------------------------------------------------------- | ------ |
| `call.started`            | A SIP call is established (vq-core `SipCallStart`).                   | one per call |
| `call.failed`             | A call attempt failed: rejected, canceled, timed out.                 | one per attempt |
| `call.ended`              | BYE, or the dialog timed out.                                         | one per call |
| `call.updated`            | re-INVITE / UPDATE.                                                   | few |
| `call.health`             | vq-core's call-level verdict (one-way audio, asymmetries, …).         | one or a few per call |
| `call.agent_detection`    | The turn-taking estimate of a party changed (score, turns, reply gaps, …), and the final estimate. | up to ~1 a second per call |
| `stream.started`          | An RTP stream started. Sent with the stream's first report (about 10 s later), once its SIP call is known. | one per stream |
| `stream.report`           | Every interval report (MOS, R-factor, loss, jitter, …).               | one every ~10 s per stream |
| `stream.quality`          | An interval's MOS fell below `dashboard.good-mos-threshold` (`state: "poor"`), or rose back to it + 0.1 (`"good"`). Sevana MOS when decoded, else network MOS. | on change |
| `stream.synthetic_speech` | The synthetic speech score, its provisional value or the speech it rests on changed, and the stream's last value. Streams vq-core analysed only. | up to one per report |
| `stream.ended`            | The stream's final report; `reason: "ghost"` when vq-db closed it (no end seen within `server.ghost-stream-timeout`, or vq-core restarted). | one per stream |

The human / voice-agent and synthetic-speech figures are unvalidated cues (see [Voice-agent and synthetic-speech estimates](#voice-agent-and-synthetic-speech-estimates)).

### Request

`POST <url>` with `Content-Type: application/json` and:

| Header           | Value |
| ---------------- | ----- |
| `X-VQ-Event`     | the event type |
| `X-VQ-Delivery`  | the event id (also `id` in the body; the same event sent to two subscriptions has the same id) |
| `X-VQ-Signature` | with a secret: `t=<unix seconds>,v1=<hex HMAC-SHA256(secret, "<t>.<raw body>")>` |
| `Authorization`  | the subscription's value, when set |
| `User-Agent`     | `vq-db/<version>` |

Verify the signature over the raw body, before parsing it, and reject old `t` values to stop replays:

```python
import hmac, hashlib
def verify(secret: bytes, header: str, body: bytes) -> bool:
    p = dict(kv.split("=", 1) for kv in header.split(","))
    mac = hmac.new(secret, p["t"].encode() + b"." + body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(mac, p["v1"])
```

An example receiver that prints each event and checks the signature and `seq`: `scripts/webhook_receiver.py` (Python standard library only: `python3 webhook_receiver.py --port 8080 --secret <secret>`).

Any `2xx` answer is success; anything else, a timeout or a redirect (not followed) is a failure. A failed event is retried after 1 s, 5 s, 30 s and 2 min, holding back the subscription's later events so they stay in order, and then dropped. Each subscription is delivered from its own queue, so a slow receiver delays only itself; when its queue is full, new events are dropped. Delivery is best effort: queued events are lost when vq-db stops. `seq` counts the events given to a subscription (from 1 at vq-db's start), so a gap shows what a receiver missed. The admin panel shows each subscription's delivered / failed / dropped counters and its last 50 attempts, and has a **Test** button that sends a `ping` event (`seq` 0).

### Body

```json
{
  "id": "4fb70c09-1866-41de-b147-1df39b6fad2b",
  "type": "call.agent_detection",
  "seq": 3,
  "time": "2026-12-04T12:26:11.324Z",
  "timestamp_ms": 1796387171324,
  "instance": { "id": "probe-1", "name": "Probe" },
  "subscription": "crm",
  "data": { … }
}
```

`time` / `timestamp_ms` is the event's own time (the SIP message, the end of the report's interval, the estimate). Every `data` has a **`sip`** object, `null` for a stream with no SIP call:

```json
"sip": { "call_id": "a84b4c76e66710@pc33.example.com",
         "from": "sip:+4930123456@carrier.example", "to": "sip:support@example.com",
         "from_user_agent": "Phone/1.0", "to_user_agent": "PBX/2.1" }
```

`from` / `to` are the AORs of the From and To headers of the call's INVITE (no display name or tag: vq-core does not publish them). The user agents are given in call events. A stream event of a call whose start vq-db never saw (it started before vq-db did and is not in the database) gives the stream report's two parties with `"direction_known": false`: then `from` / `to` are not known to be in that order. With `dashboard.public-url` set, `data.links` holds `stream` and/or `call`: the dashboard pages.

Stream events also carry **`stream`**: `{ "link_id", "src_ip", "src_port", "dst_ip", "dst_port", "ssrc" }` (`link_id` is the `/streamhistory` and `/audio` id).

| `type` | `data` fields besides `sip` (and `stream`) |
| ------ | ------------------------------------------ |
| `call.started` | `timestamp_ms`, `invite_timestamp_ms`, `post_dial_delay_ms`, `setup_code`, `from_codecs`, `to_codecs` |
| `call.failed`  | `timestamp_ms`, `invite_timestamp_ms`, `reason` (`rejected` / `canceled` / `timeout` / `unknown`), `response_code`, `reason_phrase` |
| `call.ended`   | `timestamp_ms`, `duration_ms`, `has_bye` (false: timed out), `bye_direction` (`caller_to_callee` / `callee_to_caller` / `unknown`), `response_codes` |
| `call.updated` | `timestamp_ms`, `is_request`, `direction`, `updated_peer` `{aor, user_agent, codecs}` |
| `call.health`  | `timestamp_ms`, `stream_count`, `healthy`, `warnings` `[{code, tag, explanation, stream_ids}]` (as in `/sip_call`) |
| `call.agent_detection` | `timestamp_ms`, `final`, `parties` (below) |
| `stream.started` | `timestamp_ms` (when vq-core detected the stream) |
| `stream.report` / `stream.ended` | the report's figures, named as in `/stats`: `start_ms`, `end_ms`, `duration` (ms), `codec`, `sevana_mos`, `network_mos` (`null` when not measured), `sevana_rfactor`, `jitter`, `rtt_delay`, `rtp_packet_counter`, `lost_packet_counter`, `illegal_packet_counter`, `packet_loss_percent`, `duration_audio`, `dtx_sid` / `dtx_count` / `dtx_total`, `silence_ratio`, `synthetic_score`, `synthetic_speech_s`, `synthetic_provisional_score`; `stream.report` adds `interval_start_ms` (the report's interval is `interval_start_ms`..`end_ms`), `stream.ended` adds `reason` (`final` / `ghost`) |
| `stream.quality` | `state` (`poor` / `good`), `mos`, `mos_source` (`sevana_mos` / `network_mos`), `threshold`, `metrics` (as `stream.report`) |
| `stream.synthetic_speech` | `final`, `synthetic_score` (`null` until about 20 s of speech), `synthetic_speech_s`, `synthetic_provisional_score` (when vq-core sends one), `previous_score` |

`call.agent_detection` parties: each party's turn-taking figures (as `turn_taking.parties` in `/sip_call`), plus `score` (`null` while `has_score` is false), `previous_score` (the party's score in the previous event, `null` when none) and `class`: `agent` (score ≥ 0.7), `human` (≤ 0.3), `uncertain` between, `unknown` without a score.

**`min_score_change`** (`min-score-change` in the config file): with 0, the default, `call.agent_detection` is sent on every change of the estimate. Set to e.g. `0.05`, it is sent to that subscription only when a party's score moved at least that much since the last event sent to it, or a score appeared or went away; the final estimate is always sent.

## Alarms

vq-db evaluates threshold alarms over the data it stores and notifies a shell command and/or a webhook when a rule enters or leaves the alarm state. Rules are configured in the YAML (there is no API to change them), evaluated every 10 seconds from the database, so they survive restarts and cover every vq-core feeding this vq-db.

```yaml
alarm:
  - name:        low-network-mos        # shown on the dashboard and in notifications
    counter:     network_mos            # what to measure (table below)
    limit:       3.6
    interval:    15m                    # window the counter is measured over (default 15m)
    op:          below                  # optional: below | above (default per counter)
    min-samples: 5                      # optional: fewer samples in the window = no verdict (default 1)
    filter:      'sip_dst ~ "@carrier-a"'   # optional: dashboard filter language (streams or SIP calls)
    command:     /opt/alarms/notify.sh $network_mos $limit
    webhook:     https://hooks.example.com/vq
    on-clear:    true                   # optional: also run the command when the alarm clears
  - name:        one-way-calls
    counter:     call_health
    code:        one_way_audio          # call_health only: count this warning only (default: any)
    limit:       10                     # percent of the window's calls
    interval:    1h
    webhook:     https://hooks.example.com/vq
  - name:        voice-agents
    counter:     agent_calls
    score:       0.7                    # agent_calls / synthetic_streams only: count from this score (defaults 0.7 / 0.5)
    limit:       20                     # percent of the window's scored calls
    interval:    1h
    min-samples: 10
    webhook:     https://hooks.example.com/vq
```

`name`, `counter`, `limit`, `interval` and `command` are the keys the C++ vq-db documented; existing configurations keep working. A rule needs a `limit` and at least one of `command` / `webhook`; an invalid rule is logged and skipped.

| `counter`         | Measured over                       | Value                                                         | Default `op` | `filter` |
| ----------------- | ----------------------------------- | ------------------------------------------------------------- | ------------ | -------- |
| `network_mos`     | finished streams in the window      | average network MOS                                           | below        | streams  |
| `sevana_mos`      | streams PVQA analysed               | average Sevana MOS                                            | below        | streams  |
| `r_factor`        | streams PVQA analysed               | average Sevana R-factor                                       | below        | streams  |
| `packet_loss`     | finished streams                    | lost / expected packets, %                                    | above        | streams  |
| `jitter`          | finished streams                    | average jitter, ms                                            | above        | streams  |
| `duration`        | finished streams                    | average stream duration, s                                    | below        | streams  |
| `silent_streams`  | streams PVQA analysed               | % carrying only silence (the dashboard's 🔇 rule)             | above        | streams  |
| `call_health`     | calls vq-core judged in the window  | % with a call-health warning (or with `code`)                 | above        | SIP calls |
| `failed_calls`    | calls set up or failed in the window| % that failed                                                 | above        | SIP calls |
| `agent_calls`     | calls with a turn-taking score in the window | % in which a party scores `score` or more as a voice agent (default 0.7) | above | SIP calls |
| `synthetic_streams` | finished streams with a synthetic speech score | % scoring `score` or more (default 0.5)             | above        | streams  |
| `capture_drops`   | vq-core's capture                   | packets dropped in the window (hardware/kernel + DPDK buffers) | above       | —        |
| `free_disk_space` | the database's filesystem           | free share, 0..1                                              | below        | —        |

Stream filters use the `/stats` grammar, SIP calls filters the `/sip_calls` one (`caller`, `callee`, `status`, …).

**States.** A rule is *raised* when its value crosses the limit, notified again (*repeat*) once per `interval` while it stays bad, and *cleared* when it recovers. A window with fewer than `min-samples` samples keeps the current state (no traffic is not evidence either way); the dashboard shows it as *No data*.

**Command.** Runs through `/bin/sh -c`, one at a time, with a 1 minute timeout, for raised and repeated events (and cleared ones with `on-clear: true`). The placeholders `$r_factor`, `$sevana_mos`, `$network_mos`, `$packet_loss`, `$jitter`, `$duration`, `$limit` and `$free_disk_space` are replaced by numbers (the window's averages under the rule's filter); a leading `~` is the home directory. Everything else comes as environment variables, never pasted into the command line: `VQ_ALARM_NAME`, `VQ_ALARM_STATE` (`alarm` / `repeat` / `cleared`), `VQ_ALARM_COUNTER`, `VQ_ALARM_VALUE`, `VQ_ALARM_OP`, `VQ_ALARM_LIMIT`, `VQ_ALARM_UNIT`, `VQ_ALARM_SAMPLES`, `VQ_ALARM_WINDOW_S`, `VQ_ALARM_FILTER`, `VQ_ALARM_CODE`, `VQ_ALARM_TIME` (RFC 3339), `VQ_INSTANCE_ID`, `VQ_INSTANCE_NAME`, and the window's KPIs `VQ_STREAMS`, `VQ_R_FACTOR`, `VQ_SEVANA_MOS`, `VQ_NETWORK_MOS`, `VQ_PACKET_LOSS`, `VQ_JITTER`, `VQ_DURATION`, `VQ_FREE_DISK_SPACE`.

**Webhook.** A `POST` with `Content-Type: application/json` for raised, repeated and cleared events, retried once after 5 s on a network error or a non-2xx answer:

```json
{
  "alarm": "low-network-mos", "state": "alarm", "counter": "network_mos",
  "op": "below", "limit": 3.6, "unit": "MOS", "value": 2.91, "samples": 12,
  "window_s": 900, "filter": "sip_dst ~ \"@carrier-a\"", "code": "",
  "time": "2026-10-09T14:25:48Z", "timestamp_ms": 1791555948000,
  "instance": { "id": "agent_1", "name": "First instance" },
  "kpis": { "streams": 12, "sevana_streams": 0, "r_factor": 0, "sevana_mos": 0,
            "network_mos": 2.91, "packet_loss": 6.2, "jitter": 31.5, "duration": 64.0 }
}
```

### `GET /alarms` — alarm rules and recent state changes

| Parameter | Type | Default | Description |
| --------- | ---- | ------- | ----------- |
| `limit`   | int  | `50`    | Number of recent events (1–1000). |

```json
{
  "instance": { "id": "agent_1", "name": "First instance" },
  "configured": true,
  "rules": [
    { "name": "low-network-mos", "counter": "network_mos", "op": "below", "limit": 3.6, "unit": "MOS",
      "window_s": 900, "min_samples": 5, "filter": "sip_dst ~ \"@carrier-a\"", "code": "",
      "notify": { "command": true, "webhook": true, "on_clear": true },
      "state": "alarm", "value": 2.91, "samples": 12, "measured": true,
      "last_check_ms": 1791555958000, "last_change_ms": 1791555948000, "error": "" }
  ],
  "events": [
    { "name": "low-network-mos", "kind": "alarm", "counter": "network_mos", "op": "below",
      "value": 2.91, "limit": 3.6, "samples": 12, "timestamp_ms": 1791555948000 }
  ]
}
```

`state` is `alarm`, `ok`, `no data` (too few samples in the window) or `pending` (not checked yet). Rules never include the command line or the webhook URL, which may carry tokens; `notify` only says which are configured. Events are kept for `database.records-lifetime`. The dashboard's **Alarms** page shows the same data.

## Data retention

The data returned by the listing and detail endpoints (`/stats` finished list, `/streamhistory`, `/report`, and the SIP endpoints) is not kept forever. A background sweep (hourly) expires old data according to two independent lifetimes configured in the YAML; both default to `0`, which means **keep forever** (no sweeping). Durations accept a unit suffix — `7d`, `12h`, `30m`, `10200ms`, or a bare number (seconds).

```yaml
database:
  records-lifetime: 30d   # stream records (and SIP events); 0 = keep forever
  audio-lifetime: 7d      # decoded-audio rows; 0 = keep forever
```

- **`database.records-lifetime`** — bounds how long a stream stays queryable. A stream is expired as a **whole unit**: the parent stream row together with all of its interval / statistics / audio children are removed once the stream has no row newer than the cutoff *and* the stream itself is old. "Old" means it has only already-expired report rows, **or** it was opened before the cutoff. The second condition is what ages out a stream that never produced a report (opened on `stream_start` but seen with no interval/final) — it expires by its open time rather than lingering indefinitely. An in-flight stream (any recent row, or opened within the lifetime) is never deleted out from under the ingest pipeline.

  SIP events (`/sip_calls`, `/sip_call`, `/sip_events`) are not tied to a stream, so they are pruned independently by their own event timestamp under the same `records-lifetime`.

- **`database.audio-lifetime`** — bounds how long decoded-audio rows are retained, independently of the record lifetime. Once audio is swept, `decoded_filename` on a stream may reference data that is no longer present. Transcripts stay: they go with the stream record.

- **`database.compact`** (default `true`, SQLite files only) — gives the space of swept rows back to the filesystem. Without it an SQLite file never shrinks: deleted rows only free pages inside the file for later reuse. vq-db runs SQLite in incremental auto-vacuum mode, and each sweep ends by returning the freed pages, at most a minute per sweep (log line `cleanup compact`). Each write transaction is sized by time: it starts at 32 pages, grows to at most 8 MB while steps stay fast, shrinks when one takes over half a second, and pauses 200 ms before the next so ingest gets the lock. When even the smallest step takes 3 s or longer, the freelist is too fragmented for this: the sweep stops and logs `gave_up`, and a full `VACUUM` with vq-db stopped (`sqlite3 <db> VACUUM`) is the remedy. Expired audio is likewise deleted 25 chunks per statement. A database created before this setting existed is converted once at startup with a full `VACUUM`. It rewrites the live data under an exclusive lock, so ingest starts only when it finishes (log lines `compacting database` / `database compacted`). It is skipped, with a warning, when the disk lacks room for it: about twice the live data next to the database plus 64 MB. A skipped conversion is retried at the next start. `false` turns off both the conversion and the sweeps' compaction.

Clients that need long-term history should export it (the CSV download on `/stats`) before it ages out, or run with the lifetimes set to `0`.

## Search engines

The dashboard and the API hold call data, so search engines are kept out of them. Only the public capabilities page, `/ui/about` (linked from the VQ mark at the top of the sidebar), may be indexed: a static page describing call-quality estimation, voice-agent detection and investigation, with a meta description, Open Graph tags and a schema.org `SoftwareApplication` JSON-LD block. It is the same for every visitor, crawler or not.

```yaml
dashboard:
  indexing:   about                    # about (default) | off
  public-url: https://vq.example.com   # optional: the about page's canonical address
```

- **`X-Robots-Tag: noindex, nofollow, noarchive`** on every answer: the dashboard pages, the JSON endpoints, audio, CSV, redirects and `404`s. Only `/ui/about` goes without it, and only with `indexing: about`. Dashboard pages also carry the same `<meta name="robots">`, for proxies that drop the header.
- **`GET /robots.txt`** (`text/plain`): with `about`, `Allow` for `/ui/about` and `/ui/static/` (the page's CSS and the VQ mark) and `Disallow: /` for the rest; with `off`, `Disallow: /` only. Under a reverse proxy it honours `X-Forwarded-Prefix`, but crawlers read `robots.txt` only at the host root, so behind a prefix the header is what counts.
- `indexing: off` makes the about page noindex too.

None of this is access control: crawlers may ignore it. Keep a dashboard that should not be public behind the reverse proxy's authentication.

## Static dashboard

If `dashboard.root` is configured in the YAML, any request that does not match one of the endpoints above and that resolves to an existing file under that directory is served as a static asset. A request for the root path (`/`) returns `index.html`. This is the mechanism the bundled web dashboard uses.

## Examples

```bash
# Ask for a single combined snapshot of active + finished streams (what the dashboard does).
curl 'http://localhost:9126/stats?show_active=true&show_finished=true'

# Page 2 of the database list, 25 rows per page, sorted by Sevana MOS ascending.
curl 'http://localhost:9126/stats?show_finished=true&db_filter=sevana_mos/asc/25/25'

# Last 24 hours of finished streams as CSV (with detector counters).
NOW=$(date +%s); YESTERDAY=$((NOW - 86400))
curl -OJ "http://localhost:9126/stats?download_db=true&show_detectors=true&db_start_timestamp=${YESTERDAY}&db_end_timestamp=${NOW}"

# Drill into one stream and one chunk.
SID="…stream_id from /stats…"
curl "http://localhost:9126/streamhistory?stream_id=${SID}"
curl "http://localhost:9126/report?stream_id=${SID}&timestamp=1716625984123"

# SIP call lifecycle (timestamps are Unix milliseconds here).
curl 'http://localhost:9126/sip_calls?limit=25'
curl 'http://localhost:9126/sip_call?call_id=9f6e%40pbx.example'
curl 'http://localhost:9126/sip_events?type=4'   # only failed-call events

# Human / voice-agent verdict of a call, waiting up to 20 s for a clear one.
curl 'http://localhost:9126/agent_detection?call_id=9f6e%40pbx.example&wait=20'
curl 'http://localhost:9126/agent_detection?call_id=9f6e%40pbx.example&party_ip=10.0.0.2&format=text'

# Navigate between a SIP call and its RTP streams via the shared Call-ID.
CID='9f6e@pbx.example'
curl "http://localhost:9126/sip_calls?call_id=${CID}"                                  # the call summary
curl "http://localhost:9126/stats?show_active=true&show_finished=true&sip_callid=${CID}" # its RTP streams

# Process metadata.
curl http://localhost:9126/server_stats
curl http://localhost:9126/instance_list
```

## Error responses

| HTTP code | When                                                                                                                                                                                        |
| --------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `200`     | Successful response, body is JSON (or CSV in download mode).                                                                                                                                |
| `404`     | Path does not match any handler and no static file exists.                                                                                                                                  |
| `501`     | The request method is not `GET`.                                                                                                                                                            |
| `503`     | An exception was thrown while processing — body is usually `{"error": "<message>"}`. Common cases: missing required parameter, unknown `stream_id`, database disabled when CSV export is requested. A few cases (e.g. the SIP endpoints when the database is disabled) return a plain-text body such as `Database is not active.`. |
