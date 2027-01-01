"""Read one approved conversation from a verified history.py v1 archive offline.

See README.md for the private request format. Never send output to a worker.
"""
import argparse
from contextlib import contextmanager
import gzip
import hashlib
import json
import os
from pathlib import Path
import stat
import sys
import tempfile
import zlib


def require(condition):
    if not condition:
        raise ValueError


def private(info):
    require(info.st_uid == os.getuid() and not info.st_mode & 0o077)


@contextmanager
def source(path):
    private(path.parent.lstat())
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, 'rb') as stream:
        info = os.fstat(fd)
        require(stat.S_ISREG(info.st_mode))
        private(info)
        yield stream


def unique(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs))
    return result


def record(stream, limit=64 * 1024 * 1024):
    line = stream.readline(limit + 1)
    require(len(line) <= limit and line.endswith(b'\n'))
    row = json.loads(line.decode('utf-8'), object_pairs_hook=unique)
    require(isinstance(row, dict))
    return row


def selection(path):
    with source(path) as stream:
        request = record(stream, 16384)
        require(not stream.read(1))
    require(request.keys() == {'sha256', 'org', 'conv', 'participants'})
    parties = request['participants']
    require(isinstance(parties, list) and len(parties) == 2)
    for party in parties:
        require(isinstance(party, dict) and party.keys() == {'id', 'kind'})
        require(isinstance(party['kind'], str))
    for value in (request['org'], request['conv'], parties[0]['id'], parties[1]['id']):
        require(isinstance(value, str) and value.strip())
    require(parties[0]['id'] != parties[1]['id'])
    return request


class HashReader:
    """Bind verification to the compressed bytes actually consumed by gzip."""
    def __init__(self, stream):
        self.stream = stream
        self.digest = hashlib.sha256()

    def read(self, size):
        data = self.stream.read(size)
        self.digest.update(data)
        return data


def messages(stream, request):
    org = request['org']
    header = record(stream)
    require(header == {'version': 1, 'org': org} and type(header['version']) is int)
    parties = request['participants']
    for table in ('messages', 'web_messages', 'message_receipts', 'extension_log'):
        header = record(stream)
        count = header['count']
        require(header == {'table': table, 'count': count} and type(count) is int and count >= 0)
        for _ in range(count):
            row = record(stream)
            require(row['org'] == org)
            if table != 'messages' or row['conv'] != request['conv']:
                continue
            endpoints = [{'id': row[key], 'kind': row[key + '_kind']}
                         for key in ('sender', 'recipient')]
            if endpoints != parties and endpoints != parties[::-1]:
                continue
            # Never follow references or include arbitrary columns, even on matching rows.
            fields = ('id', 'kind', 'sender', 'recipient', 'body', 'answer')
            require(all(isinstance(row[key], str) for key in fields))
            require(type(row['at']) is int and type(row['answer_at']) is int)
            yield {key: row[key] for key in (*fields, 'at', 'answer_at')}
    require(not stream.read(1))


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument('--archive', type=Path, required=True)
    parser.add_argument('--request', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    request = selection(args.request)
    private(args.output.parent.lstat())
    with tempfile.TemporaryDirectory(dir=args.output.parent) as scratch:
        path = Path(scratch) / 'conversation.jsonl'
        count = 0
        with source(args.archive) as archive, path.open('x', encoding='ascii') as output:
            reader = HashReader(archive)
            with gzip.GzipFile(fileobj=reader, mode='rb') as stream:
                for message in messages(stream, request):
                    output.write(json.dumps(message) + '\n')
                    count += 1
            require(count and reader.digest.hexdigest() == request['sha256'])
            output.flush()
            os.fsync(output.fileno())
        os.link(path, args.output)
    print(json.dumps({'messages': count}))


if __name__ == '__main__':
    os.umask(0o077)
    try:
        main()
    except (OSError, ValueError, KeyError, TypeError, EOFError, RecursionError, zlib.error):
        sys.exit('History read failed. Check private storage, archive integrity and exact selection.')
