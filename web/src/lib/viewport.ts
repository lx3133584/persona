// Phones: the soft keyboard and touch input. iOS Safari does not shrink the page for the keyboard (the visual viewport
// does, the layout one stays), so the shell sizes itself to what is visible: the composer rides on the keyboard and
// the chat above it is not hidden under it. Chrome on Android resizes the page itself (`interactive-widget` in
// index.html), and 100dvh is enough there.
import { useCallback, useEffect, useSyncExternalStore, type RefObject } from "react";

const KEYBOARD_MIN = 120;

export interface ViewportFrame {
  top: number;
  height: number;
}

/** Where the visible part of the page is while something (the keyboard) covers its bottom; undefined when nothing
 *  does, or the page is pinch-zoomed (the visual viewport is small then too, and following it would jump around). */
export function keyboardFrame(innerHeight: number, vv: { height: number; offsetTop: number; scale: number } | null | undefined): ViewportFrame | undefined {
  if (!vv || Math.abs(vv.scale - 1) > 0.01) return undefined;
  // a scrollbar or a toolbar sliding away is not a keyboard
  if (innerHeight - vv.height < KEYBOARD_MIN) return undefined;
  return { top: Math.max(0, vv.offsetTop), height: Math.round(vv.height) };
}

const KB_VARS = ["--kb-top", "--kb-h"] as const;

/** The visible viewport as the variables fixed overlays on a phone sit in (styles.css `--kb-top` / `--kb-h`); null when
 *  nothing covers the page, and the stylesheet's defaults (0 and 100dvh) apply. */
export function keyboardVars(f: ViewportFrame | undefined): Record<(typeof KB_VARS)[number], string> | null {
  return f ? { "--kb-top": `${f.top}px`, "--kb-h": `${f.height}px` } : null;
}

const typesInto = (el: Element | null) => Boolean(el?.matches('input, textarea, [contenteditable]:not([contenteditable="false"])'));

/** Keeps `ref`'s element over the visible part while the keyboard is up, and `--kb-top` / `--kb-h` on the root element
 *  for the other fixed things (the side panel, sheets), with `data-kb` on it meanwhile for the stylesheet (a waiting
 *  card's own field, styles.css). It sets the styles itself: the keyboard sends a stream of frames as it slides, and a
 *  React state per frame would re-render the whole page. */
export function useKeyboardFrame(ref: RefObject<HTMLElement | null>) {
  useEffect(() => {
    const vv = typeof window === "undefined" ? undefined : window.visualViewport;
    if (!vv) return;
    const html = document.documentElement;
    const root = html.style;
    let last = "";
    // Chrome on Android shrinks the page itself (no frame, 100dvh is right): its keyboard is the page standing well
    // short of the tallest it was at this width while something takes typing. Turning the phone starts over.
    let width = 0;
    let tallest = 0;
    let hadVisualKb = false;
    const pageResizeKb = () => matches(COARSE) || !matches(PRIMARY_FINE);
    const update = () => {
      const allowPageResizeKb = pageResizeKb();
      if (window.innerWidth !== width || !allowPageResizeKb) {
        width = window.innerWidth;
        tallest = window.innerHeight;
      } else {
        tallest = Math.max(tallest, window.innerHeight);
      }
      const f = keyboardFrame(window.innerHeight, vv);
      const hadKb = html.hasAttribute("data-kb");
      const nextVisualKb = Boolean(f);
      const nextKb = nextVisualKb || (allowPageResizeKb && tallest - window.innerHeight >= KEYBOARD_MIN && typesInto(document.activeElement));
      html.toggleAttribute("data-kb", nextKb);
      if (nextKb !== hadKb || nextVisualKb !== hadVisualKb) {
        hadVisualKb = nextVisualKb;
        notifyEnterSend();
      }
      // the visual viewport scrolls while the keyboard stands still: a root variable restyles the whole page, so only
      // a frame that moved is written
      const key = f ? `${f.top}/${f.height}` : "";
      if (key === last) return;
      last = key;
      const vars = keyboardVars(f);
      KB_VARS.forEach((k) => (vars ? root.setProperty(k, vars[k]) : root.removeProperty(k)));
      const el = ref.current;
      if (!el) return;
      el.style.position = f ? "fixed" : "";
      el.style.insetInline = f ? "0" : "";
      el.style.top = f ? `${f.top}px` : "";
      el.style.height = f ? `${f.height}px` : "";
    };
    update();
    vv.addEventListener("resize", update);
    vv.addEventListener("scroll", update);
    window.addEventListener("resize", update);
    const pointerQueries = [mediaList(PRIMARY_FINE), mediaList(COARSE)];
    pointerQueries.forEach((q) => q?.addEventListener?.("change", update));
    return () => {
      vv.removeEventListener("resize", update);
      vv.removeEventListener("scroll", update);
      window.removeEventListener("resize", update);
      pointerQueries.forEach((q) => q?.removeEventListener?.("change", update));
      KB_VARS.forEach((k) => root.removeProperty(k));
      if (html.hasAttribute("data-kb") || hadVisualKb) {
        hadVisualKb = false;
        html.removeAttribute("data-kb");
        notifyEnterSend();
      }
    };
  }, [ref]);
}

// one list per query: the chat reads them on every render (a streaming reply re-renders it per delta)
const lists = new Map<string, MediaQueryList>();
function mediaList(q: string): MediaQueryList | undefined {
  if (typeof matchMedia !== "function") return undefined;
  let l = lists.get(q);
  if (!l) lists.set(q, (l = matchMedia(q)));
  return l;
}
const matches = (q: string) => Boolean(mediaList(q)?.matches);

const FINE = "(any-pointer: fine)";
const PRIMARY_FINE = "(pointer: fine)";
const COARSE = "(pointer: coarse)";
const KB_ATTR = "data-kb";
let lastPointerType: string | undefined;
let sawMouse = false;
let watchingPointer = false;
const fineListeners = new Set<() => void>();
const enterSendListeners = new Set<() => void>();
let kbObserver: MutationObserver | undefined;

function notifyEnterSend() {
  enterSendListeners.forEach((listener) => listener());
}

function pointerInput(e: PointerEvent) {
  // Mouse movement restores desktop input before the first click; touch/pen movement never changes the mode.
  if (e.type === "pointermove" && (e.pointerType !== "mouse" || lastPointerType === "mouse")) return;
  if (e.pointerType !== "mouse" && e.pointerType !== "touch" && e.pointerType !== "pen") return;
  const beforeFine = hasFinePointer();
  const beforeEnter = prefersEnterSend();
  if (e.pointerType === "mouse") sawMouse = true;
  lastPointerType = e.pointerType;
  if (hasFinePointer() !== beforeFine) fineListeners.forEach((listener) => listener());
  if (prefersEnterSend() !== beforeEnter) notifyEnterSend();
}

function watchPointer() {
  if (watchingPointer || typeof window === "undefined") return;
  watchingPointer = true;
  // Keep observing switches in either direction, including between imperative callers with no hook mounted.
  // Capture before a surface stops propagation; passive because this only observes.
  window.addEventListener("pointerdown", pointerInput, { capture: true, passive: true });
  window.addEventListener("pointermove", pointerInput, { capture: true, passive: true });
}

/** The latest pointer press or mouse movement decides focus restoration: mouse/trackpad enables auto-focusing,
 *  touch/pen presses do not (avoiding unexpected soft keyboards on touch tablets). Before input, prefer a coarse
 *  primary pointer over a tablet's fine stylus. */
export function hasFinePointer(): boolean {
  watchPointer();
  return lastPointerType ? lastPointerType === "mouse" : !matches(COARSE) && matches(FINE);
}

const softKeyboardOpen = () =>
  typeof document !== "undefined" && document.documentElement.hasAttribute(KB_ATTR);

const visualViewportKeyboardOpen = () =>
  typeof window !== "undefined" && Boolean(keyboardFrame(window.innerHeight, window.visualViewport));

/** Whether plain Enter should send instead of inserting a newline.
 *  Whenever `visualViewport` confirms an on-screen soft keyboard covering the bottom of the page (including on
 *  primary-fine hybrid touchscreen devices), or while `data-kb` is active on a coarse-primary or non-fine device,
 *  Return stays a newline even if a mouse or trackpad moves, so soft-keyboard taps never send accidentally. Desktop
 *  whole-window resizes shrink `innerHeight` and `visualViewport.height` together (not a `visualViewport` keyboard)
 *  and stay gated by the primary pointer, keeping plain Enter sending on desktop and hybrid laptops. */
export function prefersEnterSend(): boolean {
  watchPointer();
  if (visualViewportKeyboardOpen()) return false;
  if (softKeyboardOpen() && (matches(COARSE) || !matches(FINE))) return false;
  if (lastPointerType === "mouse" || sawMouse) return true;
  return matches(FINE);
}

/** Whether Enter (without Shift or Ctrl) sends: with desktop/hybrid Enter-send input (`prefersEnterSend()`), yes;
 *  on a touch-only screen or open tablet soft keyboard it is a new line and only the button sends. Cmd+Enter sends
 *  on any pointer, while Ctrl+Enter inserts a new line.
 *  Mod+Alt+Enter and Mod+Shift+Enter are left out for window shortcuts (lib/shortcuts.ts). */
export function enterSends(
  e: { key: string; shiftKey: boolean; altKey?: boolean; ctrlKey?: boolean; metaKey?: boolean },
  fine: boolean = prefersEnterSend(),
): boolean {
  if (e.key !== "Enter" || e.shiftKey || e.ctrlKey) return false;
  return e.metaKey ? !e.altKey : fine;
}

/** Whether Ctrl+Enter explicitly inserts a new line in a chat/reply composer without stealing Ctrl+Alt/Shift+Enter. */
export function enterInsertsNewline(e: { key: string; shiftKey?: boolean; altKey?: boolean; ctrlKey?: boolean; metaKey?: boolean }): boolean {
  return e.key === "Enter" && Boolean(e.ctrlKey) && !e.metaKey && !e.altKey && !e.shiftKey;
}

/** Inserts `\n` at the current selection of a controlled `<textarea>` and restores the caret right after `\n`. */
export function insertTextareaNewline(el: HTMLTextAreaElement, apply: (next: string, caret: number) => void): void {
  if (el.disabled || el.readOnly) return;
  const start = el.selectionStart ?? el.value.length;
  const end = el.selectionEnd ?? start;
  const next = `${el.value.slice(0, start)}\n${el.value.slice(end)}`;
  if (el.maxLength >= 0 && next.length > el.maxLength) return;
  const caret = start + 1;
  apply(next, caret);
  queueMicrotask(() => {
    if (el.isConnected && el.value === next) el.setSelectionRange(caret, caret);
  });
}

/** The narrow layout (below lg: the sidebar is a drawer, the side panel covers the page): Tailwind's `max-lg:`, kept in step. */
export const NARROW = "(max-width: 1023px)";
/** Below md (Tailwind's `max-md:`, kept in step): a list and its detail take turns instead of sitting side by side. */
export const ONE_PANE = "(max-width: 767px)";
/** A phone on its side: little height for anything above the composer. */
export const SHORT = "(max-height: 500px)";
/** A phone-width screen (Tailwind's max-sm): Dialog is a bottom sheet, Settings a list of categories. */
export const PHONE = "(max-width: 639px)";
/** No hover (a touch screen): what shows on hover elsewhere stays shown. */
export const NO_HOVER = "(hover: none)";
/** Whether a media query matches now (once, not following it). */
export const mediaMatches = (q: string) => matches(q);

/** Whether a media query matches, following it. */
export function useMedia(query: string): boolean {
  const subscribe = useCallback((l: () => void) => {
    const q = mediaList(query);
    q?.addEventListener("change", l);
    return () => q?.removeEventListener("change", l);
  }, [query]);
  return useSyncExternalStore(subscribe, () => matches(query), () => false);
}

function subscribeFine(listener: () => void) {
  fineListeners.add(listener);
  watchPointer();
  const queries = [mediaList(FINE), mediaList(COARSE)];
  queries.forEach((q) => q?.addEventListener("change", listener));
  return () => {
    fineListeners.delete(listener);
    queries.forEach((q) => q?.removeEventListener("change", listener));
  };
}

/** Follows pointer presses and mouse movement; before input, follows the primary/available pointer queries. */
export function useFinePointer(): boolean {
  return useSyncExternalStore(subscribeFine, hasFinePointer, () => false);
}

function subscribeEnterSend(listener: () => void) {
  enterSendListeners.add(listener);
  watchPointer();
  if (!kbObserver && typeof MutationObserver !== "undefined" && typeof document !== "undefined") {
    kbObserver = new MutationObserver((records) => {
      if (records.some((record) => record.attributeName === KB_ATTR)) notifyEnterSend();
    });
    kbObserver.observe(document.documentElement, { attributes: true });
  }
  const queries = [mediaList(FINE), mediaList(COARSE)];
  queries.forEach((q) => q?.addEventListener?.("change", listener));
  const vv = typeof window === "undefined" ? undefined : window.visualViewport;
  vv?.addEventListener("resize", listener);
  if (typeof window !== "undefined") window.addEventListener("resize", listener);
  return () => {
    enterSendListeners.delete(listener);
    queries.forEach((q) => q?.removeEventListener?.("change", listener));
    vv?.removeEventListener("resize", listener);
    if (typeof window !== "undefined") window.removeEventListener("resize", listener);
    if (enterSendListeners.size === 0 && kbObserver) {
      kbObserver.disconnect();
      kbObserver = undefined;
    }
  };
}

/** Follows whether plain Enter sends (`prefersEnterSend()`), reacting to pointer changes, media queries, and
 *  `:root[data-kb]` soft-keyboard state so placeholders and `enterKeyHint` never contradict actual Enter behavior. */
export function usePrefersEnterSend(): boolean {
  return useSyncExternalStore(subscribeEnterSend, prefersEnterSend, () => false);
}
