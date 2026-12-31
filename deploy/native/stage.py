#!/usr/bin/python3 -I
"""Offline native release staging. See stage.md for the activation boundary."""

import argparse
import fcntl
import hashlib
import os
from pathlib import Path
import re
import stat
import sys
import tarfile
import tempfile


BASE = Path('/opt/cdrop')
RELEASES = BASE / 'releases'
CURRENT = BASE / 'current'
CONFIG = Path('/etc/cdrop/native.conf')
SERVER = 'bin/cdrop-server'
UNIT = 'cdrop-native.service'
SERVICE = b'''[Unit]
Description=Context Drop native server
After=network.target

[Service]
Type=exec
DynamicUser=yes
EnvironmentFile=/etc/cdrop/native.conf
ExecStart=/usr/bin/env LISTEN_ADDR=127.0.0.1:8080 ALLOW_SIGNUP=false /opt/cdrop/current/bin/cdrop-server
Restart=on-failure
RestartSec=5s
TimeoutStopSec=30s
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
UMask=0077
'''


def require(condition, message):
    if not condition:
        raise SystemExit(message)


def directory(path, create=False):
    if create:
        path.mkdir(mode=0o755, exist_ok=True)
    info = path.lstat()
    require(stat.S_ISDIR(info.st_mode) and info.st_uid == 0
            and not info.st_mode & 0o022 and info.st_mode & 0o001,
            f'unsafe or inaccessible directory: {path}')


def check_file(path, mode):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid == 0
            and info.st_nlink == 1 and stat.S_IMODE(info.st_mode) == mode,
            f'unexpected file type, owner, links or mode: {path}')


def config_metadata():
    directory(CONFIG.parent.parent)
    # The system manager, not the service user, reads the private file.
    parent = CONFIG.parent.lstat()
    require(stat.S_ISDIR(parent.st_mode) and parent.st_uid == 0
            and not parent.st_mode & 0o022, 'unsafe config directory')
    check_file(CONFIG, 0o600)
    require(CONFIG.stat().st_size > 0, 'empty operator config')


def copy_hash(source, output=None):
    digest = hashlib.sha256()
    while chunk := source.read(1024 * 1024):
        digest.update(chunk)
        if output is not None:
            output.write(chunk)
    return digest.digest()


def unpack(package, sha, binary):
    # Parse only the exact bytes that passed the independent digest check.
    with tempfile.TemporaryFile(dir=RELEASES) as snapshot:
        with package.open('rb') as source:
            require(stat.S_ISREG(os.fstat(source.fileno()).st_mode), 'not a local file')
            require(copy_hash(source, snapshot).hex() == sha, 'package SHA-256 mismatch')
        snapshot.seek(0)
        found = False
        with tarfile.open(fileobj=snapshot, mode='r:gz') as archive:
            for member in archive:
                if member.name != SERVER:
                    continue
                require(not found and member.isfile() and member.size >= 64,
                        'duplicate or invalid server member')
                found = True
                with archive.extractfile(member) as source:
                    digest = copy_hash(source, binary)
        require(found, 'missing bin/cdrop-server')
    binary.seek(0)
    header = binary.read(20)
    machine = {'x86_64': 62, 'aarch64': 183}.get(os.uname().machine)
    require(header.startswith(b'\x7fELF\x02\x01\x01') and header[7] in (0, 3)
            and int.from_bytes(header[16:18], 'little') in (2, 3)
            and int.from_bytes(header[18:20], 'little') == machine,
            'expected a native Linux amd64 or arm64 ELF executable')
    binary.seek(0)
    return digest


def verify(release, digest):
    directory(release)
    directory(release / 'bin')
    require(set(os.listdir(release)) == {'bin', UNIT}
            and os.listdir(release / 'bin') == ['cdrop-server'], 'unexpected release layout')
    check_file(release / SERVER, 0o755)
    check_file(release / UNIT, 0o644)
    require((release / UNIT).read_bytes() == SERVICE, 'unit mismatch')
    with (release / SERVER).open('rb') as server:
        require(copy_hash(server) == digest, 'installed binary mismatch')


def stage(release, binary, digest):
    release.mkdir(mode=0o700)  # exclusive, including dangling links and empty directories
    created = []
    try:
        (release / 'bin').mkdir()
        created.append(release / 'bin')
        with (release / SERVER).open('xb') as server:
            created.append(release / SERVER)
            copy_hash(binary, server)
            os.fchmod(server.fileno(), 0o755)
        with (release / UNIT).open('xb') as unit:
            created.append(release / UNIT)
            unit.write(SERVICE)
        release.chmod(0o755)
        verify(release, digest)
    except BaseException:
        for path in reversed(created):
            if path == release / 'bin':
                path.rmdir()
            else:
                path.unlink()
        release.rmdir()
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=('stage', 'verify', 'unstage'))
    parser.add_argument('--package', type=Path, required=True)
    parser.add_argument('--sha256', required=True)
    args = parser.parse_args()
    require(sys.platform == 'linux' and os.geteuid() == 0, 'requires Linux root')
    require(re.fullmatch('[0-9a-f]{64}', args.sha256), 'expected lowercase SHA-256')
    os.umask(0o022)
    create = args.action == 'stage'
    directory(BASE.parent)
    directory(BASE, create)
    directory(RELEASES, create)
    lock = os.open(BASE, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if args.action != 'unstage':
            config_metadata()
        with tempfile.TemporaryFile(dir=RELEASES) as binary:
            digest = unpack(args.package, args.sha256, binary)
            release = RELEASES / digest.hex()
            if args.action != 'verify' and os.path.lexists(CURRENT):
                require(CURRENT.is_symlink(), 'current must be a symlink')
                selected = CURRENT.resolve(strict=True)
                require(selected.parent == RELEASES and selected.is_dir()
                        and re.fullmatch('[0-9a-f]{64}', selected.name)
                        and os.readlink(CURRENT) in (str(selected), str(selected.relative_to(BASE)))
                        and selected != release and not (release.exists() and selected.samefile(release)),
                        'current is invalid or selects this release')
            if create:
                stage(release, binary, digest)
            else:
                verify(release, digest)
                if args.action == 'unstage':
                    (release / UNIT).unlink()
                    (release / SERVER).unlink()
                    (release / 'bin').rmdir()
                    release.rmdir()
        print(f'{args.action} OK: {release}')
    finally:
        os.close(lock)


if __name__ == '__main__':
    try:
        main()
    except (OSError, tarfile.TarError, EOFError, RuntimeError) as error:
        sys.exit(f'staging failed: {error}')
