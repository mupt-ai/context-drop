"""Offline CLI cases for verify-restore.py; synthetic metadata only."""

import json
from pathlib import Path
import subprocess
import sys
import unittest


SCRIPT = Path(__file__).with_name('verify-restore.py')
SOURCE = 'example-live:us-central1:original'
TARGET = 'example-scratch:us-central1:copy'
VPC = 'projects/example-scratch/global/networks/quarantine'
PRIVATE = {'type': 'PRIVATE', 'ipAddress': '10.1.2.3'}


class RestoreCheck(unittest.TestCase):
    def setUp(self):
        self.config = {'privateNetwork': VPC, 'ipv4Enabled': False}
        self.instance = {
            'project': 'example-scratch', 'region': 'us-central1', 'name': 'copy',
            'connectionName': TARGET, 'settings': {'ipConfiguration': self.config},
            'ipAddresses': [PRIVATE],
        }

    def check_cli(self, source=SOURCE, **changes):
        return subprocess.run(
            [sys.executable, SCRIPT, source, TARGET, VPC], text=True, capture_output=True,
            input=json.dumps({**self.instance, **changes}),
        )

    def reject(self, **changes):
        result = self.check_cli(**changes)
        self.assertEqual(result.returncode, 1, result)
        self.assertTrue(result.stderr.startswith('FAIL:'), result)

    def test_private_target(self):
        result = self.check_cli()
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_unsafe_target(self):
        for changes in [
            {'source': 'example-scratch:us-central1:original'},
            {'source': 'example-live:us-central1:copy'},
            {'source': 'example-live:us-east1:original'},
            {'connectionName': SOURCE}, {'name': 'other'}, {'region': 'us-east1'},
            {'project': 'example-live'}, {'ipAddresses': []},
            {'ipAddresses': [PRIVATE, {'type': 'PRIMARY', 'ipAddress': '192.0.2.1'}]},
            {'ipAddresses': [{'type': 'PRIVATE', 'ipAddress': '192.0.2.1'}]},
            {'ipv6Address': '2001:db8::1'},
        ]:
            with self.subTest(changes=changes):
                self.reject(**changes)

    def test_unsafe_network_config(self):
        for config in [
            {'ipv4Enabled': False}, {'privateNetwork': VPC},
            {**self.config, 'privateNetwork': VPC + '-other'},
            {**self.config, 'authorizedNetworks': [{'value': '0.0.0.0/0'}]},
            {**self.config, 'ipv4Enabled': True}, {**self.config, 'ipv4Enabled': 'false'},
        ]:
            with self.subTest(config=config):
                self.reject(settings={'ipConfiguration': config})


if __name__ == '__main__':
    unittest.main()
