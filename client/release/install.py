"""Install a verified native CLI alongside, never over, an existing client."""

import argparse
import hashlib
from pathlib import Path
import shutil
import tarfile
import tempfile


def install(source, digest):
    root = Path.home() / '.cdrop-native'
    binary = root / 'bin' / 'cdrop'
    # Verify the same bytes we extract, even if the download is replaced.
    with source.open('rb') as download, tempfile.TemporaryFile() as snapshot:
        checksum = hashlib.sha256()
        for block in iter(lambda: download.read(1024 * 1024), b''):
            checksum.update(block)
            snapshot.write(block)
        if checksum.hexdigest() != digest:
            raise ValueError('SHA-256 mismatch')
        snapshot.seek(0)
        with tarfile.open(fileobj=snapshot, mode='r:gz') as archive:
            member = archive.next()
            if (not member or member.name != 'cdrop' or not member.isfile()
                    or not member.size or not member.mode & 0o100 or archive.next()):
                raise ValueError('expected a single executable cdrop')
            # Never extract paths, links or permissions supplied by the archive.
            # Exclusive mkdir also rejects an existing symlink to a legacy home.
            root.mkdir(mode=0o700)
            binary.parent.mkdir(mode=0o700)
            with archive.extractfile(member) as src, binary.open('xb') as dst:
                shutil.copyfileobj(src, dst)
            binary.chmod(0o700)
    return binary


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('archive', type=Path)
    parser.add_argument('sha256', help='trusted SHA-256 from the reviewed workflow run')
    args = parser.parse_args()
    try:
        print(install(args.archive, args.sha256))
    except (OSError, EOFError, ValueError, tarfile.TarError) as error:
        parser.exit(1, f'Installation failed: {error}\n')
