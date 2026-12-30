#!/usr/bin/env python3
"""Build or smoke-test a local Incus VM image in an explicit project."""
import argparse
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile
import time
import uuid

ROOT = Path(__file__).resolve().parents[3]
GUEST = ROOT / "deploy/cloud/guest"
FILES = ("install", "guest.py", "cdrop-guest.service", "cdrop-inspect")


def digest(value):
    if not re.fullmatch("[0-9a-f]{64}", value):
        raise argparse.ArgumentTypeError("expected a full lowercase SHA-256")
    return value


def name(value):
    if not re.fullmatch("[A-Za-z0-9][A-Za-z0-9_-]*", value):
        raise argparse.ArgumentTypeError("invalid Incus name")
    return value


class Incus:
    def __init__(self, args):
        self.args = args
        self.vm = "pi-test-" + secrets.token_hex(8)
        self.target = "local:" + self.vm
        self.pool = "local:" + args.pool

    def call(self, *args, data=b"", timeout=180):
        return subprocess.run(["incus", "--project", self.args.project, *args],
                              check=True, input=data, timeout=timeout).returncode

    def execute(self, *args, **kw):
        self.call("exec", self.target, "--", *args, **kw)

    def shell(self, script, **kw):
        self.execute("/bin/sh", "-ec", script, **kw)

    @contextmanager
    def boot(self, workspace=False):
        self.call("init", "local:" + self.args.image, self.target, "--vm",
                  "--storage", self.args.pool, "-c", "boot.autostart=false",
                  "-c", "limits.cpu=2", "-c", "limits.memory=2GiB")
        try:
            if workspace:
                self.call("config", "device", "add", self.target, "workspace",
                          "disk", "pool=" + self.args.pool, "source=" + self.vm,
                          "path=/workspace")
            self.call("start", self.target)
            for _ in range(60):
                try:
                    self.shell("mountpoint -q /workspace" if workspace else "true", timeout=10)
                    break
                except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
                    time.sleep(2)
            else:
                raise RuntimeError("incus-agent or workspace unavailable")
            self.shell('''
                . /etc/os-release
                test "$ID:$VERSION_ID" = debian:13
                test "$(findmnt -n -o FSTYPE -T /run)" = tmpfs
                test "$(wc -l </proc/swaps)" -eq 1
            ''')
            yield
        finally:
            self.call("delete", self.target, "--force")


def build(host):
    args = host.args
    node = args.node.resolve(strict=True)
    with node.open("rb") as f:
        if hashlib.file_digest(f, "sha256").hexdigest() != args.sha256:
            raise ValueError("Node archive checksum mismatch")
    for filename in FILES:
        if not (GUEST / filename).is_file():
            raise FileNotFoundError(GUEST / filename)
    with tempfile.TemporaryDirectory() as tmp:
        binary = Path(tmp) / "cdrop"
        subprocess.run(["go", "build", "-mod=readonly", "-trimpath", "-o", binary,
                        "./cmd/cdrop"], check=True, cwd=ROOT,
                       env=dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOARCH=args.arch))
        with host.boot():
            host.shell("mkdir -m700 /run/pi-build")
            for path in [binary, node, *(GUEST / f for f in FILES)]:
                dest = "node.tar.xz" if path == node else path.name
                host.call("file", "push", str(path), host.target + "/run/pi-build/" + dest)
            host.shell(f'''
                cd /run/pi-build
                test "$(dpkg --print-architecture)" = {args.arch}
                echo "{args.sha256}  node.tar.xz" | sha256sum -c -
                install -m755 cdrop /usr/local/bin/cdrop
                NODE_ARCHIVE=/run/pi-build/node.tar.xz sh ./install
                test "$(node -p 'process.versions.node.split(".")[0]')" = 24
                test -x /usr/local/bin/cdrop-inspect
                test ! -e /run/cdrop
                apt-get clean
                npm cache clean --force
                test ! -d /etc/ssh || find /etc/ssh -maxdepth 1 -name "ssh_host_*" -delete
                test ! -e /var/lib/systemd/random-seed || unlink /var/lib/systemd/random-seed
                truncate -s0 /etc/machine-id
            ''', timeout=1800)
            host.call("stop", host.target, "--timeout", "90")
            # Publish without an alias so existing images cannot be replaced.
            host.call("publish", host.target, "local:", timeout=900)


def smoke(host):
    # Only this random volume is ever snapshotted. Never pass user credentials.
    host.call("storage", "volume", "create", host.pool, host.vm)
    snapshot = False
    try:
        with host.boot(workspace=True):
            host.shell('''
                test ! -e /run/cdrop
                test -x /usr/local/bin/cdrop-guest
                test -x /usr/local/bin/cdrop-inspect
                for tool in cdrop pi tmux git gh chromium; do command -v "$tool"; done
                test "$(node -p 'process.versions.node.split(".")[0]')" = 24
            ''')
            grant = dict(machine="cloud-smoke", org="smoke", server="https://127.0.0.1",
                         token="synthetic-machine-token", session_id=str(uuid.uuid4()),
                         repo="", resume=False,
                         credentials={"opencode": {"opencode": {"type": "api", "key": "synthetic-api-key"}}})
            host.execute("/usr/local/bin/cdrop-guest", data=json.dumps(grant).encode())
            host.shell('''
                test -s /run/cdrop/home/.pi/agent/auth.json
                test -s /run/cdrop/home/.context-drop/org.json
                runuser -u pi -- sh -ec '
                    echo file > /workspace/repo/smoke
                    echo session > /workspace/.sessions/smoke
                    HOME=/run/cdrop/home /usr/local/bin/cdrop-inspect >/dev/null
                '
            ''')
            host.call("stop", host.target, "--timeout", "90")
        host.call("storage", "volume", "snapshot", "create", host.pool, host.vm, "idle")
        snapshot = True
        with host.boot(workspace=True):
            host.shell('''
                test ! -e /run/cdrop
                test "$(cat /workspace/repo/smoke)" = file
                test "$(cat /workspace/.sessions/smoke)" = session
                status=0
                grep -raqE 'synthetic-machine-token|synthetic-api-key' /workspace || status=$?
                test "$status" = 1
            ''')
    finally:
        try:
            if snapshot:
                host.call("storage", "volume", "snapshot", "delete", host.pool, host.vm, "idle")
        finally:
            host.call("storage", "volume", "delete", host.pool, host.vm)


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(required=True)
    for fn in (build, smoke):
        cmd = commands.add_parser(fn.__name__)
        cmd.set_defaults(fn=fn)
        cmd.add_argument("--project", type=name, required=True)
        cmd.add_argument("--pool", type=name, required=True)
        cmd.add_argument("--image", type=digest, required=True)
        if fn is build:
            cmd.add_argument("--node", type=Path, required=True)
            cmd.add_argument("--sha256", type=digest, required=True)
            cmd.add_argument("--arch", choices=("amd64", "arm64"), required=True)
    args = parser.parse_args(argv)
    if args.project == "default":
        parser.error("use a dedicated Incus project")
    host = Incus(args)
    print(f"Project {args.project}, temporary resource {host.vm}", file=sys.stderr)
    args.fn(host)


if __name__ == "__main__":
    main(sys.argv[1:])
