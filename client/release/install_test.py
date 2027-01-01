"""Offline installation checks using synthetic homes and archives."""

import hashlib
import io
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest


class InstallTest(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.home = Path(work.name)
        self.root = self.home / '.cdrop-native'
        self.archive = self.home / 'candidate.tar.gz'

    def package(self, *names):
        with tarfile.open(self.archive, 'w:gz') as archive:
            for name in names:
                member = tarfile.TarInfo(name)
                member.mode = 0o755
                member.size = 3
                archive.addfile(member, io.BytesIO(b'new'))
        return hashlib.sha256(self.archive.read_bytes()).hexdigest()

    def install(self, digest):
        return subprocess.run(
            [sys.executable, '-I', Path(__file__).with_name('install.py'), self.archive, digest],
            env={'HOME': str(self.home)}, capture_output=True, text=True,
        )

    def test_reject_before_creating_installation(self):
        self.package('cdrop')
        result = self.install('0' * 64)
        self.assertIn('SHA-256 mismatch', result.stderr)
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(self.root.exists())
        result = self.install(self.package('cdrop', 'server'))
        self.assertIn('single executable', result.stderr)
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(self.root.exists())

    def test_private_first_install_only(self):
        digest = self.package('cdrop')
        legacy = self.home / '.context-drop'
        legacy.mkdir()
        self.root.symlink_to(legacy)
        self.assertNotEqual(self.install(digest).returncode, 0)
        self.assertEqual(list(legacy.iterdir()), [])
        self.root.unlink()
        result = self.install(digest)
        self.assertEqual(result.returncode, 0, result.stderr)
        binary = self.root / 'bin' / 'cdrop'
        self.assertEqual(binary.read_bytes(), b'new')
        self.assertEqual(binary.stat().st_mode & 0o777, 0o700)
        binary.write_bytes(b'existing')
        self.assertNotEqual(self.install(digest).returncode, 0)
        self.assertEqual(binary.read_bytes(), b'existing')


if __name__ == '__main__':
    unittest.main()
