// @vitest-environment jsdom
// Regression suite for Web composer Enter-to-send / Ctrl+Enter-to-newline and immediate post-IME-commit Enter.
import { act, useState, type ComponentProps } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n, t } from "../../i18n";
import { COMPOSER_INPUT } from "../../lib/dock-focus";
import { ON_DOCUMENT } from "../../lib/doc-comments";
import { loadPages } from "../../lib/lazy-page";
import { resolveMessagingCapabilities, type MessagingSourceProvider } from "../../lib/messaging-sources";
import type { CollabGroupDetail } from "../../lib/collab";
import type { InboxItem } from "../../lib/inbox";
import { ItemManager, resetManagerChoice } from "../../lib/manager-choice";
import type { Interaction } from "../../lib/types";
import { pinFollowUpMode } from "../../test/follow-up-placement";
import { AgentComposer } from "../agents/AgentsView";
import { DecisionReply, type ReplyTodo } from "../assistant/DecisionReply";
import type { IncomingCallView } from "../assistant/IncomingCall";
import { ConnectorBody } from "../inbox/ConnectorThread";
import { LarkComposer } from "../inbox/LarkComposer";
import { CollabThread } from "../messages/CollabThread";
import { MessagingThread } from "../messages/MessagingThread";
import { DocCommentsView, type DocComments } from "../link/DocComments";
import { UrgentCallFallback } from "../assistant/UrgentCallFallback";
import { LiveAsk } from "../../modules/recording/meetings/LiveAsk";
import { setJustMeDeps } from "../../modules/recording/meetings/just-me";
import type { Recording } from "../../modules/recording/meetings/recorder";
import { Composer, type Outgoing } from "../shell/chat/Composer";
import { ApprovalQuestion } from "./ApprovalQuestion";
import { CommentBar } from "./CommentBar";
import { InPlaceEditBubble } from "./InPlaceEditBubble";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;
let now = 1_000;
let phoneViewport = false;
let finePointer = true;
let coarsePointer = false;
const mediaListeners = new Map<string, Set<() => void>>();
const setPointerMode = (fine: boolean, coarse: boolean) => {
  finePointer = fine;
  coarsePointer = coarse;
  for (const listeners of mediaListeners.values()) listeners.forEach((l) => l());
};
const originalScrollHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollHeight");

beforeAll(async () => {
  Element.prototype.scrollIntoView ??= () => {};
  await loadPages();
});

beforeEach(async () => {
  localStorage.clear();
  now = 1_000;
  phoneViewport = false;
  finePointer = true;
  coarsePointer = false;
  document.documentElement.removeAttribute("data-kb");
  vi.spyOn(performance, "now").mockImplementation(() => now);
  vi.stubGlobal("matchMedia", (query: string) => ({
    media: query,
    get matches() {
      if (query.includes("fine")) return finePointer;
      if (query.includes("coarse")) return coarsePointer;
      if (query.includes("639px")) return phoneViewport;
      return false;
    },
    addEventListener(type: string, listener: () => void) {
      if (type !== "change") return;
      if (!mediaListeners.has(query)) mediaListeners.set(query, new Set());
      mediaListeners.get(query)!.add(listener);
    },
    removeEventListener(type: string, listener: () => void) {
      if (type === "change") mediaListeners.get(query)?.delete(listener);
    },
  }));
  Object.defineProperty(HTMLTextAreaElement.prototype, "scrollHeight", {
    configurable: true,
    get(this: HTMLTextAreaElement) {
      return this.value.split("\n").length * 24;
    },
  });
  await initI18n("zh-Hans");
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  document.body.replaceChildren();
  document.documentElement.removeAttribute("data-kb");
  if (originalScrollHeight) Object.defineProperty(HTMLElement.prototype, "scrollHeight", originalScrollHeight);
  else delete (HTMLTextAreaElement.prototype as { scrollHeight?: number }).scrollHeight;
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

const valueSetter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!;
const flush = async (n = 4) => {
  for (let i = 0; i < n; i++) await act(async () => { await Promise.resolve(); });
};

const setTextareaValue = async (el: HTMLTextAreaElement, value: string, caret = value.length) => {
  await act(async () => {
    valueSetter.call(el, value);
    el.setSelectionRange(caret, caret);
    el.dispatchEvent(new Event("input", { bubbles: true }));
    await Promise.resolve();
  });
};

const dispatchEnter = async (el: HTMLElement, extra: KeyboardEventInit = {}, simulateBrowserNewline = false) => {
  const event = new KeyboardEvent("keydown", {
    key: "Enter",
    keyCode: 13,
    bubbles: true,
    cancelable: true,
    ...extra,
  });
  await act(async () => {
    el.dispatchEvent(event);
    await Promise.resolve();
  });
  // Native <textarea> inserts \n on unmodified Enter or Shift+Enter when defaultPrevented is false.
  if (
    simulateBrowserNewline &&
    !event.defaultPrevented &&
    el instanceof HTMLTextAreaElement &&
    !extra.ctrlKey &&
    !extra.metaKey &&
    !extra.altKey &&
    !extra.isComposing &&
    extra.keyCode !== 229
  ) {
    const start = el.selectionStart;
    const end = el.selectionEnd;
    await setTextareaValue(el, `${el.value.slice(0, start)}\n${el.value.slice(end)}`, start + 1);
  }
  return event;
};

describe("Composer Enter=send and Ctrl+Enter=newline", () => {
  const mount = (props: Partial<ComponentProps<typeof Composer>> = {}) =>
    act(() => root.render(<Composer draftKey="enter-send" placeholder="" onSend={async () => true} {...props} />));
  const box = () => host.querySelector<HTMLTextAreaElement>(COMPOSER_INPUT)!;

  it("sends immediately on plain Enter right after IME compositionend instead of inserting a newline", async () => {
    const onSend = vi.fn(async (_m: Outgoing) => true);
    mount({ onSend });
    const el = box();

    act(() => { el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true, data: "你好" })); });
    await setTextareaValue(el, "你好");
    act(() => { el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true, data: "你好" })); });

    // Immediate Enter 10ms after candidate commit must send, never fall through to a browser newline.
    now += 10;
    const ev = await dispatchEnter(el, {}, true);
    expect(ev.defaultPrevented).toBe(true);
    expect(onSend).toHaveBeenCalledExactlyOnceWith({ text: "你好", images: [] });
    expect(el.value).toBe("");

    // Also works at 0ms elapsed after compositionend.
    act(() => { el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true, data: "世界" })); });
    await setTextareaValue(el, "世界");
    act(() => { el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true, data: "世界" })); });
    const ev0 = await dispatchEnter(el, {}, true);
    expect(ev0.defaultPrevented).toBe(true);
    expect(onSend).toHaveBeenCalledTimes(2);
    expect(onSend).toHaveBeenLastCalledWith({ text: "世界", images: [] });
  });

  it("still protects active IME composition (isComposing, keyCode 229, Process, and compositionstart..end)", async () => {
    const onSend = vi.fn(async (_m: Outgoing) => true);
    mount({ onSend });
    const el = box();
    await setTextareaValue(el, "中文");

    for (const extra of [
      { isComposing: true },
      { keyCode: 229 },
      { key: "Process", keyCode: 0 },
      { ctrlKey: true, isComposing: true },
      { ctrlKey: true, keyCode: 229 },
    ]) {
      expect((await dispatchEnter(el, extra)).defaultPrevented).toBe(false);
    }

    // Active composition window without isComposing flag.
    act(() => { el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    expect((await dispatchEnter(el)).defaultPrevented).toBe(false);
    expect((await dispatchEnter(el, { ctrlKey: true })).defaultPrevented).toBe(false);

    // Safari's post-compositionend committing Enter still carries keyCode 229 and must not send.
    act(() => { el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })); });
    expect((await dispatchEnter(el, { keyCode: 229 })).defaultPrevented).toBe(false);

    expect(onSend).not.toHaveBeenCalled();
    expect(el.value).toBe("中文");
  });

  it("handles captured macOS WKWebView SCIM Pinyin paired paths: Enter commit (229) does not send, next Enter (13) 2-6ms later sends immediately", async () => {
    const onSend = vi.fn(async (_m: Outgoing) => true);
    mount({ onSend });
    const el = box();

    // Path A (macOS 15.3.1 / 13.5.2 WKWebView real capture T1/T3): Enter commits raw pinyin -> compositionend -> keydown(Enter, 229, isComposing=false)
    // must NOT send; a second Enter(13) arriving 6ms later MUST send immediately.
    act(() => { el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true, data: "" })); });
    await setTextareaValue(el, "nihao");
    act(() => { el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true, data: "nihao" })); });
    now += 5;
    expect((await dispatchEnter(el, { keyCode: 229, isComposing: false })).defaultPrevented).toBe(false);
    expect(onSend).not.toHaveBeenCalled();
    expect(el.value).toBe("nihao");

    now += 1;
    expect((await dispatchEnter(el, { keyCode: 13, isComposing: false }, true)).defaultPrevented).toBe(true);
    expect(onSend).toHaveBeenCalledExactlyOnceWith({ text: "nihao", images: [] });
    expect(el.value).toBe("");

    // Path B (macOS 15.3.1 WKWebView real capture T2): Space commits candidate "你好" -> compositionend -> keydown(" ", 229) -> keydown(Enter, 13) +2ms later
    // must send "你好" immediately instead of falling through to a stray newline.
    act(() => { el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true, data: "" })); });
    await setTextareaValue(el, "你好");
    act(() => { el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true, data: "你好" })); });
    now += 1;
    act(() => {
      el.dispatchEvent(new KeyboardEvent("keydown", { key: " ", keyCode: 229, isComposing: false, bubbles: true, cancelable: true }));
    });
    now += 1;
    expect((await dispatchEnter(el, { keyCode: 13, isComposing: false }, true)).defaultPrevented).toBe(true);
    expect(onSend).toHaveBeenCalledTimes(2);
    expect(onSend).toHaveBeenLastCalledWith({ text: "你好", images: [] });
    expect(el.value).toBe("");
  });

  it("inserts a newline at the caret on Ctrl+Enter without sending, overriding queues, or picking menus", async () => {
    const onSend = vi.fn(async (_m: Outgoing) => true);
    const onSendNow = vi.fn();
    mount({
      commands: [{ word: "/compact", desc: "Compact", text: "/compact" }],
      mention: { files: () => ["/code/app/lib/links.ts"] },
      working: true,
      deliveryMode: "queue",
      canSteer: true,
      onSend,
      onSendNow,
    });
    const el = box();

    // Insert newline in the middle of text and keep caret right after \n.
    await setTextareaValue(el, "你好世界", 2);
    const midEv = await dispatchEnter(el, { ctrlKey: true });
    expect(midEv.defaultPrevented).toBe(true);
    expect(el.value).toBe("你好\n世界");
    expect([el.selectionStart, el.selectionEnd]).toEqual([3, 3]);
    expect(onSend).not.toHaveBeenCalled();
    expect(onSendNow).not.toHaveBeenCalled();

    // With slash palette open, Ctrl+Enter inserts a newline instead of picking or sending.
    await setTextareaValue(el, "/compact");
    await act(async () => {
      await vi.waitFor(() => expect(host.querySelector("[data-slash-palette] [role=option]")).not.toBeNull());
    });
    const slashEv = await dispatchEnter(el, { ctrlKey: true });
    expect(slashEv.defaultPrevented).toBe(true);
    expect(el.value).toBe("/compact\n");
    expect(onSend).not.toHaveBeenCalled();

    // With @ mention panel open, Ctrl+Enter inserts a newline instead of picking or sending.
    act(() => el.focus());
    await setTextareaValue(el, "see @links");
    await act(async () => {
      await vi.waitFor(() => expect(host.querySelector('[data-composer-panel="at"] [role=option]')).not.toBeNull());
    });
    const atEv = await dispatchEnter(el, { ctrlKey: true });
    expect(atEv.defaultPrevented).toBe(true);
    expect(el.value).toBe("see @links\n");
    expect(onSend).not.toHaveBeenCalled();

    // Plain Enter sends normally (with multiline text intact).
    await setTextareaValue(el, "第一行\n第二行");
    expect((await dispatchEnter(el)).defaultPrevented).toBe(true);
    expect(onSend).toHaveBeenCalledExactlyOnceWith({ text: "第一行\n第二行", images: [] });
    expect(onSendNow).not.toHaveBeenCalled();
  });

  it("does not nudge blocked state on Ctrl+Enter and preserves Shift+Enter and global Mod+Shift/Alt+Enter chords", async () => {
    const onNudge = vi.fn();
    const onSend = vi.fn(async (_m: Outgoing) => true);
    mount({ blocked: { label: "Finish setup", onNudge }, onSend });
    const el = box();
    await setTextareaValue(el, "line 1");

    expect((await dispatchEnter(el, { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(el.value).toBe("line 1\n");
    expect(onNudge).not.toHaveBeenCalled();
    expect(onSend).not.toHaveBeenCalled();

    // Shift+Enter still falls through as newline without sending.
    expect((await dispatchEnter(el, { shiftKey: true }, true)).defaultPrevented).toBe(false);
    expect(el.value).toBe("line 1\n\n");
    expect(onSend).not.toHaveBeenCalled();

    // Window shortcut chords must not be swallowed.
    const seen: KeyboardEvent[] = [];
    const onWindowKey = (event: KeyboardEvent) => seen.push(event);
    window.addEventListener("keydown", onWindowKey);
    try {
      for (const extra of [
        { ctrlKey: true, altKey: true },
        { metaKey: true, altKey: true },
        { ctrlKey: true, shiftKey: true },
        { metaKey: true, shiftKey: true },
      ]) {
        expect((await dispatchEnter(el, extra)).defaultPrevented).toBe(false);
      }
    } finally {
      window.removeEventListener("keydown", onWindowKey);
    }
    expect(seen).toHaveLength(4);
    expect(onSend).not.toHaveBeenCalled();
  });

  it("keeps plain Enter sending after a touch tap on hybrid touchscreen laptops across Composer, InlineMentionInput, CommentBar and InPlaceEditBubble", async () => {
    const onSend = vi.fn(async (_m: Outgoing) => true);
    mount({ onSend });
    const el = box();

    // User taps the composer with a finger on a touchscreen laptop (any-pointer: fine, pointer: coarse = false),
    // then types on the physical keyboard and presses plain Enter.
    act(() => {
      el.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "touch", bubbles: true }));
    });
    await setTextareaValue(el, "触屏点击后回车发送");
    const ev = await dispatchEnter(el, {}, true);
    expect(ev.defaultPrevented).toBe(true);
    expect(onSend).toHaveBeenCalledExactlyOnceWith({ text: "触屏点击后回车发送", images: [] });
    expect(el.value).toBe("");

    // Hybrid 2-in-1 reporting both (any-pointer: fine) and (pointer: coarse) without a soft keyboard (no data-kb)
    // still sends on physical Enter after a touch tap; when a soft keyboard is open (data-kb), Return stays newline.
    coarsePointer = true;
    act(() => {
      el.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "touch", bubbles: true }));
    });
    await setTextareaValue(el, "二合一物理键盘");
    const hybridEv = await dispatchEnter(el, {}, true);
    expect(hybridEv.defaultPrevented).toBe(true);
    expect(onSend).toHaveBeenCalledTimes(2);
    expect(onSend).toHaveBeenLastCalledWith({ text: "二合一物理键盘", images: [] });

    document.documentElement.setAttribute("data-kb", "");
    await setTextareaValue(el, "平板软键盘");
    const softKbEv = await dispatchEnter(el, {}, true);
    expect(softKbEv.defaultPrevented).toBe(false);
    expect(el.value).toBe("平板软键盘\n");
    expect(onSend).toHaveBeenCalledTimes(2);
    document.documentElement.removeAttribute("data-kb");
    coarsePointer = false;

    // CommentBar after a touch tap on a touchscreen laptop still saves on plain Enter.
    const onSave = vi.fn();
    await act(async () => root.render(
      <CommentBar
        anchor={new DOMRect(20, 40, 100, 20)}
        bounds={new DOMRect(0, 0, 800, 600)}
        number={1}
        context="quoted"
        onSave={onSave}
        onCancel={vi.fn()}
        onDismiss={vi.fn()}
      />,
    ));
    const commentBox = document.querySelector<HTMLTextAreaElement>("[data-comment-bar] textarea")!;
    act(() => {
      commentBox.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "touch", bubbles: true }));
    });
    await setTextareaValue(commentBox, "触屏批注");
    expect((await dispatchEnter(commentBox, {}, true)).defaultPrevented).toBe(true);
    expect(onSave).toHaveBeenCalledTimes(1);

    // InPlaceEditBubble after a touch tap on a touchscreen laptop still submits on plain Enter.
    const onSubmit = vi.fn();
    await act(async () => root.render(
      <InPlaceEditBubble
        mid="m1"
        sid="s1"
        initialText="原内容"
        turnsAfter={1}
        backgroundTurnsAfter={0}
        submitting={false}
        onSubmit={onSubmit}
        onCancel={vi.fn()}
      />,
    ));
    const editBox = host.querySelector<HTMLTextAreaElement>("[data-in-place-edit-input]")!;
    act(() => {
      editBox.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "touch", bubbles: true }));
    });
    await setTextareaValue(editBox, "触屏编辑后");
    expect((await dispatchEnter(editBox, {}, true)).defaultPrevented).toBe(true);
    expect(onSubmit).toHaveBeenCalledExactlyOnceWith("触屏编辑后");
  });

  it("shows consistent Ctrl+Enter newline copy on the send button and hides Cmd+Enter on non-Mac platforms across en/zh-Hans/ja", async () => {
    pinFollowUpMode();
    for (const locale of ["en", "zh-Hans", "ja"] as const) {
      await initI18n(locale);
      mount({ working: false, deliveryMode: "send" });
      const sendBtn = host.querySelector<HTMLButtonElement>('[data-testid="composer-send"]')!;
      expect(sendBtn.title).toContain("Ctrl+Enter");
      expect(sendBtn.title).not.toContain("Cmd");
      expect(sendBtn.title).not.toContain("⌘");
      expect(t("chat-composer.queue_hint")).not.toMatch(/Cmd|Ctrl|⌘/);
      expect(t("chat-composer.send_immediately_hint")).not.toMatch(/Cmd|Ctrl|⌘/);
      expect(t("agents-agentsview.composer_placeholder")).toContain("Ctrl+Enter");
      expect(t("agents-agentsview.composer_placeholder")).not.toMatch(/Cmd|⌘/);

      // On non-Mac platforms (Linux/Windows jsdom default), FollowUpModeToggle must never mention Cmd+Enter or Ctrl+Enter.
      // Explicit platform="mac" shows Cmd+Enter on both Queue and Steer tips; platform="other" omits it.
      for (const steer of [false, true]) {
        mount({
          working: true,
          deliveryMode: steer ? "immediate" : "queue",
          canSteer: true,
          followUpMode: { steer, onToggle: vi.fn() },
        });
        const pill = host.querySelector<HTMLButtonElement>('[data-testid="composer-follow-up-mode"]')!;
        expect(pill.title).not.toContain("Ctrl+Enter");
        expect(pill.title).not.toContain("Cmd+Enter");
        expect(pill.title).not.toContain("⌘");
        expect(pill.getAttribute("aria-label")).toBe(pill.title);

        mount({
          working: true,
          deliveryMode: steer ? "immediate" : "queue",
          canSteer: true,
          followUpMode: { steer, onToggle: vi.fn(), platform: "mac" },
        });
        const macPill = host.querySelector<HTMLButtonElement>('[data-testid="composer-follow-up-mode"]')!;
        expect(macPill.title).toContain("Cmd+Enter");
        expect(macPill.title).not.toContain("Ctrl+Enter");
        expect(macPill.getAttribute("aria-label")).toBe(macPill.title);

        mount({
          working: true,
          deliveryMode: steer ? "immediate" : "queue",
          canSteer: true,
          followUpMode: { steer, onToggle: vi.fn(), platform: "other" },
        });
        const otherPill = host.querySelector<HTMLButtonElement>('[data-testid="composer-follow-up-mode"]')!;
        expect(otherPill.title).not.toContain("Cmd+Enter");
        expect(otherPill.title).not.toContain("Ctrl+Enter");
        expect(otherPill.title).not.toContain("⌘");
        expect(otherPill.getAttribute("aria-label")).toBe(otherPill.title);
      }
    }
    await initI18n("zh-Hans");
  });

  it("handles immediate post-IME Enter and Ctrl+Enter newline identically inside InlineMentionInput rich mode", async () => {
    const onSend = vi.fn(async (_m: Outgoing) => true);
    mount({ mention: { files: () => ["/code/app/lib/links.ts"] }, onSend });
    act(() => box().focus());
    await setTextareaValue(box(), "see @links");
    await act(async () => {
      await vi.waitFor(() => expect(host.querySelector('[data-composer-panel="at"] [role=option]')).not.toBeNull());
    });
    // Pick the inline mention to switch ComposerField into InlineMentionInput (contentEditable).
    await dispatchEnter(box());
    await act(async () => {
      await vi.waitFor(() => expect(host.querySelector('[role="textbox"][contenteditable="true"]')).not.toBeNull());
    });
    const rich = host.querySelector<HTMLElement>('[role="textbox"][contenteditable="true"]')!;

    // Ctrl+Enter inserts a newline without sending.
    const ctrlEv = await dispatchEnter(rich, { ctrlKey: true });
    expect(ctrlEv.defaultPrevented).toBe(true);
    expect(onSend).not.toHaveBeenCalled();

    // Touch tap on the rich input (hybrid touchscreen laptop) still keeps post-IME Enter sending.
    act(() => { rich.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "touch", bubbles: true })); });
    // compositionend followed immediately by plain Enter sends immediately.
    act(() => { rich.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true, data: "好" })); });
    act(() => { rich.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true, data: "好" })); });
    await flush();
    now += 10;
    const sendEv = await dispatchEnter(rich);
    expect(sendEv.defaultPrevented).toBe(true);
    expect(onSend).toHaveBeenCalledTimes(1);
    expect(onSend.mock.calls[0][0].text).toContain("\n");
  });

  it("inserts a newline on Ctrl+Enter in ExpandedComposer without sending", async () => {
    const onSend = vi.fn(async (_m: Outgoing) => true);
    phoneViewport = true;
    mount({ onSend });
    const manyLines = Array.from({ length: 9 }, (_, i) => `line ${i + 1}`).join("\n");
    await setTextareaValue(box(), manyLines);
    const expandBtn = host.querySelector<HTMLButtonElement>('[data-testid="composer-expand"]')!;
    await act(async () => { expandBtn.click(); });
    await act(async () => {
      await vi.waitFor(() => expect(document.querySelector('[data-testid="composer-expanded"] textarea')).not.toBeNull());
    });
    const expandedField = document.querySelector<HTMLTextAreaElement>('[data-testid="composer-expanded"] textarea')!;
    expandedField.setSelectionRange(6, 6);
    const ev = await dispatchEnter(expandedField, { ctrlKey: true });
    expect(ev.defaultPrevented).toBe(true);
    expect(expandedField.value.startsWith("line 1\n\nline 2")).toBe(true);
    expect(onSend).not.toHaveBeenCalled();
    expect(document.querySelector('[data-testid="composer-expanded"]')).not.toBeNull();
  });
});

describe("Sibling chat and reply composers share Enter=send and Ctrl+Enter=newline", () => {
  it("AgentComposer: immediate post-IME Enter sends, IME composing blocked, Ctrl+Enter inserts newline", async () => {
    const onSend = vi.fn();
    await act(async () => root.render(<AgentComposer id="lark:test" disabled={false} reason="" onSend={onSend} />));
    const el = host.querySelector<HTMLTextAreaElement>("textarea")!;
    expect(el.placeholder).toContain("Ctrl+Enter");

    await setTextareaValue(el, "第一行", 3);
    const ctrlEv = await dispatchEnter(el, { ctrlKey: true });
    expect(ctrlEv.defaultPrevented).toBe(true);
    await flush();
    expect(el.value).toBe("第一行\n");
    expect(onSend).not.toHaveBeenCalled();

    // IME composing blocked.
    act(() => { el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    await dispatchEnter(el);
    expect(onSend).not.toHaveBeenCalled();

    // Immediate Enter after compositionend sends.
    act(() => { el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })); });
    now += 10;
    const sendEv = await dispatchEnter(el, {}, true);
    expect(sendEv.defaultPrevented).toBe(true);
    expect(onSend).toHaveBeenCalledExactlyOnceWith("第一行");
  });

  it("CommentBar: immediate post-IME Enter saves, Ctrl+Enter inserts newline", async () => {
    const onSave = vi.fn();
    await act(async () => root.render(
      <CommentBar
        anchor={new DOMRect(20, 40, 100, 20)}
        bounds={new DOMRect(0, 0, 800, 600)}
        number={1}
        context="quoted"
        onSave={onSave}
        onCancel={vi.fn()}
        onDismiss={vi.fn()}
      />,
    ));
    const el = document.querySelector<HTMLTextAreaElement>("[data-comment-bar] textarea")!;
    await setTextareaValue(el, "批注A", 3);
    expect((await dispatchEnter(el, { ctrlKey: true })).defaultPrevented).toBe(true);
    await flush();
    expect(el.value).toBe("批注A\n");
    expect(onSave).not.toHaveBeenCalled();

    act(() => { el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    act(() => { el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })); });
    now += 10;
    expect((await dispatchEnter(el, {}, true)).defaultPrevented).toBe(true);
    expect(onSave).toHaveBeenCalledTimes(1);
  });

  it("InPlaceEditBubble: immediate post-IME Enter submits, IME composing blocked, Ctrl+Enter inserts newline", async () => {
    const onSubmit = vi.fn();
    await act(async () => root.render(
      <InPlaceEditBubble
        mid="m1"
        sid="s1"
        initialText="原消息"
        turnsAfter={1}
        backgroundTurnsAfter={0}
        submitting={false}
        onSubmit={onSubmit}
        onCancel={vi.fn()}
      />,
    ));
    const el = host.querySelector<HTMLTextAreaElement>("[data-in-place-edit-input]")!;
    await setTextareaValue(el, "改后消息", 2);
    expect((await dispatchEnter(el, { ctrlKey: true })).defaultPrevented).toBe(true);
    await flush();
    expect(el.value).toBe("改后\n消息");
    expect([el.selectionStart, el.selectionEnd]).toEqual([3, 3]);
    expect(onSubmit).not.toHaveBeenCalled();

    act(() => { el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    await dispatchEnter(el);
    expect(onSubmit).not.toHaveBeenCalled();

    act(() => { el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })); });
    now += 10;
    expect((await dispatchEnter(el, {}, true)).defaultPrevented).toBe(true);
    expect(onSubmit).toHaveBeenCalledExactlyOnceWith("改后\n消息");
  });

  it("DecisionReply: immediate post-IME Enter sends, Ctrl+Enter inserts newline", async () => {
    const posts: unknown[] = [];
    vi.stubGlobal("fetch", vi.fn(async (_url: string, init?: RequestInit) => {
      if (init?.method === "POST") {
        posts.push(JSON.parse(String(init.body)));
        return new Response(JSON.stringify({ outcome: "answered", ask: "todo:decision@2026-12-22T00:00:00Z" }), {
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({ todos: [] }), { headers: { "Content-Type": "application/json" } });
    }));
    const todo: ReplyTodo = { id: "t1", title: "Test", origin: "conv-main" };
    await act(async () => root.render(
      <DecisionReply
        id="reply-enter-send"
        todo={todo}
        ask={{ outcome: "decide", verdict: "Needs decision", question: "确认？", asked_at: "2026-12-22T00:00:00Z" }}
        target={{ askId: "todo:decision@2026-12-22T00:00:00Z" }}
      />,
    ));
    const el = host.querySelector<HTMLTextAreaElement>("[data-decision-reply] textarea")!;
    await setTextareaValue(el, "行一", 2);
    expect((await dispatchEnter(el, { ctrlKey: true })).defaultPrevented).toBe(true);
    await flush();
    expect(el.value).toBe("行一\n");
    expect(posts).toHaveLength(0);

    act(() => { el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    act(() => { el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })); });
    now += 10;
    expect((await dispatchEnter(el, {}, true)).defaultPrevented).toBe(true);
    await flush();
    expect(posts).toEqual([{ text: "行一" }]);
  });

  it("LarkComposer: immediate post-IME Enter sends, Ctrl+Enter inserts newline", async () => {
    const onSend = vi.fn(async (_text: string) => true);
    await act(async () => root.render(<LarkComposer onSend={onSend} />));
    const el = host.querySelector<HTMLTextAreaElement>("textarea")!;
    await setTextareaValue(el, "飞书消息", 2);
    expect((await dispatchEnter(el, { ctrlKey: true })).defaultPrevented).toBe(true);
    await flush();
    expect(el.value).toBe("飞书\n消息");
    expect([el.selectionStart, el.selectionEnd]).toEqual([3, 3]);
    expect(onSend).not.toHaveBeenCalled();

    act(() => { el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    act(() => { el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })); });
    now += 10;
    expect((await dispatchEnter(el, {}, true)).defaultPrevented).toBe(true);
    expect(onSend).toHaveBeenCalledTimes(1);
    expect(onSend.mock.calls[0][0]).toBe("飞书\n消息");
  });

  it("ApprovalQuestion: immediate post-IME Enter sends, IME composing blocked, Ctrl+Enter inserts newline", async () => {
    const onSubmitQuestion = vi.fn(async () => {});
    const ix = { id: "ix_1", machine_id: "m1", session_id: "s1", kind: "permission" } as Interaction;
    await act(async () => root.render(
      <ApprovalQuestion ix={ix} busy={false} onClose={vi.fn()} onSubmitQuestion={onSubmitQuestion} />,
    ));
    const el = host.querySelector<HTMLTextAreaElement>("[data-approval-question] textarea")!;
    await setTextareaValue(el, "请问这里", 2);
    expect((await dispatchEnter(el, { ctrlKey: true })).defaultPrevented).toBe(true);
    await flush();
    expect(el.value).toBe("请问\n这里");
    expect(onSubmitQuestion).not.toHaveBeenCalled();

    act(() => { el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    await dispatchEnter(el);
    expect(onSubmitQuestion).not.toHaveBeenCalled();

    act(() => { el.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })); });
    now += 10;
    expect((await dispatchEnter(el, {}, true)).defaultPrevented).toBe(true);
    await flush();
    expect(onSubmitQuestion).toHaveBeenCalledExactlyOnceWith("请问\n这里");
  });

  it("MessagingThread and CollabThread: Enter sends, IME composing blocked, Ctrl+Enter inserts newline", async () => {
    const sentMessaging: string[] = [];
    vi.stubGlobal("fetch", vi.fn(async () =>
      new Response(JSON.stringify({ senders: [], messages: [] }), { headers: { "Content-Type": "application/json" } }),
    ));
    const source = {
      id: "src_1",
      name: "Team",
      channel: "im",
      icon: "chat",
      extension_id: "ext_im",
      capabilities: ["send", "read"],
    } as unknown as MessagingSourceProvider["source"];
    const capabilities = { ...resolveMessagingCapabilities(source), canSend: true, canRead: true };
    const msgProvider: MessagingSourceProvider = {
      source,
      capabilities,
      status: async () => ({ configured: true, connected: true, signed_in: true }),
      conversations: async () => ({ conversations: [] }),
      messages: async () => ({ messages: [], has_older: false }),
      mediaUrl: (p) => p,
      send: async (_cid, outgoing) => {
        sentMessaging.push(outgoing.text);
        return { message_id: "m1" };
      },
    };
    await act(async () => root.render(<MessagingThread provider={msgProvider} conversationId="c1" />));
    await flush(8);
    const msgBox = host.querySelector<HTMLTextAreaElement>("textarea")!;
    await setTextareaValue(msgBox, "消息AB", 2);
    expect((await dispatchEnter(msgBox, { ctrlKey: true })).defaultPrevented).toBe(true);
    await flush();
    expect(msgBox.value).toBe("消息\nAB");
    expect(sentMessaging).toEqual([]);
    await dispatchEnter(msgBox, { keyCode: 229 });
    expect(sentMessaging).toEqual([]);
    act(() => { msgBox.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    act(() => { msgBox.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })); });
    now += 10;
    expect((await dispatchEnter(msgBox, {}, true)).defaultPrevented).toBe(true);
    await flush();
    expect(sentMessaging).toEqual(["消息\nAB"]);

    // CollabThread
    const sentCollab: string[] = [];
    const detail: CollabGroupDetail = {
      group: {
        id: "g1", name: "Group", topic: "", visibility: "private", default_policy: { mode: "linear" },
        epoch: 1, created_at: "2026-12-22T00:00:00Z", updated_at: "2026-12-22T00:00:00Z",
      },
      members: [],
      runs: [],
      messages: [],
    };
    vi.stubGlobal("fetch", vi.fn(async () =>
      new Response(JSON.stringify(detail), { headers: { "Content-Type": "application/json" } }),
    ));
    const collabProvider: MessagingSourceProvider = {
      ...msgProvider,
      send: async (_cid, outgoing) => {
        sentCollab.push(outgoing.text);
        return { message_id: "cm1" };
      },
    };
    await act(async () => root.render(<CollabThread provider={collabProvider} conversationId="g1" />));
    await flush(8);
    const collabBox = host.querySelector<HTMLTextAreaElement>("textarea")!;
    await setTextareaValue(collabBox, "协作CD", 2);
    expect((await dispatchEnter(collabBox, { ctrlKey: true })).defaultPrevented).toBe(true);
    await flush();
    expect(collabBox.value).toBe("协作\nCD");
    expect(sentCollab).toEqual([]);
    await dispatchEnter(collabBox, { keyCode: 229 });
    expect(sentCollab).toEqual([]);
    act(() => { collabBox.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true })); });
    act(() => { collabBox.dispatchEvent(new CompositionEvent("compositionend", { bubbles: true })); });
    now += 10;
    expect((await dispatchEnter(collabBox, {}, true)).defaultPrevented).toBe(true);
    await flush();
    expect(sentCollab).toEqual(["协作\nCD"]);
    expect(t("chat-composer.send_hint")).toContain("Ctrl+Enter");
  });
});

describe("Coarse-only mobile policy and platform-specific FollowUpModeToggle hints", () => {
  it("keeps plain Enter as newline on coarse-only touch devices without any fine pointer", async () => {
    finePointer = false;
    coarsePointer = true;
    const onSend = vi.fn(async (_m: Outgoing) => true);
    await act(async () => root.render(<Composer draftKey="mobile-only" placeholder="" onSend={onSend} />));
    const el = host.querySelector<HTMLTextAreaElement>(COMPOSER_INPUT)!;
    act(() => {
      el.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "touch", bubbles: true }));
    });
    await setTextareaValue(el, "手机第一行");

    // Plain Enter, Shift+Enter, and Ctrl+Enter all insert newlines without sending on coarse-only mobile.
    expect((await dispatchEnter(el, {}, true)).defaultPrevented).toBe(false);
    expect(el.value).toBe("手机第一行\n");
    expect((await dispatchEnter(el, { shiftKey: true }, true)).defaultPrevented).toBe(false);
    expect(el.value).toBe("手机第一行\n\n");
    expect((await dispatchEnter(el, { ctrlKey: true })).defaultPrevented).toBe(true);
    expect(el.value).toBe("手机第一行\n\n\n");
    expect(onSend).not.toHaveBeenCalled();

    // CommentBar and InPlaceEditBubble follow the same coarse-only mobile rule.
    const onSave = vi.fn();
    await act(async () => root.render(
      <CommentBar
        anchor={new DOMRect(20, 40, 100, 20)}
        bounds={new DOMRect(0, 0, 800, 600)}
        number={1}
        context="quoted"
        onSave={onSave}
        onCancel={vi.fn()}
        onDismiss={vi.fn()}
      />,
    ));
    const commentBox = document.querySelector<HTMLTextAreaElement>("[data-comment-bar] textarea")!;
    await setTextareaValue(commentBox, "手机批注");
    expect((await dispatchEnter(commentBox, {}, true)).defaultPrevented).toBe(false);
    expect(commentBox.value).toBe("手机批注\n");
    expect(onSave).not.toHaveBeenCalled();

    const onSubmit = vi.fn();
    await act(async () => root.render(
      <InPlaceEditBubble
        mid="m1"
        sid="s1"
        initialText="手机编辑"
        turnsAfter={1}
        backgroundTurnsAfter={0}
        submitting={false}
        onSubmit={onSubmit}
        onCancel={vi.fn()}
      />,
    ));
    const editBox = host.querySelector<HTMLTextAreaElement>("[data-in-place-edit-input]")!;
    expect((await dispatchEnter(editBox, {}, true)).defaultPrevented).toBe(false);
    expect(editBox.value).toBe("手机编辑\n");
    expect(onSubmit).not.toHaveBeenCalled();
  });

  it("keeps plain Enter as newline across all 7 secondary composers on pure coarse-only mobile and open tablet soft keyboards, while Cmd+Enter still sends", async () => {
    const assertCoarseNewlineAndCmdSend = async (
      name: string,
      getBox: () => HTMLTextAreaElement,
      seedText: string,
      getSentCount: () => number,
    ) => {
      // Pure coarse-only touch device (no fine pointer): plain Enter and Ctrl+Enter insert newlines; Cmd+Enter sends.
      finePointer = false;
      coarsePointer = true;
      document.documentElement.removeAttribute("data-kb");
      const box = getBox();
      await setTextareaValue(box, seedText);
      const before = getSentCount();
      expect((await dispatchEnter(box, {}, true)).defaultPrevented, `${name} coarse plain Enter`).toBe(false);
      expect(box.value, `${name} coarse plain Enter newline`).toBe(`${seedText}\n`);
      expect(getSentCount(), `${name} coarse plain Enter no send`).toBe(before);

      expect((await dispatchEnter(box, { ctrlKey: true })).defaultPrevented, `${name} coarse Ctrl+Enter`).toBe(true);
      await flush();
      expect(box.value, `${name} coarse Ctrl+Enter newline`).toBe(`${seedText}\n\n`);
      expect(getSentCount(), `${name} coarse Ctrl+Enter no send`).toBe(before);

      // Hybrid coarse-primary tablet with soft keyboard open (data-kb): plain Enter also stays newline.
      finePointer = true;
      coarsePointer = true;
      document.documentElement.setAttribute("data-kb", "");
      expect((await dispatchEnter(box, {}, true)).defaultPrevented, `${name} tablet data-kb plain Enter`).toBe(false);
      expect(box.value, `${name} tablet data-kb newline`).toBe(`${seedText}\n\n\n`);
      expect(getSentCount(), `${name} tablet data-kb no send`).toBe(before);

      // Explicit Cmd+Enter sends even on coarse-only / soft-keyboard state.
      finePointer = false;
      coarsePointer = true;
      document.documentElement.removeAttribute("data-kb");
      expect((await dispatchEnter(box, { metaKey: true })).defaultPrevented, `${name} Cmd+Enter sends`).toBe(true);
      await flush(6);
      expect(getSentCount(), `${name} Cmd+Enter send count`).toBe(before + 1);
    };

    // 1. AgentComposer
    const agentSent: string[] = [];
    await act(async () => root.render(
      <AgentComposer id="coarse-agent" disabled={false} reason="" onSend={(text) => agentSent.push(text)} />,
    ));
    await assertCoarseNewlineAndCmdSend("AgentComposer", () => host.querySelector<HTMLTextAreaElement>("textarea")!, "代理消息", () => agentSent.length);

    // 2. DecisionReply
    let decisionPosts = 0;
    vi.stubGlobal("fetch", vi.fn(async (_url: string, init?: RequestInit) => {
      if (init?.method === "POST") decisionPosts += 1;
      return new Response(JSON.stringify({ ok: true }), { headers: { "Content-Type": "application/json" } });
    }));
    const todo: ReplyTodo = { id: "t-coarse", title: "Coarse decision", origin: "conv-1" };
    await act(async () => root.render(
      <DecisionReply
        id="reply-coarse"
        todo={todo}
        ask={{ outcome: "decide", verdict: "Pick", question: "Q?", asked_at: "2026-12-22T00:00:00Z" }}
        target={{ askId: "todo:decision@2026-12-22T00:00:00Z" }}
      />,
    ));
    await assertCoarseNewlineAndCmdSend("DecisionReply", () => host.querySelector<HTMLTextAreaElement>("textarea")!, "决策回复", () => decisionPosts);

    // 3. ApprovalQuestion
    let approvalCalls = 0;
    const ix = { id: "ix_coarse", machine_id: "m1", session_id: "s1", kind: "permission" } as Interaction;
    await act(async () => root.render(
      <ApprovalQuestion ix={ix} busy={false} onClose={vi.fn()} onSubmitQuestion={async () => { approvalCalls += 1; }} />,
    ));
    await assertCoarseNewlineAndCmdSend("ApprovalQuestion", () => host.querySelector<HTMLTextAreaElement>("[data-approval-question] textarea")!, "审批提问", () => approvalCalls);

    // 4. ConnectorThread
    resetManagerChoice();
    globalThis.ResizeObserver ??= class { observe() {} unobserve() {} disconnect() {} } as unknown as typeof ResizeObserver;
    let connectorReplies = 0;
    vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.includes("/thread/reply") && init?.method === "POST") {
        connectorReplies += 1;
        return new Response(JSON.stringify({ ok: true }), { headers: { "Content-Type": "application/json" } });
      }
      return new Response(JSON.stringify({
        chat: { id: "demo", name: "Demo", kind: "group", reply: "demo_send" },
        messages: [],
      }), { headers: { "Content-Type": "application/json" } });
    }));
    const connectorItem = {
      id: "demo:1", source: "demo", kind: "group", account: "demo", account_name: "Demo",
      title: "Demo thread", preview: "", count: 1, connector: { thread: "primary.demo" },
    } as InboxItem;
    await act(async () => root.render(<ItemManager value={undefined}><ConnectorBody item={connectorItem} /></ItemManager>));
    await flush(8);
    await assertCoarseNewlineAndCmdSend("ConnectorThread", () => host.querySelector<HTMLTextAreaElement>("textarea")!, "连接器回复", () => connectorReplies);

    // 5. LarkComposer
    let larkSends = 0;
    await act(async () => root.render(<LarkComposer onSend={async () => { larkSends += 1; return true; }} />));
    await assertCoarseNewlineAndCmdSend("LarkComposer", () => host.querySelector<HTMLTextAreaElement>("textarea")!, "飞书回复", () => larkSends);

    // 6. MessagingThread
    let msgSends = 0;
    vi.stubGlobal("fetch", vi.fn(async () =>
      new Response(JSON.stringify({ senders: [], messages: [] }), { headers: { "Content-Type": "application/json" } }),
    ));
    const source = {
      id: "src_coarse", name: "Team", channel: "im", icon: "chat", extension_id: "ext_im", capabilities: ["send", "read"],
    } as unknown as MessagingSourceProvider["source"];
    const capabilities = { ...resolveMessagingCapabilities(source), canSend: true, canRead: true };
    const msgProvider: MessagingSourceProvider = {
      source,
      capabilities,
      status: async () => ({ configured: true, connected: true, signed_in: true }),
      conversations: async () => ({ conversations: [] }),
      messages: async () => ({ messages: [], has_older: false }),
      mediaUrl: (p) => p,
      send: async () => { msgSends += 1; return { message_id: "m-coarse" }; },
    };
    await act(async () => root.render(<MessagingThread provider={msgProvider} conversationId="c-coarse" />));
    await flush(8);
    await assertCoarseNewlineAndCmdSend("MessagingThread", () => host.querySelector<HTMLTextAreaElement>("textarea")!, "消息回复", () => msgSends);

    // 7. CollabThread
    let collabSends = 0;
    const detail: CollabGroupDetail = {
      group: {
        id: "g-coarse", name: "Group", topic: "", visibility: "private", default_policy: { mode: "linear" },
        epoch: 1, created_at: "2026-12-22T00:00:00Z", updated_at: "2026-12-22T00:00:00Z",
      },
      members: [],
      runs: [],
      messages: [],
    };
    vi.stubGlobal("fetch", vi.fn(async () =>
      new Response(JSON.stringify(detail), { headers: { "Content-Type": "application/json" } }),
    ));
    await act(async () => root.render(
      <CollabThread provider={{ ...msgProvider, send: async () => { collabSends += 1; return { message_id: "cm-coarse" }; } }} conversationId="g-coarse" />,
    ));
    await flush(8);
    await assertCoarseNewlineAndCmdSend("CollabThread", () => host.querySelector<HTMLTextAreaElement>("textarea")!, "协作回复", () => collabSends);
  });

  it("shows Cmd+Enter on FollowUpModeToggle only on Apple/Mac platforms and omits it on Windows/Linux across en/zh-Hans/ja", async () => {
    const origPlatform = Object.getOwnPropertyDescriptor(Navigator.prototype, "platform");
    const origUserAgentData = Object.getOwnPropertyDescriptor(Navigator.prototype, "userAgentData");
    const setPlatform = (platform: string) => {
      Object.defineProperty(Navigator.prototype, "platform", { configurable: true, get: () => platform });
      Object.defineProperty(Navigator.prototype, "userAgentData", { configurable: true, get: () => undefined });
    };
    try {
      for (const [navPlatform, expectCmd] of [
        ["MacIntel", true],
        ["Win32", false],
        ["Linux x86_64", false],
      ] as const) {
        setPlatform(navPlatform);
        vi.resetModules();
        const { initI18n: initFresh } = await import("../../i18n");
        const { FollowUpModeToggle } = await import("./FollowUpModeToggle");
        for (const locale of ["en", "zh-Hans", "ja"] as const) {
          await initFresh(locale);
          for (const steer of [false, true]) {
            await act(async () => root.render(<FollowUpModeToggle steer={steer} onToggle={vi.fn()} />));
            const btn = host.querySelector<HTMLButtonElement>('[data-testid="composer-follow-up-mode"]')!;
            expect(btn.title.length).toBeGreaterThan(0);
            expect(btn.getAttribute("aria-label")).toBe(btn.title);
            expect(btn.title).not.toContain("Ctrl+Enter");
            if (expectCmd) {
              expect(btn.title).toContain("Cmd+Enter");
            } else {
              expect(btn.title).not.toContain("Cmd+Enter");
              expect(btn.title).not.toContain("⌘");
            }
          }
        }
      }
    } finally {
      if (origPlatform) Object.defineProperty(Navigator.prototype, "platform", origPlatform);
      if (origUserAgentData) Object.defineProperty(Navigator.prototype, "userAgentData", origUserAgentData);
      else delete (Navigator.prototype as { userAgentData?: unknown }).userAgentData;
      vi.resetModules();
    }
  });

  it("aligns AgentComposer placeholder, Composer send hint, and enterKeyHint with desktop vs pure-touch and open soft-keyboard behavior across en/zh-Hans/ja", async () => {
    const todo: ReplyTodo = { id: "t-hint", title: "Hint decision", origin: "conv-1" };
    for (const locale of ["en", "zh-Hans", "ja"] as const) {
      await initI18n(locale);

      // Pure coarse touch (Return inserts newline): no misleading "Enter to send" hint; enterKeyHint="enter".
      act(() => setPointerMode(false, true));
      await act(async () => root.render(
        <div>
          <AgentComposer id={`hint-agent-${locale}`} disabled={false} reason="" onSend={vi.fn()} />
          <DecisionReply
            id={`hint-decision-${locale}`}
            todo={todo}
            ask={{ outcome: "decide", verdict: "Pick", question: "Q?", asked_at: "2026-12-22T00:00:00Z" }}
            target={{ askId: "todo:decision@2026-12-22T00:00:00Z" }}
          />
          <Composer
            draftKey={`m1/s-hint-${locale}`}
            working={false}
            disabled={false}
            placeholder="Message"
            onSend={async () => true}
            onStop={vi.fn()}
          />
        </div>,
      ));
      const [agentTouch, decisionTouch] = host.querySelectorAll<HTMLTextAreaElement>("textarea");
      const mainTouch = host.querySelector<HTMLTextAreaElement>(COMPOSER_INPUT)!;
      const sendTouch = host.querySelector<HTMLButtonElement>('[data-testid="composer-send"]')!;
      expect(agentTouch.placeholder.length, `${locale} touch agent placeholder non-empty`).toBeGreaterThan(0);
      expect(agentTouch.placeholder, `${locale} touch agent not raw key`).not.toContain("composer_placeholder");
      expect(agentTouch.placeholder, `${locale} touch agent no Enter`).not.toMatch(/Enter|回车/);
      expect(agentTouch.getAttribute("enterKeyHint"), `${locale} touch agent enterKeyHint`).toBe("enter");
      expect(decisionTouch.getAttribute("enterKeyHint"), `${locale} touch decision enterKeyHint`).toBe("enter");
      expect(mainTouch.getAttribute("enterKeyHint"), `${locale} touch main enterKeyHint`).toBe("enter");
      expect(sendTouch.title, `${locale} touch send title no Enter`).not.toMatch(/Enter|回车/);

      // Desktop (Enter sends): AgentComposer mentions Enter/Ctrl+Enter and sets enterKeyHint="send"; DecisionReply & Composer set enterKeyHint="send".
      await act(async () => {
        setPointerMode(true, false);
        await Promise.resolve();
      });
      const [agentDesktop, decisionDesktop] = host.querySelectorAll<HTMLTextAreaElement>("textarea");
      const mainDesktop = host.querySelector<HTMLTextAreaElement>(COMPOSER_INPUT)!;
      const sendDesktop = host.querySelector<HTMLButtonElement>('[data-testid="composer-send"]')!;
      expect(agentDesktop.placeholder, `${locale} desktop agent placeholder`).toContain("Enter");
      expect(agentDesktop.placeholder, `${locale} desktop agent Ctrl+Enter`).toContain("Ctrl+Enter");
      expect(agentDesktop.getAttribute("enterKeyHint"), `${locale} desktop agent enterKeyHint`).toBe("send");
      expect(decisionDesktop.getAttribute("enterKeyHint"), `${locale} desktop decision enterKeyHint`).toBe("send");
      expect(mainDesktop.getAttribute("enterKeyHint"), `${locale} desktop main enterKeyHint`).toBe("send");
      expect(sendDesktop.title, `${locale} desktop send title`).toContain("Enter");
    }

    // Dynamic soft-keyboard toggle on coarse-primary tablet switches hints live via MutationObserver.
    await initI18n("zh-Hans");
    await act(async () => {
      setPointerMode(true, true);
      document.documentElement.removeAttribute("data-kb");
      await Promise.resolve();
    });
    const [agentTablet, decisionTablet] = host.querySelectorAll<HTMLTextAreaElement>("textarea");
    expect(agentTablet.getAttribute("enterKeyHint")).toBe("send");
    expect(agentTablet.placeholder).toContain("Enter");
    expect(decisionTablet.getAttribute("enterKeyHint")).toBe("send");

    await act(async () => {
      document.documentElement.setAttribute("data-kb", "");
      await Promise.resolve();
    });
    expect(agentTablet.getAttribute("enterKeyHint")).toBe("enter");
    expect(agentTablet.placeholder).not.toMatch(/Enter|回车/);
    expect(decisionTablet.getAttribute("enterKeyHint")).toBe("enter");

    await act(async () => {
      document.documentElement.removeAttribute("data-kb");
      await Promise.resolve();
    });
    expect(agentTablet.getAttribute("enterKeyHint")).toBe("send");
    expect(agentTablet.placeholder).toContain("Enter");
    expect(decisionTablet.getAttribute("enterKeyHint")).toBe("send");
  });

  it("unifies audited sibling composers (DocCommentsView, UrgentCallFallback, LiveAsk) on Enter=send, Ctrl+Enter=newline, IME guards, and touch Return=newline", async () => {
    // 1. DocCommentsView
    const docSends: string[] = [];
    function DocCommentsHarness() {
      const [draft, setDraft] = useState("");
      const model: DocComments = {
        threads: [],
        loadError: "",
        reload: vi.fn(),
        target: ON_DOCUMENT,
        setTarget: vi.fn(),
        draft,
        setDraft,
        pickPerson: vi.fn(),
        sending: false,
        resolving: new Set(),
        send: async () => {
          if (!draft.trim()) return;
          docSends.push(draft);
          setDraft("");
        },
        resolve: async () => {},
      };
      return <DocCommentsView url="https://example.com/doc/1" model={model} writes resolved={false} onResolved={vi.fn()} onBack={vi.fn()} focus={0} />;
    }
    act(() => setPointerMode(true, false));
    await act(async () => root.render(<DocCommentsHarness />));
    const docBox = host.querySelector<HTMLTextAreaElement>("textarea")!;
    await setTextareaValue(docBox, "评论A评论B", 3);
    expect((await dispatchEnter(docBox, { ctrlKey: true })).defaultPrevented).toBe(true);
    await flush();
    expect(docBox.value).toBe("评论A\n评论B");
    expect(docSends).toEqual([]);
    expect(docBox.getAttribute("enterKeyHint")).toBe("send");
    await act(async () => { docBox.dispatchEvent(new Event("compositionstart", { bubbles: true })); });
    await dispatchEnter(docBox);
    await dispatchEnter(docBox, { keyCode: 229 });
    expect(docSends).toEqual([]);
    await act(async () => { docBox.dispatchEvent(new Event("compositionend", { bubbles: true })); });
    expect((await dispatchEnter(docBox, { keyCode: 13 })).defaultPrevented).toBe(true);
    await flush();
    expect(docSends).toEqual(["评论A\n评论B"]);

    await act(async () => { setPointerMode(false, true); await Promise.resolve(); });
    expect(docBox.getAttribute("enterKeyHint")).toBe("enter");
    await setTextareaValue(docBox, "触屏评论");
    expect((await dispatchEnter(docBox, {}, true)).defaultPrevented).toBe(false);
    expect(docSends).toEqual(["评论A\n评论B"]);

    // 2. UrgentCallFallback
    const callPosts: string[] = [];
    vi.stubGlobal("fetch", vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === "POST" && init.body) callPosts.push(String(init.body));
      return new Response(JSON.stringify({ ok: true }), { headers: { "Content-Type": "application/json" } });
    }));
    const callView = {
      id: "call_1",
      machine_id: "m1",
      conversation_id: "c1",
      title: "Urgent",
      body: "Need reply",
      created_at: "2026-12-22T00:00:00Z",
    } as unknown as IncomingCallView;
    act(() => setPointerMode(true, false));
    await act(async () => root.render(<UrgentCallFallback call={callView} onDone={vi.fn()} />));
    const callBox = host.querySelector<HTMLTextAreaElement>('[data-testid="walkie-talkie-input"]')!;
    expect(callBox.tagName).toBe("TEXTAREA");
    expect(callBox.getAttribute("enterKeyHint")).toBe("send");
    await setTextareaValue(callBox, "一行二行", 2);
    expect((await dispatchEnter(callBox, { ctrlKey: true })).defaultPrevented).toBe(true);
    await flush();
    expect(callBox.value).toBe("一行\n二行");
    expect(callPosts).toHaveLength(0);
    await dispatchEnter(callBox, { isComposing: true });
    await dispatchEnter(callBox, { keyCode: 229 });
    expect(callPosts).toHaveLength(0);
    expect((await dispatchEnter(callBox, { keyCode: 13 })).defaultPrevented).toBe(true);
    await flush(6);
    expect(callPosts).toHaveLength(1);
    expect(JSON.parse(callPosts[0])).toMatchObject({ text: "一行\n二行" });
    await act(async () => { setPointerMode(false, true); await Promise.resolve(); });
    expect(callBox.getAttribute("enterKeyHint")).toBe("enter");
    await setTextareaValue(callBox, "触屏对讲");
    expect((await dispatchEnter(callBox, {}, true)).defaultPrevented).toBe(false);
    expect(callPosts).toHaveLength(1);

    // 3. LiveAsk
    const liveAsks: Record<string, unknown>[] = [];
    setJustMeDeps({
      post: async (_recording, body) => {
        liveAsks.push(body);
        return {};
      },
      uuid: () => `ask-${liveAsks.length + 1}`,
    });
    try {
      act(() => setPointerMode(true, false));
      const rec = { id: "rec_1", phase: "recording" } as Recording;
      await act(async () => root.render(<LiveAsk rec={rec} />));
      const askBox = host.querySelector<HTMLTextAreaElement>('[data-testid="meeting-ask-input"]')!;
      expect(askBox.tagName).toBe("TEXTAREA");
      expect(askBox.getAttribute("enterKeyHint")).toBe("send");
      await setTextareaValue(askBox, "问题A问题B", 3);
      expect((await dispatchEnter(askBox, { ctrlKey: true })).defaultPrevented).toBe(true);
      await flush();
      expect(askBox.value).toBe("问题A\n问题B");
      expect(liveAsks).toHaveLength(0);
      await dispatchEnter(askBox, { isComposing: true });
      await dispatchEnter(askBox, { keyCode: 229 });
      expect(liveAsks).toHaveLength(0);
      expect((await dispatchEnter(askBox, { keyCode: 13 })).defaultPrevented).toBe(true);
      await flush(6);
      expect(liveAsks).toHaveLength(1);
      expect(liveAsks[0]).toMatchObject({ text: "问题A\n问题B" });
      await act(async () => { setPointerMode(false, true); await Promise.resolve(); });
      expect(askBox.getAttribute("enterKeyHint")).toBe("enter");
      await setTextareaValue(askBox, "触屏提问");
      expect((await dispatchEnter(askBox, {}, true)).defaultPrevented).toBe(false);
      expect(liveAsks).toHaveLength(1);
    } finally {
      setJustMeDeps(null);
    }
  });
});
