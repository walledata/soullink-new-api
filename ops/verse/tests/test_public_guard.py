import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().with_name("public_guard.py")
# Build sample values at run time so this file never contains them literally.
PUBLIC_IP = ".".join(["8", "8", "4", "4"])
API_KEY = "sk" + "-" + "a1B2" * 8
HOST = "gateway" + ".example" + ".com"


class PublicGuard(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.repo = Path(self.tmp.name)
        self.env = {
            k: v for k, v in os.environ.items() if not k.startswith(("VERSE_PUBLIC_", "PR_"))
        } | {
            "GIT_CONFIG_GLOBAL": os.devnull,
            "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_AUTHOR_NAME": "fixture",
            "GIT_AUTHOR_EMAIL": "fixture@example.invalid",
            "GIT_COMMITTER_NAME": "fixture",
            "GIT_COMMITTER_EMAIL": "fixture@example.invalid",
        }
        self.git("init", "-q")
        (self.repo / "old.txt").write_text(f"removed {PUBLIC_IP}\n")
        self.base = self.commit("base")

    def tearDown(self):
        self.tmp.cleanup()

    def git(self, *args):
        return subprocess.run(
            ["git", *args], cwd=self.repo, env=self.env, check=True, capture_output=True, text=True
        ).stdout.strip()

    def commit(self, message):
        self.git("add", "-A")
        self.git("commit", "-q", "--allow-empty", "-m", message)
        return self.git("rev-parse", "HEAD")

    def change(self, text, message="change"):
        (self.repo / "docs").mkdir(exist_ok=True)
        (self.repo / "docs" / "notes.md").write_text(f"title\n{text}\n")
        self.commit(message)

    def guard(self, **env):
        return subprocess.run(
            [sys.executable, "-B", str(SCRIPT), "--base", self.base],
            cwd=self.repo, env=self.env | env, capture_output=True, text=True,
        )

    def assert_blocked(self, result, location, kind, *hidden):
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertIn(f"{location}: {kind}", result.stderr)
        for value in hidden:
            self.assertNotIn(value, result.stderr + result.stdout)

    def test_placeholders_private_addresses_and_removed_lines_pass(self):
        (self.repo / "old.txt").unlink()
        self.change("127.0.0.1 10.0.0.8 192.168.1.2 203.0.113.5 https://gateway.example.invalid v1.2.3.4-rc 999.1.1.1 sk-fixture")
        result = self.guard()
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_public_ip_reports_line_without_value(self):
        self.change(f"upstream {PUBLIC_IP}:443")
        self.assert_blocked(self.guard(), "docs/notes.md:2", "public IPv4 address", PUBLIC_IP)

    def test_credentials_are_blocked(self):
        samples = {
            "API key": API_KEY,
            "bearer credential": "Authorization: Bearer " + "z9" * 16,
            "private key": "-----BEGIN " + "PRIVATE KEY-----",
            "credential assignment": "api_key = '" + "Q7" * 10 + "'",
        }
        for kind, text in samples.items():
            with self.subTest(kind=kind):
                self.change(text)
                self.assert_blocked(self.guard(), "docs/notes.md:2", kind, text)

    def test_commit_message_and_pull_request_text_are_scanned(self):
        self.change("clean", message=f"deploy to {PUBLIC_IP}")
        sha = self.git("rev-parse", "--short=12", "HEAD")
        self.assert_blocked(self.guard(), f"commit {sha} message", "public IPv4 address", PUBLIC_IP)
        self.git("commit", "-q", "--amend", "-m", "clean")
        result = self.guard(PR_TITLE="ok", PR_BODY=f"token {API_KEY}")
        self.assert_blocked(result, "pull request body", "API key", API_KEY)

    def test_deny_list_from_secret_and_file_ignores_case(self):
        self.change(f"see https://{HOST.upper()}/x")
        self.assert_blocked(self.guard(VERSE_PUBLIC_DENYLIST=f"# hosts\n{HOST}\n"), "docs/notes.md:2", "deny-listed name", HOST)
        listing = self.repo.parent / f"{self.repo.name}-deny.txt"
        listing.write_text(HOST + "\n")
        try:
            result = self.guard(VERSE_PUBLIC_DENYLIST_FILE=str(listing))
            self.assert_blocked(result, "docs/notes.md:2", "deny-listed name", HOST)
        finally:
            listing.unlink()


if __name__ == "__main__":
    unittest.main()
