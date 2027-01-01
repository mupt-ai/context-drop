#!/usr/bin/python3 -I
"""Start a preconfigured dedicated tenant only after its first owner is assigned."""
import json
import os
import re
import sys
from pathlib import Path


def valid_owner(email):
    local, _, domain = email.partition('@')
    return bool(local and domain and '@' not in domain and not any(c.isspace() for c in email))


def activate(slot):
    raw = (slot / 'requests/binding.json').read_bytes()
    job = json.loads(raw)
    origin = (slot / 'origin').read_text().strip()
    if not (origin == job['url'] == os.environ['SERVER_URL'] and
            job['slug'] == slot.name and origin.startswith('https://' + slot.name + '.') and
            valid_owner(job['owner_email']) and
            re.fullmatch('[0-9a-f-]{36}', job['id'])):
        raise ValueError('unexpected tenant')
    # Refuse rebinding even if the controller loses its request directory.
    pinned = slot / 'status/tenant.json'
    try:
        with pinned.open('xb') as f:
            f.write(raw)
            f.flush()
            os.fsync(f.fileno())
    except FileExistsError:
        if pinned.read_bytes() != raw:
            raise ValueError('existing tenant differs')
    os.environ.update(OWNER_EMAIL=job['owner_email'], ALLOW_SIGNUP='false')
    for k in ('ORG_DOMAIN', 'ORG_PROVISIONER'):
        os.environ.pop(k, None)
    os.execl('/opt/cdrop/current/bin/cdrop-server', 'cdrop-server')


def ready(slot):
    # Called by the service manager after startup, never by the controller.
    import http.client
    import time
    from urllib.parse import urlsplit
    job = json.loads((slot / 'status/tenant.json').read_bytes())
    addr = urlsplit('http://' + os.environ['LISTEN_ADDR'])
    if addr.hostname != '127.0.0.1' or not addr.port:
        raise ValueError('expected loopback tenant address')
    for _ in range(60):
        try:
            client = http.client.HTTPConnection('127.0.0.1', addr.port, timeout=2)
            client.request('GET', '/auth/session')
            if client.getresponse().status == 401:
                tmp = slot / 'status/ready.tmp'
                tmp.write_text(job['id'])
                tmp.chmod(0o640)
                tmp.replace(slot / 'status/ready')
                return
        except OSError:
            pass
        finally:
            client.close()
        time.sleep(1)
    raise TimeoutError('tenant not ready')


if __name__ == '__main__':
    os.umask(0o077)
    name = sys.argv[2]
    if not re.fullmatch('[a-z][a-z0-9-]{1,30}[a-z0-9]', name):
        sys.exit('invalid slot name')
    slot = Path('/var/lib/cdrop-slots') / name
    try:
        {'activate': activate, 'ready': ready}[sys.argv[1]](slot)
    except (OSError, KeyError, TypeError, ValueError):
        sys.exit('slot operation failed')
