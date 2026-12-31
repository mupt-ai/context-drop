import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import guest


class GuestTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name)
        self.data = dict(server="https://example.org", org="test", machine="cloud-test",
                         token="fake", repo="owner/repo", credentials={
                             "opencode": {"opencode": {"type": "api", "key": "test"}},
                             "github": "synthetic", "extensions": {"test.ts": "// hello"}})

    def test_files_and_rotation(self):
        guest.configure(self.data, self.home)
        agent = self.home / ".pi/agent"
        self.assertEqual(json.loads((agent / "auth.json").read_text()),
                         {"opencode": {"type": "api_key", "key": "test"}})
        self.assertEqual((agent / "extensions/test.ts").read_text(), "// hello")
        for path in self.home.rglob("*"):
            if path.is_file():
                self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        env = dict(HOME=str(self.home), PATH=os.environ["PATH"])
        subprocess.run(["gh", "auth", "setup-git", "--hostname", "github.com"], env=env, check=True)
        self.assertNotIn("synthetic", (self.home / ".gitconfig").read_text())
        self.data["token"] = "replacement"
        del self.data["credentials"]["github"]
        guest.configure(self.data, self.home)
        self.assertFalse((self.home / ".config/gh/hosts.yml").exists())
        self.assertEqual(json.loads((self.home / ".context-drop/org.json").read_text())["credential"], "replacement")

    def test_prepare_clone_and_resume(self):
        work = self.home / "work"
        work.mkdir()
        calls = []
        def command(*args, **kwargs):
            calls.append(args[0])
            if args[0] == "cdrop":
                token = json.loads((self.home / ".context-drop/org.json").read_text())["credential"]
                self.assertEqual(token, self.data["token"])
            if args[:2] == ("git", "clone"):
                Path(args[-1]).mkdir()
                (Path(args[-1]) / "marker").touch()
        with patch.object(guest, "HOME", self.home), patch.object(guest, "WORK", work), patch(
                "os.chdir"), patch.object(guest, "run", side_effect=command), patch(
                "subprocess.check_output", return_value=b"https://github.com/owner/repo.git"):
            guest.prepare(self.data, False)
            self.assertEqual(calls[0], "cdrop")
            self.assertEqual(sorted(p.name for p in work.iterdir()), [".sessions", "repo"])
            self.assertTrue((work / "repo/marker").exists())
            calls.clear()
            guest.prepare(self.data, False)
            self.assertTrue((work / "repo/marker").exists())

    def test_codex(self):
        auth = guest.model_auth({"codex": {"tokens": dict(access_token="x.eyJleHAiOjEyM30.x",
                                                        refresh_token="r", account_id="a")}})
        self.assertEqual(auth["openai-codex"]["expires"], 123000)
        self.assertEqual(auth["openai-codex"]["accountId"], "a")

    def test_extension_paths(self):
        for name in ["../auth.json", "/tmp/bad.ts", "context-drop.ts", "dir/sub.js"]:
            with self.assertRaises(ValueError):
                guest.configure(dict(self.data, extensions={name: "bad"}), self.home)

    def test_resume_only_expected_id(self):
        sid = "408216e7-1d5a-4c0f-ad1b-72355527c37d"
        registry = self.home / ".context-drop/pi/1.json"
        def launch(*args):
            if args[0] == "tmux":
                self.assertEqual(args[-2:], ("--session-id", sid))
                guest.write(registry, dict(sessionId=sid, pid=1, socket="test"))
        with patch.object(guest, "HOME", self.home), patch("os.chdir"), patch.object(
                guest, "run", side_effect=launch) as run, patch.object(Path, "is_socket", return_value=True), patch.object(
                    Path, "exists", return_value=True):
            registry.parent.mkdir(parents=True, exist_ok=True)
            guest.resume(sid)
            guest.resume(sid)
            self.assertEqual(sum(c.args[0] == "tmux" for c in run.call_args_list), 1)
            run.assert_called_with("cdrop", "share", "pi-59c52608")
