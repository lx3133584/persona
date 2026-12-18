#!/usr/bin/env python3
"""Every localized catalog ships the same set of languages as the hub (docs/protocol/i18n.md, "Adding a language").

The hub's `server/internal/i18n/locales/<code>/` directories are the reference set, which must include en, zh-Hans
and ja. The web locales and every Apple String Catalog with
localized strings must carry exactly that set. Run directly to print the problems, or under unittest.
"""
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
REQUIRED = {"en", "zh-Hans", "ja"}
SKIP_DIRS = {".git", "node_modules", "build", ".gradle", "DerivedData", ".build", "oh_modules", "dist", ".cxx"}


def walk(root):
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = [d for d in dirnames if d not in SKIP_DIRS]
        for name in filenames:
            yield Path(dirpath) / name


def subdirs(path):
    return {p.name for p in path.iterdir() if p.is_dir()} if path.is_dir() else set()


def problems(root):
    root = Path(root)
    out = []
    hub = subdirs(root / "server/internal/i18n/locales")
    if not REQUIRED <= hub:
        out.append(f"server/internal/i18n/locales: missing {sorted(REQUIRED - hub)}")

    def compare(where, langs):
        if langs != hub:
            missing, extra = sorted(hub - langs), sorted(langs - hub)
            out.append(f"{where}: languages {sorted(langs)} differ from the hub's {sorted(hub)}"
                       f" (missing {missing}, extra {extra})")

    compare("web/src/i18n/locales", subdirs(root / "web/src/i18n/locales"))

    for path in walk(root):
        rel = path.relative_to(root).as_posix()
        if path.suffix == ".xcstrings":
            data = json.loads(path.read_text(encoding="utf-8"))
            langs = {data.get("sourceLanguage", "")}
            for entry in data.get("strings", {}).values():
                langs.update(entry.get("localizations", {}).keys())
            compare(rel, langs)
    return out


class RepositoryTest(unittest.TestCase):
    def test_repository_locale_sets_match(self):
        self.assertEqual(problems(ROOT), [])


class CheckerTest(unittest.TestCase):
    def tree(self, files):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        for rel, text in files.items():
            p = Path(tmp.name) / rel
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_text(text, encoding="utf-8")
        return tmp.name

    def base(self):
        files = {}
        for code in REQUIRED:
            files[f"server/internal/i18n/locales/{code}/a.json"] = "{}"
            files[f"web/src/i18n/locales/{code}/a.json"] = "{}"
        files["apple/Localizable.xcstrings"] = json.dumps({"sourceLanguage": "en", "strings": {"Open": {
            "localizations": {"en": {}, "zh-Hans": {}, "ja": {}}}}})
        return files

    def test_consistent_tree_passes(self):
        self.assertEqual(problems(self.tree(self.base())), [])

    def test_web_language_missing_fails(self):
        files = self.base()
        del files["web/src/i18n/locales/ja/a.json"]
        self.assertTrue(any(p.startswith("web/src/i18n/locales") for p in problems(self.tree(files))))

    def test_hub_without_required_language_fails(self):
        files = self.base()
        for code in ("zh-Hans",):
            del files[f"server/internal/i18n/locales/{code}/a.json"]
        self.assertTrue(any("missing ['zh-Hans']" in p for p in problems(self.tree(files))))

    def test_new_hub_language_needs_every_client(self):
        files = self.base()
        files["server/internal/i18n/locales/ko/a.json"] = "{}"
        found = problems(self.tree(files))
        for where in ("web/src/i18n/locales", "apple/Localizable"):
            self.assertTrue(any(p.startswith(where) for p in found), (where, found))

    def test_apple_catalog_extra_language_fails(self):
        files = self.base()
        files["apple/Other.xcstrings"] = json.dumps({"sourceLanguage": "en", "strings": {"Open": {
            "localizations": {"en": {}, "zh-Hans": {}, "ja": {}, "fr": {}}}}})
        self.assertTrue(any(p.startswith("apple/Other.xcstrings") for p in problems(self.tree(files))))


if __name__ == "__main__":
    if sys.argv[1:] == ["check"]:
        found = problems(ROOT)
        print("\n".join(found) or "locale sets match")
        sys.exit(1 if found else 0)
    unittest.main()
