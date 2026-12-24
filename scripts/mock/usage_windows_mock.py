"""A large subscription account pool for the Resources quotas performance tests (#32560)."""
import json
import os
import re
import time
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import unquote

FIXTURES = Path(__file__).resolve().parents[2] / "spec/fixtures/usage-windows"
# One account of every kind the clients list apart (accounts.json): model pools, a protection line passed, a prepaid balance
# that is spent, one that has to sign in again, a board seat just past its reset, an old reading, a saved Codex session.
LISTED = ("pools", "paused", "week", "empty", "note", "seat", "old", "team", "session")


def pool_response(count):
    now = time.time()

    def iso(timestamp):
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(timestamp))

    def window(label, minutes, used, seconds_left):
        return {"label": label, "window_minutes": minutes, "used_percent": used, "resets_at": iso(now + seconds_left)}

    claude_count = (count * 3 + 2) // 5
    accounts = []
    for number in range(1, count + 1):
        provider = "claude" if number <= claude_count else "codex"
        name = f"pool-{provider}-{number:03d}"
        short = window("5h", 300, (number * 17) % 101, 3600 + (number * 3571) % (4 * 3600))
        week = window("7d", 10080, (number * 37 + 11) % 101, 86400 + (number * 131071) % (6 * 86400))
        if number % 3 == 0:
            week["protect_percent"] = 90 + number % 10
        account = {
            "id": name, "provider": provider, "name": name, "sources": ["Relay"],
            "sampled_at": iso(now - (number * 137) % 600), "windows": [short, week],
        }
        if number % 25 == 0:
            account.update(stale=True, problem="unreachable")
        accounts.append(account)
    return {"accounts": accounts, "checked_at": iso(now)}


def agy_accounts_response():
    """Three Antigravity accounts on two computers: one working, one waiting, one with every quota used up."""
    now = time.time()

    def iso(timestamp):
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(timestamp))

    def window(label, minutes, used, seconds_left, model):
        return {"label": label, "window_minutes": minutes, "used_percent": used, "resets_at": iso(now + seconds_left), "model": model}

    def account(number, used, use, launchers):
        windows = [
            window("5h", 300, used[0], 2 * 3600, "Gemini Models"),
            window("7d", 10080, used[1], 4 * 86400, "Gemini Models"),
            window("5h", 300, used[2], 40 * 60, "Claude and GPT models"),
            window("7d", 10080, used[3], 3 * 86400, "Claude and GPT models"),
        ]
        return {
            "id": f"antigravity-{number}", "provider": "antigravity", "name": "Google AI Ultra", "local": True,
            "machines": ["Desk", "Laptop"], "machine_launchers": launchers, "sampled_at": iso(now - 60),
            "windows": windows, "use": use,
        }

    cooling = iso(now + 40 * 60)
    return {"accounts": [
        account(1, (42, 18, 30, 12), {"state": "active", "active_on": ["Desk"]}, {"desk": ["agy@work"], "laptop": ["agy"]}),
        account(2, (5, 9, 0, 3), {"state": "standby"}, {"desk": ["agy@home"]}),
        account(3, (100, 64, 100, 71), {"state": "cooling", "cooling_until": cooling}, {"desk": ["agy@spare"]}),
    ], "checked_at": iso(now), "can_refresh": True}


def moved_fixture(name):
    """A shared fixture with every UTC time in it moved from its `now` to the present."""
    fixture = json.loads((FIXTURES / name).read_text(encoding="utf-8"))
    moved = datetime.now(timezone.utc) - datetime.fromisoformat(fixture["now"].replace("Z", "+00:00"))

    def move(value):
        if isinstance(value, dict):
            return {key: move(item) for key, item in value.items()}
        if isinstance(value, list):
            return [move(item) for item in value]
        if isinstance(value, str) and re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ", value):
            return stamp(datetime.fromisoformat(value.replace("Z", "+00:00")) + moved)
        return value

    return move(fixture)


def stamp(at):
    return at.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def scale_response():
    """The accounts of the shared Remaining / Used fixture."""
    return {"accounts": moved_fixture("percent-scale.json")["accounts"], "checked_at": stamp(datetime.now(timezone.utc))}


def listed_response():
    """One of every kind of account (LISTED), each with the window the hub picks marked."""
    accounts = {}
    for scene in moved_fixture("accounts.json")["scenes"]:
        for account in scene["accounts"]:
            pick = scene["tightest"][account["id"]]
            if pick:
                account["windows"][pick["window"]]["tightest"] = True
            accounts[account["id"]] = account
    return {"accounts": [accounts[name] for name in LISTED], "checked_at": stamp(datetime.now(timezone.utc)), "can_refresh": True}


def launcher_quota(launchers, name):
    """A launcher's answer from launchers.json: the gateway reports in turn, `claude` without a gateway on its subscription."""
    fixture = moved_fixture("launchers.json")
    checked = {"machine": "macbook", "checked_at": stamp(datetime.now(timezone.utc))}

    def shown(pick, windows):
        if not pick:
            return None
        window = next(w for w in windows if w["label"] == pick["label"] and (pick["remaining_percent"] > 0 or w.get("exhausted")))
        return {**window, **pick}

    if name == "claude":
        windows = [{"label": w["label"], "used_ratio": w["used_percent"] / 100, "resets_at": w["resets_at"]}
                   for w in fixture["accounts"][0]["windows"] if "model" not in w]
        return {**checked, "error": "No gateway address", "unsupported": True, "weekly": shown(fixture["subscriptions"][0]["weekly"], windows)}
    case = fixture["reports"][launchers.index(name) % len(fixture["reports"]) if name in launchers else 0]
    report = {**case["report"], "gateway_name": "Example gateway"}
    windows = list(report.get("budget", []))
    for pool in report.get("pools", []):
        windows += pool.get("windows", []) + [w for m in pool.get("models", []) for w in m["windows"]]
    picks = {key: shown(case[key], windows) for key in ("weekly", "tightest")}
    return {**checked, "quota": report, **{key: value for key, value in picks.items() if value}}


def limited_models(listing):
    """The list with its second model's quota used up until 08:00 on New Year's Day, and its third's waiting for a check."""
    ids = [m["id"] for m in listing.get("models", []) if m["id"] != "default" and not m.get("default")]
    back = datetime(datetime.now().year + 1, 1, 1, 8).astimezone()
    return {**listing, "unavailable_models": {i: stamp(back) for i in ids[1:2]}, "pending_quota_models": ids[2:3]}


def register_listed(d):
    d.hub.mock_usage_windows = listed_response
    names = [launcher["name"] for launcher in d.hub.LAUNCHERS if launcher["name"] != "claude"]

    def refresh(h, req):
        time.sleep(2)  # long enough to see the button work
        h.send_json(listed_response())

    d.route("POST", "/api/v1/usage/windows/refresh", refresh)
    d.route("GET", r"/api/v1/launchers/(?P<name>[^/]+)/quota",
            lambda h, req: h.send_json(launcher_quota(names, unquote(req.match["name"]))))
    d.route("GET", r"/api/v1/machines/[^/]+/launchers/(?P<name>[^/]+)/models",
            lambda h, req: h.send_json(limited_models(d.hub.LAUNCHER_MODELS.get(unquote(req.match["name"]), {"agent": "traex", "models": []}))))


def register(d):
    d.help("MOCK_USAGE=pool  Subscription Quotas account pool. MOCK_USAGE_ACCOUNTS sets the count (default 300, #32560)")
    d.help("MOCK_USAGE=agy-accounts  three Antigravity accounts: in use, standby and used up (UsageAccount.use)")
    d.help("MOCK_USAGE=scale  the accounts of spec/fixtures/usage-windows: roomy, low, used up, protected, out of date and prepaid")
    d.help("MOCK_USAGE=listed  one of every kind of account of spec/fixtures/usage-windows: balance spent, sign in again, "
           "a board seat past its reset, out of date, a saved Codex session; launcher quotas and models whose quota is used up")
    if os.environ.get("MOCK_USAGE") == "listed":
        register_listed(d)
    elif os.environ.get("MOCK_USAGE") == "scale":
        d.hub.mock_usage_windows = scale_response
    elif os.environ.get("MOCK_USAGE") == "pool":
        count = int(os.environ.get("MOCK_USAGE_ACCOUNTS", "300"))
        d.hub.mock_usage_windows = lambda: pool_response(count)
    elif os.environ.get("MOCK_USAGE") == "agy-accounts":
        d.hub.mock_usage_windows = agy_accounts_response
