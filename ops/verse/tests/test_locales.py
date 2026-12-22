import json
import unittest
from pathlib import Path


class LocaleTest(unittest.TestCase):
    def test_labels_exist_in_every_locale(self):
        files = list((Path(__file__).resolve().parents[3] / "web/src/i18n/locales").glob("*.json"))
        self.assertEqual(len(files), 7)
        for file in files:
            texts = json.loads(file.read_text())["translation"]
            for key in (
                "Sync Now",
                "Syncing...",
                "Operation successful",
                "Operation failed",
                "Task timed out",
                "No permission to perform this action",
                "Network connection failed or server not responding",
                "Please wait a moment before trying again.",
            ):
                self.assertTrue(texts[key], file.name)
