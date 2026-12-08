# vq-db

The dashboard and storage component of the **Sevana VQ monitor**.

`vq-db` subscribes to `vq-core`'s ZeroMQ event bus and saves call-quality data
(RTP stream reports, SIP calls, MOS / R-factor / PVQA metrics, audio chunks) to
a database. It serves that data through a read-only REST API and a built-in
web dashboard.

- **One static binary.** Written in Go with no CGo: pure-Go SQLite
  (`modernc.org/sqlite`) and ZeroMQ (`go-zeromq/zmq4`). It cross-compiles
  with `GOOS`/`GOARCH` and needs no runtime dependencies.
- **Built-in dashboard.** The pages are rendered on the server with Go
  templates and htmx, compiled into the binary, and served at `/ui/`. There
  is no separate frontend build.
- **REST API.** GET-only JSON endpoints plus CSV export and WAV audio
  download. The API has a filter mini-language, and every SQL query uses
  parameters.
- **Live view.** Shows active streams, vq-core instance stats, and a proxy
  for vq-core's `/track*` control socket.
- **Retention controls.** Old records and audio are cleaned up by age. You
  can also cap the number of stored calls or store only calls that match a
  SIP filter, and the database can run fully in memory.

## Quick start

Requires Go 1.25+ (`GOTOOLCHAIN=auto` fetches it).

```sh
cd backend-go
go build ./cmd/vq-db
./vq-db --config /etc/vq-monitor/vq-monitor.cfg
```

Open `http://<host>:9126/ui/`; the port is `dashboard.port` in the config.

`vq-db` reads the same `vq-monitor.cfg` YAML file as `vq-core`. It uses only
the `logging`, `server.*` (instance, ZeroMQ ports, resync/ghost timeouts),
`dashboard` and `database` blocks. See
[`scripts/vq-db.cfg.sample`](scripts/vq-db.cfg.sample)
for an annotated example.

### Try a release bundle without installing

```sh
scripts/build_bundle.py                 # -> backend-go/dist/vq-db-<ver>-<os>-<arch>.tgz
tar xzf backend-go/dist/vq-db-*.tgz && cd vq-db-*/
./run_test.sh                           # dashboard + API on :9156, throwaway SQLite DB
```

### Install as a systemd service

```sh
curl -fsSL https://f.sevana.biz/install-vq-db.sh | sudo bash     # or: ... | sudo bash -s -- 2.5.2
```

The service listens on port 9146 of every interface without a login or TLS. Set
`dashboard.host: 127.0.0.1` and put a reverse proxy in front before exposing it. On
Debian/Ubuntu there is also a package, `vq-db_<version>_amd64.deb`
(`sudo apt install ./vq-db_<version>_amd64.deb`). From a bundle:

```sh
sudo ./install.sh                       # from the bundle; installs to /opt/vq-db
sudo systemctl enable --now vq-db
```

Before 2.8.2 the service was `vq-monitor-db-go` under `/opt/vq-monitor-db-go`.
`install.sh` and the `.deb` take such an install over: they move its config,
admin password and database to `/opt/vq-db`, remove the old unit, and start
`vq-db` if the old service ran. An old C++ `vq-db.service` is stopped and
disabled, its unit file kept as `<unit>.cpp-backup`.

A distroless `Dockerfile` is included in `backend-go/`.

## Repository layout

| Path | Contents |
| --- | --- |
| [`backend-go/`](backend-go) | The Go daemon (`cmd/vq-db`) and its `internal/*` packages. See [`backend-go/README.md`](backend-go/README.md). |
| [`backend-go/internal/web/`](backend-go/internal/web) | The embedded dashboard (templates, htmx, CSS). |
| [`docs/`](docs) | [REST API reference](docs/vq_db_api.md), the [filter language](docs/FILTER.md), and the [`/stats` endpoint](docs/STATS.md). |
| [`scripts/`](scripts) | Build, bundle, install and test scripts, the systemd unit, the config sample, and the nginx config. See [`scripts/README.md`](scripts/README.md). |

## Development

```sh
cd backend-go
go test ./...
go vet ./...
gofmt -l .
```

Every `internal/*` package has tests. The protobuf bindings are
pre-generated. Regenerate them with `internal/proto/generate.sh` only if
`capturemessage.proto` changes.

## License

Copyright 2026 Sevana Ou PTE. LTD.

Licensed under the [Apache License, Version 2.0](LICENSE). See
[NOTICE](NOTICE) for third-party attributions.
