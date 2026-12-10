# Deploying vq-db

> The vq-db backend is now the Go implementation in [`../backend-go`](../backend-go)
> (it replaced the earlier Python backend, which is not part of this repo). The web
> dashboard is embedded in the Go binary (`internal/web`, htmx) and served at
> `/ui/`. This directory holds the backend build/deploy scripts (`build.py`,
> `build_bundle.py`, `install_bundle.sh`, `run_test.sh`, the systemd unit and
> config sample) and the reverse-proxy config.

vq-db is a drop-in peer of vq-core: it subscribes to vq-core's ZeroMQ bus,
persists to the configured database, and serves the dashboard. It reads the same
`vq-monitor.cfg` as vq-core (only the `logging`, `server.instance`,
`server.zeromq-*`, `dashboard`, and `database` blocks are used).

## Backend (Go) — build & install

```sh
# Build a self-contained bundle (static binary with embedded dashboard + installer):
scripts/build_bundle.py            # -> backend-go/dist/vq-db-<version>-<os>-<arch>.tgz
GOOS=linux GOARCH=arm64 scripts/build_bundle.py   # cross-compile

# Copy the .tgz + install.sh to the target, then:
sudo ./install.sh                             # unpacks the newest vq-db-*.tgz beside it
sudo systemctl enable --now vq-db
journalctl -u vq-db -f
```

Or in one line, from the published bundle (a version is optional; it also enables and
starts the service):

```sh
curl -fsSL https://f.sevana.biz/install-vq-db.sh | sudo bash
curl -fsSL https://f.sevana.biz/install-vq-db.sh | sudo bash -s -- 2.8.2
```

Installs under `/opt/vq-db` as the `vq-db` service (dashboard port **9146**).
The one-line installer downloads `vq-db-<version>-linux-<arch>.tgz` (or
`vq-db-latest-linux-<arch>.tgz`) from the base URL: publish the bundles under
those names. A version before 2.8.2 is installed with its own bundle's
`install.sh`.

Upgrading from before 2.8.2 (`vq-monitor-db-go.service`, `/opt/vq-monitor-db-go`):
`install.sh` and the `.deb` stop and disable the old service, move its
`etc/vq-monitor.cfg` (with `/opt/vq-monitor-db-go/` paths rewritten to
`/opt/vq-db/`), `etc/admin-password.txt` and `data/` (the database) to
`/opt/vq-db`, remove the old unit, and enable and start `vq-db` if the old
service was running or enabled. When `/opt/vq-db/etc/vq-monitor.cfg` already
exists the old directory is left alone. A `vq-db.service` that is not this one
(the old C++ vq-db) is stopped and disabled and its unit file renamed to
`<unit>.cpp-backup`; `/etc/vq-monitor` and `/var/vq-monitor` are not touched.

To smoke-test a bundle in place
without installing, unpack it and run `./run_test.sh` (dashboard + local SQLite
on :9156). Full details: [`../backend-go/README.md`](../backend-go/README.md).

## Frontend

The dashboard is server-rendered by the backend itself
(`backend-go/internal/web`: Go templates + htmx, all assets embedded via
`go:embed`) — there is no separate frontend build or deploy step. (The old
Flutter app and its `frontend_*.py` helpers are not part of this repo.)

To serve vq-db under a sub-path of another site, pass the prefix in
`X-Forwarded-Prefix`; the backend uses it for UI links and redirects. For
nginx, inside the site's `server` block (set `dashboard.host: 127.0.0.1`):

```nginx
location = /vq { return 301 /vq/; }
location /vq/ {
    proxy_pass http://127.0.0.1:9146/;          # the trailing slash strips /vq
    proxy_set_header Host               $host;
    proxy_set_header X-Forwarded-For    $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto  $scheme;
    proxy_set_header X-Forwarded-Prefix /vq;
    proxy_buffering    off;                     # audio and CSV downloads
    proxy_read_timeout 300s;                    # also covers /agent_detection?wait=
}
```

## Config expectations

```yaml
server:
  instance: { id: agent_1, name: First instance }
  zeromq-port: 9125            # vq-core PUB bus (default)
  zeromq-control-port: 9127    # vq-core REP control socket (default)
  track-resync-interval: 60    # re-apply persisted track patterns if vq-core restarts (0 disables)
  ghost-stream-timeout: 120s   # finalize a stream whose stream_finish never arrived (0 disables)
dashboard:
  host: 0.0.0.0                # bind address; 127.0.0.1 behind a reverse proxy (--host overrides)
  port: 9146                   # web UI is embedded, served at /ui/ ("root:" is deprecated/ignored)
  max-streams: 40
  good-mos-threshold: 3.6
  sevana-mos: auto             # Sevana MOS (PVQA) figures in the UI: auto | on | off
  indexing: about              # search engines: about (only /ui/about) | off (nothing)
pvqa:
  config: /opt/vq-monitor/pvqa.cfg   # detector IntThresh values for the detector counters
database:
  engine: sqlite3
  connection: "db=/opt/vq-db/data/vq-monitor.sqlite"
  records-lifetime: 7d
  audio-lifetime: 1d
  compact: true                # shrink the SQLite file as old data is swept (default; see docs/vq_db_api.md)
alarm:                          # optional threshold alarms (docs/vq_db_api.md, "Alarms")
  - name: low-network-mos
    counter: network_mos
    limit: 3.6
    interval: 15m
    command: /opt/alarms/notify.sh $network_mos $limit   # and/or webhook: https://...
```

Postgres/MySQL: set `engine: postgresql` / `mysql` and a SOCI-style `connection`
(`dbname=… host=… user=… password=…`). The Go build currently wires only the
SQLite driver — enable the pg/mysql drivers in `backend-go/internal/db/open.go`
before using those engines.
