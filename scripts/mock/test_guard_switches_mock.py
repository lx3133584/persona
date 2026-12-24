"""Unit tests for guard_switches_mock.py: the four MOCK_* switches moved out of mock_hub.py in the 2026-12-01
freeze batch (#19405, freeze #12737).

The whole-domain load on mock_hub.py's own globals is covered by test_mock_domains.py's EndToEndTests (it starts
mock_hub.py with every DOMAINS module), and the Close Space / Idle Space flows by the Apple and web e2e suites. These tests pin the moved route and feature
contracts in isolation, the way test_mock_domains.py's RegistryTests do.
"""
import json
import os
import sys
import unittest
from pathlib import Path
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import guard_switches_mock as g  # noqa: E402
import mock_domains  # noqa: E402


class FakeHandler:
    """The subset of mock_hub.py's H a domain handler uses."""

    def __init__(self, path):
        self.path = path
        self.sent = []

    def send_json(self, obj, status=200, headers=None):
        self.sent.append((status, obj))

    def bad_network(self):
        return False


def mount(namespace):
    registry = mock_domains.Registry(namespace)
    domain = mock_domains.Domain(registry, "guard_switches_mock")
    g.register(domain)
    return registry


class SideChatFeatureTests(unittest.TestCase):
    def test_default_advertises_session_side_when_side_fold_is_on(self):
        r = mount({"SIDE_FOLD": True})
        with patch.dict(os.environ, {}, clear=True):
            self.assertIn("session_side", r.features(["sessions_side_fold"]))

    def test_mock_side_chat_zero_drops_session_side_but_keeps_the_fold(self):
        r = mount({"SIDE_FOLD": True})
        with patch.dict(os.environ, {"MOCK_SIDE_CHAT": "0"}, clear=True):
            self.assertEqual(r.features(["sessions_side_fold"]), ["sessions_side_fold"])

    def test_no_side_fold_never_advertises_session_side(self):
        r = mount({"SIDE_FOLD": False})
        with patch.dict(os.environ, {}, clear=True):
            self.assertEqual(r.features(["sessions_side_fold"]), ["sessions_side_fold"])


class LooseFixturesTests(unittest.TestCase):
    @staticmethod
    def fake_sess(mid, sid, title, cwd, status, state, space, sidx, slot, slidx, minutes, last, **kw):
        return {"machine_id": mid, "session_id": sid, "title": title, "cwd": cwd,
                "space_name": space, "workspace_id": "w%s" % sidx, **kw}

    def test_mock_loose_appends_four_studio_rows_and_strips_workspace_keys(self):
        rows = []
        r = mount({"SESSIONS": rows, "sess": self.fake_sess, "ago": lambda **kw: "now"})
        with patch.dict(os.environ, {"MOCK_LOOSE": "1"}, clear=True):
            # register already ran without the flag; re-run the fixture step directly as register would have.
            g.add_loose_fixtures(r.hub)
        self.assertEqual(len(rows), 4)
        self.assertTrue(all(row["machine_id"] == "studio" for row in rows))
        self.assertEqual(rows[0]["space_name"], "course")  # the one herdr space "course"
        for row in rows[1:]:  # the three Agents outside any terminal workspace
            for key in ("space_kind", "space_id", "space_name", "space_index", "slot_id", "slot_name",
                        "slot_index", "pane_id", "tab_id", "workspace_id"):
                self.assertNotIn(key, row)

    def test_without_mock_loose_nothing_is_added(self):
        rows = []
        mount({"SESSIONS": rows, "sess": self.fake_sess, "ago": lambda **kw: "now"})
        with patch.dict(os.environ, {}, clear=True):
            g.add_loose_fixtures(mock_domains.Registry({"SESSIONS": rows}).hub)
        self.assertEqual(rows, [])


class HostLaunchersTests(unittest.TestCase):
    def test_paseo_host_answers_the_paseo_list(self):
        paseo = [{"name": "claude-sub"}, {"name": "codex-cpa"}, {"name": "grok"}]
        r = mount({"ENGINE_SETS": True, "PASEO_HOST_LAUNCHERS": paseo,
                   "launcher_health_list": lambda launchers: launchers})
        h = FakeHandler("/api/v1/machines/studio/launchers?host=paseo")
        with patch.dict(os.environ, {"MOCK_HOST_LAUNCHERS_SECONDS": "0"}, clear=True):
            self.assertTrue(r.http(h, "GET", "/api/v1/machines/studio/launchers"))
        status, obj = h.sent[0]
        self.assertEqual(status, 200)
        self.assertEqual([l["name"] for l in obj["launchers"]], ["claude-sub", "codex-cpa", "grok"])
        self.assertIsNot(obj["launchers"], paseo)  # the route copies each entry, as the built-in did

    def test_other_host_hands_on(self):
        r = mount({"ENGINE_SETS": True, "PASEO_HOST_LAUNCHERS": [],
                   "launcher_health_list": lambda launchers: launchers})
        h = FakeHandler("/api/v1/machines/studio/launchers?host=herdr")
        self.assertFalse(r.http(h, "GET", "/api/v1/machines/studio/launchers"))

    def test_engine_sets_off_hands_on_even_for_paseo_host(self):
        r = mount({"ENGINE_SETS": False, "PASEO_HOST_LAUNCHERS": [],
                   "launcher_health_list": lambda launchers: launchers})
        h = FakeHandler("/api/v1/machines/studio/launchers?host=paseo")
        self.assertFalse(r.http(h, "GET", "/api/v1/machines/studio/launchers"))


class SpaceCloseTests(unittest.TestCase):
    PATH = "/api/v1/machines/studio/spaces/close"

    def setUp(self):
        self.session = {"machine_id": "studio", "session_id": "s1", "title": "课程目录",
                        "status": "idle", "state": "idle"}
        self.ns = {
            "AGENT_ARCHIVES": "1",
            "SESSIONS": [self.session],
            "ARCHIVED_AGENTS": [],
            "ARCHIVE_ORIGINALS": {},
            "agent_archive_busy": lambda s: False,
            "is_read_only": lambda h: False,
            "push_machine": lambda mid: None,
        }
        self.r = mount(self.ns)
        self._dirty = g.SPACE_CLOSE_DIRTY
        g.SPACE_CLOSE_DIRTY = 2
        g.SPACE_CLOSE_PLANS.clear()
        g.SPACE_CLOSE_UNDOS.clear()
        self.addCleanup(setattr, g, "SPACE_CLOSE_DIRTY", self._dirty)

    def call(self, body):
        h = FakeHandler(self.PATH)
        self.assertTrue(self.r.http(h, "POST", self.PATH, json.dumps(body).encode()))
        return h.sent[-1]

    def test_preview_confirm_and_undo_round_trip(self):
        status, prev = self.call({"preview": True, "sessions": ["s1"], "workspace_id": "w31", "kind": "herdr"})
        self.assertEqual(status, 200)
        self.assertTrue(prev["ready"])
        self.assertEqual(prev["agents"][0]["outcome"], "close")
        self.assertEqual(prev["workspace"], {"workspace_id": "w31", "kind": "herdr", "action": "close",
                                             "worktree": True, "branch": "main", "dirty": 2})
        token = prev["token"]

        status, conf = self.call({"token": token})
        self.assertEqual(status, 200)
        self.assertEqual(conf["agents"][0]["outcome"], "closed")
        self.assertEqual(conf["workspace"]["action"], "closed")
        self.assertEqual([s["session_id"] for s in self.ns["SESSIONS"]], [])
        self.assertEqual(len(self.ns["ARCHIVED_AGENTS"]), 1)
        undo = conf["undo_token"]

        status, und = self.call({"undo_token": undo})
        self.assertEqual(status, 200)
        self.assertEqual(und["restored"], ["s1"])
        self.assertEqual([s["session_id"] for s in self.ns["SESSIONS"]], ["s1"])
        self.assertEqual(self.ns["ARCHIVED_AGENTS"], [])

    def test_busy_agent_makes_the_preview_not_ready_and_issues_no_token(self):
        self.ns["agent_archive_busy"] = lambda s: True
        status, prev = self.call({"preview": True, "sessions": ["s1"]})
        self.assertEqual(status, 200)
        self.assertFalse(prev["ready"])
        self.assertEqual(prev["agents"][0]["outcome"], "blocked")
        self.assertNotIn("token", prev)

    def test_read_only_device_is_refused(self):
        self.ns["is_read_only"] = lambda h: True
        status, body = self.call({"preview": True, "sessions": ["s1"]})
        self.assertEqual((status, body["error"]), (403, "This device cannot close spaces"))

    def test_unknown_confirm_token_is_410(self):
        status, body = self.call({"token": "not-a-plan"})
        self.assertEqual((status, body["code"]), (410, "preview_expired"))

    def test_without_agent_archives_the_route_hands_on(self):
        ns = {"AGENT_ARCHIVES": "", "SESSIONS": [], "ARCHIVED_AGENTS": [], "ARCHIVE_ORIGINALS": {}}
        r = mount(ns)
        h = FakeHandler(self.PATH)
        self.assertFalse(r.http(h, "POST", self.PATH, b'{"preview": true}'))
        self.assertEqual(h.sent, [])


if __name__ == "__main__":
    unittest.main()
