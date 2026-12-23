"""Lexical guard enforcing single-factory Hub request construction and protocol headers.

The Hub enforces `MinClientProtocol` in `Hub.admitClient` before route dispatch and returns HTTP 409
`app_too_old` whenever a device request omits `X-Persona-Client-Protocol` / `X-Persona-Min-Hub-Protocol`.
Instead of heuristic control-flow or URL-provenance inference, this guard enforces a structural invariant
with purely lexical checks across all non-test Swift files in `apple/`:

1. Single factory: `apple/Shared/HubRequestFactory.swift` is the sole non-test Swift file allowed to
   construct Hub `URLRequest` values (`makeAuthenticated` and `makeUnauthenticated`) and the sole place
   that writes raw `Authorization` headers.
2. Lexical ban + exact-count registry: Outside the factory file, any `URLRequest(` / `URLRequest.init(` /
   `NSURLRequest(` / `NSMutableURLRequest(` / `URLRequest`-compatible `.init(url:`, as well as raw-URL
   network/media/file loaders (`data(from:)`, `bytes(from:)`, `download(from:)`, raw-URL `webSocketTask` /
   `dataTask` / `downloadTask` / `uploadTask`, `AVURLAsset(url:)`, `AVPlayer(url:)`, `AVPlayerItem(url:)`,
   `Data(contentsOf:)`, `NSData(contentsOf:)`, `String(contentsOf:)`) fail unless explicitly registered
   with `(file, exact_count, reason)`. Both extra and missing occurrences fail.
3. Retained invariants:
   - Shared factory, `ServerConfig`/`APIClient`/`ExtensionSurfaceClient`, `LarkMedia.data`, and
     `CloudflareAccess.follow` / `stripHubHeaders` cross-origin stripping contracts.
   - No raw `Authorization` header writes outside `HubRequestFactory.authorize`.
   - No `AVURLAssetHTTPHeaderFieldsKey` usage in non-test Apple code.
   - `APIClient` callers preserve explicit `RequestClientMetadata`.
   - Pure request-builder Swift packages (`IntegrationsClient`, `TaskTransport`) remain paired with
     app-side transports calling `config.authorize(&..., clientMetadata: clientMetadata)`.
"""

from functools import cache
import os
from pathlib import Path
import re
import sys
import tempfile
import unittest

IMPLEMENTATION_ROOT = Path(__file__).resolve().parents[2]


def _source_root() -> Path:
    configured = os.environ.get("PERSONA_CI_SOURCE_ROOT")
    if configured:
        if not Path(configured).is_absolute():
            raise ValueError("PERSONA_CI_SOURCE_ROOT must be absolute")
        return Path(configured)
    return IMPLEMENTATION_ROOT


ROOT = _source_root()
sys.path.insert(0, str(IMPLEMENTATION_ROOT / "scripts" / "i18n"))
import apple_comments  # noqa: E402

SKIP_DIRS = apple_comments.SKIP_DIRS | {"SourcePackages"}

FACTORY_FILES = frozenset({"apple/Shared/HubRequestFactory.swift"})
FACTORY_EXPECTED_URL_REQUEST_CTORS = 2

# Audited explicit exception registry: category -> {rel_path: (exact_count, reason)}.
# Every entry is audited by reading source; extra or missing occurrences both fail.
EXCEPTION_REGISTRY: dict[str, dict[str, tuple[int, str]]] = {
    "url_request": {
        "apple/Packages/PersonaIntegrations/Sources/PersonaIntegrations/IntegrationsClient.swift": (1, "Pure package builder; IntegrationsAdapter injects Hub auth and clientMetadata."),
        "apple/Packages/TasksKernel/Sources/TasksKernel/TaskTransport.swift": (1, "Pure package builder; TasksKernelTransport injects Hub auth and clientMetadata."),
        "apple/Persona/App/PushRelay.swift": (1, "External APNs push relay (Info.plist PersonaPushRelay /v1/register), never Hub."),
        "apple/Persona/Views/Link/LinkSheet.swift": (1, "General in-app WKWebView browser and forwarded dev-server preview; never sends Hub Bearer auth."),
        "apple/Persona/Views/Settings/ExtensionImageCache.swift": (1, "Third-party extension public HTTPS icon cookie-free/unauthenticated redirect sanitizer; never carries Hub credentials."),
        "apple/Persona/Views/Settings/InAppTunnelView.swift": (2, "Embedded tunnel core local loopback control panel WKWebView (PersonaTunnelStart), not Hub."),
        "apple/Persona/Views/Settings/LarkSyncSection.swift": (1, "Third-party Feishu/Lark OAuth WKWebView; cancels navigation before Hub /lark-oauth loads."),
        "apple/Persona/Views/Settings/WebBundleBrowser.swift": (1, "Offline in-memory WKURLSchemeHandler sandbox (persona-sealed://page/...)."),
        "apple/Persona/Views/WebPublishing/WebPublishingPreviewSheet.swift": (2, "Isolated publishing-origin WKWebView validated to reject appURL/Hub host."),
    },
    "raw_url_session": {
        "apple/Persona/Views/Inbox/Lark/LarkMedia.swift": (1, "External CDN or self-signed ?sig= media fetch; unsigned Hub URLs route via hubRelativePath to APIClient."),
        "apple/Persona/Views/Settings/ExtensionImageCache.swift": (1, "Third-party extension public HTTPS icon cookie-free/unauthenticated download; never carries Hub credentials."),
        "apple/Persona/Views/Settings/ExtensionMedia.swift": (1, "Public HTTPS extension image src.url fetch without Hub auth; Hub-signed src.path uses model.picture."),
    },
    "av_url_asset": {
        "apple/Persona/Views/Chat/AudioFileView.swift": (1, "Local temporary audio file downloaded via MachineFileDownload.fetch + APIClient."),
        "apple/Persona/Views/Chat/VideoAttach.swift": (3, "Local picked/staged video files read for duration inspection and MP4 compression."),
        "apple/Persona/Views/Chat/VideoCards.swift": (2, "Local cached/downloaded video files (via api.download) checked and played in AVPlayer."),
        "apple/Persona/Views/Chat/VideoFileResource.swift": (1, "Custom persona-video:// scheme backed by AVAssetResourceLoaderDelegate + VideoFileSource factory."),
        "apple/Persona/Views/Inbox/Lark/LarkMedia.swift": (2, "Line 204 bare asset for !requiresHubAuth external/signed URLs; line 605 custom scheme for LarkMediaStreamLoader."),
    },
    "data_contents_of": {
        "apple/LiveActivity/FleetPersona.swift": (1, "Reads local cached persona artwork file from App Group root."),
        "apple/Packages/PersonaInputKit/Sources/PersonaInputKit/PhoneScreen.swift": (1, "Reads local phone-screen restore JSON file."),
        "apple/Packages/PersonaWire/Sources/PersonaWire/StateCache.swift": (2, "Reads local JSON cache files on disk."),
        "apple/Persona/App/DemoHub.swift": (1, "Reads bundled Demo.json resource from Bundle.main."),
        "apple/Persona/App/SendSafety.swift": (1, "Reads local persisted send-safety state file."),
        "apple/Persona/DevMode/DevStore.swift": (2, "Reads local connection-tally diagnostics file."),
        "apple/Persona/Intents/HandleNotificationIntent.swift": (1, "Reads local cached shortcut items JSON file."),
        "apple/Persona/Persona/PersonaStore.swift": (2, "Reads local cached persona package index and shown manifest files."),
        "apple/Persona/Recording/MeetingPhotos.swift": (1, "Reads local meeting photo file on disk."),
        "apple/Persona/Recording/MeetingReplay.swift": (1, "Reads local tape.json replay file."),
        "apple/Persona/Recording/MeetingTape.swift": (1, "Reads local meeting tape JSON file."),
        "apple/Persona/Recording/MeetingTapeLibrary.swift": (5, "Reads local/downloaded meeting tape JSON files from disk."),
        "apple/Persona/Recording/RecordingDayStore.swift": (8, "Reads local all-day recording metadata, journal, events, and erasure files."),
        "apple/Persona/Recording/RecordingSync.swift": (1, "Reads local sync.json state file."),
        "apple/Persona/Views/Chat/ChatImageLoader.swift": (1, "Reads local cached chat image file on disk."),
        "apple/Persona/Views/Chat/FileViewer.swift": (1, "Reads local temp file downloaded by MachineFileDownload.fetch."),
        "apple/Persona/Views/Chat/QuickLookFile.swift": (1, "Reads local cached QuickLook preview file on disk."),
        "apple/Persona/Views/Inbox/Lark/LarkAttachment.swift": (2, "Reads local staged attachment file bytes before upload."),
        "apple/Persona/Views/Inbox/Lark/LarkConversationsModel.swift": (1, "Reads local cached Lark conversations snapshot JSON."),
        "apple/Persona/Views/Inbox/Lark/LarkMedia.swift": (1, "Reads local cached Lark media file from cachesDirectory."),
        "apple/Persona/Views/Inbox/Lark/LarkOutboxIdentity.swift": (1, "Reads local cached Lark outbox identity file."),
        "apple/Persona/Views/Inbox/Lark/LarkOutboxStore.swift": (1, "Reads local encrypted Lark outbox record file."),
        "apple/Persona/Views/Settings/AvatarUploadModel.swift": (1, "Reads local picked avatar image file before upload."),
        "apple/Persona/Views/Settings/ExtensionThemesModel.swift": (1, "Reads local cached extension theme JSON file."),
        "apple/Persona/Views/Settings/SkillsSettingsView.swift": (1, "Reads local security-scoped skill archive file."),
        "apple/PersonaLink/App/Sources/PersonaLink/AppUpdater.swift": (3, "Reads local app bundle Info.plist, LaunchAgent plists, and link status JSON."),
        "apple/PersonaLink/App/Sources/PersonaLink/LegacyMigration.swift": (5, "Reads local macOS service profile, plists, and link.status.json files."),
        "apple/PersonaLink/App/Sources/PersonaLink/LinkModel.swift": (2, "Reads local PersonaLink status and config JSON files."),
        "apple/PersonaLink/App/Sources/PersonaLink/LinkStatePaths.swift": (2, "Reads local LaunchAgent plist and macOS service profile JSON."),
        "apple/PersonaWatch/WatchPetView.swift": (2, "Reads local watch pet manifest and downloaded asset chunk for SHA-256 verification."),
        "apple/Shared/APIClient.swift": (2, "Reads local staged upload file bytes inside test-only LocalRequest transport branch."),
        "apple/Shared/ChatStore.swift": (2, "Reads local cached chat index and entry JSON files on disk."),
        "apple/Shared/ErrorReports.swift": (2, "Reads local extension error report and note files on disk."),
        "apple/Shared/ExtensionSurfaceStore.swift": (1, "Reads local protected extension surface snapshot file."),
        "apple/Shared/HomeWidgets/HomeCalendar.swift": (1, "Reads local home widget calendar state JSON from App Group."),
        "apple/Shared/HomeWidgets/HomeSnapshotStore.swift": (1, "Reads local home widget snapshot JSON from App Group."),
        "apple/Shared/HomeWidgets/QuotaRefresh.swift": (1, "Reads the Quota Board widget's last answer from App Group."),
        "apple/Shared/Recording/AllDaySnapshot.swift": (1, "Reads local all-day recording snapshot JSON from App Group."),
        "apple/Shared/Recording/RecordingLibrary.swift": (2, "Reads local recording library deleted.json and entry metadata files."),
        "apple/Shared/Recording/RecordingSegmentWriter.swift": (1, "Reads local recording segment file during recovery compaction."),
        "apple/Shared/Recording/WatchDayTransfer.swift": (1, "Reads local recorded audio chunk file for Watch transfer framing."),
        "apple/Shared/WatchPetSnapshot.swift": (1, "Reads local watch pet snapshot JSON from App Group."),
    },
    "string_contents_of": {
        "apple/Persona/DevMode/DevPackage.swift": (1, "Reads local dev package text file from disk."),
        "apple/Persona/DevMode/DevStore.swift": (1, "Reads local dev error log text file from disk."),
        "apple/Persona/Views/Chat/QuickLookFile.swift": (1, "Reads local QuickLook ETag sidecar file from disk."),
        "apple/Persona/Views/Link/PreviewBar.swift": (1, "Reads bundled preview_pick.js resource from Bundle.main."),
        "apple/Persona/Views/Machines/BrowserLoginsSection.swift": (1, "Reads local security-scoped imported cookie text file."),
    },
}

RAW_AUTH_HEADER_RE = re.compile(r'forHTTPHeaderField:\s*"authorization"|"authorization"\s*:', re.IGNORECASE)
AVURLASSET_HEADERS_KEY_RE = re.compile(r'"AVURLAssetHTTPHeaderFieldsKey"')
URL_REQUEST_DIRECT_RE = re.compile(r"\b(?:NS|NSMutable)?URLRequest\s*(?:\.\s*init\s*)?\(")
URL_REQUEST_TYPEALIAS_RE = re.compile(
    r"\btypealias\s+[A-Za-z_]\w*\s*(?:<[^>]*>)?\s*=\s*(?:Foundation\.)?(?:NS|NSMutable)?URLRequest\b"
)
IMPLICIT_INIT_URL_RE = re.compile(r"(?<![A-Za-z0-9_])\.init\s*\(\s*url\s*:")
URL_REQUEST_INIT_LABELS = frozenset({"url", "cachePolicy", "timeoutInterval"})
# Explicitly audited non-request return types allowed to use `return .init(url: ...)`.
NON_REQUEST_RETURN_TYPES = frozenset({"ExtensionViewModel.Outcome"})
FACTORY_CALL_RE = re.compile(r"\bHubRequestFactory\.(?:makeAuthenticated|makeUnauthenticated)\s*\(")
RAW_URL_FROM_RE = re.compile(r"\.\s*(?:data|bytes|download)\s*\(\s*from\s*:")
RAW_URL_TASK_WITH_RE = re.compile(r"\.\s*(?:webSocketTask|dataTask|downloadTask|uploadTask)\s*\(\s*with\s*:")
AV_URL_ASSET_RE = re.compile(r"\b(?:AVURLAsset|AVPlayer|AVPlayerItem)\s*(?:\.\s*init\s*)?\(\s*url\s*:")
DATA_CONTENTS_OF_RE = re.compile(r"\b(?:Data|NSData)\s*(?:\.\s*init\s*)?\(\s*contentsOf\s*:")
STRING_CONTENTS_OF_RE = re.compile(r"\bString\s*(?:\.\s*init\s*)?\(\s*contentsOf\s*:")

API_CONFIG_CALL_RE = re.compile(r"\bapi\.config\.(authorize|makeRequest)\s*\(")
BARE_CONFIG_CALL_RE = re.compile(r"(?<![\w.])config\.(authorize|makeRequest)\s*\(")
RECEIVER_CALL_RE = re.compile(r"\b([A-Za-z_]\w*)\.(authorize|makeRequest)\s*\(")
EXTENSION_APICLIENT_RE = re.compile(r"\b(?:struct|extension)\s+APIClient\b")
FUNC_OR_INIT_RE = re.compile(r"(?<!\.)\b(?:func\s+[A-Za-z_]\w*|init\??)\s*[<(][^{;]*\{")


def blank(src: str, spans) -> str:
    out = list(src)
    for start, end in spans:
        for i in range(start, end):
            if out[i] != "\n":
                out[i] = " "
    return "".join(out)


def without_comments(src: str) -> str:
    return blank(src, apple_comments.c_comments(src))


def code_only(src: str) -> str:
    """Blank comments and string literal bodies while keeping string interpolations and line numbers."""
    spans, n = [], len(src)

    def string(i: int) -> int:
        j = i
        while j < n and src[j] == "#":
            j += 1
        hashes = j - i
        multi = src.startswith('"""', j)
        close = ('"""' if multi else '"') + "#" * hashes
        esc = "\\" + "#" * hashes
        k = start = j + (3 if multi else 1)
        while k < n:
            if src.startswith(esc, k):
                m = k + len(esc)
                if m < n and src[m] == "(":
                    spans.append((start, k))
                    k = start = code(m + 1, True)
                    continue
                k = m + 1
                continue
            if src.startswith(close, k):
                spans.append((start, k))
                return k + len(close)
            if not multi and src[k] == "\n":
                break
            k += 1
        spans.append((start, k))
        return k

    def code(i: int, paren: bool = False) -> int:
        depth = 0
        while i < n:
            c = src[i]
            if src.startswith("//", i):
                j = src.find("\n", i)
                j = n if j < 0 else j
                spans.append((i, j))
                i = j
                continue
            if src.startswith("/*", i):
                start, d, i = i, 1, i + 2
                while i < n and d:
                    if src.startswith("/*", i):
                        d, i = d + 1, i + 2
                    elif src.startswith("*/", i):
                        d, i = d - 1, i + 2
                    else:
                        i += 1
                spans.append((start, i))
                continue
            if c == '"' or (c == "#" and re.match(r'#+"', src[i:i + 8])):
                i = string(i)
                continue
            if paren:
                if c == "(":
                    depth += 1
                elif c == ")":
                    if depth == 0:
                        return i + 1
                    depth -= 1
            i += 1
        return i

    code(0)
    return blank(src, spans)


def line_number(text: str, pos: int) -> int:
    return text.count("\n", 0, pos) + 1


def find_matching(code: str, start: int, opener: str, closer: str) -> int:
    depth = 0
    for i in range(start, len(code)):
        ch = code[i]
        if ch == opener:
            depth += 1
        elif ch == closer:
            depth -= 1
            if depth == 0:
                return i
    return len(code) - 1


def extract_declaration_blocks(code: str, pattern: re.Pattern) -> list[tuple[int, int, str]]:
    blocks = []
    for match in pattern.finditer(code):
        brace = code.find("{", match.end())
        if brace < 0:
            continue
        end = find_matching(code, brace, "{", "}") + 1
        blocks.append((match.start(), end, code[match.start():brace]))
    return blocks


def extract_func(code: str, no_comments: str, func_name: str, start: int = 0, end: int | None = None) -> tuple[str, str, int, int] | None:
    limit = len(code) if end is None else end
    for m in re.finditer(rf"\bfunc\s+{re.escape(func_name)}\s*\(", code[start:limit]):
        pos = start + m.start()
        brace = code.find("{", start + m.end(), limit)
        if brace < 0:
            continue
        body_end = find_matching(code, brace, "{", "}") + 1
        return (no_comments[pos:brace], no_comments[brace:body_end], brace, body_end)
    return None


def enclosing_function_span(code: str, pos: int) -> tuple[int, int, str] | None:
    best: tuple[int, int, str] | None = None
    for m in FUNC_OR_INIT_RE.finditer(code):
        brace = m.end() - 1
        if brace >= pos:
            break
        end = find_matching(code, brace, "{", "}") + 1
        if brace < pos < end and (best is None or (end - m.start()) < (best[1] - best[0])):
            best = (m.start(), end, code[m.start():brace])
    return best


def is_test_path(rel_parts: tuple[str, ...]) -> bool:
    return any(part.endswith("Tests") or part.endswith("UITests") or part == "Tests" for part in rel_parts)


@cache
def non_test_swift_files(root: Path = ROOT) -> tuple[Path, ...]:
    apple_dir = root / "apple"
    if not apple_dir.is_dir():
        return ()
    found = []
    for directory, dirs, names in os.walk(apple_dir):
        dirs[:] = sorted(d for d in dirs if d not in SKIP_DIRS)
        rel_dir = Path(directory).relative_to(apple_dir)
        if is_test_path(rel_dir.parts):
            dirs[:] = []
            continue
        for name in sorted(names):
            if name.endswith(".swift"):
                found.append(Path(directory, name))
    return tuple(found)


def _split_top_level_args(args: str) -> list[str]:
    parts, depth, start = [], 0, 0
    for i, ch in enumerate(args):
        if ch in "([{":
            depth += 1
        elif ch in ")]}":
            depth = max(0, depth - 1)
        elif ch == "," and depth == 0:
            parts.append(args[start:i].strip())
            start = i + 1
    if tail := args[start:].strip():
        parts.append(tail)
    return parts


def _find_url_request_positions(code: str) -> list[int]:
    positions: set[int] = {m.start() for m in URL_REQUEST_DIRECT_RE.finditer(code)}
    positions.update(m.start() for m in URL_REQUEST_TYPEALIAS_RE.finditer(code))
    for m in IMPLICIT_INIT_URL_RE.finditer(code):
        open_paren = code.find("(", m.start(), m.end())
        close_paren = find_matching(code, open_paren, "(", ")")
        parts = _split_top_level_args(code[open_paren + 1:close_paren])
        labels = [p.split(":", 1)[0].strip() for p in parts if ":" in p]
        if not labels or not set(labels) <= URL_REQUEST_INIT_LABELS:
            continue
        # Only exempt `return .init(url: ...)` inside functions explicitly returning an audited non-request type.
        before = code[max(0, m.start() - 24):m.start()]
        if re.search(r"\breturn\s+$", before):
            fn = enclosing_function_span(code, m.start())
            if fn is not None:
                ret = re.search(r"->\s*(.+)$", fn[2], re.DOTALL)
                if ret and ret.group(1).strip() in NON_REQUEST_RETURN_TYPES:
                    continue
        positions.add(m.start())
    return sorted(positions)


def _is_known_url_request_ident(code: str, ident: str, call_pos: int) -> bool:
    if "url" in ident.lower():
        return False
    fn = enclosing_function_span(code, call_pos)
    if fn is None:
        return False
    scope = code[fn[0]:call_pos]
    if re.search(rf"\b{re.escape(ident)}\s*:\s*URL\b", scope):
        return False
    # Only accept compiler-enforced `: URLRequest` annotations or direct `HubRequestFactory` calls (never name-based heuristics).
    has_typed = bool(re.search(rf"\b{re.escape(ident)}\s*:\s*URLRequest\b", scope))
    has_factory = bool(re.search(
        rf"\b(?:let|var)\s+{re.escape(ident)}\s*=\s*[^\n;]*\bHubRequestFactory\.(?:makeAuthenticated|makeUnauthenticated)\s*\(",
        scope,
    ))
    if not (has_typed or has_factory):
        return False
    for m in re.finditer(rf"\b(?:let|var)\s+{re.escape(ident)}\b([^\n;]*)", scope):
        tail = m.group(1)
        if re.match(r"\s*:\s*URLRequest\b", tail):
            continue
        if FACTORY_CALL_RE.search(tail):
            continue
        return False
    return True


def _find_raw_url_session_positions(code: str) -> list[int]:
    positions: list[int] = []
    for m in RAW_URL_FROM_RE.finditer(code):
        open_paren = code.find("(", m.start(), m.end())
        close_paren = find_matching(code, open_paren, "(", ")")
        if "documentAttributes:" in code[open_paren + 1:close_paren]:
            continue
        positions.append(m.start())

    for m in RAW_URL_TASK_WITH_RE.finditer(code):
        open_paren = code.find("(", m.start(), m.end())
        close_paren = find_matching(code, open_paren, "(", ")")
        parts = _split_top_level_args(code[open_paren + 1:close_paren])
        if not parts:
            continue
        if any(p.startswith("protocols:") for p in parts[1:]):
            positions.append(m.start())
            continue
        first = parts[0]
        if first.startswith("with:"):
            first = first[len("with:"):].strip()
        if not re.fullmatch(r"[A-Za-z_]\w*", first) or not _is_known_url_request_ident(code, first, m.start()):
            positions.append(m.start())
    return sorted(positions)


def scan_lexical_constructions(root: Path = ROOT) -> dict[str, dict[str, list[int]]]:
    found: dict[str, dict[str, list[int]]] = {cat: {} for cat in EXCEPTION_REGISTRY}
    for path in non_test_swift_files(root):
        rel = path.relative_to(root).as_posix()
        src = path.read_text(errors="replace")
        code = code_only(src)

        if rel not in FACTORY_FILES:
            if pos := _find_url_request_positions(code):
                found["url_request"][rel] = [line_number(src, p) for p in pos]
        if pos := _find_raw_url_session_positions(code):
            found["raw_url_session"][rel] = [line_number(src, p) for p in pos]
        if pos := [m.start() for m in AV_URL_ASSET_RE.finditer(code)]:
            found["av_url_asset"][rel] = [line_number(src, p) for p in pos]
        if pos := [m.start() for m in DATA_CONTENTS_OF_RE.finditer(code)]:
            found["data_contents_of"][rel] = [line_number(src, p) for p in pos]
        if pos := [m.start() for m in STRING_CONTENTS_OF_RE.finditer(code)]:
            found["string_contents_of"][rel] = [line_number(src, p) for p in pos]
    return found


def check_lexical_request_constructions(
    root: Path = ROOT,
    registry: dict[str, dict[str, tuple[int, str]]] | None = None,
) -> list[str]:
    active = EXCEPTION_REGISTRY if registry is None else registry
    problems: list[str] = []
    for cat, entries in active.items():
        for rel, (expected, reason) in entries.items():
            if expected < 1 or not reason.strip():
                problems.append(f"registry[{cat}][{rel}]: invalid entry (expected >= 1 and non-empty reason required)")

    found = scan_lexical_constructions(root)
    for cat in sorted(active):
        entries = active[cat]
        observed = found.get(cat, {})
        for rel in sorted(set(entries) | set(observed)):
            lines = observed.get(rel, [])
            actual = len(lines)
            if rel not in entries:
                src_lines = (root / rel).read_text(errors="replace").split("\n")
                for n in lines:
                    problems.append(f"{rel}:{n}: [{cat}] forbidden outside HubRequestFactory and not registered: {src_lines[n - 1].strip()}")
            else:
                expected, _ = entries[rel]
                if actual != expected:
                    line_list = ", ".join(str(n) for n in lines) if lines else "none"
                    problems.append(f"{rel}: [{cat}] registered count mismatch (expected {expected}, found {actual}; lines: {line_list})")
    return problems


def check_shared_entrypoints(root: Path = ROOT) -> list[str]:
    problems: list[str] = []

    factory_rel = "apple/Shared/HubRequestFactory.swift"
    factory_path = root / factory_rel
    if not factory_path.is_file():
        problems.append(f"{factory_rel}: missing single Hub request factory file")
    else:
        src = factory_path.read_text(errors="replace")
        no_comments, code = without_comments(src), code_only(src)

        targets_hub = extract_func(code, no_comments, "targetsHub")
        if targets_hub is None or "CloudflareAccess.sameOrigin(" not in targets_hub[1] or "HubTransport.via(" not in targets_hub[1]:
            problems.append(f"{factory_rel}: targetsHub(_:hub:) must check CloudflareAccess.sameOrigin and HubTransport.via")

        is_signed = extract_func(code, no_comments, "isSignedURL")
        if (
            is_signed is None
            or not all(k in is_signed[1].lower() for k in ('"sig"', '"x-amz-signature"', '"x-goog-signature"'))
            or "!value.isEmpty" not in is_signed[1]
        ):
            problems.append(f"{factory_rel}: isSignedURL(_:) must detect non-empty sig, x-amz-signature, and x-goog-signature")

        auth_fn = extract_func(code, no_comments, "authorize")
        if auth_fn is None or "RequestClientMetadata" not in auth_fn[0] or "= .current" not in auth_fn[0]:
            problems.append(f"{factory_rel}: authorize must accept `clientMetadata: RequestClientMetadata = .current`")
        elif "Authorization" not in auth_fn[1] or "CloudflareAccess.apply" not in auth_fn[1] or "clientMetadata.apply(to: &request)" not in auth_fn[1]:
            problems.append(f"{factory_rel}: authorize must apply Authorization, CloudflareAccess, and clientMetadata")

        make_auth = extract_func(code, no_comments, "makeAuthenticated")
        if (
            make_auth is None
            or not all(k in make_auth[0] for k in ("cachePolicy:", "timeoutInterval:", "RequestClientMetadata", "skipAuthIfSigned: Bool = false"))
            or "targetsHub(" not in make_auth[1]
            or "!(skipAuthIfSigned && isSignedURL(" not in make_auth[1]
            or "authorize(&request" not in make_auth[1]
        ):
            problems.append(f"{factory_rel}: makeAuthenticated must default skipAuthIfSigned = false, preserve cachePolicy/timeoutInterval/clientMetadata, and gate authorize on targetsHub && !(skipAuthIfSigned && isSignedURL)")

        make_unauth = extract_func(code, no_comments, "makeUnauthenticated")
        if (
            make_unauth is None
            or not all(k in make_unauth[0] for k in ("cachePolicy:", "timeoutInterval:", "RequestClientMetadata"))
            or "if let hub" not in make_unauth[1]
            or "targetsHub(" not in make_unauth[1]
            or "clientMetadata.apply(to: &request)" not in make_unauth[1]
        ):
            problems.append(f"{factory_rel}: makeUnauthenticated must preserve cachePolicy/timeoutInterval/clientMetadata, guard known hub via targetsHub, and apply clientMetadata")

        ctors = _find_url_request_positions(code)
        allowed_spans = [fn[2:4] for fn in (make_auth, make_unauth) if fn is not None]
        if len(ctors) != FACTORY_EXPECTED_URL_REQUEST_CTORS or not all(any(s <= p < e for s, e in allowed_spans) for p in ctors):
            problems.append(
                f"{factory_rel}: expected exactly {FACTORY_EXPECTED_URL_REQUEST_CTORS} URLRequest constructions inside makeAuthenticated and makeUnauthenticated, found {len(ctors)}"
            )

    api_path = root / "apple/Shared/APIClient.swift"
    if api_path.is_file():
        src = api_path.read_text(errors="replace")
        no_comments, code = without_comments(src), code_only(src)

        sc_blocks = extract_declaration_blocks(code, re.compile(r"\bstruct\s+ServerConfig\b"))
        if not sc_blocks:
            problems.append("apple/Shared/APIClient.swift: missing struct ServerConfig")
        else:
            sc_start, sc_end, _ = sc_blocks[0]
            sc_auth = extract_func(code, no_comments, "authorize", sc_start, sc_end)
            if sc_auth is None or "RequestClientMetadata" not in sc_auth[0] or "HubRequestFactory.authorize(" not in sc_auth[1]:
                problems.append("apple/Shared/APIClient.swift: ServerConfig.authorize must delegate to HubRequestFactory.authorize with clientMetadata")
            sc_make = extract_func(code, no_comments, "makeRequest", sc_start, sc_end)
            if (
                sc_make is None
                or not all(k in sc_make[0] for k in ("cachePolicy:", "timeoutInterval:", "RequestClientMetadata", "skipAuthIfSigned: Bool = false"))
                or "HubRequestFactory.makeAuthenticated(" not in sc_make[1]
                or "clientMetadata: clientMetadata" not in sc_make[1]
                or "skipAuthIfSigned: skipAuthIfSigned" not in sc_make[1]
            ):
                problems.append("apple/Shared/APIClient.swift: ServerConfig.makeRequest must delegate to HubRequestFactory.makeAuthenticated and forward skipAuthIfSigned")
            hub_rel = extract_func(code, no_comments, "hubRelativePath", sc_start, sc_end)
            if hub_rel is None or "targetsHub(" not in hub_rel[1] or "isSignedURL(" not in hub_rel[1]:
                problems.append("apple/Shared/APIClient.swift: ServerConfig.hubRelativePath(for:) must gate on targetsHub and !isSignedURL")

        api_blocks = extract_declaration_blocks(code, re.compile(r"\bstruct\s+APIClient\b"))
        if not api_blocks:
            problems.append("apple/Shared/APIClient.swift: missing struct APIClient")
        else:
            a_start, a_end, _ = api_blocks[0]
            api_auth = extract_func(code, no_comments, "authorize", a_start, a_end)
            if api_auth is None or "config.authorize(&" not in api_auth[1] or "clientMetadata: clientMetadata" not in api_auth[1]:
                problems.append("apple/Shared/APIClient.swift: APIClient.authorize(_:) must forward clientMetadata")
            api_make = extract_func(code, no_comments, "makeRequest", a_start, a_end)
            if api_make is None or "config.makeRequest(" not in api_make[1] or "clientMetadata: clientMetadata" not in api_make[1]:
                problems.append("apple/Shared/APIClient.swift: APIClient.makeRequest must forward clientMetadata to config.makeRequest")

    ext_path = root / "apple/Shared/ExtensionSurfaceClient.swift"
    if ext_path.is_file():
        src = ext_path.read_text(errors="replace")
        ext_make = extract_func(code_only(src), without_comments(src), "makeRequest")
        if ext_make is None or "HubRequestFactory.makeAuthenticated(" not in ext_make[1] or "clientMetadata: clientMetadata" not in ext_make[1]:
            problems.append("apple/Shared/ExtensionSurfaceClient.swift: ExtensionSurfaceClient.makeRequest must delegate to HubRequestFactory.makeAuthenticated")

    cf_path = root / "apple/Packages/PersonaWire/Sources/PersonaWire/CloudflareAccess.swift"
    if cf_path.is_file():
        src = cf_path.read_text(errors="replace")
        no_comments, code = without_comments(src), code_only(src)
        follow = extract_func(code, no_comments, "follow")
        if follow is None or "sameOrigin(" not in follow[1] or "stripHubHeaders(" not in follow[1]:
            problems.append("apple/Packages/PersonaWire/Sources/PersonaWire/CloudflareAccess.swift: CloudflareAccess.follow must strip Hub headers on cross-origin redirects")
        lower = no_comments.lower()
        if not all(k in lower for k in ('"authorization"', '"x-persona-"', '"x-jarvis-"')):
            problems.append("apple/Packages/PersonaWire/Sources/PersonaWire/CloudflareAccess.swift: stripHubHeaders must strip Authorization, X-Persona-*, and X-Jarvis-* headers")

    lark_media_path = root / "apple/Persona/Views/Inbox/Lark/LarkMedia.swift"
    if lark_media_path.is_file() and "hubRelativePath(for:" not in without_comments(lark_media_path.read_text(errors="replace")):
        problems.append("apple/Persona/Views/Inbox/Lark/LarkMedia.swift: LarkMedia.data(_:) must route unsigned absolute Hub URLs via ServerConfig.hubRelativePath(for:)")

    return problems


def check_raw_authorization_headers(root: Path = ROOT) -> list[str]:
    problems: list[str] = []
    for path in non_test_swift_files(root):
        src = path.read_text(errors="replace")
        if "authorization" not in src.lower():
            continue
        rel = path.relative_to(root).as_posix()
        no_comments, code, lines = without_comments(src), code_only(src), src.split("\n")
        allowed_spans = []
        if rel in FACTORY_FILES:
            for m in re.finditer(r"\bfunc\s+authorize\s*\(", code):
                brace = code.find("{", m.end())
                if brace >= 0:
                    allowed_spans.append((brace, find_matching(code, brace, "{", "}") + 1))
        for m in RAW_AUTH_HEADER_RE.finditer(no_comments):
            if any(start <= m.start() < end for start, end in allowed_spans):
                continue
            n = line_number(src, m.start())
            problems.append(f"{rel}:{n}: raw Authorization header outside HubRequestFactory.authorize: {lines[n - 1].strip()}")
    return problems


def check_api_client_metadata_preservation(root: Path = ROOT) -> list[str]:
    problems: list[str] = []
    for path in non_test_swift_files(root):
        src = path.read_text(errors="replace")
        if ".authorize(" not in src and ".makeRequest(" not in src:
            continue
        rel = path.relative_to(root).as_posix()
        code, lines = code_only(src), src.split("\n")
        reported: set[int] = set()

        def call_args(match: re.Match) -> str:
            open_paren = match.end() - 1
            return code[open_paren + 1:find_matching(code, open_paren, "(", ")")]

        for m in API_CONFIG_CALL_RE.finditer(code):
            if "clientMetadata:" not in call_args(m):
                reported.add(m.start())
                n = line_number(src, m.start())
                problems.append(f"{rel}:{n}: use `api.{m.group(1)}(...)` instead of `api.config.{m.group(1)}(...)` to preserve clientMetadata: {lines[n - 1].strip()}")

        api_blocks = extract_declaration_blocks(code, EXTENSION_APICLIENT_RE)
        for b_start, b_end, _ in api_blocks:
            for m in BARE_CONFIG_CALL_RE.finditer(code, b_start, b_end):
                if "clientMetadata:" not in call_args(m):
                    reported.add(m.start())
                    n = line_number(src, m.start())
                    problems.append(f"{rel}:{n}: inside APIClient use `{m.group(1)}(...)` instead of `config.{m.group(1)}(...)` to preserve clientMetadata: {lines[n - 1].strip()}")

        for m in RECEIVER_CALL_RE.finditer(code):
            receiver, method = m.group(1), m.group(2)
            if receiver in {"api", "self"} or "clientMetadata:" in call_args(m):
                continue
            if m.start() in reported or any(b_start <= m.start() < b_end for b_start, b_end, _ in api_blocks):
                continue
            if code[max(0, m.start() - 4):m.start()] == "api.":
                continue
            fn = enclosing_function_span(code, m.start())
            if fn and (re.search(r"\bapi\??\.config\b", code[fn[0]:fn[1]]) or "RequestClientMetadata" in fn[2]):
                n = line_number(src, m.start())
                problems.append(f"{rel}:{n}: `{receiver}.{method}(...)` drops explicit RequestClientMetadata (forward `clientMetadata:` or call `api.{method}(...)`): {lines[n - 1].strip()}")
    return problems


def check_avurlasset_headers(root: Path = ROOT) -> list[str]:
    problems: list[str] = []
    for path in non_test_swift_files(root):
        src = path.read_text(errors="replace")
        if "AVURLAssetHTTPHeaderFieldsKey" not in src:
            continue
        rel = path.relative_to(root).as_posix()
        no_comments, lines = without_comments(src), src.split("\n")
        for m in AVURLASSET_HEADERS_KEY_RE.finditer(no_comments):
            n = line_number(src, m.start())
            problems.append(f"{rel}:{n}: AVURLAssetHTTPHeaderFieldsKey bypasses HubRedirects on cross-origin redirects; use LarkMediaStreamLoader: {lines[n - 1].strip()}")
    return problems


def check_package_transports(root: Path = ROOT) -> list[str]:
    problems: list[str] = []
    expected = (
        ("apple/Persona/Features/Integrations/IntegrationsAdapter.swift", "config.authorize(&prepared, clientMetadata: clientMetadata)"),
        ("apple/Persona/Features/TasksKernel/TasksKernelTransport.swift", "config.authorize(&request, clientMetadata: clientMetadata)"),
    )
    for rel, needle in expected:
        path = root / rel
        if path.is_file() and needle not in without_comments(path.read_text(errors="replace")):
            problems.append(f"{rel}: expected `{needle}` so local package requests carry Hub protocol admission headers")
    return problems


class AppleClientProtocolHeaderTests(unittest.TestCase):
    def test_shared_entrypoints_preserve_factory_and_redirect_contracts(self):
        found = check_shared_entrypoints()
        self.assertEqual(found, [], "Shared Hub factory / redirect contracts broke:\n" + "\n".join(found))

    def test_no_raw_authorization_header_outside_factory(self):
        found = check_raw_authorization_headers()
        self.assertEqual(found, [], "Raw Authorization headers outside HubRequestFactory.authorize:\n" + "\n".join(found))

    def test_api_client_callers_preserve_explicit_client_metadata(self):
        found = check_api_client_metadata_preservation()
        self.assertEqual(found, [], "Direct config.authorize / config.makeRequest calls dropping clientMetadata:\n" + "\n".join(found))

    def test_avurlasset_headers_are_forbidden(self):
        found = check_avurlasset_headers()
        self.assertEqual(found, [], "Forbidden AVURLAssetHTTPHeaderFieldsKey usage:\n" + "\n".join(found))

    def test_lexical_request_constructions_match_factory_and_exact_registry(self):
        found = check_lexical_request_constructions()
        self.assertEqual(found, [], "Unregistered or mismatched request / raw-URL constructions:\n" + "\n".join(found))

    def test_package_transports_apply_client_metadata(self):
        found = check_package_transports()
        self.assertEqual(found, [], "App-side package transport missing protocol header injection:\n" + "\n".join(found))

    def test_scan_reaches_all_non_test_apple_targets(self):
        tops = {p.relative_to(ROOT / "apple").parts[0] for p in non_test_swift_files()}
        self.assertTrue({"Persona", "Shared", "Modules", "PersonaWatch", "PersonaWidgets", "PersonaShare", "Packages"} <= tops, tops)
        self.assertFalse({"PersonaTests", "PersonaUITests"} & tops, tops)

    def test_synthetic_lexical_regressions_and_registered_exceptions(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            files = {
                "apple/Shared/HubRequestFactory.swift": """
enum HubRequestFactory {
    static func targetsHub(_ u: URL?, hub: URL) -> Bool { CloudflareAccess.sameOrigin(u, hub) || HubTransport.via(hub) != nil }
    static func isSignedURL(_ u: URL?) -> Bool { let value = u?.query ?? ""; return !value.isEmpty && ["sig", "x-amz-signature", "x-goog-signature"].contains(value) }
    static func authorize(_ request: inout URLRequest, hub: URL, token: String, access: HubAccess? = nil, clientMetadata: RequestClientMetadata = .current) {
        request.setValue("Bearer \\(token)", forHTTPHeaderField: "Authorization")
        CloudflareAccess.apply(access, to: &request, hub: hub)
        clientMetadata.apply(to: &request)
    }
    static func makeAuthenticated(url: URL, hub: URL, token: String, access: HubAccess? = nil, cachePolicy: URLRequest.CachePolicy = .useProtocolCachePolicy, timeoutInterval: TimeInterval = 60, clientMetadata: RequestClientMetadata = .current, skipAuthIfSigned: Bool = false) -> URLRequest {
        var request = URLRequest(url: url, cachePolicy: cachePolicy, timeoutInterval: timeoutInterval)
        if targetsHub(url, hub: hub), !(skipAuthIfSigned && isSignedURL(url)) { authorize(&request, hub: hub, token: token, access: access, clientMetadata: clientMetadata) }
        return request
    }
    static func makeUnauthenticated(url: URL, cachePolicy: URLRequest.CachePolicy = .useProtocolCachePolicy, timeoutInterval: TimeInterval = 60, access: HubAccess? = nil, hub: URL? = nil, clientMetadata: RequestClientMetadata = .current) -> URLRequest {
        var request = URLRequest(url: url, cachePolicy: cachePolicy, timeoutInterval: timeoutInterval)
        if let hub { guard targetsHub(url, hub: hub) else { return request } }
        clientMetadata.apply(to: &request)
        return request
    }
}
""",
                "apple/Shared/APIClient.swift": """
struct ServerConfig {
    func hubRelativePath(for u: URL) -> String? { guard targetsHub(u), !Self.isSignedURL(u) else { return nil }; return u.path }
    func authorize(_ request: inout URLRequest, clientMetadata: RequestClientMetadata = .current) { HubRequestFactory.authorize(&request, hub: url, token: token, access: access, clientMetadata: clientMetadata) }
    func makeRequest(url: URL, cachePolicy: URLRequest.CachePolicy = .useProtocolCachePolicy, timeoutInterval: TimeInterval = 60, clientMetadata: RequestClientMetadata = .current, skipAuthIfSigned: Bool = false) -> URLRequest { HubRequestFactory.makeAuthenticated(url: url, hub: self.url, token: token, access: access, cachePolicy: cachePolicy, timeoutInterval: timeoutInterval, clientMetadata: clientMetadata, skipAuthIfSigned: skipAuthIfSigned) }
}
struct APIClient {
    var config: ServerConfig; var clientMetadata: RequestClientMetadata = .current
    func authorize(_ request: inout URLRequest) { config.authorize(&request, clientMetadata: clientMetadata) }
    func makeRequest(url: URL, cachePolicy: URLRequest.CachePolicy = .useProtocolCachePolicy, timeoutInterval: TimeInterval = 60) -> URLRequest { config.makeRequest(url: url, cachePolicy: cachePolicy, timeoutInterval: timeoutInterval, clientMetadata: clientMetadata) }
}
""",
                "apple/Shared/ExtensionSurfaceClient.swift": """
struct ExtensionSurfaceClient {
    private func makeRequest(url: URL) -> URLRequest { HubRequestFactory.makeAuthenticated(url: url, hub: credential.url, token: credential.token, access: credential.access, clientMetadata: clientMetadata) }
}
""",
                "apple/Packages/PersonaWire/Sources/PersonaWire/CloudflareAccess.swift": """
public enum CloudflareAccess {
    public static func isHubHeader(_ n: String) -> Bool { ["authorization", "x-persona-", "x-jarvis-"].contains(n.lowercased()) }
    public static func stripHubHeaders(from r: URLRequest) -> URLRequest { r }
    public static func follow(_ next: URLRequest, from orig: URLRequest?) -> URLRequest? { sameOrigin(next.url, orig?.url) ? next : stripHubHeaders(from: next) }
}
""",
                "apple/Persona/Views/Inbox/Lark/LarkMedia.swift": """
final class LarkMedia { func data(_ u: String, using o: APIClient?) -> Data { _ = o?.config.hubRelativePath(for: URL(string: u)!); return Data() } }
""",
                # Registered positive example: external push relay (exact count 1).
                "apple/Persona/App/PushRelay.swift": """
func registerPush(relay: URL) async throws {
    var req = URLRequest(url: relay.appending(path: "v1/register"), timeoutInterval: 15)
    req.httpMethod = "POST"
    _ = try await URLSession.shared.data(for: req)
}
""",
                # Clean non-URLRequest .init(url:), NSAttributedString.data(from:), and factory-backed webSocketTask.
                "apple/Persona/CleanNonNetwork.swift": """
struct Outcome { var url: URL? }
func makeOutcome(_ u: URL) -> ExtensionViewModel.Outcome { return .init(url: u) }
func makeElement() { _ = Box(element: .init(url: "http://localhost:5173", selector: "button")) }
func makeRTF(_ s: NSAttributedString, range: NSRange) -> Data? { try? s.data(from: range, documentAttributes: [.documentType: NSAttributedString.DocumentType.rtf]) }
func factoryWS(api: APIClient) { let req: URLRequest = api.makeRequest(url: api.url("/api/v1/ws")); _ = api.session.webSocketTask(with: req) }
func directFactoryWS(hub: URL) { let req = HubRequestFactory.makeAuthenticated(url: hub.appending(path: "api/v1/ws"), hub: hub, token: "t"); _ = URLSession.shared.webSocketTask(with: req) }
""",
                # Final-review blocker #1: #if-guarded auth then unconditional send -> fails for constructing outside factory.
                "apple/Persona/BlockerIfDirective.swift": """
func badIfDirectiveAuth(api: APIClient) async throws {
    var req = URLRequest(url: api.url("/api/v1/items"))
    #if os(iOS)
    api.authorize(&req)
    #endif
    _ = try await api.session.data(for: req)
}
""",
                # Final-review blocker #2: conditional switch to external endpoint -> fails for constructing outside factory.
                "apple/Persona/BlockerConditionalExternal.swift": """
func badConditionalExternalEndpoint(api: APIClient, relay: URL, useRelay: Bool) async throws {
    var target = api.url("/api/v1/items")
    if useRelay { target = relay.appending(path: "/api/v1/notify") }
    var req = URLRequest(url: target)
    _ = try await URLSession.shared.data(for: req)
}
""",
                # Round-4 lexical bypass #1: typealias ... = URLRequest + return .init(url:).
                "apple/Persona/BadTypealiasInit.swift": """
typealias SneakyReq = URLRequest
func badTypealiasReturnInit(url: URL) -> SneakyReq { return .init(url: url) }
""",
                # Round-4 lexical bypass #2: fake makeRequest() returning bare URL passed to webSocketTask/dataTask.
                "apple/Persona/BadFakeMakeRequest.swift": """
func makeRequest(_ path: String) -> URL { URL(string: "https://hub.example" + path)! }
func badFakeMakeRequestWS() { let target = makeRequest("/api/v1/ws"); _ = URLSession.shared.webSocketTask(with: target) }
func badFakeHelperMakeRequestData(helper: AnyObject) { let target = helper.makeRequest("/api/v1/items"); _ = URLSession.shared.dataTask(with: target) }
""",
                # Lexical bypasses outside factory and registry.
                "apple/Persona/BadLexicalForms.swift": """
func badExplicitInit(url: URL) { _ = URLRequest.init(url: url) }
func badTypedInit(url: URL) { let req: URLRequest = .init(url: url); _ = req }
func badReassignInit(url: URL) { var req: URLRequest; req = .init(url: url); _ = req }
func badArgInit(url: URL) async throws { _ = try await URLSession.shared.data(for: .init(url: url)) }
func badReturnInit(url: URL) -> URLRequest { return .init(url: url) }
func badRawFetch(url: URL) async throws { _ = try await URLSession.shared.data(from: url) }
func badRawWS(url: URL) { _ = URLSession.shared.webSocketTask(with: url) }
func badRawWSProtocols(endpoint: URL) { _ = URLSession.shared.webSocketTask(with: endpoint, protocols: ["v1"]) }
func badRawWSUntyped(api: APIClient) { let req = api.url("/api/v1/ws"); _ = api.session.webSocketTask(with: req) }
func badAsset(url: URL) { _ = AVURLAsset(url: url) }
func badDataContents(url: URL) throws { _ = try Data(contentsOf: url) }
func badStringContents(url: URL) throws { _ = try String(contentsOf: url, encoding: .utf8) }
""",
                "apple/Persona/BadRawAuth.swift": """
func badRawAuth(req: inout URLRequest, token: String) { req.setValue("Bearer \\(token)", forHTTPHeaderField: "Authorization") }
""",
                "apple/Persona/BadDropMetadata.swift": """
func badDrop(api: APIClient) { _ = api.config.makeRequest(url: api.url("/api/v1/items")) }
extension APIClient { func badExtDrop() { _ = config.makeRequest(url: url("/api/v1/items")) } }
""",
                "apple/Persona/BadAssetHeaders.swift": """
func badAssetHeaders(full: URL) { _ = AVURLAsset(url: full, options: ["AVURLAssetHTTPHeaderFieldsKey": [:]]) }
""",
            }
            for rel, content in files.items():
                target = root / rel
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text(content)

            reg: dict[str, dict[str, tuple[int, str]]] = {
                "url_request": {"apple/Persona/App/PushRelay.swift": (1, "Registered external APNs relay.")},
                "raw_url_session": {}, "av_url_asset": {}, "data_contents_of": {}, "string_contents_of": {},
            }

            non_test_swift_files.cache_clear()
            try:
                self.assertEqual(check_shared_entrypoints(root), [])
                self.assertEqual(len(check_raw_authorization_headers(root)), 1)
                self.assertEqual(len(check_api_client_metadata_preservation(root)), 2)
                self.assertEqual(len(check_avurlasset_headers(root)), 1)

                lexical = check_lexical_request_constructions(root, registry=reg)
                self.assertFalse(any("PushRelay.swift" in item for item in lexical), lexical)
                self.assertFalse(any("CleanNonNetwork.swift" in item for item in lexical), lexical)
                self.assertTrue(any("BlockerIfDirective.swift:3:" in item for item in lexical), lexical)
                self.assertTrue(any("BlockerConditionalExternal.swift:5:" in item for item in lexical), lexical)
                self.assertTrue(any("BadTypealiasInit.swift:2:" in item for item in lexical), lexical)
                self.assertTrue(any("BadTypealiasInit.swift:3:" in item for item in lexical), lexical)
                self.assertTrue(any("BadFakeMakeRequest.swift:3:" in item for item in lexical), lexical)
                self.assertTrue(any("BadFakeMakeRequest.swift:4:" in item for item in lexical), lexical)
                for expected_line in range(2, 14):
                    self.assertTrue(any(f"BadLexicalForms.swift:{expected_line}:" in item for item in lexical), f"missing line {expected_line}: {lexical}")

                too_few = check_lexical_request_constructions(root, registry={**reg, "url_request": {"apple/Persona/App/PushRelay.swift": (2, "Too high.")}})
                self.assertTrue(any("PushRelay.swift" in item and "expected 2, found 1" in item for item in too_few), too_few)

                (root / "apple/Persona/App/PushRelay.swift").write_text("func a(u: URL) { _ = URLRequest(url: u); _ = URLRequest(url: u) }\n")
                too_many = check_lexical_request_constructions(root, registry=reg)
                self.assertTrue(any("PushRelay.swift" in item and "expected 1, found 2" in item for item in too_many), too_many)
            finally:
                non_test_swift_files.cache_clear()

    def test_synthetic_broken_factory_is_caught(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "apple/Shared").mkdir(parents=True)
            (root / "apple/Shared/HubRequestFactory.swift").write_text("""
enum HubRequestFactory {
    static func authorize(_ request: inout URLRequest, hub: URL, token: String) {
        request.setValue("Bearer \\(token)", forHTTPHeaderField: "Authorization")
    }
    static func makeAuthenticated(url: URL) -> URLRequest { URLRequest(url: url) }
    static func makeUnauthenticated(url: URL) -> URLRequest { URLRequest(url: url) }
    static func sneakRaw(url: URL) -> URLRequest { URLRequest(url: url) }
}
""")
            non_test_swift_files.cache_clear()
            try:
                problems = check_shared_entrypoints(root)
                self.assertTrue(any("expected exactly 2 URLRequest constructions" in p for p in problems), problems)
                self.assertTrue(any("clientMetadata" in p for p in problems), problems)
            finally:
                non_test_swift_files.cache_clear()


if __name__ == "__main__":
    unittest.main()
