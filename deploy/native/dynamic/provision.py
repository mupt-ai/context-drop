#!/usr/bin/python3 -I
"""One systemd socket activation per organizations.Job. No cloud control plane."""
import base64
import fcntl
import http.client
import json
import os
from pathlib import Path
import pwd
import re
import secrets
import socket
import ssl
import subprocess
import sys
import tempfile
import time
from urllib.parse import parse_qs, urlsplit

STATE = Path('/var/lib/cdrop-provision')
CLIENTS = Path('/etc/cdrop/clients.json')
UNITS = Path('/etc/systemd/system')
ROUTES = Path('/etc/nginx/cdrop')
PROVIDERS = {'google': 'https://accounts.google.com/o/oauth2/v2/auth',
             'github': 'https://github.com/login/oauth/authorize'}
UUID = r'[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}'
LABEL = r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?'


def require(condition):
    if not condition:
        raise ValueError('provisioning invariant failed')


def unique(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs))
    return result


def authorize(job, config):
    require(set(job) == {'id', 'slug', 'url', 'owner_id', 'owner_email'})
    require(re.fullmatch(UUID, job['id']) and re.fullmatch('person:' + UUID, job['owner_id']))
    slug = job['slug']
    require(re.fullmatch('[a-z][a-z0-9-]{1,30}[a-z0-9]', slug) and '--' not in slug)
    require(slug not in 'admin api app auth console dashboard docs help login mail root signup static status support www'.split())
    domain = config['domain']
    require(len(domain) <= 220 and re.fullmatch(rf'{LABEL}(?:\.{LABEL})+', domain))
    host = slug + '.' + domain
    require(job['url'] == 'https://' + host)
    email = job['owner_email']
    require(len(email.encode()) <= 254 and email.isprintable() and
            re.fullmatch(rf'[^@\s]{{1,64}}@{LABEL}(?:\.{LABEL})+', email, re.I | re.ASCII))
    if 'google_broker' in config:
        broker = config['google_broker']
        require('clients' not in config and re.fullmatch(rf'https://{LABEL}(?:\.{LABEL})+', broker))
        require(broker != job['url'] and slug not in config['reserved'])
        return host, dict(provider='google', client_id=job['url'], broker=broker,
                          memberships=config.get('memberships') is True,
                          plans=config.get('hire_plans') is True)
    clients = config['clients']
    client = clients[host]
    require(client['provider'] in PROVIDERS)
    for key in ('client_id', 'client_secret'):
        require(re.fullmatch('[A-Za-z0-9_.-]{1,256}', client[key]))
        require(sum(c[key] == client[key] for c in clients.values()) == 1)
    return host, client


def publish(path, data, *, update=False):
    # Outside of the private ledger, never overwrite a conflicting resource.
    if not update and path.exists():
        require(not path.is_symlink() and path.read_bytes() == data)
        return
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
        tmp = Path(f.name)
        f.write(data)
        f.flush()
        os.fsync(f.fileno())
    try:
        if update:
            os.replace(tmp, path)
        else:
            os.link(tmp, path)
    finally:
        tmp.unlink(missing_ok=True)
    fd = os.open(path.parent, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def run(*args, sql=''):
    return subprocess.run(args, check=True, input=sql, text=True, timeout=25,
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                          env={'PATH': '/usr/sbin:/usr/bin:/sbin:/bin'}).stdout.strip()


def postgres(sql):
    return run('/usr/sbin/runuser', '-u', 'postgres', '--', '/usr/bin/psql',
               '-XqAt', '-v', 'ON_ERROR_STOP=1', '-h', '/var/run/postgresql',
               '-d', 'postgres', sql='SET statement_timeout = 20000;\n' + sql)


def identity(name):
    try:
        user = pwd.getpwnam(name)
    except KeyError:
        return None
    require(user.pw_uid > 0 and user.pw_shell == '/usr/sbin/nologin')
    return user.pw_uid


def resources(name):
    require(re.fullmatch('cd[0-9a-f]{24}', name))
    # Distinguish absence from drift. Non-owner on the DB: only schema creation
    # and connection rights, no ability to reopen it to PUBLIC.
    row = postgres(f"""
SELECT (SELECT CASE WHEN rolsuper OR rolcreatedb OR rolcreaterole OR rolreplication
    OR rolbypassrls OR EXISTS (SELECT FROM pg_auth_members WHERE member=r.oid)
    THEN -1 ELSE oid::bigint END FROM pg_roles r WHERE rolname='{name}'),
    (SELECT CASE WHEN datdba <> 'postgres'::regrole THEN -1 ELSE oid::bigint END
    FROM pg_database WHERE datname='{name}');
""")
    role, db = row.split('|')
    require(role != '-1' and db != '-1')
    return [identity(name), role, db]


def reserve(job, client):
    records = [json.loads(p.read_bytes()) for p in STATE.glob('*.json')]
    used = set()
    match = None
    for record in records:
        old = record['job']
        used.add(record['port'])
        if old['slug'] == job['slug'] or old['id'] == job['id']:
            require(old == job and match is None)
            match = record
        else:
            require(record['client_id'] != client['client_id'])
    if match:
        require(match['client_id'] == client['client_id'])
        require(match.get('broker') == client.get('broker'))
        return match
    name = 'cd' + secrets.token_hex(12)
    require(not any(resources(name)))
    require(not (ROUTES / (job['slug'] + '.conf')).exists())
    port = next(p for p in range(800, 1000) if p not in used)
    with socket.socket() as check:
        check.bind(('127.0.0.1', port))
    record = dict(job=job, name=name, port=port, client_id=client['client_id'])
    if 'broker' in client:
        record['broker'] = client['broker']
    publish(STATE / (job['slug'] + '.json'), json.dumps(record).encode())
    return record


def initialize(record):
    name = record['name']
    uid, role, db = resources(name)
    if 'pins' in record:
        require(record['pins'] == [uid, role, db])
        return
    # An interrupted CREATE may have committed. Only resume in the random,
    # preflighted namespace, before the first service has ever been installed.
    if not uid:
        run('/usr/sbin/useradd', '--system', '--user-group', '--no-create-home',
            '--shell', '/usr/sbin/nologin', name)
    if not role:
        postgres(f'CREATE ROLE {name} NOLOGIN NOINHERIT;')
    if not db:
        postgres(f'CREATE DATABASE {name} TEMPLATE template0 ALLOW_CONNECTIONS false;')
    postgres(f"""
BEGIN;
REVOKE ALL ON DATABASE {name} FROM PUBLIC;
GRANT CONNECT, CREATE ON DATABASE {name} TO {name};
ALTER DATABASE {name} ALLOW_CONNECTIONS true;
ALTER ROLE {name} LOGIN CONNECTION LIMIT 6;
COMMIT;
""")
    pins = resources(name)
    require(all(pins))
    record['pins'] = pins
    publish(STATE / (record['job']['slug'] + '.json'), json.dumps(record).encode(), update=True)


def service(record, client):
    name, port, job = record['name'], record['port'], record['job']
    env = STATE / (name + '.env')
    provider = client['provider'].upper()
    if 'broker' in client:
        login = f"GOOGLE_BROKER_URL={client['broker']}"
        if client.get('memberships'):
            login += '\nORG_MEMBERSHIP_ROOT=/var/lib/cdrop-orgs'
            run('/usr/bin/install', '-d', '-o', name, '-g', 'cdrop-members', '-m', '2750',
                '/var/lib/cdrop-orgs/' + job['slug'])
    else:
        login = (f"{provider}_CLIENT_ID={client['client_id']}\n"
                 f"{provider}_CLIENT_SECRET={client['client_secret']}")
    owner = job['owner_email'].replace('\\', '\\\\').replace('"', '\\"')
    publish(env, f'''SERVER_URL={job['url']}
LISTEN_ADDR=127.0.0.1:{port}
DATABASE_URL=postgres://{name}@/{name}?host=/var/run/postgresql&pool_max_conns=4
OWNER_EMAIL="{owner}"
ALLOW_SIGNUP=false
{login}
'''.encode())
    unit = name + '.service'
    access = ('SupplementaryGroups=cdrop-members\nReadWritePaths=/var/lib/cdrop-orgs/' + job['slug'] + '\n'
              if client.get('memberships') else '')
    if client.get('plans'):
        # One root-readable key per tenant, stable across reconciliation.
        # A missing key for an existing vault is not a fresh installation.
        keyfile = STATE / (name + '.plans')
        directory = '/var/lib/cdrop-plans-' + name
        if not keyfile.exists():
            require(not Path(directory).exists())
            key = base64.b64encode(secrets.token_bytes(32)).decode('ascii')
            publish(keyfile, f'HIRE_PLANS_KEY={key}\n'.encode())
        require(keyfile.is_file() and not keyfile.is_symlink() and
                keyfile.stat().st_uid == 0 and not keyfile.stat().st_mode & 0o077)
        access += (f'StateDirectory=cdrop-plans-{name}\nStateDirectoryMode=0700\n'
                   f'EnvironmentFile={keyfile}\nEnvironment=HIRE_PLANS_DIR={directory}\n'
                   'Environment=HIRE_PLANS_ADAPTER=/opt/cdrop/gateway/index.mjs\n')
    publish(UNITS / unit, f'''[Unit]
After=postgresql.service network.target

[Service]
User={name}
Group={name}
{access}EnvironmentFile={env}
UnsetEnvironment=ORG_DOMAIN ORG_PROVISIONER
ExecStart=/opt/cdrop/current/bin/cdrop-server
Restart=on-failure
RestartSec=5
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
SocketBindDeny=any
SocketBindAllow=ipv4:tcp:{port}
NoNewPrivileges=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectHome=yes
ProtectSystem=strict
ProtectProc=invisible
RestrictNamespaces=yes
RestrictSUIDSGID=yes
UMask=0077
LimitCORE=0

[Install]
WantedBy=multi-user.target
'''.encode())
    run('/usr/bin/systemctl', 'daemon-reload')
    run('/usr/bin/systemctl', 'enable', '--now', unit)
    return unit


def route(record, host):
    path = ROUTES / (record['job']['slug'] + '.conf')
    listener = ('listen 127.0.0.1:799;' if 'broker' in record else
                f'listen 443 ssl;\n    if ($ssl_server_name != {host}) {{ return 421; }}')
    publish(path, f'''server {{
    {listener}
    server_name {host};
    if ($http_host !~* ^{host.replace('.', '[.]')}(:443)?$) {{ return 421; }}
    access_log off;
    error_log /dev/null;
    location / {{
        proxy_pass http://127.0.0.1:{record['port']};
        proxy_http_version 1.1;
        proxy_set_header Host {host};
        proxy_set_header X-Forwarded-Proto https;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $cdrop_connection;
        proxy_buffering off;
        proxy_read_timeout 1h;
    }}
}}
'''.encode())
    run('/usr/sbin/nginx', '-t')
    run('/usr/bin/systemctl', 'reload', 'nginx')


def probe(host, client):
    # Broker tenants must also be reachable over the external TLS edge.
    broker = client.get('broker')
    endpoint = broker + '/auth/broker/start' if broker else PROVIDERS[client['provider']]
    context = ssl.create_default_context()
    provider = client['provider']
    for path, status in [('/health', 204), ('/auth/session', 401),
                         (f'/auth/{provider}/start', 302)]:
        conn = http.client.HTTPSConnection(host, timeout=2, context=context)
        try:
            with socket.create_connection((host if broker else '127.0.0.1', 443), 2) as local:
                conn.sock = context.wrap_socket(local, server_hostname=host)
                conn.request('GET', path)
                response = conn.getresponse()
                if response.status != status:
                    return False
                if status == 302:
                    redirect = response.getheader('Location', '')
                    query = parse_qs(urlsplit(redirect).query)
                    return (redirect.partition('?')[0] == endpoint and
                            query.get('client_id') == [client['client_id']] and
                            query.get('redirect_uri') == [f'https://{host}/auth/{provider}/callback'])
        finally:
            conn.close()


def provision(job, config):
    host, client = authorize(job, config)
    with (STATE / 'lock').open('a') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        record = reserve(job, client)
        initialize(record)
        unit = service(record, client)
        # Wait for migrations and a live listener before exposing a new route.
        until = time.monotonic() + 45
        while True:
            try:
                with socket.create_connection(('127.0.0.1', record['port']), 1):
                    break
            except OSError:
                if time.monotonic() >= until:
                    raise TimeoutError
                time.sleep(1)
        route(record, host)
        until = time.monotonic() + 45
        while time.monotonic() < until:
            try:
                if probe(host, client):
                    run('/usr/bin/systemctl', 'is-active', '--quiet', unit)
                    return
            except (OSError, http.client.HTTPException):
                pass
            time.sleep(1)
        raise TimeoutError


if __name__ == '__main__':
    os.umask(0o077)
    try:
        require(os.geteuid() == 0)
        for path in (CLIENTS, STATE):
            require(path.stat().st_uid == 0 and not path.stat().st_mode & 0o077)
        require(int(Path('/proc/sys/net/ipv4/ip_unprivileged_port_start').read_text()) >= 1000)
        config = json.loads(CLIENTS.read_bytes(), object_pairs_hook=unique)
        if len(sys.argv) == 3 and sys.argv[1] == 'status':
            slug = sys.argv[2]
            require(re.fullmatch('[a-z][a-z0-9-]{1,30}[a-z0-9]', slug))
            record = json.loads((STATE / (slug + '.json')).read_bytes())
            host, client = authorize(record['job'], config)
            require(record['job']['slug'] == slug and record['pins'] == resources(record['name']))
            run('/usr/bin/systemctl', 'is-active', '--quiet', record['name'] + '.service')
            require(probe(host, client))
        else:
            require(len(sys.argv) == 1)
            raw = sys.stdin.buffer.read(4097)
            require(len(raw) <= 4096)
            provision(json.loads(raw.decode(), object_pairs_hook=unique), config)
    except Exception:
        sys.exit(1)
    print('OK')
