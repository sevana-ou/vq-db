#!/usr/bin/env python3
"""A minimal OpenAI-compatible speech-to-text server for vq-db's transcriber,
running NVIDIA Parakeet through NeMo.

vq-db (transcriber.url) posts 16 kHz mono WAV to POST /v1/audio/transcriptions
and reads {"text", "segments": [{"start", "end", "text"}]}. Any service with
that API works (the Parakeet NIM serves it too); this one is for a host where
you would rather run the open model yourself.

Install (a CUDA GPU is strongly advised; CPU works, slowly):

    python3 -m venv /opt/parakeet && . /opt/parakeet/bin/activate
    pip install "nemo_toolkit[asr]" fastapi uvicorn python-multipart

Run:

    python3 parakeet_server.py --model nvidia/parakeet-tdt-0.6b-v3 --port 9000

nvidia/parakeet-tdt-0.6b-v3 recognises 25 European languages and finds the
language itself; nvidia/parakeet-tdt-0.6b-v2 is English only. The model is
downloaded from Hugging Face on first start. The `model` and `language` form
fields are accepted and ignored: the model is the one loaded at start.

Bind it to 127.0.0.1 (the default) or a private network: it has no
authentication.
"""

import argparse
import tempfile
import threading
from typing import Optional

import uvicorn
from fastapi import FastAPI, File, Form, HTTPException, UploadFile
from fastapi.responses import PlainTextResponse


def build_app(model_name: str) -> FastAPI:
    import nemo.collections.asr as nemo_asr

    asr = nemo_asr.models.ASRModel.from_pretrained(model_name=model_name)
    asr.eval()
    lock = threading.Lock()  # one transcription at a time on the model
    app = FastAPI(title="parakeet-server")

    @app.get("/health")
    def health():
        return {"status": "ok", "model": model_name}

    @app.post("/v1/audio/transcriptions")
    def transcriptions(
        file: UploadFile = File(...),
        response_format: str = Form("json"),
        model: Optional[str] = Form(None),  # noqa: ARG001 - accepted for compatibility
        language: Optional[str] = Form(None),  # noqa: ARG001
    ):
        if response_format not in ("json", "verbose_json", "text"):
            raise HTTPException(400, f"unsupported response_format: {response_format}")
        verbose = response_format == "verbose_json"
        with tempfile.NamedTemporaryFile(suffix=".wav") as tmp:
            tmp.write(file.file.read())
            tmp.flush()
            with lock:
                out = asr.transcribe([tmp.name], timestamps=verbose, verbose=False)[0]
        text = out.text if hasattr(out, "text") else str(out)
        if response_format == "text":
            return PlainTextResponse(text)
        body = {"text": text}
        if verbose:
            stamps = (getattr(out, "timestamp", None) or {}).get("segment", [])
            body["segments"] = [
                {"start": float(s["start"]), "end": float(s["end"]), "text": s["segment"]}
                for s in stamps
            ]
        return body

    return app


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--model", default="nvidia/parakeet-tdt-0.6b-v3")
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=9000)
    args = ap.parse_args()
    uvicorn.run(build_app(args.model), host=args.host, port=args.port, workers=1)


if __name__ == "__main__":
    main()
