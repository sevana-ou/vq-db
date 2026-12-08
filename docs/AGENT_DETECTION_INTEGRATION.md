# Agent detection by Call-ID: `GET /agent_detection`

How a PBX or dialer asks vq-db, during a call, whether the other party sounds like a person or an automated voice agent, and branches on the answer. The figures come from vq-core's turn-taking estimate (`server.turn-taking.enabled` in vq-core; design and limits in [`TURN_TAKING.md`](TURN_TAKING.md)); vq-db only reduces them to a verdict. The rest of the REST API is in [`vq_db_api.md`](vq_db_api.md).

## Request

The turn-taking estimate of one SIP call, reduced to a verdict that a PBX can branch on, **live while the call runs**. It answers from an in-memory copy of vq-core's latest `TurnTaking` event (updated about once a second, unlike the stored copy's 5 s), then from `rtpmon_turn_taking` (finished calls, or after a vq-db restart). Like the rest of the read API it needs no authentication.

| Parameter   | Notes |
| ----------- | ----- |
| `call_id`   | required; the SIP Call-ID, exact match (URL-encode the `@`) |
| `wait`      | optional, seconds (decimals allowed, at most 60): hold the request until the verdict is `agent` or `human`, the estimate is final, the call ends or fails, or the time runs out; then answer what is known. Default 0: answer at once |
| `min_turns` | optional; a party with fewer turns than this counts as `unknown` (default 0: whenever vq-core gives a score) |
| `party_ip`  | optional; take the verdict from the party whose RTP **source** is this address: an IP (`10.0.0.2`, `2001:db8::2`) or `ip:port` (`[2001:db8::2]:5000` for IPv6). Without it, the highest-scoring party is taken, as the dashboard's 🤖 chip does. A `party_ip` that matches no party gives `unknown` |
| `format`    | `json` (default) or `text`: the bare class, no newline, `text/plain` |

`class` is `agent` (score ≥ 0.7), `human` (≤ 0.3), `uncertain` between, or `unknown`: no estimate yet, no score yet (`has_score` false, or the party's audio is `not_analysable`), under `min_turns`, or no party at `party_ip`. An unknown Call-ID is not an error: it answers `200` with `call_state: "unknown"`, since the request may come before vq-core reported the call.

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
  "min_turns":  0,
  "party_ip":   null,               // as given
  "timestamp":  1796387171324,      // capture time of the estimate, ms; null for none
  "age_ms":     800,                // now minus timestamp; null for none
  "parties":    [ { "stream_id": "…", "source": "10.0.0.2:5000", "destination": "10.0.0.1:4000",
                    "has_score": true, "score": 0.92, "class": "agent", "turns": 6, … } ]
}
```

`parties` holds both directions with the figures of `turn_taking.parties` plus each party's own `class` (not subject to `min_turns`). Errors: `422` for a missing `call_id` or a bad parameter, `503` when the database fails. With `format=text` the body is then `unknown` (with the same status), so a dialplan falls through to its default branch.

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
same => n,Goto(agent)                                ; uncertain / unknown
```

`CHANNEL(rtp,dest)` is the remote RTP address Asterisk sends to (`ip:port`); `CUT` (which takes a variable name) keeps the IPv4 address, since the remote's port may differ from the one it sends from. For IPv6, pass `${URIENCODE(${VQ_RTP})}` whole instead. The Call-ID must be that of the SIP leg vq-core captures. The channel waits silently in `CURL()` until the answer comes.

## Implementation

- `backend-go/internal/api/agent_detection.go`: the handler (parameters, party choice, long poll, JSON / text answers).
- `backend-go/internal/state/turntaking.go`: the in-memory copy of the latest estimate per call, fed by `ingest.Pipeline` on every `TurnTaking` event; final estimates are kept 10 minutes, a running call's last estimate an hour, then the database answers.
- `model.TurnTakingParty.Class()`: the class thresholds, shared with the webhooks' `call.agent_detection` and the dashboard's 🤖 chip.
