"""The four MOCK_* switches the 2026-12-01 guard-freeze batch moved out of mock_hub.py (#19405, freeze #12737).

mock_hub.py takes no new MOCK_* switch (scripts/mock/mock_hub_switches.txt); each switch below keeps its exact
behavior and defaults here, behind the domain registry:

- MOCK_SIDE_CHAT=0 with MOCK_SIDE_SESSIONS=1 (default MOCK_SIDE_FOLD) leaves the `session_side` hello feature off,
  so "Ask on the side…" is not advertised (#19005).
- MOCK_LOOSE=1 adds the Mac Studio idle herdr space "course" (one seen agent) and the three Agents outside any
  terminal workspace, one in the course folder and two in folders of their own (#19119).
- MOCK_HOST_LAUNCHERS_SECONDS=<s> delays the Paseo host launcher list (default 1 s) when MOCK_ENGINE_SETS=1 and
  ?host=paseo (#19313).
- MOCK_SPACE_DIRTY=<n> drives the Close Space preview's dirty-file count on
  POST /api/v1/machines/{mid}/spaces/close (#19202, with MOCK_AGENT_ARCHIVES=1): preview, confirm and undo on one
  route, with the plans/undo tokens kept in this module.
"""
import copy
import json
import os
import time
import uuid
from datetime import datetime, timedelta, timezone

HELP = (
    "MOCK_SIDE_CHAT=0  With MOCK_SIDE_SESSIONS=1 (and the default MOCK_SIDE_FOLD): leave the `session_side` feature "
    "off, so \"Ask on the side…\" on any Agent chat is not advertised (#19005)",
    "MOCK_LOOSE=1  On Mac Studio an idle herdr space \"course\", an Agent with no space in its folder and two in folders of "
    "their own (#19119: By Project lists one course with 2 Agents, and notes and drafts)",
    "MOCK_HOST_LAUNCHERS_SECONDS=<s>  With MOCK_ENGINE_SETS=1 and ?host=paseo: wait before answering the Paseo launcher "
    "list (default 1 second; New Agent's list waits meanwhile, #19313)",
    "MOCK_SPACE_DIRTY=<n>  With MOCK_AGENT_ARCHIVES: POST /api/v1/machines/{mid}/spaces/close (#19202) previews, confirms and "
    "undoes a space close; a herdr workspace's preview names <n> files with uncommitted changes (they stay)",
)

# Close a space (#19146 hub, #19202 app; docs/protocol/protocol.md "Close a space"), with MOCK_AGENT_ARCHIVES: preview,
# confirm and undo on one route. A herdr workspace closes, others stay; MOCK_SPACE_DIRTY=<n> files with uncommitted
# changes in it (they stay). Closed Agents go to the hub's ARCHIVED_AGENTS as an archive and close does; undo puts them
# back as they were (the hub leaves them closed).
SPACE_CLOSE_DIRTY = int(os.environ.get("MOCK_SPACE_DIRTY", "0") or 0)
SPACE_CLOSE_PLANS: dict = {}
SPACE_CLOSE_UNDOS: dict = {}


def add_loose_fixtures(hub):
    """MOCK_LOOSE=1 (#19119): the Mac Studio course space and the folder-only Agents."""
    if not os.environ.get("MOCK_LOOSE"):
        return
    hub.SESSIONS.append(hub.sess("studio", "e4f6a8c1-0000-4000-8000-000000000001", "整理课程项目的目录结构", "/Users/me/code/course",
                                 "idle", "idle", "course", 31, "setup", 1, 60 * 24, "目录整理好了。", seen_at=hub.ago(minutes=60 * 23)))
    for i, (cwd, title, last, minutes) in enumerate((
            ("/Users/me/code/course", "删掉 GUIDE.md 并检查作业", "作业检查完了。", 60 * 26),
            ("/Users/me/notes", "把会议记录整理成要点", "要点列好了。", 60 * 30),
            ("/Users/me/code/drafts", "检查文章里的坏链接", "没有坏链接。", 60 * 34))):
        row = hub.sess("studio", "e4f6a8c1-0000-4000-8000-%012d" % (i + 2), title, cwd, "idle", "idle", "", 0, "", 0,
                       minutes, last, seen_at=hub.ago(minutes=60 * 23))
        for key in ("space_kind", "space_id", "space_name", "space_index", "slot_id", "slot_name", "slot_index", "pane_id",
                    "tab_id", "workspace_id"):
            row.pop(key, None)
        hub.SESSIONS.append(row)


def host_launchers(h, req, hub):
    """GET /api/v1/machines/{mid}/launchers?host=paseo with MOCK_ENGINE_SETS=1 (#19313): Paseo's providers alone, after
    MOCK_HOST_LAUNCHERS_SECONDS. Every other case hands on to mock_hub.py's built-in machine launchers."""
    if not hub.ENGINE_SETS or req.query.get("host", [""])[0] != "paseo":
        return False
    time.sleep(float(os.environ.get("MOCK_HOST_LAUNCHERS_SECONDS", "1")))
    return h.send_json({"launchers": hub.launcher_health_list([dict(l) for l in hub.PASEO_HOST_LAUNCHERS])})


def space_close_route(h, mid, body, hub):
    """The moved POST /api/v1/machines/{mid}/spaces/close handler, verbatim in behavior."""
    req = json.loads(body or b"{}") if isinstance(body, (bytes, str)) else (body or {})
    if hub.is_read_only(h):
        return h.send_json({"error": "This device cannot close spaces"}, 403) or True
    live = lambda sid: next((x for x in hub.SESSIONS if x["machine_id"] == mid and x["session_id"] == sid), None)
    if req.get("preview"):
        agents, acting, ready = [], [], True
        for sid in req.get("sessions") or []:
            s = live(sid)
            if s is None:
                agents.append({"session_id": sid, "outcome": "gone"})
            elif hub.agent_archive_busy(s) or s.get("loop") or s.get("queued") or s.get("ports"):
                ready = False
                agents.append({"session_id": sid, "title": s.get("title", ""), "outcome": "blocked",
                               "reason": "正在工作，等它做完或先停掉它" if s.get("state") == "working" else "在等你回复，先回复它或停掉它"})
            else:
                acting.append(sid)
                agents.append({"session_id": sid, "title": s.get("title", ""), "outcome": "close" if s.get("status") != "offline" else "archive"})
        reply = {"ready": ready, "agents": agents}
        ws = req.get("workspace_id") or ""
        if ws:
            kind = req.get("kind") or next((x.get("space_kind") for x in hub.SESSIONS if x.get("workspace_id") == ws), "")
            if kind == "herdr":
                reply["workspace"] = {"workspace_id": ws, "kind": kind, "action": "close", "worktree": True, "branch": "main", "dirty": SPACE_CLOSE_DIRTY}
            else:
                reply["workspace"] = {"workspace_id": ws, "kind": kind, "action": "keep", "reason": "这个引擎的工作区会保留，只关闭其中的 Agent"}
        if ready and acting:
            token = uuid.uuid4().hex
            SPACE_CLOSE_PLANS[token] = (mid, acting, reply.get("workspace"))
            reply.update(token=token, expires_at=(datetime.now(timezone.utc) + timedelta(minutes=10)).isoformat().replace("+00:00", "Z"))
        else:
            reply["ready"] = False
        return h.send_json(reply) or True
    if req.get("token"):
        plan = SPACE_CLOSE_PLANS.pop(req["token"], None)
        if plan is None or plan[0] != mid:
            return h.send_json({"error": "确认已过期，请重新关闭空间", "code": "preview_expired"}, 410) or True
        _, acting, ws = plan
        if any(live(sid) and hub.agent_archive_busy(live(sid)) for sid in acting):
            return h.send_json({"error": "空间里有 Agent 开始工作了，没有关闭任何东西", "code": "agent_busy"}, 409) or True
        agents, archived = [], []
        for sid in acting:
            s = live(sid)
            if s is None:
                agents.append({"session_id": sid, "outcome": "gone"}); continue
            hub.SESSIONS.remove(s)
            hub.ARCHIVE_ORIGINALS.setdefault((mid, sid), copy.deepcopy(s))
            running = s.get("status") != "offline"
            hub.ARCHIVED_AGENTS.append(dict(s, archived=True, status="offline", state="offline", pane_id=""))
            archived.append(sid)
            agents.append({"session_id": sid, "title": s.get("title", ""), "archived": True, "outcome": "closed" if running else "not_running"})
        reply = {"agents": agents}
        if ws:
            reply["workspace"] = dict(ws, action="closed" if ws.get("action") == "close" else "keep")
        if archived:
            undo = uuid.uuid4().hex
            SPACE_CLOSE_UNDOS[undo] = (mid, archived)
            reply.update(undo_token=undo, undo_expires_at=(datetime.now(timezone.utc) + timedelta(minutes=10)).isoformat().replace("+00:00", "Z"))
        hub.push_machine(mid)
        return h.send_json(reply) or True
    if req.get("undo_token"):
        undo = SPACE_CLOSE_UNDOS.pop(req["undo_token"], None)
        if undo is None or undo[0] != mid:
            return h.send_json({"error": "已经不能撤销了", "code": "undo_expired"}, 410) or True
        restored = []
        for sid in undo[1]:
            s = next((x for x in hub.ARCHIVED_AGENTS if x["machine_id"] == mid and x["session_id"] == sid), None)
            if s is None:
                continue
            hub.ARCHIVED_AGENTS.remove(s)
            hub.SESSIONS.append(copy.deepcopy(hub.ARCHIVE_ORIGINALS.pop((mid, sid), {k: v for k, v in s.items() if k != "archived"})))
            restored.append(sid)
        hub.push_machine(mid)
        return h.send_json({"restored": restored}) or True
    return h.send_json({"error": "bad request"}, 400) or True


def close_space(h, req, hub):
    # The built-in agent_archives_route only owns this route while MOCK_AGENT_ARCHIVES is on; keep that gate.
    if not hub.AGENT_ARCHIVES:
        return False
    return space_close_route(h, req.match["mid"], req.body, hub)


def register(d):
    d.help(*HELP)
    hub = d.hub
    # The `session_side` feature used to be inline in mock_hub.features() next to `sessions_side_fold`; same condition,
    # evaluated per hello/health so MOCK_SIDE_CHAT=0 is honored at any time.
    d.feature("session_side",
              when=lambda: bool(hub.SIDE_FOLD) and os.environ.get("MOCK_SIDE_CHAT") != "0")
    add_loose_fixtures(hub)
    d.route("GET", r"/api/v1/machines/(?P<mid>[^/]+)/launchers",
            lambda h, req: host_launchers(h, req, hub))
    d.route("POST", r"/api/v1/machines/(?P<mid>[^/]+)/spaces/close",
            lambda h, req: close_space(h, req, hub))
