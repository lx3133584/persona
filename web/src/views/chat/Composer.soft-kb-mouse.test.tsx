// @vitest-environment jsdom
// End-to-end regression suite for soft-keyboard (`data-kb`) + mouse/trackpad movement on coarse-primary tablets:
// moving a mouse while the on-screen keyboard is still open must NOT turn Return into Send across Composer,
// AgentComposer, and DecisionReply; once `data-kb` clears, physical Enter sends immediately again.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n } from "../../i18n";
import { COMPOSER_INPUT } from "../../lib/dock-focus";
import { loadPages } from "../../lib/lazy-page";
import { prefersEnterSend } from "../../lib/viewport";
import { AgentComposer } from "../agents/AgentsView";
import { DecisionReply } from "../assistant/DecisionReply";
import { Composer } from "../shell/chat/Composer";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;
let finePointer = true;
let coarsePointer = true;
const mediaListeners = new Map<string, Set<() => void>>();

Object.defineProperty(window, "matchMedia", {
  configurable: true,
  writable: true,
  value: ((query: string) => ({
    media: query,
    get matches() {
      if (query.includes("fine")) return finePointer;
      if (query.includes("coarse")) return coarsePointer;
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
    addListener() {},
    removeListener() {},
    dispatchEvent: () => false,
  })) as unknown as typeof window.matchMedia,
});

beforeAll(async () => {
  Element.prototype.scrollIntoView ??= () => {};
  await loadPages();
});

beforeEach(async () => {
  localStorage.clear();
  finePointer = true;
  coarsePointer = true;
  document.documentElement.removeAttribute("data-kb");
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
const dispatchEnter = async (
  el: HTMLTextAreaElement,
  init: KeyboardEventInit & { keyCode?: number } = {},
  simulateNativeNewline = false,
) => {
  const ev = new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true, ...init });
  if (init.keyCode !== undefined) Object.defineProperty(ev, "keyCode", { value: init.keyCode });
  await act(async () => {
    el.dispatchEvent(ev);
    if (simulateNativeNewline && !ev.defaultPrevented) {
      const start = el.selectionStart ?? el.value.length;
      const end = el.selectionEnd ?? start;
      const next = `${el.value.slice(0, start)}\n${el.value.slice(end)}`;
      valueSetter.call(el, next);
      el.setSelectionRange(start + 1, start + 1);
      el.dispatchEvent(new Event("input", { bubbles: true }));
    }
    await Promise.resolve();
  });
  return ev;
};

describe("Soft keyboard open + mouse move Return guard", () => {
  it("keeps soft-keyboard Return as newline after a mouse move on coarse-primary tablets across Composer, AgentComposer, and DecisionReply, then restores Enter-send when data-kb clears", async () => {
    finePointer = true;
    coarsePointer = true;
    document.documentElement.setAttribute("data-kb", "");
    expect(prefersEnterSend()).toBe(false);

    // 1. Main Composer
    const mainSent: string[] = [];
    await act(async () => root.render(
      <Composer
        draftKey="m1/s-kb-mouse"
        working={false}
        disabled={false}
        placeholder="Message"
        onSend={async (m) => { mainSent.push(m.text); return true; }}
        onStop={vi.fn()}
      />,
    ));
    const mainBox = host.querySelector<HTMLTextAreaElement>(COMPOSER_INPUT)!;
    await setTextareaValue(mainBox, "平板草稿");
    await act(async () => {
      window.dispatchEvent(new PointerEvent("pointermove", { pointerType: "mouse", bubbles: true }));
    });
    expect((await dispatchEnter(mainBox, {}, true)).defaultPrevented).toBe(false);
    expect(mainBox.value).toBe("平板草稿\n");
    expect(mainSent).toEqual([]);
    expect(mainBox.getAttribute("enterKeyHint")).toBe("enter");

    // Closing soft keyboard restores physical Enter sending immediately.
    await act(async () => { document.documentElement.removeAttribute("data-kb"); });
    await flush();
    expect(mainBox.getAttribute("enterKeyHint")).toBe("send");
    expect((await dispatchEnter(mainBox)).defaultPrevented).toBe(true);
    await flush();
    expect(mainSent).toEqual(["平板草稿"]);

    // 2. AgentComposer
    document.documentElement.setAttribute("data-kb", "");
    const agentSent: string[] = [];
    await act(async () => root.render(
      <AgentComposer id="kb-mouse-agent" disabled={false} reason="" onSend={(text) => agentSent.push(text)} />,
    ));
    const agentBox = host.querySelector<HTMLTextAreaElement>("textarea")!;
    await setTextareaValue(agentBox, "代理草稿");
    await act(async () => {
      window.dispatchEvent(new PointerEvent("pointermove", { pointerType: "mouse", bubbles: true }));
    });
    expect((await dispatchEnter(agentBox, {}, true)).defaultPrevented).toBe(false);
    expect(agentBox.value).toBe("代理草稿\n");
    expect(agentSent).toEqual([]);
    expect(agentBox.getAttribute("enterKeyHint")).toBe("enter");
    await act(async () => { document.documentElement.removeAttribute("data-kb"); });
    await flush();
    expect(agentBox.getAttribute("enterKeyHint")).toBe("send");
    expect((await dispatchEnter(agentBox)).defaultPrevented).toBe(true);
    await flush();
    expect(agentSent).toEqual(["代理草稿"]);

    // 3. DecisionReply
    document.documentElement.setAttribute("data-kb", "");
    let decisionPosts = 0;
    vi.stubGlobal("fetch", vi.fn(async (_url: string, init?: RequestInit) => {
      if (init?.method === "POST") decisionPosts += 1;
      return new Response(JSON.stringify({ ok: true }), { headers: { "Content-Type": "application/json" } });
    }));
    await act(async () => root.render(
      <DecisionReply
        id="reply-kb-mouse"
        todo={{ id: "t-kb-mouse", title: "Tablet decision", origin: "conv-1" }}
        ask={{ outcome: "decide", verdict: "Pick", question: "Q?", asked_at: "2026-12-22T00:00:00Z" }}
        target={{ askId: "todo:decision@2026-12-22T00:00:00Z" }}
      />,
    ));
    const decBox = host.querySelector<HTMLTextAreaElement>("textarea")!;
    await setTextareaValue(decBox, "决策草稿");
    await act(async () => {
      window.dispatchEvent(new PointerEvent("pointermove", { pointerType: "mouse", bubbles: true }));
    });
    expect((await dispatchEnter(decBox, {}, true)).defaultPrevented).toBe(false);
    expect(decBox.value).toBe("决策草稿\n");
    expect(decisionPosts).toBe(0);
    expect(decBox.getAttribute("enterKeyHint")).toBe("enter");
    await act(async () => { document.documentElement.removeAttribute("data-kb"); });
    await flush();
    expect(decBox.getAttribute("enterKeyHint")).toBe("send");
    expect((await dispatchEnter(decBox)).defaultPrevented).toBe(true);
    await flush(6);
    expect(decisionPosts).toBe(1);
  });
});
