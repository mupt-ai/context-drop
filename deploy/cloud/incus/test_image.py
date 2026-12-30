"""Offline only. No Incus daemon, network, or host configuration required."""
import hashlib
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import image

ARGS = ["--project", "sandbox", "--pool", "fast", "--image", "a" * 64]


class ImageTests(unittest.TestCase):
    def setUp(self):
        self.calls = []
        self.fail = None
        run = subprocess.run

        def record(argv, **kwargs):
            if argv[0] == "go":
                self.assertEqual(kwargs["env"]["GOOS"], "linux")
                self.assertEqual(kwargs["env"]["CGO_ENABLED"], "0")
                return
            self.assertEqual(argv[:3], ["incus", "--project", "sandbox"])
            cmd = argv[3:]
            self.calls.append((cmd, kwargs["input"]))
            if "/bin/sh" in cmd:
                run(["/bin/sh", "-n"], input=cmd[-1], text=True, check=True)
            if self.fail and self.fail in cmd:
                raise subprocess.CalledProcessError(1, cmd)
            return subprocess.CompletedProcess(argv, 0)

        self.enterContext(patch.object(subprocess, "run", side_effect=record))

    def test_smoke(self):
        image.main(["smoke", *ARGS])
        commands = [cmd for cmd, _ in self.calls]
        vms = [cmd for cmd in commands if cmd[0] == "init"]
        self.assertEqual(len(vms), 2)
        self.assertEqual(vms[0], vms[1])
        self.assertIn("--vm", vms[0])
        self.assertEqual(sum(c[0] == "delete" for c in commands), 2)
        self.assertEqual(commands[-2][:4], ["storage", "volume", "snapshot", "delete"])
        self.assertEqual(commands[-1][:3], ["storage", "volume", "delete"])
        payloads = [data for _, data in self.calls if data]
        self.assertEqual(len(payloads), 1)
        self.assertIn(b"synthetic-api-key", payloads[0])
        self.assertFalse(any(c[0] == "publish" for c in commands))

    def test_bootstrap_failure(self):
        self.fail = "/usr/local/bin/cdrop-guest"
        with self.assertRaises(subprocess.CalledProcessError):
            image.main(["smoke", *ARGS])
        self.assertEqual(self.calls[-2][0][0], "delete")
        self.assertEqual(self.calls[-1][0][:3], ["storage", "volume", "delete"])

    def test_build(self):
        guest = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.enterContext(patch.object(image, "GUEST", guest))
        for f in image.FILES:
            (guest / f).touch()
        node = guest / "node.tar.xz"
        node.write_bytes(b"test")
        args = ["build", *ARGS, "--node", str(node), "--arch", "amd64", "--sha256"]
        with self.assertRaises(ValueError):
            image.main([*args, "b" * 64])
        self.assertFalse(self.calls)
        image.main([*args, hashlib.sha256(b"test").hexdigest()])
        self.assertEqual([cmd[0] for cmd, _ in self.calls[-3:]], ["stop", "publish", "delete"])
        files = [cmd[-1].split("/")[-1] for cmd, _ in self.calls if cmd[0] == "file"]
        self.assertCountEqual(files, ["cdrop", "node.tar.xz", *image.FILES])
