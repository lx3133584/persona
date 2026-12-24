"""MOCK_USAGE=listed (usage_windows_mock.py): one of every kind of account of the shared fixture, launcher quotas with the
window the hub picks, and a model list with a used-up model."""
import time
import unittest

from test_machine_alerts_mock import call, start, stop


class ListedAccounts(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.process, cls.log, cls.base = start({"MOCK_USAGE": "listed", "MOCK_MODELS_SECONDS": "0"})
        cls.addClassCleanup(stop, cls.process, cls.log)

    def ask(self, path, method="GET"):
        status, answer = call(self.base, path, method)
        self.assertEqual(200, status)
        return answer

    def test_every_kind_of_account_with_the_window_picked(self):
        answer = self.ask("/api/v1/usage/windows")
        accounts = {a["id"]: a for a in answer["accounts"]}
        self.assertTrue(answer["can_refresh"])
        self.assertEqual("0.00", accounts["empty"]["balance"]["amount"])
        self.assertEqual("Sign in again", accounts["note"]["notice"])
        self.assertLess(accounts["seat"]["windows"][0]["resets_at"], time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()))
        self.assertEqual([False, True], [w.get("tightest", False) for w in accounts["week"]["windows"]])
        self.assertEqual(list(accounts), [a["id"] for a in self.ask("/api/v1/usage/windows/refresh", "POST")["accounts"]])

    def test_a_launcher_says_its_week_and_its_tightest_window(self):
        main = self.ask("/api/v1/launchers/cc_main/quota?machine=macbook")
        self.assertEqual((60, 5), (main["weekly"]["remaining_percent"], main["tightest"]["remaining_percent"]))
        plain = self.ask("/api/v1/launchers/claude/quota?machine=macbook")
        self.assertEqual((True, 28), (plain["unsupported"], plain["weekly"]["remaining_percent"]))

    def test_a_used_up_model_says_when_it_is_back(self):
        models = self.ask("/api/v1/machines/macbook/launchers/claude/models")
        self.assertEqual(["opus"], list(models["unavailable_models"]))
        self.assertEqual(["sonnet"], models["pending_quota_models"])


if __name__ == "__main__":
    unittest.main()
