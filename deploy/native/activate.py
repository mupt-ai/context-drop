"""Select a staged native release without starting the service. See activate.md."""

import argparse
import fcntl
import hashlib
import os
from pathlib import Path
import re
import secrets
import stat
import subprocess
import sys

ROOT = Path('/opt/cdrop')
RELEASES = ROOT / 'releases'
CURRENT = ROOT / 'current'
UNIT = 'cdrop-native.service'
EMPTY = 'none'


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def digest(value):
    if not re.fullmatch('[0-9a-f]{64}', value):
        raise argparse.ArgumentTypeError('expected lowercase binary SHA-256')
    return value


def trusted(path, kind):
    info = path.lstat()
    require(kind(info.st_mode) and info.st_uid == 0 and not info.st_mode & 0o022,
            f'unsafe type, owner or permissions: {path}')
    return info


def verify_release(pin):
    release = RELEASES / pin
    trusted(release, stat.S_ISDIR)
    trusted(release / 'bin', stat.S_ISDIR)
    binary = release / 'bin/cdrop-server'
    info = trusted(binary, stat.S_ISREG)
    require(info.st_size and info.st_nlink == 1 and not info.st_mode & 0o6000
            and info.st_mode & 0o111 and os.access(binary, os.X_OK),
            f'unsafe or non-executable binary: {binary}')
    checksum = hashlib.sha256()
    with binary.open('rb') as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b''):
            checksum.update(block)
    require(checksum.hexdigest() == pin, f'binary digest mismatch: {pin}')


def verify_current(expected):
    try:
        info = CURRENT.lstat()
    except FileNotFoundError:
        require(expected == EMPTY, 'current is absent')
        return
    require(expected != EMPTY and stat.S_ISLNK(info.st_mode) and info.st_uid == 0,
            'unexpected or unsafe current entry')
    require(os.readlink(CURRENT) == str(RELEASES / expected), 'current target mismatch')


def require_stopped():
    properties = {'LoadState': 'loaded', 'ActiveState': 'inactive',
                  'SubState': 'dead', 'MainPID': '0', 'ControlPID': '0', 'Job': ''}
    result = subprocess.run(
        ['/usr/bin/systemctl', '--system', '--no-pager', 'show', '--all',
         '--property=' + ','.join(properties), UNIT],
        env={'PATH': '/usr/bin:/bin', 'LC_ALL': 'C'}, timeout=10,
        stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, check=True)
    expected = sorted(f'{key}={value}' for key, value in properties.items())
    require(sorted(result.stdout.splitlines()) == expected,
            f'{UNIT} must be loaded, inactive/dead and have no pending job')


def switch(source, target, directory):
    # One namespace change at the commit point; never unlink before replacement.
    if target == EMPTY:
        require_stopped()
        verify_current(source)
        CURRENT.unlink()
    else:
        pending = ROOT / ('.current-' + secrets.token_hex(16))
        pending.symlink_to(RELEASES / target)
        try:
            require_stopped()
            verify_current(source)
            os.replace(pending, CURRENT)
        finally:
            pending.unlink(missing_ok=True)
    os.fsync(directory)
    verify_current(target)
    require_stopped()


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument('action', choices=('activate', 'rollback'))
    parser.add_argument('previous', type=lambda s: s if s == EMPTY else digest(s),
                        help='previous binary SHA-256 or none for first install')
    parser.add_argument('release', type=digest, help='new binary SHA-256')
    parser.add_argument('--apply', action='store_true')
    parser.add_argument('--confirm-offline', action='store_true',
                        help='attest intake is closed and service starts are fenced')
    args = parser.parse_args()
    require(not args.apply or args.confirm_offline, 'apply requires --confirm-offline')
    require(not args.apply or os.geteuid() == 0, 'apply requires root')
    source, target = args.previous, args.release
    if args.action == 'rollback':
        source, target = target, source
    require(source != target, 'identical pins')
    for path in (ROOT.parent, ROOT, RELEASES):
        trusted(path, stat.S_ISDIR)
    directory = os.open(ROOT, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
        verify_current(source)
        for pin in (source, target):
            if pin != EMPTY:
                verify_release(pin)
        require_stopped()
        print('APPLY' if args.apply else 'DRY RUN', f'{CURRENT}: {source} -> {target}',
              flush=True)
        if args.apply:
            switch(source, target, directory)
            print(f'current={target}; {UNIT} remains stopped')
    finally:
        os.close(directory)


if __name__ == '__main__':
    try:
        main()
    except (RuntimeError, OSError, subprocess.SubprocessError) as error:
        sys.exit(f'Refused or incomplete: {error}. Keep offline; inspect current before retry.')
