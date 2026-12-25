// @vitest-environment jsdom
// The refusal notice is a lazy chunk: the ordinary Lines path must still draw it once that chunk arrives.
import { act } from "react";
import { createRoot } from "react-dom/client";
import { describe, expect, it, vi } from "vitest";
import { chatLines, type ChatLine } from "../../lib/turns";
import type { Item } from "../../lib/types";
import { onModelPicker } from "../../lib/model-switch";
import { ChatLineView, RefusalNotice as RefusalNoticePage } from "./Lines";
import { assistantPickerKey } from "./ModelPill";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

describe("the lazy refusal notice", () => {
  const item = {
    id: "r1", seq: 1, role: "system", kind: "notice", text: "Upstream refused",
    model_refusal: { subtype: "model_refusal_fallback", original_model: "primary-x", fallback_model: "fallback-y", scope: "session" },
  } as Item;
  it("loads through an ordinary transcript notice line", async () => {
    const line = chatLines([item]).find((l) => l.kind === "notice")!;
    const host = document.createElement("div");
    document.body.append(host);
    const root = createRoot(host);
    await act(async () => {
      root.render(<ChatLineView line={line} mid="m" sid="s" expandFold={async () => {}} />);
      await RefusalNoticePage.preload();
    });
    expect(host.textContent).toContain("Primary X → Fallback Y");
    expect(host.textContent).toContain("被拒绝");
    await act(async () => root.unmount());
    host.remove();
  });
  it.each([
    ["model_refusal_no_fallback", "frontier_llm", "被安全检查拦下（frontier_llm）· 不会自动重发"],
    ["refusal_stop", undefined, "被安全检查拦下 · 不会自动重发"],
    ["model_refusal_future", "frontier_llm", "这条请求被拒绝了"],
  ])("says what stopped the turn: %s", async (subtype, category, words) => {
    const line = chatLines([{ ...item, model_refusal: { subtype, category } }]).find((l) => l.kind === "notice")!;
    const host = document.createElement("div");
    document.body.append(host);
    const root = createRoot(host);
    await act(async () => {
      root.render(<ChatLineView line={line} mid="m" sid="s" expandFold={async () => {}} />);
      await RefusalNoticePage.preload();
    });
    expect(host.querySelector('[data-testid="refusal-notice"]')?.textContent).toBe(words);
    await act(async () => root.unmount());
    host.remove();
  });
  it.each([
    ["refusal_stop", 1],
    ["model_refusal_no_fallback", 1],
    ["model_refusal_future", 0],
  ])("offers the chat's model panel under a stop only: %s", async (subtype, offered) => {
    const opened = vi.fn();
    const off = onModelPicker(assistantPickerKey("m", "s"), opened);
    const line = chatLines([{ ...item, model_refusal: { subtype, category: "frontier_llm" } }]).find((l) => l.kind === "notice")!;
    const host = document.createElement("div");
    document.body.append(host);
    const root = createRoot(host);
    await act(async () => {
      root.render(<ChatLineView line={line} mid="m" sid="s" expandFold={async () => {}} offersModel />);
      await RefusalNoticePage.preload();
    });
    const buttons = [...host.querySelectorAll("button")];
    expect(buttons.map((b) => b.textContent)).toEqual(offered ? ["换模型接着做"] : []);
    if (offered) {
      expect(document.getElementById(buttons[0].getAttribute("aria-describedby")!)?.textContent).toBe("选好模型后，再发一句「接着做」");
      expect(host.querySelector('[role="separator"] button')).toBeNull(); // a separator's children are not read out
      act(() => buttons[0].click());
    }
    expect(opened).toHaveBeenCalledTimes(offered);
    await act(async () => root.unmount());
    host.remove();
    off();
  });
  it("draws nothing in an Agents chat when the exchange's own divider already says the switch (#24276)", async () => {
    const line = { ...chatLines([item]).find((l) => l.kind === "notice")!, onDivider: true } as ChatLine;
    const host = document.createElement("div");
    document.body.append(host);
    const root = createRoot(host);
    await act(async () => {
      root.render(<ChatLineView line={line} mid="m" sid="s" expandFold={async () => {}} />);
      await RefusalNoticePage.preload();
    });
    expect(host.textContent).toBe("");
    await act(async () => root.unmount());
    host.remove();
  });
});
