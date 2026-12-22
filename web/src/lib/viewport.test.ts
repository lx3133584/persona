// @vitest-environment jsdom
import { act, createElement, useRef } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { enterInsertsNewline, enterSends, insertTextareaNewline, keyboardFrame, keyboardVars, useKeyboardFrame } from "./viewport";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement | undefined;
let root: Root | undefined;
let cleanUpPointers: (() => void) | undefined;

afterEach(() => {
  if (root) act(() => root!.unmount());
  root = undefined;
  host?.remove();
  host = undefined;
  cleanUpPointers?.();
  cleanUpPointers = undefined;
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("keyboardFrame", () => {
  it("follows the visible part while the keyboard covers the bottom", () => {
    expect(keyboardFrame(844, { height: 508.4, offsetTop: 120, scale: 1 })).toEqual({ top: 120, height: 508 });
  });

  it("is nothing without a keyboard, without visualViewport, or while pinch-zoomed", () => {
    expect(keyboardFrame(844, { height: 844, offsetTop: 0, scale: 1 })).toBeUndefined();
    expect(keyboardFrame(844, { height: 829, offsetTop: 0, scale: 1 })).toBeUndefined(); // a scrollbar
    expect(keyboardFrame(844, undefined)).toBeUndefined();
    expect(keyboardFrame(844, { height: 400, offsetTop: 200, scale: 2 })).toBeUndefined();
  });
});

describe("keyboardVars", () => {
  it("puts the visible part in --kb-top / --kb-h while the keyboard is up", () => {
    expect(keyboardVars({ top: 120, height: 508 })).toEqual({ "--kb-top": "120px", "--kb-h": "508px" });
  });

  it("leaves them to the stylesheet without a keyboard", () => {
    expect(keyboardVars(undefined)).toBeNull();
  });
});

describe("useKeyboardFrame", () => {
  const html = document.documentElement;
  const startWidth = window.innerWidth;
  const startHeight = window.innerHeight;
  const setInner = (w: number, h: number) => {
    Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: w });
    Object.defineProperty(window, "innerHeight", { configurable: true, writable: true, value: h });
  };
  afterEach(() => {
    delete (window as { visualViewport?: unknown }).visualViewport;
    setInner(startWidth, startHeight);
    document.querySelectorAll("[data-kb-test]").forEach((e) => e.remove());
  });
  /** A visual viewport (jsdom has none) and the shell on it. */
  function mount() {
    const vv = Object.assign(new EventTarget(), { height: window.innerHeight, offsetTop: 0, scale: 1 });
    Object.defineProperty(window, "visualViewport", { configurable: true, value: vv });
    function Shell() {
      const ref = useRef<HTMLDivElement>(null);
      useKeyboardFrame(ref);
      return createElement("div", { ref });
    }
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
    act(() => root!.render(createElement(Shell)));
    return vv;
  }
  /** Chrome on Android: the whole page (and its visual viewport with it) is resized; the window's resize says so. */
  const page = (vv: { height: number }, w: number, h: number) => act(() => {
    setInner(w, h);
    vv.height = h;
    window.dispatchEvent(new Event("resize"));
  });
  const field = () => {
    const input = document.createElement("input");
    input.setAttribute("data-kb-test", "");
    document.body.append(input);
    input.focus();
    return input;
  };

  it("marks the root with data-kb while the keyboard is up, and clears it when it goes or the shell unmounts", () => {
    // iOS: only the visual viewport shrinks (jsdom's innerHeight is 768)
    const vv = mount();
    const keyboard = (height: number) => act(() => {
      vv.height = height;
      vv.dispatchEvent(new Event("resize"));
    });
    expect(html.hasAttribute("data-kb")).toBe(false);

    keyboard(400);
    expect(html.hasAttribute("data-kb")).toBe(true);
    expect(html.style.getPropertyValue("--kb-h")).toBe("400px");
    keyboard(380); // still sliding
    expect(html.hasAttribute("data-kb")).toBe(true);

    keyboard(window.innerHeight);
    expect(html.hasAttribute("data-kb")).toBe(false);
    expect(html.style.getPropertyValue("--kb-h")).toBe("");

    keyboard(400);
    act(() => root!.unmount());
    root = undefined;
    expect(html.hasAttribute("data-kb")).toBe(false);
    expect(html.style.getPropertyValue("--kb-h")).toBe("");
  });

  it("marks it for a keyboard that resizes the whole page while a field is focused, leaving --kb-h to 100dvh", () => {
    setInner(390, 844);
    const vv = mount();
    field();
    page(vv, 390, 508);
    expect(html.hasAttribute("data-kb")).toBe(true);
    expect(html.style.getPropertyValue("--kb-h")).toBe("");
    expect(html.style.getPropertyValue("--kb-top")).toBe("");
    page(vv, 390, 844);
    expect(html.hasAttribute("data-kb")).toBe(false);

    page(vv, 390, 508);
    act(() => root!.unmount());
    root = undefined;
    expect(html.hasAttribute("data-kb")).toBe(false);
  });

  it("is not a keyboard with nothing taking typing, nor a page that only turned", () => {
    setInner(390, 844);
    const vv = mount();
    page(vv, 390, 508); // the page got shorter, but no field has the focus
    expect(html.hasAttribute("data-kb")).toBe(false);
    page(vv, 390, 844);

    // turned: the tallest height starts over at the new width
    const input = field();
    page(vv, 844, 390);
    expect(html.hasAttribute("data-kb")).toBe(false);
    page(vv, 844, 250);
    expect(html.hasAttribute("data-kb")).toBe(true);
    input.blur();
    page(vv, 844, 240);
    expect(html.hasAttribute("data-kb")).toBe(false);
  });
});

describe("enterSends", () => {
  it("sends on Enter with a precise pointer, never with Shift; Mod+Alt+Enter is the card shortcut's, not a send", () => {
    expect(enterSends({ key: "Enter", shiftKey: false }, true)).toBe(true);
    expect(enterSends({ key: "Enter", shiftKey: true }, true)).toBe(false);
    // Alt alone keeps sending as it always did; the shortcut carries Mod with it
    expect(enterSends({ key: "Enter", shiftKey: false, altKey: true }, true)).toBe(true);
    expect(enterSends({ key: "Enter", shiftKey: false, altKey: true, ctrlKey: true }, true)).toBe(false);
    expect(enterSends({ key: "Enter", shiftKey: false, altKey: true, metaKey: true }, true)).toBe(false);
    expect(enterSends({ key: "a", shiftKey: false }, true)).toBe(false);
  });

  it("makes a new line on a touch screen alone", () => {
    expect(enterSends({ key: "Enter", shiftKey: false }, false)).toBe(false);
    expect(enterSends({ key: "Enter", shiftKey: true }, false)).toBe(false);
  });

  it.each([
    [{ key: "Enter", shiftKey: false, metaKey: true }, false],
    [{ key: "Enter", shiftKey: false, metaKey: true }, true],
  ])("sends Cmd+Enter whatever the pointer query says: %j, fine=%s", (event, fine) => {
    expect(enterSends(event, fine)).toBe(true);
  });

  it.each([
    [{ key: "Enter", shiftKey: false, ctrlKey: true }, false],
    [{ key: "Enter", shiftKey: false, ctrlKey: true }, true],
  ])("never sends Ctrl+Enter (reserved for newline): %j, fine=%s", (event, fine) => {
    expect(enterSends(event, fine)).toBe(false);
    expect(enterInsertsNewline(event)).toBe(true);
  });

  it.each([
    [{ key: "Enter", shiftKey: true, ctrlKey: true }, false],
    [{ key: "Enter", shiftKey: true, metaKey: true }, false],
    [{ key: "Enter", shiftKey: true, ctrlKey: true }, true],
    [{ key: "Enter", shiftKey: true, metaKey: true }, true],
    [{ key: "Enter", shiftKey: false, altKey: true, ctrlKey: true }, false],
    [{ key: "Enter", shiftKey: false, altKey: true, metaKey: true }, false],
    [{ key: "Enter", shiftKey: false, altKey: true, ctrlKey: true }, true],
    [{ key: "Enter", shiftKey: false, altKey: true, metaKey: true }, true],
    [{ key: "Enter", shiftKey: false, ctrlKey: true, metaKey: true }, true],
  ])("leaves Mod+Shift+Enter, Mod+Alt+Enter and Ctrl+Cmd+Enter alone: %j, fine=%s", (event, fine) => {
    expect(enterSends(event, fine)).toBe(false);
    expect(enterInsertsNewline(event)).toBe(false);
  });

  it("inserts a newline at selection and restores the caret via insertTextareaNewline", async () => {
    const el = document.createElement("textarea");
    document.body.append(el);
    try {
      el.value = "hello world";
      el.setSelectionRange(5, 6);
      const applied: [string, number][] = [];
      insertTextareaNewline(el, (next, caret) => {
        applied.push([next, caret]);
        el.value = next;
      });
      await Promise.resolve();
      expect(applied).toEqual([["hello\nworld", 6]]);
      expect(el.value).toBe("hello\nworld");
      expect([el.selectionStart, el.selectionEnd]).toEqual([6, 6]);

      el.maxLength = 11;
      el.setSelectionRange(11, 11);
      insertTextareaNewline(el, (next, caret) => { applied.push([next, caret]); });
      expect(applied).toHaveLength(1);
    } finally {
      el.remove();
    }
  });
});

describe("fine pointer detection", () => {
  let hasFinePointer: typeof import("./viewport").hasFinePointer;
  let useFinePointer: typeof import("./viewport").useFinePointer;
  let prefersEnterSend: typeof import("./viewport").prefersEnterSend;
  let usePrefersEnterSend: typeof import("./viewport").usePrefersEnterSend;
  let freshEnterSends: typeof import("./viewport").enterSends;
  let freshUseKeyboardFrame: typeof import("./viewport").useKeyboardFrame;
  beforeEach(async () => {
    vi.resetModules();
    ({ hasFinePointer, useFinePointer, prefersEnterSend, usePrefersEnterSend, enterSends: freshEnterSends, useKeyboardFrame: freshUseKeyboardFrame } = await import("./viewport"));
    document.documentElement.removeAttribute("data-kb");
    fine = false;
    primaryFine = false;
    coarse = false;
    anyCoarse = false;
    mediaListeners.clear();
    const add = vi.spyOn(window, "addEventListener");
    cleanUpPointers = () => {
      document.documentElement.removeAttribute("data-kb");
      for (const [type, listener, options] of add.mock.calls) {
        if (type === "pointerdown" || type === "pointermove") window.removeEventListener(type, listener, options);
      }
    };
  });
  let fine = false;
  let primaryFine = false;
  let coarse = false;
  let anyCoarse = false;
  const mediaListeners = new Map<string, Set<() => void>>();
  const setupMedia = () => vi.stubGlobal("matchMedia", (query: string) => ({
    media: query,
    get matches() {
      if (query === "(any-pointer: fine)") return fine;
      if (query === "(pointer: fine)") return primaryFine;
      if (query === "(pointer: coarse)") return coarse;
      if (query === "(any-pointer: coarse)") return anyCoarse;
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
  const changeMedia = (query: string, value: boolean) => act(() => {
    if (query === "(any-pointer: fine)") fine = value;
    else if (query === "(pointer: fine)") primaryFine = value;
    else if (query === "(pointer: coarse)") coarse = value;
    else if (query === "(any-pointer: coarse)") anyCoarse = value;
    mediaListeners.get(query)?.forEach((listener) => listener());
  });
  const mount = () => {
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
  };

  it("follows media changes before a press, preferring a coarse primary pointer, and cleans up subscriptions", () => {
    setupMedia();
    const add = vi.spyOn(window, "addEventListener");
    const rendered: boolean[] = [];
    function Probe() {
      rendered.push(useFinePointer());
      return null;
    }
    expect(hasFinePointer()).toBe(false);
    mount();
    act(() => root!.render(createElement(Probe)));
    expect(rendered.at(-1)).toBe(false);
    changeMedia("(any-pointer: fine)", true);
    expect(hasFinePointer()).toBe(true);
    expect(rendered.at(-1)).toBe(true);
    changeMedia("(pointer: coarse)", true);
    expect(hasFinePointer()).toBe(false);
    expect(rendered.at(-1)).toBe(false);
    changeMedia("(pointer: coarse)", false);
    expect(rendered.at(-1)).toBe(true);
    expect(add.mock.calls.filter(([type]) => type === "pointerdown")).toHaveLength(1);
    expect(add.mock.calls.filter(([type]) => type === "pointermove")).toHaveLength(1);
    act(() => root!.unmount());
    root = undefined;
    expect([...mediaListeners.values()].every((listeners) => listeners.size === 0)).toBe(true);
  });

  it("lets touch and pen override any fine device, then restores mouse behavior even when media queries misreport it", () => {
    fine = true;
    coarse = false;
    setupMedia();
    const rendered: boolean[] = [];
    function Probe() {
      rendered.push(useFinePointer());
      return null;
    }
    mount();
    act(() => root!.render(createElement(Probe)));
    expect(hasFinePointer()).toBe(true);
    // Window capture observes the press even when a card stops propagation.
    const surface = document.createElement("button");
    surface.addEventListener("pointerdown", (event) => event.stopPropagation());
    host!.append(surface);
    const press = (pointerType: string) => act(() => {
      surface.dispatchEvent(new PointerEvent("pointerdown", { pointerType, bubbles: true }));
    });
    for (const [pointerType, expected] of [["touch", false], ["mouse", true], ["pen", false], ["mouse", true]] as const) {
      press(pointerType);
      expect(hasFinePointer()).toBe(expected);
      expect(rendered.at(-1)).toBe(expected);
      expect(enterSends({ key: "Enter", shiftKey: false }, hasFinePointer())).toBe(expected);
    }
    // Windows can report no fine device; a real mouse/trackpad press still wins.
    changeMedia("(any-pointer: fine)", false);
    changeMedia("(pointer: coarse)", true);
    expect(hasFinePointer()).toBe(true);
    press("touch");
    expect(hasFinePointer()).toBe(false);
    press("mouse");
    expect(hasFinePointer()).toBe(true);
    expect(rendered.at(-1)).toBe(true);
    const beforeRepeat = rendered.length;
    press("mouse");
    press("");
    expect(rendered).toHaveLength(beforeRepeat);
  });

  it("promotes on mouse movement without a click and ignores touch/pen moves and repeated mouse moves", () => {
    coarse = true;
    setupMedia();
    const rendered: boolean[] = [];
    function Probe() {
      rendered.push(useFinePointer());
      return null;
    }
    mount();
    act(() => root!.render(createElement(Probe)));
    const pointer = (type: string, pointerType: string) => act(() => {
      window.dispatchEvent(new PointerEvent(type, { pointerType }));
    });
    expect(hasFinePointer()).toBe(false);
    for (const pointerType of ["touch", "pen"]) pointer("pointermove", pointerType);
    expect(rendered).toEqual([false]);
    pointer("pointermove", "mouse");
    expect(hasFinePointer()).toBe(true);
    expect(rendered).toEqual([false, true]);
    for (const pointerType of ["mouse", "touch", "pen"]) pointer("pointermove", pointerType);
    expect(rendered).toEqual([false, true]);
    pointer("pointerdown", "pen");
    expect(hasFinePointer()).toBe(false);
    pointer("pointermove", "pen");
    expect(hasFinePointer()).toBe(false);
    pointer("pointermove", "mouse");
    expect(hasFinePointer()).toBe(true);
    expect(rendered).toEqual([false, true, false, true]);
  });

  it("keeps plain Enter sending after touch/pen taps on hybrid fine-pointer devices while preserving mobile and soft-keyboard newline rules", () => {
    // Touchscreen laptop: (any-pointer: fine) = true, (pointer: coarse) = false.
    fine = true;
    coarse = false;
    setupMedia();
    expect(prefersEnterSend()).toBe(true);
    expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(true);

    // Finger or pen tap disables auto-focus (hasFinePointer -> false) without turning physical Enter into newline.
    for (const pointerType of ["touch", "pen"] as const) {
      act(() => {
        window.dispatchEvent(new PointerEvent("pointerdown", { pointerType, bubbles: true }));
      });
      expect(hasFinePointer()).toBe(false);
      expect(prefersEnterSend()).toBe(true);
      expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(true);
      expect(freshEnterSends({ key: "Enter", shiftKey: true })).toBe(false);
      expect(freshEnterSends({ key: "Enter", shiftKey: false, ctrlKey: true })).toBe(false);
    }

    // Hybrid 2-in-1 / stylus tablet reporting both fine and coarse: physical Enter sends when no soft keyboard is open,
    // and yields back to newline while a soft keyboard (data-kb) is visible — even if a mouse or trackpad moves.
    changeMedia("(pointer: coarse)", true);
    expect(prefersEnterSend()).toBe(true);
    document.documentElement.setAttribute("data-kb", "");
    expect(prefersEnterSend()).toBe(false);
    expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(false);
    expect(freshEnterSends({ key: "Enter", shiftKey: false, metaKey: true })).toBe(true);
    // Moving or clicking a mouse while the soft keyboard is still open must NOT turn Return into send.
    act(() => {
      window.dispatchEvent(new PointerEvent("pointermove", { pointerType: "mouse", bubbles: true }));
    });
    expect(prefersEnterSend()).toBe(false);
    expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(false);
    act(() => {
      window.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "mouse", bubbles: true }));
    });
    expect(prefersEnterSend()).toBe(false);
    expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(false);
    // Once the soft keyboard closes (data-kb removed), physical Enter sends immediately again.
    document.documentElement.removeAttribute("data-kb");
    expect(prefersEnterSend()).toBe(true);
    expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(true);
  });

  it("keeps plain Enter as newline on coarse-only mobile devices until a mouse is actually observed", () => {
    fine = false;
    coarse = true;
    setupMedia();
    expect(hasFinePointer()).toBe(false);
    expect(prefersEnterSend()).toBe(false);
    expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(false);

    act(() => {
      window.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "touch", bubbles: true }));
    });
    expect(prefersEnterSend()).toBe(false);
    expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(false);
    // Explicit Cmd+Enter still sends on any pointer.
    expect(freshEnterSends({ key: "Enter", shiftKey: false, metaKey: true })).toBe(true);

    // Windows misreporting media queries: once a real mouse is observed, a subsequent touch tap without a soft keyboard
    // does not drop physical Enter back to newline; opening a soft keyboard (data-kb) yields back to newline even if
    // the mouse moves again before the soft keyboard closes.
    act(() => {
      window.dispatchEvent(new PointerEvent("pointermove", { pointerType: "mouse", bubbles: true }));
    });
    expect(prefersEnterSend()).toBe(true);
    act(() => {
      window.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "touch", bubbles: true }));
    });
    expect(hasFinePointer()).toBe(false);
    expect(prefersEnterSend()).toBe(true);
    document.documentElement.setAttribute("data-kb", "");
    expect(prefersEnterSend()).toBe(false);
    act(() => {
      window.dispatchEvent(new PointerEvent("pointermove", { pointerType: "mouse", bubbles: true }));
    });
    expect(prefersEnterSend()).toBe(false);
    expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(false);
    document.documentElement.removeAttribute("data-kb");
    expect(prefersEnterSend()).toBe(true);
    expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(true);
  });

  it("never sets data-kb or locks physical Enter when a desktop hybrid touchscreen window shrinks vertically >=120px while focused, while still guarding coarse-primary tablet soft keyboards via real resize events", () => {
    const startW = window.innerWidth;
    const startH = window.innerHeight;
    const setInner = (w: number, h: number) => {
      Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: w });
      Object.defineProperty(window, "innerHeight", { configurable: true, writable: true, value: h });
    };
    const vv = Object.assign(new EventTarget(), { height: 900, offsetTop: 0, scale: 1 });
    Object.defineProperty(window, "visualViewport", { configurable: true, value: vv });
    const textarea = document.createElement("textarea");
    document.body.append(textarea);

    try {
      // 1. Desktop hybrid touchscreen laptop: (pointer: fine) + (any-pointer: fine) + (any-pointer: coarse), NOT (pointer: coarse).
      primaryFine = true;
      fine = true;
      coarse = false;
      anyCoarse = true;
      setupMedia();
      setInner(1280, 900);
      vv.height = 900;

      function Shell() {
        const ref = useRef<HTMLDivElement>(null);
        freshUseKeyboardFrame(ref);
        return createElement("div", { ref });
      }
      mount();
      act(() => root!.render(createElement(Shell)));
      textarea.focus();

      // Even after a touch tap on the field, shrinking browser height by 220px (>=120px) at same width
      // (both window.innerHeight and visualViewport.height shrink together) is a desktop window resize, NOT a soft keyboard.
      act(() => {
        window.dispatchEvent(new PointerEvent("pointerdown", { pointerType: "touch", bubbles: true }));
      });
      act(() => {
        setInner(1280, 680);
        vv.height = 680;
        window.dispatchEvent(new Event("resize"));
        vv.dispatchEvent(new Event("resize"));
      });
      expect(document.documentElement.hasAttribute("data-kb")).toBe(false);
      expect(prefersEnterSend()).toBe(true);
      expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(true);

      // Moving the mouse keeps physical Enter sending as well.
      act(() => {
        window.dispatchEvent(new PointerEvent("pointermove", { pointerType: "mouse", bubbles: true }));
      });
      expect(document.documentElement.hasAttribute("data-kb")).toBe(false);
      expect(prefersEnterSend()).toBe(true);
      expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(true);

      // Even if data-kb were toggled externally on a desktop primary-fine hybrid device, any-pointer: coarse alone must not lock physical Enter.
      document.documentElement.setAttribute("data-kb", "");
      expect(prefersEnterSend()).toBe(true);
      expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(true);
      document.documentElement.removeAttribute("data-kb");

      // 2. Coarse-primary tablet (Android Chrome interactive-widget): (pointer: fine) = false, (pointer: coarse) = true,
      // (any-pointer: fine) = true, (any-pointer: coarse) = true.
      changeMedia("(pointer: fine)", false);
      changeMedia("(pointer: coarse)", true);
      act(() => {
        setInner(1024, 900);
        vv.height = 900;
        window.dispatchEvent(new Event("resize"));
        vv.dispatchEvent(new Event("resize"));
      });
      expect(document.documentElement.hasAttribute("data-kb")).toBe(false);
      expect(prefersEnterSend()).toBe(true);

      // Soft keyboard shrinks the page by 340px while the textarea is focused -> data-kb MUST set and block Return even if mouse moves.
      act(() => {
        setInner(1024, 560);
        vv.height = 560;
        window.dispatchEvent(new Event("resize"));
        vv.dispatchEvent(new Event("resize"));
      });
      expect(document.documentElement.hasAttribute("data-kb")).toBe(true);
      expect(prefersEnterSend()).toBe(false);
      expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(false);
      act(() => {
        window.dispatchEvent(new PointerEvent("pointermove", { pointerType: "mouse", bubbles: true }));
      });
      expect(prefersEnterSend()).toBe(false);
      expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(false);

      // Dismissing the soft keyboard restores full height -> data-kb clears and physical Enter sends immediately again.
      act(() => {
        setInner(1024, 900);
        vv.height = 900;
        window.dispatchEvent(new Event("resize"));
        vv.dispatchEvent(new Event("resize"));
      });
      expect(document.documentElement.hasAttribute("data-kb")).toBe(false);
      expect(prefersEnterSend()).toBe(true);
      expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(true);
    } finally {
      textarea.remove();
      delete (window as { visualViewport?: unknown }).visualViewport;
      setInner(startW, startH);
      document.documentElement.removeAttribute("data-kb");
    }
  });

  it("on a primary-fine hybrid device, keeps Enter sending on equal window resize, suppresses sending when visualViewport alone shrinks for a soft keyboard, and restores sending when visualViewport recovers", () => {
    const startW = window.innerWidth;
    const startH = window.innerHeight;
    const setInner = (w: number, h: number) => {
      Object.defineProperty(window, "innerWidth", { configurable: true, writable: true, value: w });
      Object.defineProperty(window, "innerHeight", { configurable: true, writable: true, value: h });
    };
    const vv = Object.assign(new EventTarget(), { height: 900, offsetTop: 0, scale: 1 });
    Object.defineProperty(window, "visualViewport", { configurable: true, value: vv });
    const textarea = document.createElement("textarea");
    document.body.append(textarea);

    try {
      primaryFine = true;
      fine = true;
      coarse = false;
      anyCoarse = true;
      setupMedia();
      setInner(1280, 900);
      vv.height = 900;

      const enterSendStates: boolean[] = [];
      function Shell() {
        const ref = useRef<HTMLDivElement>(null);
        freshUseKeyboardFrame(ref);
        enterSendStates.push(usePrefersEnterSend());
        return createElement("div", { ref });
      }
      mount();
      act(() => root!.render(createElement(Shell)));
      textarea.focus();
      expect(enterSendStates.at(-1)).toBe(true);

      // State 1: Equal vertical window resize (innerHeight & visualViewport.height both shrink by 220px) -> NOT a soft keyboard, Enter keeps sending.
      act(() => {
        setInner(1280, 680);
        vv.height = 680;
        window.dispatchEvent(new Event("resize"));
        vv.dispatchEvent(new Event("resize"));
      });
      expect(document.documentElement.hasAttribute("data-kb")).toBe(false);
      expect(prefersEnterSend()).toBe(true);
      expect(enterSendStates.at(-1)).toBe(true);
      expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(true);

      // State 2: visualViewport alone shrinks >=120px below innerHeight (680 -> 360, scale=1) -> confirmed soft keyboard suppresses Enter send even if mouse moves.
      act(() => {
        vv.height = 360;
        vv.dispatchEvent(new Event("resize"));
      });
      expect(document.documentElement.hasAttribute("data-kb")).toBe(true);
      expect(prefersEnterSend()).toBe(false);
      expect(enterSendStates.at(-1)).toBe(false);
      expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(false);
      act(() => {
        window.dispatchEvent(new PointerEvent("pointermove", { pointerType: "mouse", bubbles: true }));
      });
      expect(prefersEnterSend()).toBe(false);
      expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(false);

      // State 3: visualViewport recovers to match innerHeight -> data-kb clears and Enter sending restores immediately.
      act(() => {
        vv.height = 680;
        vv.dispatchEvent(new Event("resize"));
      });
      expect(document.documentElement.hasAttribute("data-kb")).toBe(false);
      expect(prefersEnterSend()).toBe(true);
      expect(enterSendStates.at(-1)).toBe(true);
      expect(freshEnterSends({ key: "Enter", shiftKey: false })).toBe(true);
    } finally {
      textarea.remove();
      delete (window as { visualViewport?: unknown }).visualViewport;
      setInner(startW, startH);
      document.documentElement.removeAttribute("data-kb");
    }
  });
});
