"""What the retired AI twin leaves on the mock (MOCK_INBOX_EVENTS=1), as the hub answers it (docs/assistant/inbox.md "The
retired AI twin"): the requests only it answered are 409 inbox_twin_retired with the item as it is, an unknown id is 404, no
item offers a draft, and an instruction puts the item back in the Inbox.
"""
import json
import unittest
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from test_inbox_showcase_flag_mock import Hub as MockHub

FAILED = "lark:oc_demo6:600"


class Hub(MockHub):
    def call(self, method, path, body=None):
        data = json.dumps(body if body is not None else {}).encode() if method == "POST" else None
        request = Request(self.base + path, method=method, data=data,
                          headers={"Authorization": "Bearer mock", "Content-Type": "application/json"})
        try:
            with urlopen(request, timeout=5) as res:
                return res.status, json.load(res)
        except HTTPError as e:
            with e:
                return e.code, json.load(e)


class RetiredTests(unittest.TestCase):
    def setUp(self):
        self.hub = Hub(MOCK_INBOX_EVENTS="1")
        self.addCleanup(self.hub.stop)

    def item(self):
        _, listed = self.hub.call("GET", "/api/v1/inbox?sources=all")
        return next(x for x in listed["items"] if x["id"] == FAILED)

    def test_the_twins_requests_are_refused_and_change_nothing(self):
        before = self.item()
        for path in ("retry", "draft-agent", "task-link/recheck"):
            with self.subTest(path=path):
                status, body = self.hub.call("POST", "/api/v1/inbox/%s/%s" % (FAILED, path))
                self.assertEqual((status, body["code"], body["item"]["id"]), (409, "inbox_twin_retired", FAILED))
                status, body = self.hub.call("POST", "/api/v1/inbox/no-such-item/%s" % path)
                self.assertEqual((status, body["code"]), (404, "not_found"))
        self.assertEqual(self.item(), before)

    def test_no_item_offers_a_draft(self):
        _, listed = self.hub.call("GET", "/api/v1/inbox?sources=all")
        self.assertTrue(any(x["can_reply"] for x in listed["items"]))
        self.assertFalse(any(x["can_draft"] for x in listed["items"]))

    def test_an_older_apps_instruction_puts_the_item_back_in_the_inbox(self):
        status, item = self.hub.call("POST", "/api/v1/inbox/%s/suggestion" % FAILED,
                                     {"version": 0, "action": "instruct", "text": "请再试一次。", "client_id": "c1"})
        self.assertEqual(status, 200)
        self.assertNotIn("handling", item)
        self.assertNotEqual(item["status"], "working")
        self.assertEqual([e["kind"] for e in item["chain"][-2:]], ["instructed", "concluded"])


if __name__ == "__main__":
    unittest.main()
