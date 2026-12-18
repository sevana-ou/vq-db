# Agent detection by Call-ID: `GET /agent_detection`

How a PBX or dialer asks vq-db, during a call, whether the other party sounds like a person or an automated voice agent, and branches on the answer. The figures come from vq-core's turn-taking estimate (`server.turn-taking.enabled` in vq-core; design and limits in [`TURN_TAKING.md`](TURN_TAKING.md)); vq-db only reduces them to a verdict. Until that estimate has a score, a party whose voice sounds synthetic already answers `agent` (see [Early class from the voice](#early-class-from-the-voice)). The rest of the REST API is in [`vq_db_api.md`](vq_db_api.md).

## Request

The turn-taking estimate of one SIP call, reduced to a verdict that a PBX can branch on, **live while the call runs**. It answers from an in-memory copy of vq-core's latest `TurnTaking` event (updated about once a second, unlike the stored copy's 5 s), then from `rtpmon_turn_taking` (finished calls, or after a vq-db restart). Like the rest of the read API it needs no authentication.

The shortest request names only the call: `GET /agent_detection?call_id=<Call-ID>`. Parameters:

- **`call_id`** (required): the SIP Call-ID, exact match. URL-encode it (the `@`).
- **`format`** (optional): `json` (default) or `text`. `text` answers, as `text/plain` with no newline, each party's own class joined by `/` in the order of the JSON `parties`, e.g. `human/unknown` (one party measured, the other not yet) or `human/agent`; with `party_ip` only that party's word (`agent`). While no party is known yet, and on `error`, it is the single word of `class`. A party's class there is its turn-taking class once it has a score and `min_turns` turns, else `agent` when its voice score or provisional value is 0.6 or more, else `unknown`. The caller comes first, the callee second (`human/agent`: a person called a voice agent). vq-db tells them apart by the media addresses each side advertised in SDP, matched against the party's RTP source or destination (the full address, then the IP alone, for a NAT that changes the port); each party's `role` in the JSON says what it found. When SDP does not decide (no call-start event stored, or both sides' addresses match), the parties keep vq-core's order and `role` is `null`: then use `party_ip` to ask about one side.
- **`wait`** (optional): seconds to hold the request, decimals allowed, at most 60. The answer comes as soon as the verdict is `agent` (also the early one from the voice) or `human`, the estimate is final, or the call ends or fails; otherwise when the time runs out, with what is known then. Default 0: answer at once.
- **`min_turns`** (optional): a party with fewer turns than this has no turn-taking class (the voice may still give `agent`). Default 0: whenever vq-core gives a score.
- **`party_ip`** (optional): take the verdict from the party whose RTP **source** is this address: an IP (`10.0.0.2`, `2001:db8::2`) or `ip:port` (`[2001:db8::2]:5000` for IPv6). Without it the highest-scoring party is taken, as the dashboard's 🤖 chip does. An address that matches neither party of the call gives `error` (`unknown` while only one party is seen).

`class` is `agent` (score ≥ 0.7), `human` (≤ 0.3), `uncertain` between, or `unknown`: no estimate yet, no score yet (`has_score` false, or the party's audio is `not_analysable`), or under `min_turns`, and no synthetic-sounding voice either. `unknown` always means "this call is known, its verdict is not measured yet". `class_source` tells what the class rests on.

### Early class from the voice

Turn taking needs several replies before it scores a party. While it gives no class (what would be `unknown` above), the answer falls back on the voice: a party whose synthetic speech score is 0.6 or more answers `agent`, in both formats. The score is used when the stream has one (`class_source: "synthetic"`), otherwise its provisional value from about 10 s of speech (`"synthetic_provisional"`). Rules:

- Only `agent` comes from the voice. A voice below 0.6 leaves the class `unknown`: many TTS voices score low, so it does not show a person.
- Without `party_ip` the party with the highest voice value is taken; with it, only that party's voice.
- As soon as turn taking has a class for the call (`agent`, `human` or `uncertain`), it replaces the one from the voice, also when it says the opposite. `class_source` is then `turn_taking`.
- `score` and `turns` stay the turn-taking figures (`score` is `null` for a class from the voice); the voice value is in `synthetic_score` or the party's `synthetic_provisional_score`.
- A `wait=` request returns on the early `agent` as on any other.
- The voice figures exist only for streams vq-core decodes (SIP track list or `max-streams-audio`) with the synthetic speech analysis on, and are as old as the stream's latest interval report (about 10 s).

The early class is weaker than the turn-taking one and the provisional value weaker still (an example is at the end of [Asterisk](#asterisk)): a caller that must not act on it tests `class_source` in the JSON answer; the text answer cannot tell them apart.

`class` is `error` when the request cannot be answered, so that a wrong setup does not look like a call still being measured:

| Case                             | Status | Body                          |
| -------------------------------- | ------ | ----------------------------- |
| No call is known by `call_id`    | `404`  | usual JSON, reason in `error` |
| `party_ip` matches neither party | `404`  | usual JSON, reason in `error` |
| Missing `call_id`, bad parameter | `422`  | `{"detail": "…"}`             |
| The database fails               | `503`  | `{"detail": "…"}`             |

"No call is known" means that no SIP event and no estimate of the call is stored; the body then also has `call_state: "unknown"`. The `party_ip` case applies once both parties are known and neither sends from the address.

With `format=text` the body is the bare word `error` in all four. vq-db learns of a call when it is **answered** (vq-core's call-start event), so a correct Call-ID also answers `error` while the call still rings; with `wait=` the request holds on until the call appears or the wait runs out. An `error` that lasts into the conversation is a wrong Call-ID (another SIP leg than the one vq-core captures) or a call vq-core does not see.

```json
{
  "instance":   { "id": "probe-1", "name": "Probe" },
  "call_id":    "a84b4c76e66710@pc33.example.com",
  "call_state": "running",          // unknown (no SIP event stored) | running | ended | failed
  "status":     "live",             // none (no estimate) | live | final
  "class":      "agent",
  "class_source": "turn_taking",    // turn_taking | synthetic | synthetic_provisional; null for unknown / error
  "party":      1,                  // index in parties of the party the class comes from; null for none
  "score":      0.92,               // that party's score; null for none
  "turns":      6,                  // that party's turns; null for none
  "synthetic_score": 0.41,          // that party's voice score (below); null for none
  "classes":    ["human", "agent"], // each party's own class, in the order of parties (the format=text answer)
  "error":      null,               // why class is "error"; null otherwise
  "min_turns":  0,
  "party_ip":   null,               // as given
  "timestamp":  1796387171324,      // capture time of the estimate, ms; null for none
  "age_ms":     800,                // now minus timestamp; null for none
  "parties":    [ { "role": "callee", // caller | callee | null; the caller's party comes first
                    "stream_id": "…", "source": "10.0.0.2:5000", "destination": "10.0.0.1:4000",
                    "has_score": true, "score": 0.92, "class": "agent", "turns": 6,
                    "synthetic_score": 0.41, "synthetic_speech_s": 32.5, "synthetic_provisional_score": null, … } ]
}
```

`parties` holds both directions with the figures of `turn_taking.parties` plus each party's own `class` (not subject to `min_turns`).

**Voice score.** Each party also carries PVQA's synthetic speech score of its stream, a second and independent cue: `synthetic_score` (0-1, how much the voice sounds like TTS; `null` until the stream holds about 20 s of speech, or when vq-core does not run the analysis), `synthetic_speech_s` (the speech it rests on) and `synthetic_provisional_score` (the early, less reliable value from about 10 s of speech, `null` once the score exists). The top-level `synthetic_score` is that of the party the class comes from. Before vq-core's first turn-taking estimate of the call (`status: "none"`), `parties` lists the call's streams instead, with `has_score: false` and these voice figures, so the voice can be read from the first interval report on. These figures give `class` only while turn taking gives none (above), and a party's word in the `format=text` answer only while that party has no turn-taking score; the figures themselves are not in it: a caller may combine them by its own rule, e.g. act only when `class` is `agent` and `synthetic_score` is 0.6 or more. They come from the stream's stored reports, so during a call they are as old as its latest interval report (about 10 s), and after it they are the final ones. Below 0.4 reads as likely human, 0.6 or more as likely synthetic; many TTS voices score in between or lower, so a low score does not rule an agent out.

## Timing and limits

The turn-taking score comes from conversation timing, so it needs several exchanges: roughly **20-40 s of dialogue** before it settles, and a monologue such as a voicemail greeting has none. The early class from the voice needs about 10 s of the party's own speech and the next interval report, in a dialogue 20-30 s into the call; a monologue of a synthetic voice gets it too. It is an unvalidated cue, see [Voice-agent and synthetic-speech estimates](vq_db_api.md#voice-agent-and-synthetic-speech-estimates): route an `unknown` or `uncertain` call the safe way.

## Asterisk

The shortest dialplan step asks by the channel's SIP Call-ID and gets one word per party back (`human/agent`); `=~` tests whether any party is an agent:

```
same => n,Set(VQ_CALLID=${CHANNEL(pjsip,call-id)})
same => n,Set(VQ_CLASS=${CURL(http://vq-db:9146/agent_detection?format=text&call_id=${URIENCODE(${VQ_CALLID})})})
same => n,GotoIf($["${VQ_CLASS}" =~ "agent"]?machine)
```

To ask about one side only, add `&party_ip=` with its RTP address: the answer is then that party's single word, and `= "agent"` tests it.

The same with the JSON answer, read by `JSON_DECODE()` (module `func_json`). JSON is the way to the voice score and the error reason, which the text answer does not carry:

```
same => n,Set(VQ_CALLID=${CHANNEL(pjsip,call-id)})
same => n,Set(VQ_JSON=${CURL(http://vq-db:9146/agent_detection?call_id=${URIENCODE(${VQ_CALLID})})})
same => n,Set(VQ_CLASS=${JSON_DECODE(VQ_JSON,class)})
same => n,Set(VQ_VOICE=${JSON_DECODE(VQ_JSON,synthetic_score)})
same => n,Set(VQ_ERROR=${JSON_DECODE(VQ_JSON,error)})
same => n,GotoIf($["${VQ_CLASS}" = "agent"]?machine)
```

Both answer at once with what is known at that moment, so ask during the conversation (again after some seconds, or from a `PERIODIC_HOOK`), not once at answer. The Call-ID must be that of the SIP leg vq-core captures. Everything but `agent` should leave the call alone.

Optional parameters go on the same URL:

- `&wait=20` holds the channel silently in `CURL()` until there is a verdict, for up to 20 s.
- `&min_turns=3` ignores a party until it has three turns.
- `&party_ip=${CUT(VQ_RTP,:,1)}` after `Set(VQ_RTP=${CHANNEL(rtp,dest)})` judges the remote party only. `CHANNEL(rtp,dest)` is the remote RTP address Asterisk sends to (`ip:port`); `CUT`, which takes a variable name, keeps the IPv4 address, since the remote's port may differ from the one it sends from. For IPv6 pass `${URIENCODE(${VQ_RTP})}` whole.

To also require a synthetic-sounding voice, test the voice score with the class: `$["${VQ_CLASS}" = "agent" & "${VQ_VOICE}" != "" & 0${VQ_VOICE} >= 0.6]`. That is stricter; many TTS voices score lower.

Notes on the JSON form:

- `JSON_DECODE` takes the **name** of the variable (`VQ_JSON`, not `${VQ_JSON}`). `core show function JSON_DECODE` tells whether an Asterisk has it; one that does not stays on `format=text`.
- A JSON `null` and a missing key both read as an empty string, so test for empty before comparing a number: the voice score is `null` for the first 20 s of a party's speech. Numbers arrive in full precision (`0.69999999999999996` for 0.7), fine for `>=` but not for string equality.
- A nested value is a dotted path, array items by index: `${JSON_DECODE(VQ_JSON,parties.0.synthetic_score)}`, `parties.1.synthetic_provisional_score`; `${JSON_DECODE(VQ_JSON,parties,,c)}` is the number of parties. The third argument changes the separator.
- `CURL()` returns the body of a 404 too, so `class` is `error` and `error` holds the reason for an unknown Call-ID. When vq-db cannot be reached `VQ_JSON` is empty and so is every field.
- The answer is about 1.2 KB for a two-party call, within Asterisk's variable size.

Checked on Asterisk 20.6 against vq-db 2.8.8: finished and running calls, an unknown Call-ID, `null` fields and the nested paths. The early voice value is rough: on one human call a party's `synthetic_provisional_score` read 0.64 at 17-19 s of speech and its `synthetic_score` 0.33 at 23 s, so the early `agent` of `class_source: "synthetic_provisional"` can be wrong and be withdrawn seconds later.

## Implementation

- `backend-go/internal/api/agent_detection.go`: the handler (parameters, party choice, long poll, JSON / text answers).
- `backend-go/internal/state/turntaking.go`: the in-memory copy of the latest estimate per call, fed by `ingest.Pipeline` on every `TurnTaking` event; final estimates are kept 10 minutes, a running call's last estimate an hour, then the database answers.
- `pickVoiceParty` in the handler: the early class from the voice (`model.SyntheticAgentThreshold`).
- `partySynthetic` in the handler: the voice figures, from the stream's final report (`rtpmon_statistics`) or else its latest interval report (`rtpmon_intervals`), by `link_id`.
- `model.TurnTakingParty.Class()`: the class thresholds, shared with the webhooks' `call.agent_detection` and the dashboard's 🤖 chip.
