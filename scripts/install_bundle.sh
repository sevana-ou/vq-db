#!/usr/bin/env bash
# Install (or upgrade) vq-monitor-db-go (the Go vq-db; the dashboard is
# embedded in the binary) under /opt/vq-monitor-db-go, from a bundle built by
# scripts/build_bundle.py.
#
# Designed to run IN PARALLEL with the C++ vq-db and the Python vq-monitor-db:
# the whole install is self-contained under /opt/vq-monitor-db-go and uses its
# OWN config, dashboard port (9146), and database. It does NOT touch
# /etc/vq-monitor, /var/vq-monitor, /opt/vq-monitor-db, or any other service
# unit — the three services coexist (same vq-core bus ports, different dashboard
# ports).
#
# No venv, no wheels, no interpreter, no separate web assets: one static
# binary. Idempotent — re-running upgrades in place (stops a running service,
# replaces the binary, restarts).
#
# One line (downloads the bundle, then enables and starts the service):
#   curl -fsSL https://f.sevana.biz/install-vq-db.sh | sudo bash
#   curl -fsSL https://f.sevana.biz/install-vq-db.sh | sudo bash -s -- 2.5.2
#
# Local (as root on the target host):
#   sudo ./install.sh                   # the unpacked bundle it sits in, else the newest
#                                       # vq-monitor-db-go-*.tgz beside it (or in $PWD)
#   sudo ./install.sh vq-monitor-db-go-2.5.2-linux-amd64.tgz
#   sudo ./install.sh 2.5.2             # download that version ("latest" works too)
#
# Environment: VQ_BASEURL   download base URL  (default https://f.sevana.biz)
#              VQ_VERSION   version to fetch   (or pass it as the argument)
set -euo pipefail

# Everything is in main(), called on the last line, so a truncated download runs nothing.
main() {
downloaded=no

APP=/opt/vq-monitor-db-go
BIN="$APP/bin"
ETC="$APP/etc"
DATA="$APP/data"
SERVICE=vq-monitor-db-go
UNIT="/etc/systemd/system/${SERVICE}.service"

[ "$(id -u)" -eq 0 ] || { echo "run as root" >&2; exit 1; }

# 1. Resolve the bundle: an explicit file or version, the unpacked bundle this script
#    is part of, the newest archive beside it, or (piped from curl) a download.
BASEURL="${VQ_BASEURL:-https://f.sevana.biz}"
ARG="${1:-}"
WANT="${VQ_VERSION:-}"
ARCHIVE=""
SRC=""
SELF_DIR=""
if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
    SELF_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fi
if [ -n "$ARG" ]; then
    if [ -f "$ARG" ]; then
        ARCHIVE="$ARG"
    elif [ "$ARG" = latest ] || [[ "$ARG" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
        WANT="$ARG"
    else
        echo "no such file, and not a version: $ARG" >&2; exit 1
    fi
fi
if [ -z "$ARCHIVE" ] && [ -z "$WANT" ]; then
    if [ -z "$SELF_DIR" ]; then
        WANT=latest
    elif [ -f "$SELF_DIR/bin/vq-db" ]; then
        SRC="$SELF_DIR"
    else
        ARCHIVE="$(ls -t "$SELF_DIR"/vq-monitor-db-go-*.tgz ./vq-monitor-db-go-*.tgz 2>/dev/null | head -1 || true)"
        [ -n "$ARCHIVE" ] || WANT=latest
    fi
fi
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
if [ -z "$ARCHIVE" ] && [ -n "$WANT" ]; then
    command -v curl >/dev/null 2>&1 || { echo "curl is required to download the bundle" >&2; exit 1; }
    case "$(uname -m)" in
        x86_64)  arch=amd64 ;;
        aarch64) arch=arm64 ;;
        *) echo "no vq-db bundle for $(uname -m)" >&2; exit 1 ;;
    esac
    URL="$BASEURL/vq-monitor-db-go-$WANT-linux-$arch.tgz"
    echo ">> Downloading $URL"
    curl -fsSL "$URL" -o "$TMP/bundle.tgz" || { echo "download failed: $URL" >&2; exit 1; }
    ARCHIVE="$TMP/bundle.tgz"
    downloaded=yes
fi

# 2. Unpack to a scratch dir and sanity-check it's really a bundle.
if [ -z "$SRC" ]; then
    echo ">> Installing from: $ARCHIVE"
    tar xzf "$ARCHIVE" -C "$TMP"
    SRC="$(find "$TMP" -mindepth 1 -maxdepth 1 -type d -name 'vq-monitor-db-go-*' | head -1)"
else
    echo ">> Installing from the unpacked bundle: $SRC"
fi
[ -f "${SRC:-}/bin/vq-db" ] || { echo "bundle missing bin/vq-db — not a vq-monitor-db-go bundle" >&2; exit 1; }

# 3. Stop a running instance so the binary can be replaced atomically.
was_active=no
if systemctl is-active --quiet "$SERVICE" 2>/dev/null; then
    was_active=yes
    echo ">> Stopping running $SERVICE ..."
    systemctl stop "$SERVICE"
fi

echo ">> Creating directory tree under $APP ..."
mkdir -p "$BIN" "$ETC" "$DATA"

# 4. Binary: install into a temp name and mv into place (atomic swap).
echo ">> Installing binary ..."
install -m 0755 "$SRC/bin/vq-db" "$BIN/vq-db.new"
mv -f "$BIN/vq-db.new" "$BIN/vq-db"

# 5. Old on-disk dashboards are obsolete: the web UI ships inside the binary.
if [ -d "$APP/dashboard" ]; then
    echo ">> Removing obsolete on-disk dashboard (now embedded in the binary) ..."
    rm -rf "$APP/dashboard"
fi

# 6. systemd unit.
echo ">> Installing systemd unit ..."
install -m 0644 "$SRC/vq-monitor-db-go.service" "$UNIT"
systemctl daemon-reload

# 7. Config: always refresh the sample; never clobber an existing real config.
install -m 0644 "$SRC/vq-monitor.cfg.sample" "$ETC/vq-monitor.cfg.sample"
fresh_config=no
if [ ! -e "$ETC/vq-monitor.cfg" ]; then
    install -m 0644 "$SRC/vq-monitor.cfg.sample" "$ETC/vq-monitor.cfg"
    fresh_config=yes
fi

# 7b. The admin panel's password (dashboard.admin-password). A new config gets
#     a random one: the password in a root-only file, its hash in the config.
#     An existing config is never changed: it only gets a reminder below.
admin_pw_created=no
if [ "$fresh_config" = yes ] && grep -q "^    admin-password: *''" "$ETC/vq-monitor.cfg"; then
    ( umask 077; head -c 18 /dev/urandom | base64 | tr -d '/+=\n' > "$ETC/admin-password.txt" )
    hash="$("$BIN/vq-db" --hash-password < "$ETC/admin-password.txt" 2>/dev/null)"
    sed -i "s|^    admin-password: *''.*|    admin-password:     '$hash'|" "$ETC/vq-monitor.cfg"
    chmod 600 "$ETC/vq-monitor.cfg"
    admin_pw_created=yes
fi

# 8. If it was running before, bring it back on the new version.
if [ "$was_active" = yes ]; then
    echo ">> Restarting $SERVICE ..."
    systemctl start "$SERVICE"
fi

ver="$( [ -f "$SRC/VERSION" ] && grep -m1 '^version='  "$SRC/VERSION" | cut -d= -f2 || echo '?' )"
cat <<EOF

vq-monitor-db-go ${ver} installed into ${APP} (dashboard embedded, served at /ui/).
  binary:    ${BIN}/vq-db
  config:    ${ETC}/vq-monitor.cfg   (sample: vq-monitor.cfg.sample)
  data:      ${DATA}
  service:   ${SERVICE}   (runs in parallel with the C++ and Python vq-db)
EOF
if [ "$fresh_config" = yes ]; then
    cat <<EOF
  NOTE: a default config was just created. It connects to vq-core on the SAME
        bus ports as the other builds (9125/9127) but serves its OWN dashboard
        on port 9146. Edit ${ETC}/vq-monitor.cfg if those defaults clash with
        your host, then (re)start the service.
EOF
fi
if [ "$admin_pw_created" = yes ]; then
    cat <<EOF
  Admin panel (/ui/admin/: track list, transcription): the password is in
        ${ETC}/admin-password.txt (root only). Change it with
        ${BIN}/vq-db --hash-password  ->  dashboard.admin-password
EOF
elif ! grep -Eq "^ +admin-password: *'?[^' ]" "$ETC/vq-monitor.cfg"; then
    cat <<EOF
  NOTE: no dashboard.admin-password in ${ETC}/vq-monitor.cfg: the admin panel
        (track list, transcription) is read-only. Set one with
        ${BIN}/vq-db --hash-password, then restart ${SERVICE}.
EOF
fi
if [ "$was_active" = no ] && [ "$downloaded" = yes ]; then
    systemctl enable --now "$SERVICE"
    echo "  logs:   journalctl -u ${SERVICE} -f"
elif [ "$was_active" = no ]; then
    cat <<EOF
  start:  systemctl enable --now ${SERVICE}
  logs:   journalctl -u ${SERVICE} -f
EOF
fi
}

main "$@"
