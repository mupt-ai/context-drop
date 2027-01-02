"""Offline synthetic controller jobs. No host administration, listeners or DNS."""
import io
import json
import socket
from pathlib import Path
import shlex
import tempfile
import unittest
from unittest.mock import Mock, patch

import provision as adapter
import submit


JOB = dict(id='12345678-0000-0000-0000-000000000001', slug='north',
           url='https://north.orgs.test', owner_email='one+owner@example.test',
           owner_id='person:12345678-0000-0000-0000-000000000002')
SOUTH = dict(JOB, slug='south', url='https://south.orgs.test',
             id='12345678-0000-0000-0000-000000000003', owner_email='two@example.test')
GOOGLE = dict(provider='google', client_id='one.apps.googleusercontent.com', client_secret='dummy-one')
GITHUB = dict(provider='github', client_id='two', client_secret='dummy-two')
CONFIG = dict(domain='orgs.test', clients={'north.orgs.test': GOOGLE, 'south.orgs.test': GITHUB})


class Transport(unittest.TestCase):
    def test_only_complete_acknowledgement_succeeds(self):
        request = json.dumps(JOB).encode()
        for reply, success in [(b'OK\n', True), (b'', False), (b'OK', False), (b'OK\n!', False)]:
            client, server = socket.socketpair()
            with self.subTest(reply=reply), client, server, patch.object(submit, 'socket') as transport, \
                    patch.object(submit, 'sys') as process:
                process.stdin.buffer = io.BytesIO(request)
                transport.socket.return_value.__enter__.return_value = Mock(wraps=client)
                endpoint = transport.socket.return_value.__enter__.return_value
                endpoint.connect = Mock()  # already connected, no filesystem socket
                transport.SHUT_WR = socket.SHUT_WR
                server.sendall(reply)
                server.shutdown(socket.SHUT_WR)
                self.assertEqual(submit.submit(), success)
                server.settimeout(1)
                with server.makefile('rb') as stream:
                    self.assertEqual(stream.read(), request)


class Delivery(unittest.TestCase):
    def setUp(self):
        root = tempfile.TemporaryDirectory()
        self.addCleanup(root.cleanup)
        self.state = Path(root.name)
        for key in ('STATE', 'UNITS', 'ROUTES'):
            path = self.state / key
            path.mkdir()
            self.enterContext(patch.object(adapter, key, path))
        self.enterContext(patch.object(adapter, 'socket'))
        self.enterContext(patch.object(adapter, 'run'))
        self.enterContext(patch.object(adapter, 'probe', return_value=True))
        self.resources = self.enterContext(patch.object(adapter, 'resources'))

    def test_invalid_request_never_claims_a_slot(self):
        for change in (dict(url='https://north.orgs.test:443'), dict(slug='../north'),
                       dict(owner_email='a@test.test\nALLOW_SIGNUP=true'), dict(owner_id='admin'),
                       dict(id='invalid'), dict(port=1000),
                       dict(slug='unknown', url='https://unknown.orgs.test')):
            with self.subTest(change=change), self.assertRaises((ValueError, KeyError)):
                adapter.provision(dict(JOB, **change), CONFIG)
        with self.assertRaises(ValueError):
            adapter.provision(JOB, dict(CONFIG, clients=dict.fromkeys(CONFIG['clients'], GOOGLE)))
        self.resources.assert_not_called()
        self.assertFalse(list(adapter.STATE.glob('*.json')))

    def test_partial_create_redelivery_and_conflicts(self):
        empty, partial, pins = [None, '', ''], [801, '10', ''], [801, '10', '11']
        self.resources.side_effect = [empty, empty, partial, pins, pins]
        with patch.object(adapter, 'postgres', side_effect=[None, TimeoutError]):
            with self.assertRaises(TimeoutError):
                adapter.provision(JOB, CONFIG)
        before = json.loads((adapter.STATE / 'north.json').read_bytes())
        adapter.provision(JOB, CONFIG)
        adapter.provision(JOB, CONFIG)
        after = json.loads((adapter.STATE / 'north.json').read_bytes())
        self.assertEqual(after, dict(before, pins=pins))
        for change in [dict(owner_email='other@example.test'), dict(id=SOUTH['id']),
                       dict(slug='south', url=SOUTH['url'])]:
            with self.assertRaises(ValueError):
                adapter.provision(dict(JOB, **change), CONFIG)
        self.resources.side_effect = [[801, '10', '12']]
        with self.assertRaises(ValueError):
            adapter.provision(JOB, CONFIG)
        self.assertEqual(len(list(adapter.UNITS.iterdir())), 1)

    def test_broker_tenant_uses_its_own_origin_without_provider_credentials(self):
        cfg = dict(domain='orgs.test', google_broker='https://login.example.test', reserved=['south'])
        with self.assertRaises(ValueError):
            adapter.provision(SOUTH, cfg)
        empty = [None, '', '']
        self.resources.side_effect = [empty, empty, [801, '10', '11']]
        adapter.provision(JOB, cfg)
        env = dict(pair.split('=', 1) for pair in shlex.split(next(adapter.STATE.glob('*.env')).read_text()))
        self.assertEqual(env['GOOGLE_BROKER_URL'], cfg['google_broker'])
        self.assertEqual(env['SERVER_URL'], JOB['url'])
        self.assertNotIn('GOOGLE_CLIENT_SECRET', env)

    def test_distinct_runtime_configuration_and_private_owner_binding(self):
        empty = [None, '', '']
        self.resources.side_effect = [empty, empty, [801, '10', '11'], empty, empty, [802, '12', '13']]
        adapter.provision(JOB, CONFIG)
        adapter.provision(SOUTH, CONFIG)
        environments = {}
        for path in adapter.STATE.glob('*.env'):
            self.assertEqual(path.stat().st_mode & 0o077, 0)
            env = dict(pair.split('=', 1) for pair in shlex.split(path.read_text()))
            environments[env['SERVER_URL']] = env
        north, south = environments[JOB['url']], environments[SOUTH['url']]
        self.assertNotEqual(north['DATABASE_URL'], south['DATABASE_URL'])
        self.assertNotEqual(north['LISTEN_ADDR'], south['LISTEN_ADDR'])
        for job, env, provider in ((JOB, north, 'GOOGLE'), (SOUTH, south, 'GITHUB')):
            self.assertEqual(env['OWNER_EMAIL'], job['owner_email'])
            self.assertEqual(env['ALLOW_SIGNUP'], 'false')
            self.assertNotIn('ORG_PROVISIONER', env)
            secret = CONFIG['clients'][job['slug'] + '.orgs.test']['client_secret']
            self.assertEqual(env[provider + '_CLIENT_SECRET'], secret)
            for path in [*adapter.UNITS.iterdir(), *adapter.ROUTES.iterdir()]:
                self.assertNotIn(secret, path.read_text())
                self.assertNotIn(job['owner_email'], path.read_text())


class Readiness(unittest.TestCase):
    def test_no_ack_for_other_tenant_or_open_session(self):
        location = ('https://accounts.google.com/o/oauth2/v2/auth?client_id=one.apps.googleusercontent.com'
                    '&redirect_uri=https%3A%2F%2Fnorth.orgs.test%2Fauth%2Fgoogle%2Fcallback')
        for session, target, ok in [(401, location, True), (200, location, False),
                                    (401, location.replace('north', 'south'), False),
                                    (401, location.replace('one.apps', 'two.apps'), False)]:
            redirect = Mock(status=302)
            redirect.getheader.return_value = target
            with self.subTest(session=session, target=target), patch.object(adapter, 'socket'), \
                    patch.object(adapter, 'ssl'), patch.object(adapter.http.client, 'HTTPSConnection') as conn:
                conn.return_value.getresponse.side_effect = [Mock(status=204), Mock(status=session), redirect]
                self.assertEqual(adapter.probe('north.orgs.test', GOOGLE), ok)


if __name__ == '__main__':
    unittest.main()
