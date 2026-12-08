#!/usr/bin/env python3
"""Build a self-contained, offline-installable vq-db bundle: the Go vq-db
binary (web dashboard embedded) + deploy files, packed into ONE archive that
installs under /opt/vq-db as the vq-db systemd service.

Produces:
  backend-go/dist/vq-db-<version>-<os>-<arch>.tgz  containing:
      bin/vq-db                 the static Go binary (CGo-free, dashboard embedded)
      vq-db.service             systemd unit
      vq-monitor.cfg.sample     sample config
      install.sh                offline installer
      run_test.sh               run in-place (local sqlite, no install)
      README.md, VERSION, LICENSE, NOTICE
  backend-go/dist/vq-db_<version>_<arch>.deb   the same as a Debian package
                                (linux only, when dpkg-deb exists; --no-deb skips it)
  backend-go/dist/install.sh    a copy of the installer, so the two ship together
  backend-go/dist/install-vq-db.sh and vq-db-latest-<os>-<arch>.tgz
                                copies under the fixed names the one-line installer uses

No venv, no wheels, no separate web assets: one static binary — the dashboard
(internal/web, htmx) is compiled in via go:embed and served at /ui/.
Cross-compile freely — the binary is the only host-specific artifact:
  GOOS=linux GOARCH=amd64 scripts/build_bundle.py   (default: host os/arch)

Usage (from anywhere; paths are resolved relative to this script):
  scripts/build_bundle.py
  GOOS=linux GOARCH=arm64 scripts/build_bundle.py
  VERSION=2.1.3 scripts/build_bundle.py          # override version (default: backend-go/VERSION)
"""

from __future__ import annotations

import argparse
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
from datetime import datetime, timezone
from pathlib import Path

from build import git_commit

SELF_DIR = Path(__file__).resolve().parent          # repo/scripts
REPO_ROOT = SELF_DIR.parent
GO_DIR = REPO_ROOT / "backend-go"                    # the Go module


def die(msg: str) -> "None":
    print(msg, file=sys.stderr)
    raise SystemExit(1)


def run(cmd: list[str], **kw) -> subprocess.CompletedProcess:
    return subprocess.run(cmd, check=True, **kw)


def go_env(var: str) -> str:
    return subprocess.run(["go", "env", var], capture_output=True, text=True, check=True).stdout.strip()


def human_size(n: int) -> str:
    size = float(n)
    for unit in ("B", "K", "M", "G"):
        if size < 1024 or unit == "G":
            return f"{size:.0f}{unit}" if unit == "B" else f"{size:.1f}{unit}"
        size /= 1024
    return f"{size:.1f}G"


def main() -> int:
    parser = argparse.ArgumentParser(add_help=False)
    parser.add_argument("-h", "--help", action="store_true")
    parser.add_argument("--no-deb", dest="deb", action="store_false")
    parser.set_defaults(deb=shutil.which("dpkg-deb") is not None)
    args, extra = parser.parse_known_args()
    if args.help:
        print(__doc__)
        return 0
    if extra:
        die(f"unknown arg: {extra[0]} (try --help)")

    if shutil.which("go") is None:
        die("go toolchain not found")

    # --- Version + target triple ---------------------------------------------
    version = os.environ.get("VERSION") or ""
    if not version:
        try:
            version = (GO_DIR / "VERSION").read_text().strip()
        except OSError:
            version = ""
    if not version:
        die("could not determine version (backend-go/VERSION missing?)")
    if not re.fullmatch(r"\d+\.\d+\.\d+", version):
        die(f"version must be MAJOR.MINOR.PATCH, not {version!r}")
    goos = os.environ.get("GOOS") or go_env("GOOS")
    goarch = os.environ.get("GOARCH") or go_env("GOARCH")
    name = f"vq-db-{version}-{goos}-{goarch}"
    dist = GO_DIR / "dist"

    with tempfile.TemporaryDirectory() as stage:
        stage_path = Path(stage)
        pkg = stage_path / name
        (pkg / "bin").mkdir(parents=True)

        # --- Compile the binary (static, CGo-free) ---------------------------
        print(f">> Building vq-db {version} for {goos}/{goarch} ...")
        env = dict(os.environ, CGO_ENABLED="0", GOOS=goos, GOARCH=goarch)
        run(
            [
                "go", "build", "-trimpath",
                f"-ldflags=-s -w -X main.version={version} -X main.commit={git_commit()}",
                "-o", str(pkg / "bin" / "vq-db"), "./cmd/vq-db",
            ],
            cwd=GO_DIR, env=env,
        )
        os.chmod(pkg / "bin" / "vq-db", 0o755)

        # --- Deploy/control files --------------------------------------------
        print(">> Staging deploy files ...")
        stage_file(SELF_DIR / "install_bundle.sh", pkg / "install.sh", 0o755)
        stage_file(SELF_DIR / "run_test.sh", pkg / "run_test.sh", 0o755)
        stage_file(SELF_DIR / "vq-db.service", pkg / "vq-db.service", 0o644)
        stage_file(SELF_DIR / "vq-db.cfg.sample", pkg / "vq-monitor.cfg.sample", 0o644)
        if (GO_DIR / "README.md").is_file():
            stage_file(GO_DIR / "README.md", pkg / "README.md", 0o644)
        for legal in ("LICENSE", "NOTICE"):
            stage_file(REPO_ROOT / legal, pkg / legal, 0o644)

        git_sha = git_commit()
        go_ver = subprocess.run(["go", "version"], capture_output=True, text=True, check=True).stdout.split()[2]
        (pkg / "VERSION").write_text(
            f"name=vq-db\n"
            f"version={version}\n"
            f"git={git_sha}\n"
            f"built={datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ')}\n"
            f"go={go_ver}\n"
            f"goos={goos}\n"
            f"goarch={goarch}\n"
        )

        # --- Pack ------------------------------------------------------------
        print(">> Packing bundle ...")
        dist.mkdir(parents=True, exist_ok=True)
        archive = dist / f"{name}.tgz"
        with tarfile.open(archive, "w:gz") as tar:
            tar.add(pkg, arcname=name)
        stage_file(SELF_DIR / "install_bundle.sh", dist / "install.sh", 0o755)
        # Fixed names for the one-line installer (f.sevana.biz).
        stage_file(SELF_DIR / "install_bundle.sh", dist / "install-vq-db.sh", 0o755)
        stage_file(archive, dist / f"vq-db-latest-{goos}-{goarch}.tgz", 0o644)
        deb = None
        if args.deb and goos == "linux":
            deb = build_deb(pkg, version, goarch, dist)

    print()
    print("Built:")
    print(f"  {human_size(archive.stat().st_size)}  {archive}")
    if deb:
        print(f"  {human_size(deb.stat().st_size)}  {deb}")
    print(f"  (vq-db {version}, dashboard embedded, {goos}/{goarch})")
    print(f"Installer copied to {dist / 'install.sh'} — ship both to the target, then run:")
    print("   sudo ./install.sh            # picks the newest vq-db-*.tgz beside it")
    print("Or test in-place without installing (unpack the .tgz, then from inside it):")
    print("   ./run_test.sh               # serves the dashboard on :9156 with a local sqlite DB")
    return 0


# .deb maintainer scripts; like install_bundle.sh they never replace an existing
# vq-monitor.cfg and never delete data/. They take over what install_bundle.sh
# takes over: an install from before 2.8.2 (/opt/vq-monitor-db-go, its unit
# vq-monitor-db-go.service; the package was named vq-db already, so dpkg sees an
# upgrade and removes the old files itself) and a foreign vq-db.service (the old
# C++ vq-db) in /etc/systemd/system, which would override the packaged unit.
DEB_SCRIPTS = {
    "preinst": r"""#!/bin/sh
set -e
O=/opt/vq-monitor-db-go
if [ "$1" = install ] || [ "$1" = upgrade ]; then
    if command -v systemctl >/dev/null 2>&1; then
        # Before 2.8.2: remember whether it ran, then stop it.
        if systemctl is-enabled --quiet vq-monitor-db-go.service 2>/dev/null || \
           systemctl is-active --quiet vq-monitor-db-go.service 2>/dev/null; then
            mkdir -p "$O" && touch "$O/.vq-db-migrate-enable"
        fi
        [ ! -d /run/systemd/system ] || systemctl stop vq-monitor-db-go.service 2>/dev/null || true
        systemctl disable vq-monitor-db-go.service 2>/dev/null || true
    fi
    rm -f /etc/systemd/system/vq-monitor-db-go.service
    # A vq-db.service that is not ours (the old C++ vq-db).
    F=/etc/systemd/system/vq-db.service
    if [ -f "$F" ] && ! grep -q "^ExecStart=/opt/vq-db/bin/vq-db " "$F"; then
        echo "vq-db: stopping and disabling the previous vq-db service; its unit is kept as $F.cpp-backup" >&2
        if command -v systemctl >/dev/null 2>&1; then
            [ ! -d /run/systemd/system ] || systemctl stop vq-db.service 2>/dev/null || true
            systemctl disable vq-db.service 2>/dev/null || true
        fi
        mv -f "$F" "$F.cpp-backup"
    fi
fi
""",
    "postinst": r"""#!/bin/sh
set -e
P=/opt/vq-db
O=/opt/vq-monitor-db-go
U=vq-db.service
if [ "$1" = configure ]; then
    # Before 2.8.2: move the config, admin password and database over.
    start_migrated=no
    if [ -d "$O" ] && [ ! -e "$P/etc/vq-monitor.cfg" ]; then
        for f in vq-monitor.cfg admin-password.txt; do
            if [ -e "$O/etc/$f" ]; then mv "$O/etc/$f" "$P/etc/$f"; fi
        done
        if [ -e "$P/etc/vq-monitor.cfg" ]; then
            sed -i "s|$O/|$P/|g" "$P/etc/vq-monitor.cfg"
            echo "vq-db: moved the config, admin password and database from $O to $P"
        fi
        if [ -d "$O/data" ]; then
            find "$O/data" -mindepth 1 -maxdepth 1 -exec mv -t "$P/data" {} +
        fi
        if [ -e "$O/.vq-db-migrate-enable" ]; then start_migrated=yes; fi
        rm -f "$O/.vq-db-migrate-enable" "$O/etc/vq-monitor.cfg.sample"
        rm -rf "$O/bin" "$O/dashboard"
        rmdir "$O/data" "$O/etc" "$O" 2>/dev/null || true
    fi
    if [ ! -e "$P/etc/vq-monitor.cfg" ]; then
        install -m 0644 "$P/etc/vq-monitor.cfg.sample" "$P/etc/vq-monitor.cfg"
        # A new config gets a random admin password (as install.sh does): the
        # password in a root-only file, its hash in dashboard.admin-password.
        if grep -q "^    admin-password: *''" "$P/etc/vq-monitor.cfg"; then
            ( umask 077; head -c 18 /dev/urandom | base64 | tr -d '/+=\n' > "$P/etc/admin-password.txt" )
            hash="$("$P/bin/vq-db" --hash-password < "$P/etc/admin-password.txt" 2>/dev/null || true)"
            if [ -n "$hash" ]; then
                sed -i "s|^    admin-password: *''.*|    admin-password:     '$hash'|" "$P/etc/vq-monitor.cfg"
                chmod 600 "$P/etc/vq-monitor.cfg"
                echo "vq-db: admin panel password (/ui/admin/): see $P/etc/admin-password.txt (root only)"
            else
                rm -f "$P/etc/admin-password.txt"
            fi
        fi
    fi
    if [ -e "/etc/systemd/system/$U" ]; then
        echo "vq-db: /etc/systemd/system/$U (install.sh) overrides the packaged unit" >&2
    fi
    if [ -d /run/systemd/system ]; then
        systemctl daemon-reload
        if [ -z "$2" ] || [ "$start_migrated" = yes ]; then
            systemctl enable "$U"
            systemctl restart "$U" || true
        else
            systemctl try-restart "$U" || true
        fi
    elif [ -z "$2" ] && command -v systemctl >/dev/null 2>&1; then
        systemctl enable "$U" || true
    fi
fi
""",
    "prerm": r"""#!/bin/sh
set -e
U=vq-db.service
if [ "$1" = remove ] && command -v systemctl >/dev/null 2>&1; then
    [ ! -d /run/systemd/system ] || systemctl stop "$U" || true
    systemctl disable "$U" || true
fi
""",
    "postrm": r"""#!/bin/sh
set -e
# The database under data/ stays, even on purge.
if [ "$1" = purge ]; then rm -f /opt/vq-db/etc/vq-monitor.cfg /opt/vq-db/etc/admin-password.txt; fi
if [ -d /run/systemd/system ]; then systemctl daemon-reload || true; fi
""",
}

DEB_ARCH = {"amd64": "amd64", "arm64": "arm64", "arm": "armhf", "386": "i386"}


def build_deb(pkg: Path, version: str, goarch: str, dist: Path) -> Path:
    """Package a staged bundle directory as vq-db_<version>_<arch>.deb."""
    arch = DEB_ARCH.get(goarch, goarch)
    with tempfile.TemporaryDirectory() as td:
        root = Path(td) / "root"
        app = root / "opt/vq-db"
        doc = root / "usr/share/doc/vq-db"
        (app / "data").mkdir(parents=True)
        files = [
            ("bin/vq-db", app / "bin/vq-db", 0o755),
            ("vq-monitor.cfg.sample", app / "etc/vq-monitor.cfg.sample", 0o644),
            ("vq-db.service", root / "usr/lib/systemd/system/vq-db.service", 0o644),
            ("LICENSE", doc / "copyright", 0o644),
            ("NOTICE", doc / "NOTICE", 0o644),
            ("VERSION", doc / "VERSION", 0o644),
        ]
        for src, dst, mode in files:
            dst.parent.mkdir(parents=True, exist_ok=True)
            stage_file(pkg / src, dst, mode)
        size_kb = sum(f.stat().st_size for f in root.rglob("*") if f.is_file()) // 1024
        debian = root / "DEBIAN"
        debian.mkdir()
        (debian / "control").write_text(
            f"Package: vq-db\nVersion: {version}\nArchitecture: {arch}\n"
            "Maintainer: Sevana OU\nSection: net\nPriority: optional\n"
            f"Installed-Size: {size_kb}\n"
            "Description: VoIP monitoring database writer and dashboard (VQ suite)\n"
            " Subscribes to vq-core over ZeroMQ, stores its reports and serves the web\n"
            " dashboard on port 9146. Installs under /opt/vq-db.\n"
        )
        for name, text in DEB_SCRIPTS.items():
            (debian / name).write_text(text)
            os.chmod(debian / name, 0o755)
        for d in [root, *(p for p in root.rglob("*") if p.is_dir())]:
            os.chmod(d, 0o755)
        path = dist / f"vq-db_{version}_{arch}.deb"
        run(["dpkg-deb", "--root-owner-group", "-Zxz", "--build", str(root), str(path)])
    return path


def stage_file(src: Path, dst: Path, mode: int) -> None:
    shutil.copyfile(src, dst)
    os.chmod(dst, mode)


if __name__ == "__main__":
    raise SystemExit(main())
