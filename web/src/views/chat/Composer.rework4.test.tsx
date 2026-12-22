// @vitest-environment jsdom
// Rework Round 4 regression suite covering all three blocking defect groups + sibling follow-up composer:
// 1. Desktop hybrid touchscreen vertical window resize (>=120px while focused) must NOT mark data-kb or lock Enter.
// 2. ExtensionConversationPanel, CodeViews (CommentThread reply & Composer + DiffReview reply), SideChatDialog,
//    and RecordingConversation FollowupComposer must use Enter=send, Ctrl+Enter=newline, IME guard, and dynamic enterKeyHint.
// 3. Chat question/plan/screen/delegated free-text fields must guard IME (isComposing / keyCode 229), never submit or advance
//    on Ctrl/Shift/Meta/Alt+Enter, and upgrade multi-line free-text replies to <textarea> with Ctrl+Enter newline insertion.
import { act, useRef } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n, t } from "../../i18n";
import { setToken } from "../../lib/api";
import { COMPOSER_INPUT } from "../../lib/dock-focus";
import { ExtensionConversation, readConversation, type ConversationBinding } from "../../lib/extension-conversation";
import type { UIAction, UIItem } from "../../lib/extension-ui";
import { loadPages } from "../../lib/lazy-page";
import { setRosterDefault } from "../../lib/manager-choice";
import { getState, reset } from "../../lib/store";
import type { Interaction, Session } from "../../lib/types";
import { useKeyboardFrame } from "../../lib/viewport";
import { recording } from "../../modules/recording/module";
import "../../modules/recording/test-register";
import { SHOWCASE } from "../../showcase/snapshots";
import { Box, CommentThread, Composer as CodeComposer } from "../extensions/CodeViews";
import { ReviewProvider } from "../extensions/DiffReview";
import { INERT, ViewSections } from "../extensions/ViewBody";
import { EntryDetail } from "../knowledge/KBDetail";
import { Composer } from "../shell/chat/Composer";
import { DelegatedCard } from "./Delegated";
import ExtensionConversationPanel from "./ExtensionConversationPanel";
import { InteractionCard } from "./Interactions";
import { SideChatDialog } from "./SessionMenuDialogs";

const mediaState = vi.hoisted(() => ({
  primaryFine: true,
  anyFine: true,
  primaryCoarse: false,
  anyCoarse: true,
  listeners: new Map<string, Set<() => void>>(),
}));

const apiOpMock = vi.hoisted(() => vi.fn(async (_path: string, _init?: { json?: Record<string, unknown> }) => ({})));

vi.mock("../../lib/ops", async (original) => ({
  ...await original<typeof import("../../lib/ops")>(),
  apiOp: apiOpMock,
}));

vi.mock("../../ui/atoms", async (original) => ({
  ...await original<typeof import("../../ui/atoms")>(),
  toast: vi.fn(),
}));

Object.defineProperty(window, "matchMedia", {
  configurable: true,
  writable: true,
  value: ((query: string) => ({
    media: query,
    get matches() {
      if (query === "(pointer: fine)") return mediaState.primaryFine;
      if (query === "(any-pointer: fine)") return mediaState.anyFine;
      if (query === "(pointer: coarse)") return mediaState.primaryCoarse;
      if (query === "(any-pointer: coarse)") return mediaState.anyCoarse;
      if (query.includes("min-width")) return true;
      return false;
    },
    addEventListener(type: string, listener: () => void) {
      if (type !== "change") return;
      if (!mediaState.listeners.has(query)) mediaState.listeners.set(query, new Set());
      mediaState.listeners.get(query)!.add(listener);
    },
    removeEventListener(type: string, listener: () => void) {
      if (type === "change") mediaState.listeners.get(query)?.delete(listener);
    },
    addListener() {},
    removeListener() {},
    dispatchEvent: () => false,
  })) as unknown as typeof window.matchMedia,
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;

const textareaSetter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!;
const inputSetter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;

const setMedia = (next: Partial<Pick<typeof mediaState, "primaryFine" | "anyFine" | "primaryCoarse" | "anyCoarse">>) =>
  act(() => {
    Object.assign(mediaState, next);
    for (const listeners of mediaState.listeners.values()) {
      listeners.forEach((l) => l());
    }
  });

const flush = async (n = 5) => {
  for (let i = 0; i < n; i++) {
    await act(async () => {
      await Promise.resolve();
    });
  }
};

const setFieldValue = async (el: HTMLTextAreaElement | HTMLInputElement, value: string, caret = value.length) => {
  await act(async () => {
    (el instanceof HTMLTextAreaElement ? textareaSetter : inputSetter).call(el, value);
    el.setSelectionRange(caret, caret);
    el.dispatchEvent(new Event("input", { bubbles: true }));
    await Promise.resolve();
  });
};

const fireEnter = async (
  el: HTMLTextAreaElement | HTMLInputElement,
  init: KeyboardEventInit & { keyCode?: number } = {},
  simulateNativeNewline = false,
) => {
  const ev = new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true, ...init });
  if (init.keyCode !== undefined) Object.defineProperty(ev, "keyCode", { value: init.keyCode });
  await act(async () => {
    el.dispatchEvent(ev);
    if (simulateNativeNewline && !ev.defaultPrevented && el instanceof HTMLTextAreaElement) {
      const start = el.selectionStart ?? el.value.length;
      const end = el.selectionEnd ?? start;
      const next = `${el.value.slice(0, start)}\n${el.value.slice(end)}`;
      textareaSetter.call(el, next);
      el.setSelectionRange(start + 1, start + 1);
      el.dispatchEvent(new Event("input", { bubbles: true }));
    }
    await Promise.resolve();
  });
  return ev;
};

beforeAll(async () => {
  Element.prototype.scrollIntoView ??= () => {};
  await loadPages();
});

beforeEach(async () => {
  localStorage.clear();
  apiOpMock.mockClear();
  reset();
  setToken("synthetic-rework4");
  document.documentElement.removeAttribute("data-kb");
  setMedia({ primaryFine: true, anyFine: true, primaryCoarse: false, anyCoarse: true });
  // Ensure pointer state starts from desktop fine rather than leaking across tests.
  act(() => {
    window.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "touch", bubbles: true }));
    window.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "mouse", bubbles: true }));
  });
  await initI18n("zh-Hans");
  Object.assign(getState(), {
    sessions: { m: [{ machine_id: "m", session_id: "s" } as Session] },
    interactions: [],
    answered: {},
    delegated: {},
    reanswered: {},
  });
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  document.body.replaceChildren();
  document.documentElement.removeAttribute("data-kb");
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("Defect 1: Desktop hybrid touchscreen vertical window resize vs tablet soft keyboard", () => {
  it("keeps Composer sending on plain Enter after >=120px vertical window resize on a desktop hybrid touchscreen", async () => {
    const startW = window.innerWidth;
    const startH = window.innerHeight;
    const setInner = (w: number, h: number) => {
      Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: w });
      Object.defineProperty(window, "innerHeight", { configurable: true, writable: true, value: h });
    };
    const vv = Object.assign(new EventTarget(), { height: 900, offsetTop: 0, scale: 1 });
    Object.defineProperty(window, "visualViewport", { configurable: true, value: vv });

    try {
      setInner(1280, 900);
      vv.height = 900;
      const sent: string[] = [];
      function Harness() {
        const ref = useRef<HTMLDivElement>(null);
        useKeyboardFrame(ref);
        return (
          <div ref={ref}>
            <Composer
              draftKey="m1/hybrid-resize"
              working={false}
              disabled={false}
              placeholder="Message"
              onSend={async (m) => { sent.push(m.text); return true; }}
              onStop={vi.fn()}
            />
          </div>
        );
      }

      await act(async () => root.render(<Harness />));
      const box = host.querySelector<HTMLTextAreaElement>(COMPOSER_INPUT)!;
      act(() => box.focus());
      await setFieldValue(box, "垂直缩窗后直接回车");

      // Shrink window vertically by 220px at same width while focused.
      act(() => {
        setInner(1280, 680);
        vv.height = 680;
        window.dispatchEvent(new Event("resize"));
        vv.dispatchEvent(new Event("resize"));
      });
      await flush();

      expect(document.documentElement.hasAttribute("data-kb")).toBe(false);
      expect(box.getAttribute("enterKeyHint")).toBe("send");
      expect((await fireEnter(box, {}, true)).defaultPrevented).toBe(true);
      await flush();
      expect(sent).toEqual(["垂直缩窗后直接回车"]);
    } finally {
      delete (window as { visualViewport?: unknown }).visualViewport;
      setInner(startW, startH);
    }
  });
});

describe("Defect 2A: ExtensionConversationPanel unbound composer", () => {
  const intent = readConversation({
    conversation: { scope: "checklist", object_ref: "obj_7f2a", context_ref: "ctx_91bd" },
  })!;
  const origin = { manager: "mgr-main", extension: "example", ui: "workspace" };

  it("sends once on plain Enter, inserts newline on Ctrl+Enter, guards IME 229/isComposing, and switches to Return=newline on pure touch", async () => {
    let resolveSend: ((b: ConversationBinding) => void) | undefined;
    const sendDraft = vi.fn(
      () => new Promise<ConversationBinding>((resolve) => { resolveSend = resolve; }),
    );
    const conversation = new ExtensionConversation(origin, intent, undefined, {
      binding: { status: "unbound" },
      actions: { sendDraft },
    });

    await act(async () => root.render(<ExtensionConversationPanel conversation={conversation} onClose={() => {}} />));
    const area = () => host.querySelector<HTMLTextAreaElement>("textarea")!;
    expect(area().getAttribute("enterKeyHint")).toBe("send");

    // Ctrl+Enter inserts a newline at caret and never sends.
    await setFieldValue(area(), "第一行第二行", 3);
    expect((await fireEnter(area(), { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(area().value).toBe("第一行\n第二行");
    expect(sendDraft).not.toHaveBeenCalled();

    // IME composing (isComposing, keyCode 229, compositionstart..end) must not send.
    await fireEnter(area(), { isComposing: true });
    await fireEnter(area(), { keyCode: 229 });
    act(() => { area().dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    await fireEnter(area());
    expect(sendDraft).not.toHaveBeenCalled();
    act(() => { area().dispatchEvent(new CompositionEvent("compositionend", { bubbles: true, data: "第二行" })); });

    // Immediate post-compositionend plain Enter sends immediately, and a rapid second Enter does not double-send.
    expect((await fireEnter(area())).defaultPrevented).toBe(true);
    await fireEnter(area());
    expect(sendDraft).toHaveBeenCalledTimes(1);
    expect(sendDraft).toHaveBeenCalledWith("第一行\n第二行", conversation);

    await act(async () => {
      resolveSend?.({ status: "active", mid: "hub-1", sid: "conv-1" });
      await Promise.resolve();
    });

    // Pure touch (no fine pointer, no observed mouse) keeps Return=newline and enterKeyHint="enter".
    // Simulate a coarse-primary tablet with soft keyboard open so prefersEnterSend() === false even after prior mouse.
    setMedia({ primaryFine: false, anyFine: false, primaryCoarse: true, anyCoarse: true });
    document.documentElement.setAttribute("data-kb", "");
    const sendTouch = vi.fn();
    const touchConv = new ExtensionConversation(origin, intent, undefined, {
      binding: { status: "unbound" },
      actions: { sendDraft: sendTouch },
    });
    await act(async () => root.render(<ExtensionConversationPanel conversation={touchConv} onClose={() => {}} />));
    await setFieldValue(area(), "触屏草稿");
    expect(area().getAttribute("enterKeyHint")).toBe("enter");
    expect((await fireEnter(area(), {}, true)).defaultPrevented).toBe(false);
    expect(area().value).toBe("触屏草稿\n");
    expect(sendTouch).not.toHaveBeenCalled();

    // Non-unbound states (e.g. invalidated) never send on Enter and keep enterKeyHint="enter".
    document.documentElement.removeAttribute("data-kb");
    setMedia({ primaryFine: true, anyFine: true, primaryCoarse: false, anyCoarse: true });
    const invConv = new ExtensionConversation(origin, intent, undefined, {
      binding: { status: "invalidated" },
      actions: { sendDraft: sendTouch },
    });
    await act(async () => root.render(<ExtensionConversationPanel conversation={invConv} onClose={() => {}} />));
    expect(area().getAttribute("enterKeyHint")).toBe("enter");
    await setFieldValue(area(), "待重连草稿");
    expect((await fireEnter(area(), {}, true)).defaultPrevented).toBe(false);
    expect(sendTouch).not.toHaveBeenCalled();
  });
});

describe("Defect 2B: CodeViews discussion reply / comment composers & DiffReview thread reply", () => {
  it("unifies CommentThread reply composer (Enter=send, Ctrl+Enter=newline, IME guard, dynamic enterKeyHint) without breaking generic Box", async () => {
    const sent: [string, Record<string, string> | undefined][] = [];
    const item: UIItem = {
      type: "comment_thread",
      key: "t1",
      title: "Discussion",
      comments: [{ id: "c1", author: "bob", body: "Check this?" }],
      reply: { id: "reply", values: { thread: "t1" } },
    };
    const actFn = vi.fn((a: UIAction, v?: Record<string, string>) => {
      sent.push([a.id, v]);
    });

    await act(async () => root.render(<CommentThread item={item} act={actFn} busy="" />));
    const openBtn = [...host.querySelectorAll("button")].find((b) => b.textContent?.includes(t("extensions-codeviews.reply")))!;
    act(() => openBtn.click());
    const area = () => host.querySelector<HTMLTextAreaElement>("textarea")!;
    expect(area().getAttribute("enterKeyHint")).toBe("send");

    // Ctrl+Enter inserts newline without sending.
    await setFieldValue(area(), "第一行第二行", 3);
    expect((await fireEnter(area(), { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(area().value).toBe("第一行\n第二行");
    expect(sent).toEqual([]);

    // IME isComposing / keyCode 229 / compositionstart..end never sends.
    await fireEnter(area(), { isComposing: true });
    await fireEnter(area(), { keyCode: 229 });
    act(() => { area().dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    await fireEnter(area());
    expect(sent).toEqual([]);
    act(() => { area().dispatchEvent(new CompositionEvent("compositionend", { bubbles: true, data: "第二行" })); });

    // Immediate post-IME plain Enter sends once.
    expect((await fireEnter(area())).defaultPrevented).toBe(true);
    expect(sent).toEqual([["reply", { body: "第一行\n第二行" }]]);

    // Soft keyboard / coarse-primary mode keeps Return=newline and enterKeyHint="enter".
    setMedia({ primaryFine: false, anyFine: false, primaryCoarse: true, anyCoarse: true });
    document.documentElement.setAttribute("data-kb", "");
    const openAgain = [...host.querySelectorAll("button")].find((b) => b.textContent?.includes(t("extensions-codeviews.reply")))!;
    act(() => openAgain.click());
    await setFieldValue(area(), "平板换行");
    expect(area().getAttribute("enterKeyHint")).toBe("enter");
    expect((await fireEnter(area(), {}, true)).defaultPrevented).toBe(false);
    expect(area().value).toBe("平板换行\n");
    expect(sent).toHaveLength(1);

    // Generic Box (without enterToSend) preserves form behavior: plain Enter does NOT submit, Cmd/Ctrl+Enter submits.
    document.documentElement.removeAttribute("data-kb");
    setMedia({ primaryFine: true, anyFine: true, primaryCoarse: false, anyCoarse: true });
    const genericSubmit = vi.fn();
    await act(async () => root.render(<Box value="summary" onChange={() => {}} onSubmit={genericSubmit} placeholder="Summary" />));
    expect(area().getAttribute("enterKeyHint")).toBeNull();
    expect((await fireEnter(area())).defaultPrevented).toBe(false);
    expect(genericSubmit).not.toHaveBeenCalled();
    expect((await fireEnter(area(), { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(genericSubmit).toHaveBeenCalledTimes(1);
  });

  it("unifies CodeViews Composer and syncs en/zh-Hans/ja markdown_hint across desktop and touch, and unifies DiffReview thread reply", async () => {
    const sent: [string, Record<string, string> | undefined][] = [];
    const composerItem: UIItem = {
      type: "composer",
      key: "review",
      name: "body",
      buttons: [{ title: "Comment", action: { id: "comment" } }],
    };

    for (const locale of ["en", "zh-Hans", "ja"] as const) {
      await initI18n(locale);
      setMedia({ primaryFine: true, anyFine: true, primaryCoarse: false, anyCoarse: true });
      document.documentElement.removeAttribute("data-kb");
      await act(async () => root.render(<CodeComposer item={composerItem} act={(a, v) => { sent.push([a.id, v]); }} busy="" />));
      expect(host.textContent).toContain("Ctrl+Enter");
      expect(host.textContent).not.toContain("⌘↵");
      expect(host.querySelector("textarea")!.getAttribute("enterKeyHint")).toBe("send");

      setMedia({ primaryFine: false, anyFine: false, primaryCoarse: true, anyCoarse: true });
      await act(async () => { document.documentElement.setAttribute("data-kb", ""); });
      await flush();
      expect(host.textContent).not.toMatch(/Enter|回车|⌘↵/);
      expect(host.querySelector("textarea")!.getAttribute("enterKeyHint")).toBe("enter");
      await act(async () => { document.documentElement.removeAttribute("data-kb"); });
    }

    await initI18n("zh-Hans");
    setMedia({ primaryFine: true, anyFine: true, primaryCoarse: false, anyCoarse: true });
    await act(async () => root.render(<CodeComposer item={composerItem} act={(a, v) => { sent.push([a.id, v]); }} busy="" />));
    const area = host.querySelector<HTMLTextAreaElement>("textarea")!;
    await setFieldValue(area, "代码可以合并");
    expect((await fireEnter(area, { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(area.value).toBe("代码可以合并\n");
    expect(sent).toEqual([]);
    await fireEnter(area, { keyCode: 229 });
    expect(sent).toEqual([]);
    expect((await fireEnter(area)).defaultPrevented).toBe(true);
    expect(sent).toEqual([["comment", { body: "代码可以合并\n" }]]);

    // DiffReview ThreadCard reply composer (code-review-v5 has thread t3 with reply).
    const diffSent: [string, Record<string, string> | undefined][] = [];
    const view = SHOWCASE["code-review-v5"];
    await act(async () =>
      root.render(
        <ReviewProvider view={view} page="p" fetch={async () => ({})}>
          <ViewSections view={view} {...INERT} onAct={(a, v) => { diffSent.push([a.id, v]); }} />
        </ReviewProvider>,
      ),
    );
    const replyBtn = [...host.querySelectorAll("button")].find((b) => /^(回复|Reply)…$/.test(b.textContent?.trim() ?? ""))!;
    act(() => replyBtn.click());
    const replyArea = host.querySelector<HTMLTextAreaElement>("textarea")!;
    expect(replyArea.getAttribute("enterKeyHint")).toBe("send");
    await setFieldValue(replyArea, "已修复");
    expect((await fireEnter(replyArea, { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(replyArea.value).toBe("已修复\n");
    expect(diffSent).toEqual([]);
    await fireEnter(replyArea, { keyCode: 229 });
    expect(diffSent).toEqual([]);
    expect((await fireEnter(replyArea)).defaultPrevented).toBe(true);
    expect(diffSent.at(-1)?.[0]).toBe("reply");
    expect(diffSent.at(-1)?.[1]?.body).toBe("已修复");
  });

  it("ignores auto-repeated Enter (repeat=true) in CodeViews Composer when draft remains after completion, while preserving Ctrl+Enter newline and subsequent explicit non-repeat Enter", async () => {
    const sent: [string, Record<string, string> | undefined][] = [];
    const composerItem: UIItem = {
      type: "composer",
      key: "review-repeat",
      name: "body",
      buttons: [{ title: "Comment", action: { id: "comment" } }],
    };
    await act(async () => root.render(<CodeComposer item={composerItem} act={(a, v) => { sent.push([a.id, v]); }} busy="" />));
    const area = host.querySelector<HTMLTextAreaElement>("textarea")!;
    await setFieldValue(area, "保留草稿");

    // 1. First explicit Enter completes synchronously while draft stays populated.
    expect((await fireEnter(area, { repeat: false })).defaultPrevented).toBe(true);
    expect(sent).toEqual([["comment", { body: "保留草稿" }]]);
    expect(area.value).toBe("保留草稿");

    // 2. Auto-repeated Enter (holding key down) must NOT re-trigger the action or mutate the draft.
    expect((await fireEnter(area, { repeat: true }, true)).defaultPrevented).toBe(true);
    expect(sent).toHaveLength(1);
    expect(area.value).toBe("保留草稿");

    // 3. Ctrl+Enter still inserts newline, and a subsequent explicit non-repeat Enter sends again.
    expect((await fireEnter(area, { ctrlKey: true, repeat: false })).defaultPrevented).toBe(true);
    expect(area.value).toBe("保留草稿\n");
    expect(sent).toHaveLength(1);
    expect((await fireEnter(area, { repeat: false })).defaultPrevented).toBe(true);
    expect(sent).toEqual([
      ["comment", { body: "保留草稿" }],
      ["comment", { body: "保留草稿\n" }],
    ]);
  });
});

describe("Defect 2C: SessionMenuDialogs SideChatDialog", () => {
  const session = { machine_id: "m", session_id: "s", title: "Demo", status: "idle" } as Session;

  it("sends once on plain Enter, inserts newline on Ctrl+Enter, guards IME 229/isComposing, and switches on touch/soft-kb", async () => {
    const requests: { url: string; body: Record<string, unknown>; resolve: (r: Response) => void }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) =>
        new Promise<Response>((resolve) => {
          requests.push({ url, body: init?.body ? JSON.parse(String(init.body)) : {}, resolve });
        }),
      ),
    );
    const onClose = vi.fn();

    await act(async () => root.render(<SideChatDialog session={session} open onClose={onClose} />));
    const area = () => document.querySelector<HTMLTextAreaElement>("[role=dialog] textarea")!;
    expect(area().getAttribute("enterKeyHint")).toBe("send");

    // Ctrl+Enter inserts newline and never submits.
    await setFieldValue(area(), "问题一问题二", 3);
    expect((await fireEnter(area(), { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(area().value).toBe("问题一\n问题二");
    expect(requests).toHaveLength(0);

    // IME composing (isComposing, keyCode 229, compositionstart..end) must not submit.
    await fireEnter(area(), { isComposing: true });
    await fireEnter(area(), { keyCode: 229 });
    act(() => { area().dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    await fireEnter(area());
    expect(requests).toHaveLength(0);
    act(() => { area().dispatchEvent(new CompositionEvent("compositionend", { bubbles: true, data: "问题二" })); });

    // Plain Enter submits once (rapid second Enter ignored by ref guard).
    expect((await fireEnter(area())).defaultPrevented).toBe(true);
    await fireEnter(area());
    expect(requests).toHaveLength(1);
    expect(requests[0]!.url).toContain("/sessions/m/s/fork");
    expect(requests[0]!.body.text).toBe("问题一\n问题二");

    await act(async () => {
      requests[0]!.resolve(new Response(JSON.stringify({ session_id: "side-1" }), { status: 200, headers: { "Content-Type": "application/json" } }));
      await Promise.resolve();
    });
    await flush();
    expect(onClose).toHaveBeenCalledTimes(1);

    // Touch / open soft keyboard keeps Return=newline and enterKeyHint="enter".
    setMedia({ primaryFine: false, anyFine: false, primaryCoarse: true, anyCoarse: true });
    document.documentElement.setAttribute("data-kb", "");
    await act(async () => root.render(<SideChatDialog session={session} open={false} onClose={onClose} />));
    await act(async () => root.render(<SideChatDialog session={session} open onClose={onClose} />));
    await setFieldValue(area(), "触屏侧问");
    expect(area().getAttribute("enterKeyHint")).toBe("enter");
    expect((await fireEnter(area(), {}, true)).defaultPrevented).toBe(false);
    expect(area().value).toBe("触屏侧问\n");
    expect(requests).toHaveLength(1);
  });
});

describe("Sibling 2D: RecordingConversation FollowupComposer", () => {
  it("sends on plain Enter, inserts newline on Ctrl+Enter, guards IME 229/isComposing, and switches on touch/soft-kb", async () => {
    await initI18n("en", recording.locales!);
    setRosterDefault("assistant");
    const recId = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
    Object.assign(getState(), { features: ["meeting_attendance", "meeting_conversation"] });
    const reqs: { url: string; init?: RequestInit; resolve: (r: Response) => void }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string, init?: RequestInit) => new Promise<Response>((resolve) => { reqs.push({ url, init, resolve }); })),
    );

    await act(async () =>
      root.render(<EntryDetail kind="recordings" id={recId} reloadKey={0} onToggleSidebar={() => {}} onBack={() => {}} onOpen={() => {}} onSaved={() => {}} />),
    );
    const respond = async (urlPart: string, body: unknown) => {
      const r = reqs.find((x) => x.url.includes(urlPart));
      expect(r, `request for ${urlPart}`).toBeDefined();
      await act(async () => {
        r!.resolve(new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } }));
        await Promise.resolve();
      });
      await flush();
    };
    await respond(`/kb/recordings/${recId}`, {
      detail: {
        kind: "recordings",
        id: recId,
        path: `recordings/${recId}`,
        meta: { title: "Sync", started_at: new Date().toISOString(), complete: true, kind: "note", revision: 1, ended_at: new Date().toISOString() },
        segments: [{ start: 0, end: 2, text: "Decision made." }],
      },
    });
    await respond(`/recordings/${recId}/live`, { attendance: "off", next: 0, fed: 0, asks: [], revs: { asks: 0 } });

    const area = host.querySelector<HTMLTextAreaElement>("[data-meeting-conversation] textarea")!;
    expect(area).not.toBeNull();
    expect(area.getAttribute("enterKeyHint")).toBe("send");
    await setFieldValue(area, "Line1Line2", 5);
    expect((await fireEnter(area, { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(area.value).toBe("Line1\nLine2");
    expect(reqs.filter((r) => r.url.endsWith("/followup"))).toHaveLength(0);

    await fireEnter(area, { keyCode: 229 });
    await fireEnter(area, { isComposing: true });
    expect(reqs.filter((r) => r.url.endsWith("/followup"))).toHaveLength(0);

    // Touch / open soft keyboard keeps Return=newline at the restored caret (after "Line1\n") and enterKeyHint="enter".
    setMedia({ primaryFine: false, anyFine: false, primaryCoarse: true, anyCoarse: true });
    await act(async () => { document.documentElement.setAttribute("data-kb", ""); });
    await flush();
    expect(area.getAttribute("enterKeyHint")).toBe("enter");
    expect((await fireEnter(area, {}, true)).defaultPrevented).toBe(false);
    expect(area.value).toBe("Line1\n\nLine2");
    expect(reqs.filter((r) => r.url.endsWith("/followup"))).toHaveLength(0);

    // Restoring desktop mode allows plain Enter to send once.
    await act(async () => { document.documentElement.removeAttribute("data-kb"); });
    setMedia({ primaryFine: true, anyFine: true, primaryCoarse: false, anyCoarse: true });
    await flush();
    expect(area.getAttribute("enterKeyHint")).toBe("send");
    expect((await fireEnter(area)).defaultPrevented).toBe(true);
    const followups = reqs.filter((r) => r.url.endsWith("/followup"));
    expect(followups).toHaveLength(1);
    expect(JSON.parse(String(followups[0]!.init?.body)).text).toBe("Line1\n\nLine2");
  });
});

describe("Defect 3: Chat card free-text inputs (Interactions x3 & Delegated x1)", () => {
  it("3a: QuestionCard custom answer upgrades to <textarea>, inserts newline on Ctrl+Enter without submitting/advancing, blocks modifiers and IME, and sends/advances on plain Enter", async () => {
    const multiQ: Interaction = {
      id: "q_r4_multi",
      machine_id: "m",
      session_id: "s",
      kind: "question",
      questions: [
        { question: "第一题？", header: "Q1", multi_select: false, options: [{ label: "A" }] },
        { question: "第二题？", header: "Q2", multi_select: false, options: [{ label: "B" }] },
      ],
    };
    await act(async () => root.render(<InteractionCard ix={multiQ} />));
    const field = () => host.querySelector<HTMLTextAreaElement>(`textarea[aria-label="${t("chat-interactions.custom_answer")}"]`)!;
    expect(field()).not.toBeNull();
    expect(field().getAttribute("enterKeyHint")).toBe("send");

    // Ctrl+Enter inserts newline and MUST NOT advance to Q2 or submit.
    await setFieldValue(field(), "回答一补充", 3);
    expect((await fireEnter(field(), { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(field().value).toBe("回答一\n补充");
    expect(host.textContent).toContain("第一题？");
    expect(host.textContent).not.toContain("第二题？");
    expect(apiOpMock).not.toHaveBeenCalled();

    // Shift/Meta/Alt+Enter and IME isComposing / keyCode 229 MUST NOT advance or submit.
    for (const init of [{ shiftKey: true }, { metaKey: true }, { altKey: true }, { isComposing: true }, { keyCode: 229 }]) {
      await fireEnter(field(), init);
    }
    expect(host.textContent).toContain("第一题？");
    expect(apiOpMock).not.toHaveBeenCalled();

    // Plain Enter advances to Q2.
    expect((await fireEnter(field())).defaultPrevented).toBe(true);
    expect(host.textContent).toContain("第二题？");
    expect(apiOpMock).not.toHaveBeenCalled();

    // On the last question: Ctrl+Enter inserts newline without submitting; Shift/Meta/Alt+Enter & IME 229 do not submit; plain Enter submits.
    await setFieldValue(field(), "终答一终答二", 3);
    expect((await fireEnter(field(), { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(field().value).toBe("终答一\n终答二");
    expect(apiOpMock).not.toHaveBeenCalled();
    for (const init of [{ shiftKey: true }, { metaKey: true }, { altKey: true }, { isComposing: true }, { keyCode: 229 }]) {
      await fireEnter(field(), init);
    }
    expect(apiOpMock).not.toHaveBeenCalled();
    expect((await fireEnter(field())).defaultPrevented).toBe(true);
    await flush();
    expect(apiOpMock).toHaveBeenCalledTimes(1);
    expect(apiOpMock).toHaveBeenCalledWith(
      "/interactions/q_r4_multi/resolve",
      expect.objectContaining({ json: { answers: { "第一题？": "回答一\n补充", "第二题？": "终答一\n终答二" } } }),
    );
  });

  it("3b: PlanCard revision feedback upgrades to <textarea>, inserts newline on Ctrl+Enter without submitting, blocks modifiers and IME, and submits on plain Enter", async () => {
    const planIx: Interaction = {
      id: "plan_r4",
      machine_id: "m",
      session_id: "s",
      kind: "plan",
      tool_name: "ExitPlanMode",
      plan: "## Step 1\n\nDo the work.",
      created_at: "2026-12-22T01:00:00Z",
    };
    vi.stubGlobal("fetch", vi.fn(async () => new Response(JSON.stringify({ interactions: [] }), { status: 200, headers: { "Content-Type": "application/json" } })));

    await act(async () => root.render(<InteractionCard ix={planIx} />));
    const reqChanges = [...host.querySelectorAll("button")].find((b) => b.textContent === t("chat-interactions.request_changes"))!;
    act(() => reqChanges.click());
    const field = host.querySelector<HTMLTextAreaElement>(`textarea[placeholder="${t("chat-interactions.feedback_placeholder")}"]`)!;
    expect(field).not.toBeNull();
    expect(field.getAttribute("enterKeyHint")).toBe("send");

    await setFieldValue(field, "第一点第二点", 3);
    expect((await fireEnter(field, { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(field.value).toBe("第一点\n第二点");
    expect(apiOpMock).not.toHaveBeenCalled();

    for (const init of [{ shiftKey: true }, { metaKey: true }, { altKey: true }, { isComposing: true }, { keyCode: 229 }]) {
      await fireEnter(field, init);
    }
    expect(apiOpMock).not.toHaveBeenCalled();

    expect((await fireEnter(field)).defaultPrevented).toBe(true);
    await flush();
    expect(apiOpMock).toHaveBeenCalledTimes(1);
    expect(apiOpMock).toHaveBeenCalledWith(
      "/interactions/plan_r4/resolve",
      expect.objectContaining({ json: { approve: false, feedback: "第一点\n第二点" } }),
    );
  });

  it("3c: PlainScreenCard type_something compact input blocks Ctrl/Shift/Meta/Alt+Enter and IME 229/isComposing, and submits on plain Enter", async () => {
    const screenIx: Interaction = {
      id: "scr_r4",
      machine_id: "m",
      session_id: "s",
      kind: "screen",
      dialog: {
        question: "Pick or type",
        options: [
          { key: "1", label: "Yes" },
          { key: "2", label: "Type something", kind: "type_something" },
        ],
      },
    };
    await act(async () => root.render(<InteractionCard ix={screenIx} />));
    const typeOpt = [...host.querySelectorAll("button")].find((b) => b.textContent?.includes("Type something"))!;
    act(() => typeOpt.click());
    const input = host.querySelector<HTMLInputElement>('input[placeholder="Type something"]')!;
    expect(input).not.toBeNull();

    await setFieldValue(input, "custom option text");
    for (const init of [{ ctrlKey: true }, { shiftKey: true }, { metaKey: true }, { altKey: true }, { isComposing: true }, { keyCode: 229 }]) {
      await fireEnter(input, init);
    }
    expect(apiOpMock).not.toHaveBeenCalled();

    expect((await fireEnter(input)).defaultPrevented).toBe(true);
    await flush();
    expect(apiOpMock).toHaveBeenCalledTimes(1);
    expect(apiOpMock).toHaveBeenCalledWith(
      "/interactions/scr_r4/resolve",
      expect.objectContaining({ json: { option: "2", text: "custom option text" } }),
    );
  });

  it("3d: Delegated ReanswerForm custom answer upgrades to <textarea>, inserts newline on Ctrl+Enter without submitting, blocks modifiers and IME, and submits once on plain Enter", async () => {
    const onReanswer = vi.fn(async () => ({ ok: true as const }));
    const qIx: Interaction = {
      id: "del_r4",
      machine_id: "m",
      session_id: "s",
      kind: "question",
      questions: [{ question: "用哪个方案？", header: "方案", multi_select: false, options: [{ label: "A" }, { label: "B" }] }],
      created_at: "2026-12-22T01:00:00Z",
    };

    await act(async () =>
      root.render(
        <DelegatedCard
          d={{ ix: qIx, answers: { "用哪个方案？": "A" }, reason: "默认选 A", at: Date.parse("2026-12-22T01:01:00Z") }}
          canChange
          reanswered={null}
          onReanswer={onReanswer}
          onSuccess={vi.fn()}
        />,
      ),
    );
    const changeBtn = [...host.querySelectorAll("button")].find((b) => b.textContent?.includes(t("chat-delegate.change")))!;
    act(() => changeBtn.click());
    const field = host.querySelector<HTMLTextAreaElement>(`textarea[aria-label="${t("chat-interactions.custom_answer")}"]`)!;
    expect(field).not.toBeNull();
    expect(field.getAttribute("enterKeyHint")).toBe("send");

    await setFieldValue(field, "新方案细节", 3);
    expect((await fireEnter(field, { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(field.value).toBe("新方案\n细节");
    expect(onReanswer).not.toHaveBeenCalled();

    for (const init of [{ shiftKey: true }, { metaKey: true }, { altKey: true }, { isComposing: true }, { keyCode: 229 }]) {
      await fireEnter(field, init);
    }
    act(() => { field.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    await fireEnter(field);
    expect(onReanswer).not.toHaveBeenCalled();
    act(() => { field.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true, data: "细节" })); });

    expect((await fireEnter(field)).defaultPrevented).toBe(true);
    await fireEnter(field);
    await flush();
    expect(onReanswer).toHaveBeenCalledTimes(1);
    expect(onReanswer).toHaveBeenCalledWith("del_r4", { "用哪个方案？": "新方案\n细节" }, undefined);
  });
});
