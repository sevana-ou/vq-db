#!/usr/bin/env python3
"""Example receiver for vq-db webhooks (docs/vq_db_api.md, "Webhooks").

Prints each event it gets (type, seq, SIP From / To / Call-ID and the event's
main figures), checks the signature when a secret is given, and warns about
gaps in seq. Python 3 standard library only.

    python3 webhook_receiver.py --port 8080 --secret s3cret
    python3 webhook_receiver.py --port 8080 --log events.jsonl --full

Then add a webhook on the dashboard (Admin > Webhooks) with the URL
http://<this host>:8080/ (and the same secret), and press Test.
"""
import argparse
import hashlib
import hmac
import json
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MAX_AGE_S = 300  # reject signatures older than this (replays)


def verify(secret: bytes, header: str, body: bytes) -> str:
    """'' when the signature is valid, else why not."""
    if not header:
        return "no X-VQ-Signature header"
    try:
        parts = dict(kv.split("=", 1) for kv in header.split(","))
        ts, sig = parts["t"], parts["v1"]
    except (ValueError, KeyError):
        return "malformed X-VQ-Signature: " + header
    mac = hmac.new(secret, ts.encode() + b"." + body, hashlib.sha256).hexdigest()
    if not hmac.compare_digest(mac, sig):
        return "signature mismatch (wrong secret?)"
    if abs(time.time() - int(ts)) > MAX_AGE_S:
        return "signature too old (t=%s)" % ts
    return ""


def summary(ev: dict) -> str:
    """One line with the figures that matter for the event's type."""
    t, d = ev.get("type", "?"), ev.get("data") or {}
    out = []
    if t == "call.started":
        out.append("setup %s, post-dial delay %s ms" % (d.get("setup_code"), d.get("post_dial_delay_ms", "?")))
    elif t == "call.failed":
        out.append("%s %s %s" % (d.get("reason"), d.get("response_code"), d.get("reason_phrase", "")))
    elif t == "call.ended":
        out.append("%.1f s, %s, %s" % ((d.get("duration_ms") or 0) / 1000,
                                       "BYE" if d.get("has_bye") else "timed out", d.get("bye_direction")))
    elif t == "call.health":
        out.append("healthy" if d.get("healthy") else
                   "warnings: " + ", ".join(w.get("code", "?") for w in d.get("warnings", [])))
    elif t == "call.agent_detection":
        for p in d.get("parties", []):
            prev = p.get("previous_score")
            out.append("%s: %s score %s%s turns %s" % (
                p.get("source") or p.get("stream_id"), p.get("class"), p.get("score"),
                "" if prev is None else " (was %s)" % prev, p.get("turns")))
        out.append("changed %s%s" % (d.get("changed"), ", FINAL" if d.get("final") else ""))
    elif t in ("stream.report", "stream.ended"):
        out.append("MOS sevana %s network %s, loss %s%%, jitter %s, codec %s" % (
            d.get("sevana_mos"), d.get("network_mos"), d.get("packet_loss_percent", 0), d.get("jitter"), d.get("codec")))
        if t == "stream.ended":
            out.append("reason " + str(d.get("reason")))
    elif t == "stream.quality":
        out.append("%s: %s %s (threshold %s)" % (d.get("state"), d.get("mos_source"), d.get("mos"), d.get("threshold")))
    elif t == "stream.synthetic_speech":
        out.append("score %s (was %s), provisional %s, speech %s s%s" % (
            d.get("synthetic_score"), d.get("previous_score"), d.get("synthetic_provisional_score"),
            d.get("synthetic_speech_s"), ", FINAL" if d.get("final") else ""))
    elif t == "ping":
        out.append(d.get("message", ""))
    s = d.get("stream")
    if s:
        out.append("stream %s:%s -> %s:%s ssrc %s" % (s["src_ip"], s["src_port"], s["dst_ip"], s["dst_port"], s["ssrc"]))
    return "; ".join(x for x in out if x)


class Handler(BaseHTTPRequestHandler):
    last_seq = {}  # subscription -> seq

    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        args = self.server.args
        if args.secret:
            why = verify(args.secret.encode(), self.headers.get("X-VQ-Signature", ""), body)
            if why:
                print("!! rejected: " + why, flush=True)
                self.send_response(401)
                self.end_headers()
                return
        try:
            ev = json.loads(body)
        except ValueError:
            self.send_response(400)
            self.end_headers()
            return
        self.send_response(204)  # answer first: vq-db waits at most its timeout
        self.end_headers()

        sub, seq = ev.get("subscription", ""), ev.get("seq", 0)
        last = Handler.last_seq.get(sub)
        if seq and last is not None and seq != last + 1:
            print("!! gap in seq for %r: %d -> %d (%d event(s) missed, or vq-db restarted)"
                  % (sub, last, seq, seq - last - 1), flush=True)
        if seq:
            Handler.last_seq[sub] = seq
        sip = (ev.get("data") or {}).get("sip") or {}
        print("%s  #%-5s %-24s from=%s to=%s call-id=%s%s" % (
            ev.get("time", "")[11:23], seq, ev.get("type"), sip.get("from", "-"), sip.get("to", "-"),
            sip.get("call_id", "-"), "" if sip.get("direction_known", True) else " (direction unknown)"), flush=True)
        line = summary(ev)
        if line:
            print("      " + line, flush=True)
        if args.full:
            print(json.dumps(ev, indent=2), flush=True)
        if args.log:
            with open(args.log, "a") as f:
                f.write(json.dumps(ev) + "\n")

    def log_message(self, *a):
        pass


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--host", default="0.0.0.0")
    ap.add_argument("--port", type=int, default=8080)
    ap.add_argument("--secret", default="", help="the webhook's signing secret: requests with a bad signature get 401")
    ap.add_argument("--log", default="", help="append every event as one JSON line to this file")
    ap.add_argument("--full", action="store_true", help="also print each event's whole JSON")
    args = ap.parse_args()
    srv = ThreadingHTTPServer((args.host, args.port), Handler)
    srv.args = args
    print("listening on http://%s:%d/%s" % (args.host, args.port,
          " (checking signatures)" if args.secret else " (signatures not checked)"), flush=True)
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    sys.exit(main())
