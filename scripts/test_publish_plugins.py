import runpy
import unittest
from pathlib import Path


publisher = runpy.run_path(str(Path(__file__).with_name("publish-plugins.py")))


class CatalogTests(unittest.TestCase):
    def test_legacy_cache_can_upgrade_without_losing_revocations(self):
        common = {"id": "common"}
        scoped = {"id": "speaker", "ecosystems": ["marusia"]}
        multi = {"id": "multi", "ecosystems": ["yandex", "marusia"]}
        index = {"sequence": 30, "entries": [scoped, common, multi], "schema": 1,
                 "expires": "2030-01-01T00:00:00Z", "revocations": [{"sha256": "a" * 64, "reason": "withdrawn"}]}
        current, legacy = publisher["catalog_indexes"](index)
        self.assertEqual(current, dict(index, sequence=31))
        self.assertEqual(legacy, dict(index, entries=[common]))
        self.assertGreater(current["sequence"], legacy["sequence"])
        self.assertEqual(len(index["entries"]), 3)
