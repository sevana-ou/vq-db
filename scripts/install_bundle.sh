#!/usr/bin/env bash
# Install (or upgrade) vq-db (the dashboard is embedded in the binary) under
# /opt/vq-db as the vq-db systemd service, from a bundle built by
# scripts/build_bundle.py. The install is self-contained under /opt/vq-db: its
# own config, dashboard port (9146) and database.
#
# Earlier installs are taken over:
#   - /opt/vq-monitor-db-go (vq-monitor-db-go.service, vq-db before 2.8.2): its
#     config, admin password and database move to /opt/vq-db (paths in the
#     config rewritten), its unit is removed, and vq-db runs if it ran.
#   - a vq-db.service that is not this one (the old C++ vq-db): stopped,
#     disabled, and its unit file kept as <unit>.cpp-backup. Its config and
#     data (/etc/vq-monitor, /var/vq-monitor) are not touched.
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
#                                       # vq-db-*.tgz beside it (or in $PWD)
#   sudo ./install.sh vq-db-2.8.2-linux-amd64.tgz
#   sudo ./install.sh 2.8.2             # download that version ("latest" works too;
#                                       # bundles before 2.8.2 carry their own install.sh)
#
# Environment: VQ_BASEURL   download base URL  (default https://f.sevana.biz)
#              VQ_VERSION   version to fetch   (or pass it as the argument)
set -euo pipefail

# Everything is in main(), called on the last line, so a truncated download runs nothing.
main() {
downloaded=no

APP=/opt/vq-db
BIN="$APP/bin"
ETC="$APP/etc"
DATA="$APP/data"
SERVICE=vq-db
UNIT="/etc/systemd/system/${SERVICE}.service"
OLD_APP=/opt/vq-monitor-db-go
OLD_SERVICE=vq-monitor-db-go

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
        ARCHIVE="$(ls -t "$SELF_DIR"/vq-db-*.tgz ./vq-db-*.tgz 2>/dev/null | head -1 || true)"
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
    URL="$BASEURL/vq-db-$WANT-linux-$arch.tgz"
    echo ">> Downloading $URL"
    curl -fsSL "$URL" -o "$TMP/bundle.tgz" || { echo "download failed: $URL" >&2; exit 1; }
    ARCHIVE="$TMP/bundle.tgz"
    downloaded=yes
fi

# 2. Unpack to a scratch dir and sanity-check it's really a bundle.
if [ -z "$SRC" ]; then
    echo ">> Installing from: $ARCHIVE"
    tar xzf "$ARCHIVE" -C "$TMP"
    SRC="$(find "$TMP" -mindepth 1 -maxdepth 1 -type d -name 'vq-db-*' | head -1)"
else
    echo ">> Installing from the unpacked bundle: $SRC"
fi
[ -f "${SRC:-}/bin/vq-db" ] || { echo "bundle missing bin/vq-db — not a vq-db bundle" >&2; exit 1; }
[ -f "$SRC/vq-db.service" ] || { echo "bundle has no vq-db.service: a bundle before 2.8.2 — run its own install.sh" >&2; exit 1; }

# 3. Stop a running instance so the binary can be replaced atomically.
was_active=no
if systemctl is-active --quiet "$SERVICE" 2>/dev/null; then
    was_active=yes
fi

# 3a. A vq-db.service that is not ours (the old C++ vq-db): stop, disable, and
#     keep its unit file aside. Ours runs /opt/vq-db/bin/vq-db.
foreign_unit=""
frag="$(systemctl show -p FragmentPath --value "$SERVICE" 2>/dev/null || true)"
for f in "$frag" "$UNIT"; do
    if [ -n "$f" ] && [ -f "$f" ] && ! grep -q "^ExecStart=$BIN/vq-db " "$f"; then
        foreign_unit="$f"
        break
    fi
done
if [ -n "$foreign_unit" ]; then
    echo ">> Found another vq-db service ($foreign_unit, the old C++ vq-db?): stopping and disabling it ..."
    systemctl stop "$SERVICE" 2>/dev/null || true
    systemctl disable "$SERVICE" 2>/dev/null || true
    mv -f "$foreign_unit" "$foreign_unit.cpp-backup"
    was_active=no
elif [ "$was_active" = yes ]; then
    echo ">> Stopping running $SERVICE ..."
    systemctl stop "$SERVICE"
fi

# 3b. An install from before 2.8.2 (/opt/vq-monitor-db-go): stop it and move its
#     config, admin password and database here.
migrated=no
if [ -d "$OLD_APP" ] || [ -f "/etc/systemd/system/${OLD_SERVICE}.service" ]; then
    if systemctl is-active --quiet "$OLD_SERVICE" 2>/dev/null || systemctl is-enabled --quiet "$OLD_SERVICE" 2>/dev/null; then
        was_active=yes
    fi
    echo ">> Taking over $OLD_SERVICE ($OLD_APP) ..."
    systemctl stop "$OLD_SERVICE" 2>/dev/null || true
    systemctl disable "$OLD_SERVICE" 2>/dev/null || true
    rm -f "/etc/systemd/system/${OLD_SERVICE}.service"
    if [ -d "$OLD_APP" ]; then
        if [ -e "$ETC/vq-monitor.cfg" ]; then
            echo "   $ETC/vq-monitor.cfg already exists: $OLD_APP left as it is" >&2
        else
            mkdir -p "$ETC" "$DATA"
            for f in vq-monitor.cfg admin-password.txt; do
                if [ -e "$OLD_APP/etc/$f" ]; then mv "$OLD_APP/etc/$f" "$ETC/$f"; fi
            done
            if [ -e "$ETC/vq-monitor.cfg" ]; then sed -i "s|$OLD_APP/|$APP/|g" "$ETC/vq-monitor.cfg"; fi
            if [ -d "$OLD_APP/data" ]; then
                find "$OLD_APP/data" -mindepth 1 -maxdepth 1 -exec mv -t "$DATA" {} +
            fi
            rm -rf "$OLD_APP/bin" "$OLD_APP/dashboard"
            rm -f "$OLD_APP/etc/vq-monitor.cfg.sample"
            rmdir "$OLD_APP/data" "$OLD_APP/etc" "$OLD_APP" 2>/dev/null || true
            migrated=yes
        fi
    fi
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
install -m 0644 "$SRC/vq-db.service" "$UNIT"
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

# 8. If it (or the install it took over) was running, bring it back on the new
#    version.
if [ "$was_active" = yes ]; then
    echo ">> Starting $SERVICE ..."
    if [ "$migrated" = yes ]; then systemctl enable "$SERVICE"; fi
    systemctl start "$SERVICE"
fi

ver="$( [ -f "$SRC/VERSION" ] && grep -m1 '^version='  "$SRC/VERSION" | cut -d= -f2 || echo '?' )"
cat <<EOF

vq-db ${ver} installed into ${APP} (dashboard embedded, served at /ui/).
  binary:    ${BIN}/vq-db
  config:    ${ETC}/vq-monitor.cfg   (sample: vq-monitor.cfg.sample)
  data:      ${DATA}
  service:   ${SERVICE}
EOF
if [ "$migrated" = yes ]; then
    cat <<EOF
  Moved the config, admin password and database of ${OLD_SERVICE} from
        ${OLD_APP} (paths in the config rewritten); ${OLD_SERVICE}.service is gone.
EOF
fi
if [ -n "$foreign_unit" ]; then
    cat <<EOF
  The previous vq-db service (${foreign_unit}) is stopped and disabled; its
        unit file is kept as ${foreign_unit}.cpp-backup. Its config and data
        were not touched.
EOF
fi
if [ "$fresh_config" = yes ]; then
    cat <<EOF
  NOTE: a default config was just created. It connects to vq-core on the
        default bus ports (9125/9127) and serves the dashboard on port 9146.
        Edit ${ETC}/vq-monitor.cfg if those do not suit your host, then
        (re)start the service.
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
