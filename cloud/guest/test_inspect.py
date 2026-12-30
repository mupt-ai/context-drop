import json
import os
from pathlib import Path
import runpy
import subprocess
import tempfile
import unittest
from unittest.mock import patch


class Inspector(unittest.TestCase):
    def test_incomplete_git_snapshot(self):
        ns = runpy.run_path(str(Path(__file__).with_name("cdrop-inspect")))
        with patch.dict(ns["snapshot"].__globals__, run=lambda *a, **kw: None, artifact=lambda *a: b""):
            result = ns["snapshot"]()
            self.assertIn("could not read", result["diff"])
            self.assertIn("could not list", result["diff"])
            self.assertIsNone(result["pr"])

    def test_snapshot(self):
        ns = runpy.run_path(str(Path(__file__).with_name("cdrop-inspect")))
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, {
            "HOME": tmp, "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
        }):
            root = Path(tmp)
            repo = root / "repo"
            repo.mkdir()
            scope = ns["snapshot"].__globals__
            scope["workspace"] = root

            def git(*args):
                return subprocess.check_output(["git", *args], cwd=repo).decode().strip()

            git("init", "-q")
            source = repo / "main"
            source.write_text("old\n")
            git("add", "main")
            git("-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "base")
            git("update-ref", "refs/remotes/origin/HEAD", "HEAD")
            source.write_text("new\n")
            (repo / "other").touch()
            (root / "plan.md").write_text("Run tests")
            (root / "browser.png").symlink_to(source)
            pr = dict(url="https://github.com/example/app/pull/1", state="OPEN",
                      headRefOid=git("rev-parse", "HEAD"), isDraft=False, statusCheckRollup=[])
            gh = []

            def run(*args, **kwargs):
                if args[0] == "gh":
                    gh.append(args)
                    return json.dumps(pr)
                return ns["run"](*args, **kwargs)

            with patch.dict(scope, run=run):
                result = ns["snapshot"]()
                self.assertIn("+new", result["diff"])
                self.assertIn("other", result["diff"])
                self.assertEqual("Run tests", result["plan"])
                self.assertFalse(result["browser"])
                self.assertFalse(result["pr"]["green"])
                ns["snapshot"]()
                self.assertEqual(1, len(gh))
                git("checkout", "-qb", "fix")
                pr["statusCheckRollup"] = [{"conclusion": "SUCCESS"}]
                self.assertTrue(ns["snapshot"]()["pr"]["green"])
                self.assertEqual(2, len(gh))
                pr["statusCheckRollup"].append({"state": "PENDING"})
                self.assertFalse(ns["read_pr"](pr["headRefOid"])["green"])
                self.assertFalse(ns["read_pr"]("stale")["green"])


if __name__ == "__main__":
    unittest.main()
