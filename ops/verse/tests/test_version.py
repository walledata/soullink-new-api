import os
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().with_name("version.sh")
BASE = "v1.0.0-rc.53"


class GatewayVersion(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.repo = self.tmp.name
        self.env = {
            **os.environ,
            "GIT_CONFIG_GLOBAL": os.devnull,
            "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_AUTHOR_NAME": "fixture",
            "GIT_AUTHOR_EMAIL": "fixture@example.invalid",
            "GIT_COMMITTER_NAME": "fixture",
            "GIT_COMMITTER_EMAIL": "fixture@example.invalid",
        }
        self.git("init", "-q")
        self.parent = self.commit()
        self.head = self.commit()

    def tearDown(self):
        self.tmp.cleanup()

    def git(self, *args):
        return subprocess.run(
            ["git", *args], cwd=self.repo, env=self.env, check=True, capture_output=True, text=True
        ).stdout.strip()

    def commit(self):
        self.git("commit", "-q", "--allow-empty", "-m", "fixture")
        return self.git("rev-parse", "HEAD")

    def version(self, mode, *commit):
        return subprocess.run(
            ["sh", str(SCRIPT), mode, *commit], cwd=self.repo, env=self.env, capture_output=True, text=True
        )

    def assert_dev(self, commit="HEAD"):
        short = self.git("rev-parse", "--short=12", commit)
        result = self.version("review", commit)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, f"{BASE}+verse.dev.{short}\n")

    def assert_release_fails(self, *commit):
        result = self.version("release", *commit)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, "")
        self.assertIn(f"{BASE}+verse.N", result.stderr)

    def test_untagged_commit_fails_release_and_uses_dev_for_review(self):
        self.assert_release_fails()
        self.assert_dev()

    def test_annotated_release_tag_is_used_by_both_modes(self):
        self.git("tag", "-a", "-m", "gateway", f"{BASE}+verse.1")
        for mode in ["release", "review"]:
            result = self.version(mode)
            self.assertEqual((result.returncode, result.stdout), (0, f"{BASE}+verse.1\n"), result.stderr)

    def test_explicit_commit_reads_only_its_own_tag(self):
        self.git("tag", "-a", "-m", "gateway", f"{BASE}+verse.2", self.parent)
        self.assertEqual(self.version("release", self.parent).stdout, f"{BASE}+verse.2\n")
        self.assert_release_fails(self.head)
        self.assert_dev(self.head)

    def test_lightweight_tag_is_not_a_release(self):
        self.git("tag", f"{BASE}+verse.1")
        self.assert_release_fails()
        self.assert_dev()

    def test_invalid_number_or_other_baseline_is_not_a_release(self):
        for name in [f"{BASE}+verse.0", f"{BASE}+verse.01", f"{BASE}+verse.x", "v1.0.0-rc.52+verse.3"]:
            with self.subTest(name=name):
                self.git("tag", "-a", "-m", "gateway", name)
                self.assert_release_fails()
                self.assert_dev()
                self.git("tag", "-d", name)

    def test_two_release_tags_on_one_commit_fail(self):
        for n in [1, 2]:
            self.git("tag", "-a", "-m", "gateway", f"{BASE}+verse.{n}")
        self.assert_release_fails()

    def test_unknown_mode_or_commit_is_a_usage_error(self):
        self.assertEqual(self.version("publish").returncode, 2)
        self.assertEqual(self.version("review", "0" * 40).returncode, 2)


if __name__ == "__main__":
    unittest.main()
