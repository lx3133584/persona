// Input-method (IME) composition for text fields whose Enter does something: picking a CJK candidate is not a send.
import { useCallback, useRef, useState } from "react";
import { composing } from "./send-history";

export interface ImeState {
  /** Between `compositionstart` and `compositionend`. */
  active: boolean;
}

/** Whether a key event belongs to an active IME composition: browser `isComposing`, legacy/WebKit `keyCode === 229`
 *  (including macOS Safari's post-compositionend committing Enter), W3C `"Process"` key, or an open composition.
 *  Never applies a wall-clock cooldown after `compositionend`: once a candidate is committed, an immediate
 *  non-composing Enter (`!isComposing && keyCode !== 229`) must take effect right away. */
export function imeKey(e: { isComposing?: boolean; keyCode?: number; key?: string }, state: ImeState): boolean {
  return composing(e) || e.key === "Process" || state.active;
}

/** A field's composition tracking: spread `handlers` on it and ask `busy(e.nativeEvent)` before acting on a key.
 *  `composing` re-renders while a composition is open (palettes wait for it to end); `tracker` is the live state. */
export function useComposition() {
  const tracker = useRef<ImeState>({ active: false });
  const [open, setOpen] = useState(false);
  const onCompositionStart = useCallback(() => {
    tracker.current.active = true;
    setOpen(true);
  }, []);
  const onCompositionEnd = useCallback(() => {
    tracker.current = { active: false };
    setOpen(false);
  }, []);
  // a field that loses focus mid-composition may never get its compositionend
  const onBlur = useCallback(() => {
    if (!tracker.current.active) return;
    tracker.current.active = false;
    setOpen(false);
  }, []);
  const reset = useCallback(() => {
    tracker.current = { active: false };
    setOpen(false);
  }, []);
  const busy = useCallback((e: { isComposing?: boolean; keyCode?: number; key?: string }) => imeKey(e, tracker.current), []);
  return { composing: open, busy, tracker, handlers: { onCompositionStart, onCompositionEnd }, onBlur, reset };
}
