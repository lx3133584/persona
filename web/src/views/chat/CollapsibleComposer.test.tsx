// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ComposerSurfaceContext } from "../../lib/composer-collapse";
import { fromDraftImage, setComposerImages } from "../../lib/composer-images";
import { addComposerPasted, getComposerPasted, removeComposerPasted } from "../../lib/composer-pasted";
import { sendDraft, storeDraft } from "../../lib/drafts";
import { EXPAND_COMPOSER_EVENT } from "../../core/ui-contracts";
import { CollapsibleComposer } from "../shell/chat/CollapsibleComposer";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;

let mediaMatches = false;
const mediaListeners = new Set<() => void>();
const sharedMql = {
  get matches() {
    return mediaMatches;
  },
  media: "(max-width: 1023px)",
  onchange: null,
  addEventListener(_ev: string, fn: () => void) {
    mediaListeners.add(fn);
  },
  removeEventListener(_ev: string, fn: () => void) {
    mediaListeners.delete(fn);
  },
  addListener(fn: () => void) {
    mediaListeners.add(fn);
  },
  removeListener(fn: () => void) {
    mediaListeners.delete(fn);
  },
  dispatchEvent: () => false,
};

window.matchMedia = (() => sharedMql) as unknown as typeof window.matchMedia;

function stubMedia(matches: boolean) {
  mediaMatches = matches;
  for (const fn of mediaListeners) fn();
}

beforeEach(() => {
  localStorage.clear();
  vi.useFakeTimers();
  stubMedia(false);
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("CollapsibleComposer", () => {
  it("starts expanded in split mode, supports explicit manual collapse/expand, and responds to EXPAND_COMPOSER_EVENT", () => {
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="split">
          <CollapsibleComposer draftKey="m1/s1" isEmptyWelcome={false} placeholder="Send to agent…">
            {({ collapsed }) => <textarea data-testid="box" data-collapsed={String(collapsed)} />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });

    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
    expect(host.querySelector('[data-collapsible-composer]')?.getAttribute("data-composer-collapsed")).toBe("false");

    // Manual collapse and expand via button.
    act(() => {
      host.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).not.toBeNull();
    expect(host.querySelector('[data-collapsible-composer]')?.getAttribute("data-composer-collapsed")).toBe("true");

    act(() => {
      host.querySelector<HTMLButtonElement>("[data-composer-collapsed-bar]")!.click();
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
    expect(host.querySelector('[data-collapsible-composer]')?.getAttribute("data-composer-collapsed")).toBe("false");

    // Manual collapse and expand via keyboard shortcut event.
    act(() => {
      host.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).not.toBeNull();

    act(() => {
      window.dispatchEvent(new Event(EXPAND_COMPOSER_EVENT));
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
  });

  it("renders the optional modelSummary only inside the collapsed bar when manually collapsed (#26163)", () => {
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="split">
          <CollapsibleComposer
            draftKey="m1/s1"
            isEmptyWelcome={false}
            placeholder="Send"
            modelSummary={<span data-collapsed-model="test">Codex · GPT-5.5</span>}
          >
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });
    // Starts expanded; the expanded composer owns the full ModelPill so the summary is absent.
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
    expect(host.querySelector("[data-collapsed-model='test']")).toBeNull();

    // Manually collapsing shows the summary inside the collapsed bar.
    act(() => {
      host.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
    });
    const bar = host.querySelector("[data-composer-collapsed-bar]")!;
    const summary = bar.querySelector("[data-collapsed-model='test']");
    expect(summary).not.toBeNull();
    expect(summary?.textContent).toContain("GPT-5.5");

    // Expanding removes the collapsed bar (and its summary) again.
    act(() => {
      (bar as HTMLButtonElement).click();
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
    expect(host.querySelector("[data-collapsed-model='test']")).toBeNull();
  });

  it("does not render a modelSummary on the always-expanded desktop surface", () => {
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="normal">
          <CollapsibleComposer
            draftKey="m1/s1"
            isEmptyWelcome={false}
            modelSummary={<span data-collapsed-model="test">Codex · GPT-5.5</span>}
          >
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
    expect(host.querySelector("[data-collapsed-model='test']")).toBeNull();
  });

  it.each(["normal", "split", "side-panel"] as const)(
    "never auto-collapses an active %s composer during voice dictation (long idle, blur, visibilitychange, viewport resize, and transcript arrival)",
    (surface) => {
      if (surface === "normal") stubMedia(true);
      act(() => {
        root.render(
          <ComposerSurfaceContext.Provider value={surface}>
            <CollapsibleComposer draftKey={`m1/voice-${surface}`} isEmptyWelcome idleTimeoutMs={5_000}>
              {() => <textarea data-testid="box" />}
            </CollapsibleComposer>
          </ComposerSurfaceContext.Provider>,
        );
      });

      const box = host.querySelector<HTMLTextAreaElement>('[data-testid="box"]')!;
      expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
      expect(box.closest('[aria-hidden="true"]')).toBeNull();

      // Simulate external voice dictation: focus composer, then speak with zero page events for 10 minutes.
      act(() => {
        box.focus();
        vi.advanceTimersByTime(600_000);
      });
      expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
      expect(box.closest('[aria-hidden="true"]')).toBeNull();

      // Simulate switching to an external voice app / another tab (blur, window blur, visibilitychange).
      act(() => {
        box.blur();
        window.dispatchEvent(new Event("blur"));
        Object.defineProperty(document, "visibilityState", { value: "hidden", configurable: true });
        document.dispatchEvent(new Event("visibilitychange"));
        vi.advanceTimersByTime(300_000);
        Object.defineProperty(document, "visibilityState", { value: "visible", configurable: true });
        document.dispatchEvent(new Event("visibilitychange"));
      });
      expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();

      // Simulate viewport resizing into narrow mode and transcript arriving via SSE/polling.
      act(() => {
        stubMedia(false);
        stubMedia(true);
        root.render(
          <ComposerSurfaceContext.Provider value={surface}>
            <CollapsibleComposer draftKey={`m1/voice-${surface}`} isEmptyWelcome={false} idleTimeoutMs={5_000}>
              {() => <textarea data-testid="box" />}
            </CollapsibleComposer>
          </ComposerSurfaceContext.Provider>,
        );
        vi.advanceTimersByTime(120_000);
      });
      expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
      expect(box.closest('[aria-hidden="true"]')).toBeNull();

      // User pastes the finished voice transcript directly into the still-expanded input without losing text.
      const pastedText = "Voice dictated message pasted after speaking";
      const pasteEvent = new Event("paste", { bubbles: true, cancelable: true });
      Object.defineProperty(pasteEvent, "clipboardData", {
        value: { files: [], items: [], getData: (type: string) => (type === "text/plain" ? pastedText : "") },
      });
      act(() => {
        box.focus();
        box.dispatchEvent(pasteEvent);
        box.value = pastedText;
        box.dispatchEvent(new Event("input", { bubbles: true }));
        vi.advanceTimersByTime(60_000);
      });
      expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
      expect(box.value).toBe(pastedText);
    },
  );

  it("collapses only when the session becomes closed and re-expands if reopened", () => {
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="side-panel">
          <CollapsibleComposer draftKey="m1/close-cycle" isEmptyWelcome={false} sessionClosed={false}>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });
    const box = host.querySelector<HTMLTextAreaElement>('[data-testid="box"]')!;
    const blurSpy = vi.spyOn(box, "blur");
    act(() => {
      box.focus();
      vi.advanceTimersByTime(60_000);
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
    expect(document.activeElement).toBe(box);

    // Closing the agent collapses the composer and blurs the active field.
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="side-panel">
          <CollapsibleComposer draftKey="m1/close-cycle" isEmptyWelcome={false} disabled sessionClosed>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });
    const closedBar = host.querySelector<HTMLButtonElement>("[data-composer-collapsed-bar]");
    expect(closedBar).not.toBeNull();
    expect(closedBar?.disabled).toBe(true);
    expect(blurSpy).toHaveBeenCalledTimes(1);
    expect(document.activeElement).not.toBe(box);

    // EXPAND_COMPOSER_EVENT does not re-open a closed session.
    act(() => {
      window.dispatchEvent(new Event(EXPAND_COMPOSER_EVENT));
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).not.toBeNull();

    // Reopening / restoring the session expands the composer again.
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="side-panel">
          <CollapsibleComposer draftKey="m1/close-cycle" isEmptyWelcome={false} sessionClosed={false}>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
  });

  it("keeps unsaved pasted text visible if a session closes while the user still has draft content", () => {
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="side-panel">
          <CollapsibleComposer draftKey="m1/close-with-draft" isEmptyWelcome={false} sessionClosed={false}>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });
    const box = host.querySelector<HTMLTextAreaElement>('[data-testid="box"]')!;
    act(() => {
      box.value = "Draft text not yet copied";
      box.dispatchEvent(new Event("input", { bubbles: true }));
    });
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="side-panel">
          <CollapsibleComposer draftKey="m1/close-with-draft" isEmptyWelcome={false} disabled sessionClosed>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
    expect(box.value).toBe("Draft text not yet copied");
  });

  it("does not blur or collapse during active IME composition when sessionClosed transitions to true", () => {
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="side-panel">
          <CollapsibleComposer draftKey="m1/close-during-ime" isEmptyWelcome={false} sessionClosed={false}>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });
    const box = host.querySelector<HTMLTextAreaElement>('[data-testid="box"]')!;
    const blurSpy = vi.spyOn(box, "blur");
    act(() => {
      box.focus();
      box.dispatchEvent(new Event("compositionstart", { bubbles: true }));
    });
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="side-panel">
          <CollapsibleComposer draftKey="m1/close-during-ime" isEmptyWelcome={false} disabled sessionClosed>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
    expect(blurSpy).not.toHaveBeenCalled();
    expect(document.activeElement).toBe(box);

    act(() => {
      box.dispatchEvent(new Event("compositionend", { bubbles: true }));
    });
  });

  it("keeps manual expand, Cmd+I, and draft events reversible when an open session is transiently disabled (e.g. offline)", () => {
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="side-panel">
          <CollapsibleComposer draftKey="m1/transient-offline" isEmptyWelcome={false} disabled sessionClosed={false}>
            {() => <textarea data-testid="box" disabled />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });

    // Manually collapsing an open-but-offline session must stay reversible via click, shortcut, and draft events.
    act(() => {
      host.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
    });
    const bar = host.querySelector<HTMLButtonElement>("[data-composer-collapsed-bar]")!;
    expect(bar).not.toBeNull();
    expect(bar.disabled).toBe(false);

    act(() => {
      bar.click();
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();

    act(() => {
      host.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
    });
    act(() => {
      window.dispatchEvent(new Event(EXPAND_COMPOSER_EVENT));
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();

    act(() => {
      host.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
    });
    act(() => {
      sendDraft("m1/transient-offline", { type: "link", text: "from link" });
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
  });

  it("expands immediately when an external draft event arrives on a manually collapsed composer", () => {
    storeDraft("m1/s3", "");
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="side-panel">
          <CollapsibleComposer draftKey="m1/s3" isEmptyWelcome={false}>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });

    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();

    // Manually collapse first.
    act(() => {
      host.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).not.toBeNull();

    // Background send-failure recovery ("unsent") expands so text stays visible without stealing focus from another element.
    const outside = document.createElement("button");
    document.body.append(outside);
    outside.focus();
    act(() => {
      sendDraft("m1/s3", { type: "unsent", text: "failed send" });
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
    expect(document.activeElement).toBe(outside);
    outside.remove();

    // Collapse again, then explicit user append expands immediately.
    act(() => {
      host.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).not.toBeNull();

    act(() => {
      sendDraft("m1/s3", { type: "append", text: "quoted snippet" });
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
  });

  it("keeps mobile/split composers expanded without auto-focusing mobile keyboard even after transcript arrives", () => {
    // Split panes stay expanded without collapsing on load.
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="split">
          <CollapsibleComposer draftKey="m1/s4" isEmptyWelcome>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>
        </ComposerSurfaceContext.Provider>,
      );
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();

    // Narrow mobile screen starts expanded while empty/loading, NEVER auto-focuses mobile keyboard, and stays expanded when transcript arrives.
    let mobileAutoFocus: boolean | null = null;
    act(() => {
      stubMedia(true);
      root.render(
        <CollapsibleComposer key="mobile" draftKey="m1/s5" isEmptyWelcome>
          {({ autoFocus }) => {
            mobileAutoFocus = autoFocus;
            return <textarea data-testid="box" />;
          }}
        </CollapsibleComposer>,
      );
    });
    expect(mobileAutoFocus).toBe(false);
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();

    act(() => {
      root.render(
        <CollapsibleComposer key="mobile" draftKey="m1/s5" isEmptyWelcome={false}>
          {() => <textarea data-testid="box" />}
        </CollapsibleComposer>,
      );
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
  });

  it("keeps autoFocus stable across manual collapse, preserves unsaved state, and scopes EXPAND_COMPOSER_EVENT", () => {
    const autoFocusValues: boolean[] = [];
    stubMedia(true);
    act(() => {
      root.render(
        <CollapsibleComposer draftKey="m1/s6" isEmptyWelcome={false} idleTimeoutMs={4_000}>
          {({ autoFocus }) => {
            autoFocusValues.push(autoFocus);
            return (
              <div>
                <div data-composer-attachments>
                  <div data-state="ready">img.png</div>
                </div>
                <textarea data-testid="box" />
              </div>
            );
          }}
        </CollapsibleComposer>,
      );
    });

    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();

    // Idle time never collapses an active mobile composer.
    act(() => {
      vi.advanceTimersByTime(30_000);
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();

    // Manual collapse must NOT flip autoFocus (preventing Composer draft-restore effect from overwriting unsaved text).
    act(() => {
      host.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).not.toBeNull();
    expect(new Set(autoFocusValues).size).toBe(1);

    // Widening back to desktop immediately expands without losing state.
    act(() => {
      stubMedia(false);
    });
    expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();

    // Scoped EXPAND_COMPOSER_EVENT in multi-pane split only expands the targeted manually-collapsed pane.
    act(() => {
      root.render(
        <ComposerSurfaceContext.Provider value="split">
          <div data-split-pane="pane-1" data-focused="true">
            <CollapsibleComposer draftKey="m1/p1" isEmptyWelcome={false}>
              {() => <textarea />}
            </CollapsibleComposer>
          </div>
          <div data-split-pane="pane-2" data-focused="false">
            <CollapsibleComposer draftKey="m1/p2" isEmptyWelcome={false}>
              {() => <textarea />}
            </CollapsibleComposer>
          </div>
        </ComposerSurfaceContext.Provider>,
      );
    });
    const pane1 = host.querySelector('[data-split-pane="pane-1"]')!;
    const pane2 = host.querySelector('[data-split-pane="pane-2"]')!;
    act(() => {
      pane1.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
      pane2.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
    });
    expect(pane1.querySelector("[data-composer-collapsed-bar]")).not.toBeNull();
    expect(pane2.querySelector("[data-composer-collapsed-bar]")).not.toBeNull();

    act(() => {
      window.dispatchEvent(new CustomEvent(EXPAND_COMPOSER_EVENT, { detail: { targetContainer: pane1 } }));
    });
    expect(pane1.querySelector("[data-composer-collapsed-bar]")).toBeNull();
    expect(pane2.querySelector("[data-composer-collapsed-bar]")).not.toBeNull();
  });

  it("honors manual collapse on active sessions and collapses closed sessions on narrow switches while protecting drafts", () => {
    URL.createObjectURL ??= () => "blob:collapsible/1";
    URL.revokeObjectURL ??= () => {};
    stubMedia(true);
    const imgKey = "m1/with-img";
    const closedKey = "m1/closed-chat";
    const pastedKey = "m1/with-pasted";
    const img = fromDraftImage({ name: "photo.png", mime: "image/png", data: btoa("img") });
    setComposerImages(imgKey, [img]);
    addComposerPasted(pastedKey, "Large pasted snippet");
    try {
      act(() => {
        root.render(
          <CollapsibleComposer draftKey={imgKey} isEmptyWelcome={false}>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>,
        );
      });
      expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();

      // Switching to a closed empty session collapses cleanly; switching back to an active session expands again.
      act(() => {
        root.render(
          <CollapsibleComposer draftKey={closedKey} isEmptyWelcome={false} disabled sessionClosed>
            {() => <textarea data-testid="box" disabled />}
          </CollapsibleComposer>,
        );
      });
      expect(host.querySelector("[data-composer-collapsed-bar]")).not.toBeNull();

      act(() => {
        root.render(
          <CollapsibleComposer draftKey={imgKey} isEmptyWelcome={false}>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>,
        );
      });
      expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();

      // Explicit manual collapse stays collapsed until the session changes or new content arrives.
      act(() => {
        host.querySelector<HTMLButtonElement>("[data-composer-collapse-btn]")!.click();
      });
      expect(host.querySelector("[data-composer-collapsed-bar]")).not.toBeNull();

      // Switching to another active session with a pasted block opens expanded immediately.
      act(() => {
        root.render(
          <CollapsibleComposer draftKey={pastedKey} isEmptyWelcome={false}>
            {() => <textarea data-testid="box" />}
          </CollapsibleComposer>,
        );
      });
      expect(host.querySelector("[data-composer-collapsed-bar]")).toBeNull();
    } finally {
      setComposerImages(imgKey, []);
      for (const block of getComposerPasted(pastedKey)) removeComposerPasted(pastedKey, block.id);
    }
  });
});
