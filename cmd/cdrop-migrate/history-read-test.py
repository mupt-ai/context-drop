"""Offline CLI checks; synthetic data only."""
import gzip
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class HistoryRead(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.root = Path(work.name)
        self.archive = self.root / 'history.gz'
        self.request = self.root / 'request'
        self.output = self.root / 'result'
        self.scope = dict(org='alpha', conv='dm:one:two', participants=[
            dict(id='one', kind='person'), dict(id='two', kind='person')])
        self.first = dict(id='a', kind='send', at=10, sender='one', recipient='two',
                          body='hello\n\x1b[31m', answer='', answer_at=0)
        self.second = dict(id='b', kind='ask', at=11, sender='two', recipient='one',
                           body='question', answer='answer', answer_at=12)
        common = dict(org='alpha', conv='dm:one:two', sender_kind='person',
                      recipient_kind='person', reader='one', other_reader='two',
                      receipt='private-receipt', reply_to='c')
        hidden = dict(common, **self.first)
        hidden.update(id='c', body='private-text')
        self.rows = [dict(version=1, org='alpha'), dict(table='messages', count=5),
                     dict(common, **self.first), dict(common, **self.second),
                     dict(hidden, recipient='two-more'), dict(hidden, id='d', conv='other'),
                     dict(hidden, id='e', sender_kind='agent'),
                     dict(table='web_messages', count=1),
                     dict(org='alpha', message_id='a', metadata='private-name', payload='private-data'),
                     dict(table='message_receipts', count=1),
                     dict(org='alpha', message='a', body='private-receipt'),
                     dict(table='extension_log', count=1),
                     dict(org='alpha', name='agents-log/one', data='private-journal')]

    def prepare(self, rows, **overrides):
        data = gzip.compress(''.join(json.dumps(row) + '\n' for row in rows).encode())
        self.archive.write_bytes(data)
        scope = dict(self.scope, sha256=hashlib.sha256(data).hexdigest())
        scope.update(overrides)
        self.request.write_text(json.dumps(scope) + '\n')
        self.archive.chmod(0o400)
        self.request.chmod(0o600)

    def invoke(self, success=False):
        result = subprocess.run([sys.executable, '-I', Path(__file__).with_name('history-read.py'),
                                 '--archive', self.archive, '--request', self.request,
                                 '--output', self.output], capture_output=True)
        if success:
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads(result.stdout), {'messages': 2})
            self.assertFalse(result.stderr)
        else:
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(result.stdout)
            self.assertNotRegex(result.stderr, b'private-|alpha|hello|Traceback')

    def test_exact_projection_and_no_clobber(self):
        self.prepare(self.rows)
        self.invoke(success=True)
        self.assertEqual(self.output.stat().st_mode & 0o777, 0o600)
        self.assertEqual([json.loads(line) for line in self.output.read_text().splitlines()],
                         [self.first, self.second])
        self.output.write_text('retain')
        self.invoke()
        self.assertEqual(self.output.read_text(), 'retain')

    def test_fail_closed(self):
        for case, rows, overrides in [
            ('wrong org', self.rows, dict(org='beta')),
            ('no match', self.rows, dict(conv='dm:one')),
            ('missing peer', self.rows, dict(participants=self.scope['participants'][:1])),
            ('checksum', self.rows, dict(sha256='0' * 64)),
            ('late foreign row', self.rows[:-1] + [dict(self.rows[-1], org='beta')], {}),
            ('short section', self.rows[:-1], {}),
            ('trailing row', self.rows + [self.rows[-1]], {}),
            ('public archive', self.rows, {}),
        ]:
            with self.subTest(case=case):
                self.prepare(rows, **overrides)
                if case == 'public archive':
                    self.archive.chmod(0o644)
                self.invoke()
                self.assertEqual(set(self.root.iterdir()), {self.archive, self.request})
                self.archive.unlink()


if __name__ == '__main__':
    unittest.main()
