#!/usr/bin/env python3
"""仅用于 iOS 终端框回归的回环假 Hub。运行：python3 -I apple/verify/screen_answer_mock.py --port 29174。"""
import argparse
import copy
from http.server import ThreadingHTTPServer
import importlib.util
import os
from pathlib import Path
from urllib.parse import urlsplit

parser = argparse.ArgumentParser()
parser.add_argument('--port', type=int, required=True)
parser.add_argument('--list', action='store_true', help='在 Agents 列表发布一张可答的终端卡')
args = parser.parse_args()
os.environ.update(PORT=str(args.port), MOCK_MANAGERS='1', MOCK_TERMINAL_STREAM='1', MOCK_TERMINAL_CONTROL='1')
root = Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location('persona_mock', root / 'scripts/mock/mock_hub.py')
mock = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mock)

# A synthetic card in the pager’s own conversation, with no source message or real hooks.
card = {
    'id': 'scr_fixture_hooks_review', 'machine_id': 'server', 'session_id': mock.ASK1,
    'kind': 'screen', 'agent': 'codex', 'terminal_only': True, 'manager': 'assistant',
    'dialog': {'question': 'Hooks need review', 'rev': 'f100d', 'options': [
        {'key': '1', 'label': 'Review hooks', 'keys': ['1']},
        {'key': '3', 'label': 'Continue without trusting', 'keys': ['3']},
    ]},
}
if args.list:
    card.update(id='scr_fixture_hooks_list', machine_id='macbook', session_id=mock.REVIEW, terminal_only=False)
    row = next(s for s in mock.SESSIONS if s['machine_id'] == 'macbook' and s['session_id'] == mock.REVIEW)
else:
    row = mock.ASSISTANT[0]
row.update(state='needs_you', status='blocked', pending=1,
           capabilities={'read': True, 'send': True, 'approve': True, 'terminal': True})


def reset():
    with mock.REQUEST_LOCK:
        mock.INTERACTIONS[:] = [dict(copy.deepcopy(card), created_at=mock.ago(), expires_at=mock.later(hours=1))]
        mock.RESOLVED[:] = []


class Handler(mock.H):
    def do_GET(self):
        if urlsplit(self.path).path == '/mock/screen-answer-reset':
            reset()
            return self.send_json({'ok': True})
        return super().do_GET()


reset()
server = ThreadingHTTPServer(('127.0.0.1', args.port), Handler)
server.daemon_threads = True
mock.ENDPOINTS.append(mock.endpoint('127.0.0.1', args.port, 'http', 'lan'))
print('已启动回环终端卡夹具', flush=True)
server.serve_forever()
