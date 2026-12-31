"""Preserve one organization's history from an isolated PostgreSQL restore.

Use only with a restricted reader on an encrypted host. Outputs counts only.
The archive is sensitive data, not a live importer or a source of access grants.
"""
import argparse
import gzip
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import zlib


TABLES = {
    'messages': 'id',
    'web_messages': 'message_id',
    'message_receipts': 'id',
    'extension_log': 'name, seq',
}


def query():
    # Never join to current hires, people or messages. Deleted participants,
    # unmatched attachments, and pre-session journal paths must survive too.
    statements = ["SELECT count(*) FROM public.orgs WHERE id=:'org';"]
    for table, order in TABLES.items():
        source = f"public.{table} AS r WHERE org=:'org'"
        if table == 'extension_log':
            source += " AND name LIKE 'agents-log/%'"
        statements.append(f'SELECT count(*) FROM {source};')
        statements.append(f'SELECT row_to_json(r) FROM {source} ORDER BY {order};')
    return '\n'.join(statements)


def records(stream, org, counts):
    if stream.readline() != b'1\n':
        raise ValueError('missing org')
    yield json.dumps({'version': 1, 'org': org}).encode() + b'\n'
    for table in TABLES:
        count = int(stream.readline())
        counts[table] = count
        yield json.dumps({'table': table, 'count': count}).encode() + b'\n'
        for _ in range(count):
            line = stream.readline()
            if not line.endswith(b'\n') or json.loads(line)['org'] != org:
                raise ValueError('wrong organization or truncated input')
            yield line


def copy_and_compare(args, path):
    # One stable snapshot. Re-read the original rows after closing the gzip
    # writer and compare every byte, including opaque nested text and ordering.
    sql = 'BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;\nSET LOCAL statement_timeout=\'10min\';\n'
    sql += query() + '\n' + query() + '\nROLLBACK;'
    cmd = ['psql', '-XqAtw', '-v', 'ON_ERROR_STOP=1', '-v', 'FETCH_COUNT=100',
           '-v', 'org=' + args.org, '-h', args.host, '-p', str(args.port),
           '-U', args.user, '-d', args.database]
    env = {k: os.environ[k] for k in ('PATH', 'PGPASSFILE', 'PGSSLROOTCERT') if k in os.environ}
    env.update(PGCLIENTENCODING='UTF8', PGCONNECT_TIMEOUT='10', PGSSLMODE='verify-ca',
               PGOPTIONS='-c search_path=pg_catalog -c default_transaction_read_only=on')
    counts = {}
    with subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.DEVNULL, env=env) as client:
        try:
            client.stdin.write(sql.encode())
            client.stdin.close()
            with gzip.open(path, 'wb', compresslevel=3) as out:
                out.writelines(records(client.stdout, args.org, counts))
            with gzip.open(path, 'rb') as saved:
                for line in records(client.stdout, args.org, {}):
                    if saved.readline() != line:
                        raise ValueError('mismatch')
                if saved.read(1) or client.stdout.read(1) or client.wait():
                    raise ValueError('unexpected output or database failure')
        finally:
            if client.poll() is None:
                client.kill()
    return counts


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--org', required=True)
    parser.add_argument('--host', required=True, help='private Unix socket directory or verified loopback tunnel')
    parser.add_argument('--port', type=int, default=5432)
    parser.add_argument('--database', required=True)
    parser.add_argument('--user', required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    if not args.org or not (args.host == '127.0.0.1' or args.host.startswith('/')) or ',' in args.host:
        parser.error('expected a nonempty org and a single local endpoint')
    if not args.database.isidentifier():
        parser.error('expected a plain database name')
    parent = args.output.parent
    info = parent.stat()
    if info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) & 0o077:
        parser.error('output directory must be private and caller-owned')
    if os.path.lexists(args.output):
        parser.error('refusing to replace existing output')
    with tempfile.TemporaryDirectory(dir=parent) as scratch:
        path = Path(scratch) / 'history.gz'
        counts = copy_and_compare(args, path)
        with path.open('rb') as f:
            os.fsync(f.fileno())
        os.link(path, args.output)
    print(json.dumps({'verified': counts}))


if __name__ == '__main__':
    os.umask(0o077)
    try:
        main()
    except (OSError, ValueError, KeyError, TypeError, EOFError, zlib.error, subprocess.SubprocessError):
        sys.exit('History preservation failed. Check the isolated reader, snapshot, and private storage.')
