#!/usr/bin/python3 -I
"""Bind an approved single-tenant slot to exactly one durable organization job."""
import json
import os
from pathlib import Path
import re
import sys
import tempfile
import time


def provision(root, job):
    slug = job['slug']
    if not re.fullmatch('[a-z][a-z0-9-]{1,30}[a-z0-9]', slug) or '--' in slug:
        raise ValueError('invalid slug')
    slot = root / slug
    # Each slot must be explicitly registered by infrastructure automation.
    # Its record and readiness marker are outside the worker's writable tree.
    if slot.is_symlink() or (slot / 'origin').read_text().strip() != job['url']:
        raise ValueError('unregistered slot')
    binding = slot / 'requests' / 'binding.json'
    encoded = json.dumps(job, sort_keys=True).encode()
    with tempfile.NamedTemporaryFile(dir=binding.parent) as tmp:
        os.fchmod(tmp.fileno(), 0o640)
        tmp.write(encoded)
        tmp.flush()
        os.fsync(tmp.fileno())
        try:
            os.link(tmp.name, binding)
        except FileExistsError:
            if binding.read_bytes() != encoded:
                raise ValueError('slot already bound')
        fd = os.open(binding.parent, os.O_DIRECTORY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
    # Only an independent, successfully started tenant can acknowledge this job.
    for _ in range(150):
        try:
            if (slot / 'status' / 'ready').read_text().strip() == job['id']:
                return
            raise ValueError('unexpected tenant')
        except FileNotFoundError:
            time.sleep(1)
    raise TimeoutError('tenant startup not confirmed')


if __name__ == '__main__':
    os.umask(0o077)
    try:
        provision(Path('/var/lib/cdrop-slots'), json.load(sys.stdin))
    except (OSError, ValueError, KeyError, TypeError):
        sys.exit('organization slot unavailable')
