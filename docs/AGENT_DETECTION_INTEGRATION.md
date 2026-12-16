# Agent detection by Call-ID: `GET /agent_detection`

How a PBX or dialer asks vq-db, during a call, whether the other party sounds like a person or an automated voice agent, and branches on the answer. The figures come from vq-core's turn-taking estimate (`server.turn-taking.enabled` in vq-core; design and limits in [`TURN_TAKING.md`](TURN_TAKING.md)); vq-db only reduces them to a verdict. The rest of the REST API is in [`vq_db_api.md`](vq_db_api.md).

## Request

The turn-taking estimate of one SIP call, reduced to a verdict that a PBX can branch on, **live while the call runs**. It answers from an in-memory copy of vq-core's latest `TurnTaking` event (updated about once a second, unlike the stored copy's 5 s), then from `rtpmon_turn_taking` (finished calls, or after a vq-db restart). Like the rest of the read API it needs no authentication.

| Parameter   | Notes |
| ----------- | ----- |
| `call_id`   | required; the SIP Call-ID, exact match (URL-encode the `@`) |
| `wait`      | optional, seconds (decimals allowed, at most 60): hold the request until the verdict is `agent` or `human`, the estimate is final, the call ends or fails, or the time runs out; then answer what is known. Default 0: answer at once |
| `min_turns` | optional; a party with fewer turns than this counts as `unknown` (default 0: whenever vq-core gives a score) |
| `party_ip`  | optional; take the verdict from the party whose RTP **source** is this address: an IP (`10.0.0.2`, `2001:db8::2`) or `ip:port` (`[2001:db8::2]:5000` for IPv6). Without it, the highest-scoring party is taken, as the dashboard's 🤖 chip does. A `party_ip` that matches neither party of the call gives `error` (`unknown` while only one party is seen) |
| `format`    | `json` (default) or `text`: the bare class, no newline, `text/plain` |

`class` is `agent` (score ≥ 0.7), `human` (≤ 0.3), `uncertain` between, or `unknown`: no estimate yet, no score yet (`has_score` false, or the party's audio is `not_analysable`), or under `min_turns`. `unknown` always means "this call is known, its verdict is not measured yet".

`class` is `error` when the request cannot be answered, so that a wrong setup does not look like a call still being measured:

| Case | Status | JSON |
| --- | --- | --- |
| No call is known by `call_id`: no SIP event and no estimate of it is stored | `404` | the usual body with `class: "error"`, `call_state: "unknown"` and the reason in `error` |
| `party_ip` is given, both parties are known and neither sends from it | `404` | the usual body with `class: "error"` and the reason in `error` |
| A missing `call_id` or a bad parameter | `422` | `{"detail": "…"}` |
| The database fails | `503` | `{"detail": "…"}` |

With `format=text` the body is the bare word `error` in all four. vq-db learns of a call when it is **answered** (vq-core's call-start event), so a correct Call-ID also answers `error` while the call still rings; with `wait=` the request holds on until the call appears or the wait runs out. An `error` that lasts into the conversation is a wrong Call-ID (another SIP leg than the one vq-core captures) or a call vq-core does not see.

```json
{
  "instance":   { "id": "probe-1", "name": "Probe" },
  "call_id":    "a84b4c76e66710@pc33.example.com",
  "call_state": "running",          // unknown (no SIP event stored) | running | ended | failed
  "status":     "live",             // none (no estimate) | live | final
  "class":      "agent",
  "party":      1,                  // index in parties of the party the class comes from; null for none
  "score":      0.92,               // that party's score; null for none
  "turns":      6,                  // that party's turns; null for none
  "synthetic_score": 0.41,          // that party's voice score (below); null for none
  "error":      null,               // why class is "error"; null otherwise
  "min_turns":  0,
  "party_ip":   null,               // as given
  "timestamp":  1796387171324,      // capture time of the estimate, ms; null for none
  "age_ms":     800,                // now minus timestamp; null for none
  "parties":    [ { "stream_id": "…", "source": "10.0.0.2:5000", "destination": "10.0.0.1:4000",
                    "has_score": true, "score": 0.92, "class": "agent", "turns": 6,
                    "synthetic_score": 0.41, "synthetic_speech_s": 32.5, "synthetic_provisional_score": null, … } ]
}
```

`parties` holds both directions with the figures of `turn_taking.parties` plus each party's own `class` (not subject to `min_turns`).

**Voice score.** Each party also carries PVQA's synthetic speech score of its stream, a second and independent cue: `synthetic_score` (0-1, how much the voice sounds like TTS; `null` until the stream holds about 20 s of speech, or when vq-core does not run the analysis), `synthetic_speech_s` (the speech it rests on) and `synthetic_provisional_score` (the early, less reliable value from about 10 s of speech, `null` once the score exists). The top-level `synthetic_score` is that of the party the class comes from. Before vq-core's first turn-taking estimate of the call (`status: "none"`), `parties` lists the call's streams instead, with `has_score: false` and these voice figures, so the voice can be read from the first interval report on. These figures **take no part in `class`** and are not in the `format=text` answer: a caller may combine them by its own rule, e.g. act only when `class` is `agent` and `synthetic_score` is 0.6 or more. They come from the stream's stored reports, so during a call they are as old as its latest interval report (about 10 s), and after it they are the final ones. Below 0.4 reads as likely human, 0.6 or more as likely synthetic; many TTS voices score in between or lower, so a low score does not rule an agent out.

## Timing and limits

The score comes from conversation timing, so it needs several exchanges: roughly **20-40 s of dialogue** before it settles, and a monologue such as a voicemail greeting mostly stays `unknown`. It is an unvalidated cue, see [Voice-agent and synthetic-speech estimates](vq_db_api.md#voice-agent-and-synthetic-speech-estimates): route an `unknown` or `uncertain` call the safe way.

## Asterisk

A dialplan step, with the callee's RTP address as `party_ip`:

```
same => n,Set(VQ_CALLID=${CHANNEL(pjsip,call-id)})
same => n,Set(VQ_RTP=${CHANNEL(rtp,dest)})
same => n,Set(VQ_RESULT=${CURL(http://vq-db:9146/agent_detection?format=text&wait=20&min_turns=3&call_id=${URIENCODE(${VQ_CALLID})}&party_ip=${CUT(VQ_RTP,:,1)})})
same => n,GotoIf($["${VQ_RESULT}"="human"]?agent)
same => n,GotoIf($["${VQ_RESULT}"="agent"]?machine)
same => n,Goto(agent)                                ; uncertain / unknown / error
```

`CHANNEL(rtp,dest)` is the remote RTP address Asterisk sends to (`ip:port`); `CUT` (which takes a variable name) keeps the IPv4 address, since the remote's port may differ from the one it sends from. For IPv6, pass `${URIENCODE(${VQ_RTP})}` whole instead. The Call-ID must be that of the SIP leg vq-core captures. The channel waits silently in `CURL()` until the answer comes.

### Reading the JSON answer

Without `format=text` the answer is the JSON above, and `JSON_DECODE()` (module `func_json`) reads it. This is the way to the voice score and the error reason, which the text answer does not carry:

```
same => n,Set(VQ_JSON=${CURL(http://vq-db:9146/agent_detection?wait=20&min_turns=3&call_id=${URIENCODE(${VQ_CALLID})}&party_ip=${CUT(VQ_RTP,:,1)})})
same => n,Set(VQ_CLASS=${JSON_DECODE(VQ_JSON,class)})
same => n,Set(VQ_VOICE=${JSON_DECODE(VQ_JSON,synthetic_score)})
same => n,Set(VQ_ERROR=${JSON_DECODE(VQ_JSON,error)})
same => n,GotoIf($["${VQ_CLASS}" = "agent" & "${VQ_VOICE}" != "" & 0${VQ_VOICE} >= 0.6]?machine)
same => n,Goto(agent)                                ; anything else
```

This example treats the call as a machine only when the timing says `agent` **and** the voice scores 0.6 or more, which is stricter than the text example above; many TTS voices score lower, so drop the voice condition to act on timing alone.

- `JSON_DECODE` takes the **name** of the variable (`VQ_JSON`, not `${VQ_JSON}`). `core show function JSON_DECODE` tells whether an Asterisk has it; one that does not stays on `format=text`.
- A JSON `null` and a missing key both read as an empty string, so test for empty before comparing a number: the voice score is `null` for the first 20 s of a party's speech. Numbers arrive in full precision (`0.69999999999999996` for 0.7), fine for `>=` but not for string equality.
- A nested value is a dotted path, array items by index: `${JSON_DECODE(VQ_JSON,parties.0.synthetic_score)}`, `parties.1.synthetic_provisional_score`; `${JSON_DECODE(VQ_JSON,parties,,c)}` is the number of parties. The third argument changes the separator.
- `CURL()` returns the body of a 404 too, so `class` is `error` and `error` holds the reason for an unknown Call-ID. When vq-db cannot be reached `VQ_JSON` is empty and so is every field.
- The answer is about 1.2 KB for a two-party call, within Asterisk's variable size.

Checked on Asterisk 20.6 against vq-db 2.8.8: finished and running calls, an unknown Call-ID, `null` fields and the nested paths. The early voice value is rough: on one human call a party's `synthetic_provisional_score` read 0.64 at 17-19 s of speech and its `synthetic_score` 0.33 at 23 s, so do not act on the provisional value alone.

## Implementation

- `backend-go/internal/api/agent_detection.go`: the handler (parameters, party choice, long poll, JSON / text answers).
- `backend-go/internal/state/turntaking.go`: the in-memory copy of the latest estimate per call, fed by `ingest.Pipeline` on every `TurnTaking` event; final estimates are kept 10 minutes, a running call's last estimate an hour, then the database answers.
- `partySynthetic` in the handler: the voice figures, from the stream's final report (`rtpmon_statistics`) or else its latest interval report (`rtpmon_intervals`), by `link_id`.
- `model.TurnTakingParty.Class()`: the class thresholds, shared with the webhooks' `call.agent_detection` and the dashboard's 🤖 chip.
