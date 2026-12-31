#!/usr/bin/env python3
"""CLI contract tests using synthetic data only."""

import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class ReviewMemory(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name)
        self.source = root / 'private-source.json'
        self.review = root / 'private-review.json'
        self.output = root / 'private-output.json'
        owner = 'u_' + 'a' * 24
        self.people = [{'org': 'fixture', 'id': owner}]
        self.hires = [dict(org='fixture', owner=owner, session='pi-11111111',
                           memory='', approve_empty_memory=True),
                      dict(org='fixture', owner=owner, session='pi-22222222', memory='private-old')]
        self.manifest = dict(version=2, org='fixture',
                             excluded=dict(groups=0, messages=0, hires=0, hire_log_entries=1),
                             domains=dict(people=self.people, hires=self.hires, groups=[], messages=[]))
        self.reset = dict(session='pi-22222222', owner=owner, approve_empty_memory=True)
        self.summary = dict(session='pi-11111111', owner=owner, approve_summary=True,
                            summary='  private-approved é\n')

    def invoke(self, decisions, org='fixture'):
        self.source.write_text(json.dumps(self.manifest))
        self.review.write_text(decisions if isinstance(decisions, str) else
                               json.dumps(dict(org=org, decisions=decisions)))
        result = subprocess.run([sys.executable, Path(__file__).with_name('review-memory.py'),
                                 '--org', 'fixture', self.source, self.review, self.output],
                                capture_output=True)
        for token in (b'private-', b'fixture', b'pi-', b'u_aaaa', b'Traceback'):
            self.assertNotIn(token, result.stdout + result.stderr)
        return result.returncode

    def reject(self, decisions, org='fixture'):
        self.assertNotEqual(self.invoke(decisions, org), 0)
        self.assertFalse(self.output.exists())

    def test_decisions_follow_session_not_position(self):
        self.assertEqual(self.invoke([self.reset, self.summary]), 0)
        self.assertEqual(json.loads(self.source.read_bytes()), self.manifest)
        self.hires[0].pop('approve_empty_memory')
        self.hires[0]['memory'] = '  private-approved é\n'
        self.hires[1].update(memory='', approve_empty_memory=True)
        self.assertEqual(json.loads(self.output.read_bytes()), self.manifest)
        self.assertEqual(self.output.stat().st_mode & 0o077, 0)

    def test_no_implicit_or_ambiguous_approval(self):
        for change in [dict(approve_summary=False), dict(approve_summary=1),
                       dict(approve_empty_memory=True), dict(summary=' \n'),
                       dict(summary='private-\0'), dict(summary='é' * 32769)]:
            with self.subTest(fields=list(change)):
                self.reject([self.reset, dict(self.summary, **change)])
        self.reject([dict(self.reset, approve_empty_memory=False), self.summary])
        self.reject([self.reset, self.summary, self.summary])
        self.reject([self.reset, self.summary, dict(self.reset, session='pi-33333333')])
        self.reject([self.summary])
        raw = json.dumps(dict(org='fixture', decisions=[self.reset, self.summary]))
        self.reject(raw.replace('"approve_summary":', '"approve_summary":false,"approve_summary":'))

    def test_scope_and_owner_binding(self):
        decisions = [self.reset, self.summary]
        self.reject(decisions, org='private-other')
        self.reject([self.reset, dict(self.summary, owner='u_' + 'b' * 24)])
        self.summary['owner'] = self.hires[0]['owner'] = 'u_' + 'b' * 24
        self.reject(decisions)
        self.people.append(dict(id=self.summary['owner'], org='private-other'))
        self.reject(decisions)

    def test_duplicate_manifest_rows(self):
        for rows in (self.people, self.hires):
            rows.append(rows[0])
            self.reject([self.reset, self.summary])
            rows.pop()

    def test_never_clobber_existing_file(self):
        self.output.write_bytes(b'original')
        self.assertNotEqual(self.invoke([self.reset, self.summary]), 0)
        self.assertEqual(self.output.read_bytes(), b'original')


if __name__ == '__main__':
    unittest.main()
