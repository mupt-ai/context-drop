"""From the unpacked release: python3 /path/to/smoke.py /tmp/PRIVATE_SOCKET_DIR

Caller owns the disposable, socket-only PostgreSQL cluster (5432, local trust,
postgres role). Requires psql. The smoke owns only its newly created database.
"""

import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import time
import uuid
from http.client import HTTPConnection
from urllib.parse import urlencode


def probe(port, path, status, content_type=None):
    # Direct loopback only: no proxy, cookies, or redirects to login providers.
    conn = HTTPConnection('127.0.0.1', port, timeout=2)
    try:
        conn.request('GET', path)
        response = conn.getresponse()
        if response.status != status:
            raise RuntimeError(f'{path}: expected {status}, got {response.status}')
        if path == '/' and response.getheader('Location') != '/console/':
            raise RuntimeError('missing console redirect')
        if content_type and (response.headers.get_content_type() != content_type
                             or not response.read().strip()):
            raise RuntimeError(f'{path}: missing or invalid embedded asset')
    finally:
        conn.close()


def startup(binary, home, url):
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        port = listener.getsockname()[1]
    addr = f'127.0.0.1:{port}'
    env = {
        'HOME': home, 'DATABASE_URL': url, 'LISTEN_ADDR': addr,
        'SERVER_URL': 'http://' + addr, 'OWNER_EMAIL': 'owner@example.invalid',
        # Environment requires a login pair. Never initiate OAuth or enable extensions.
        'GITHUB_CLIENT_ID': 'unused', 'GITHUB_CLIENT_SECRET': 'unused',
    }
    proc = subprocess.Popen([binary], cwd=home, env=env, stdin=subprocess.DEVNULL,
                            stdout=sys.stderr)
    try:
        deadline = time.monotonic() + 30
        while True:
            if proc.poll() is not None:
                raise RuntimeError(f'server exited during startup ({proc.returncode})')
            try:
                probe(port, '/', 302)
                break
            except ConnectionRefusedError:
                if time.monotonic() >= deadline:
                    raise RuntimeError('server startup timed out') from None
                time.sleep(0.1)
        probe(port, '/console/', 200, 'text/html')
        probe(port, '/console/styles', 200, 'text/css')
        probe(port, '/console/app', 200, 'text/javascript')
        probe(port, '/discover', 401)
        if proc.poll() is not None:
            raise RuntimeError('server exited before shutdown')
        proc.terminate()
        if proc.wait(timeout=15) != 0:
            raise RuntimeError(f'unclean shutdown ({proc.returncode})')
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()


def main():
    if len(sys.argv) != 2 or not Path(sys.argv[1]).is_absolute():
        raise SystemExit(__doc__)
    directory = Path(sys.argv[1]).resolve(strict=True)
    info = directory.stat()
    if (info.st_uid != os.getuid() or info.st_mode & 0o077 or ',' in str(directory)
            or not (directory / '.s.PGSQL.5432').is_socket()):
        raise SystemExit('expected a private, caller-owned PostgreSQL socket directory')
    binary = Path('bin/cdrop-server').resolve(strict=True)
    db = 'smoke_' + uuid.uuid4().hex
    with tempfile.TemporaryDirectory(dir='/tmp') as home:
        def sql(statement):
            return subprocess.check_output(
                ['psql', '-XwAtq', '-v', 'ON_ERROR_STOP=1', '-h', str(directory),
                 '-p', '5432', '-U', 'postgres', '-d', 'postgres', '-c', statement],
                cwd=home, env={'PATH': os.environ['PATH'], 'HOME': home,
                               'PGPASSFILE': '/dev/null'}, timeout=15, text=True).strip()

        if sql("SELECT inet_server_addr() IS NULL AND current_setting('listen_addresses') = ''") != 't':
            raise SystemExit('expected socket-only PostgreSQL')
        query = urlencode({'host': str(directory), 'port': 5432, 'sslmode': 'disable'})
        url = f'postgresql://postgres@/{db}?{query}'
        sql(f'CREATE DATABASE {db} TEMPLATE template0')
        try:
            startup(binary, home, url)
            startup(binary, home, url)  # Reopen the migrated database.
        finally:
            sql(f'DROP DATABASE {db}')
    print('PASS: packaged server startup, console, anonymous denial, shutdown and restart')


if __name__ == '__main__':
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    try:
        main()
    except (OSError, RuntimeError, subprocess.SubprocessError) as error:
        sys.exit(f'FAIL: {error}')
