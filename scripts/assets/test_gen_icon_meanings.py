#!/usr/bin/env python3
"""Tests for gen_icon_meanings.py and spec/icons/meanings.json (#4209)."""
import json
import re
import tempfile
import unittest
from pathlib import Path



ROOT = Path(__file__).resolve().parents[2]
SOURCE = ROOT / "spec/icons/meanings.json"


def load(source=SOURCE):
    data = json.loads(Path(source).read_text(encoding="utf-8"))
    meanings = data["meanings"]
    if set(data) - {"$description", "meanings"}:
        raise ValueError("meanings.json holds $description and meanings only")
    for name, entry in meanings.items():
        if set(entry) != {"sf", "phosphor"}:
            raise ValueError(f"{name}: an entry has exactly sf and phosphor")
    return meanings


def ios_meanings():
    """Theme.Icon's meanings and their SF Symbols, aliases (`static let a = b`) resolved."""
    swift = (ROOT / "apple/Shared/Design/Icons.swift").read_text()
    literal = dict(re.findall(r'static let (\w+) = "([^"]+)"', swift))
    for name, target in re.findall(r'static let (\w+) = (\w+)\s*(?://.*)?$', swift, re.M):
        if target in literal:
            literal.setdefault(name, literal[target])
    return literal


class RepositoryTests(unittest.TestCase):
    def setUp(self):
        self.meanings = load()

    def test_every_meaning_is_an_ios_meaning_with_its_symbol(self):
        ios = ios_meanings()
        self.assertGreater(len(ios), 300)
        wrong = {name: (entry["sf"], ios.get(name)) for name, entry in self.meanings.items() if ios.get(name) != entry["sf"]}
        self.assertEqual({}, wrong, "spec/icons/meanings.json differs from Theme.Icon (meaning: (json, Icons.swift))")

class GeneratorTests(unittest.TestCase):
    def test_an_entry_has_exactly_its_symbol_and_glyph(self):
        with tempfile.TemporaryDirectory() as tmp:
            source = Path(tmp) / "meanings.json"
            source.write_text(json.dumps({"meanings": {"copy": {"sf": "doc.on.doc"}}}))
            with self.assertRaises(ValueError):
                load(source)


if __name__ == "__main__":
    unittest.main()
