// Pure guard logic and React context for composer collapse behavior on compact/mobile viewports,
// split panes, and side panels. Active sessions stay expanded and never auto-collapse (e.g. during
// external voice dictation); auto-collapse only applies once a session is genuinely closed.
import { createContext, useContext } from "react";

export type ComposerSurfaceMode = "normal" | "split" | "side-panel";

export const ComposerSurfaceContext = createContext<ComposerSurfaceMode>("normal");

export function useComposerSurfaceMode(): ComposerSurfaceMode {
  return useContext(ComposerSurfaceContext);
}

/** Only compact/mobile viewports, split panes, and side panels offer manual collapse controls. */
export function isComposerCollapsibleSurface(surfaceMode: ComposerSurfaceMode, isNarrowViewport: boolean): boolean {
  return isNarrowViewport || surfaceMode === "split" || surfaceMode === "side-panel";
}

export interface ComposerDefaultCollapseInput {
  surfaceMode: ComposerSurfaceMode;
  isNarrowViewport: boolean;
  isEmptyWelcome: boolean;
  hasDraftContent: boolean;
  needsImmediateInput: boolean;
  sessionClosed?: boolean;
}

/** Only a genuinely closed session defaults to collapsed; active sessions start expanded across all surfaces. */
export function shouldDefaultCollapseComposer(input: ComposerDefaultCollapseInput): boolean {
  if (!input.sessionClosed) {
    return false;
  }
  if (input.hasDraftContent || input.needsImmediateInput) {
    return false;
  }
  return true;
}

export interface ComposerIdleGuardState {
  sessionClosed?: boolean;
  hasDraftText: boolean;
  hasAttachmentsOrQuotes: boolean;
  isSubmittingOrLoading: boolean;
  isComposing: boolean;
  isDictating: boolean;
  hasOpenPopover: boolean;
  hasUnsyncedNativeValue: boolean;
  isDomFocused: boolean;
  allowIdleEmptyFocus?: boolean;
}

/** Only a genuinely closed session may auto-collapse, and never while unsaved user work or menus are active. */
export function canAutoCollapseComposer(state: ComposerIdleGuardState): boolean {
  if (!state.sessionClosed) return false;
  if (state.hasDraftText) return false;
  if (state.hasAttachmentsOrQuotes) return false;
  if (state.isSubmittingOrLoading) return false;
  if (state.isComposing) return false;
  if (state.isDictating) return false;
  if (state.hasOpenPopover) return false;
  if (state.hasUnsyncedNativeValue) return false;
  return true;
}

export interface ComposerDomGuardSnapshot {
  isDomFocused: boolean;
  hasOpenPopover: boolean;
  isDictating: boolean;
  hasUnsyncedNativeValue: boolean;
  hasStagedContent: boolean;
}

function isElementVisible(el: Element): boolean {
  if (!(el instanceof HTMLElement)) return false;
  const rect = el.getBoundingClientRect();
  if (rect.width <= 0 || rect.height <= 0) return false;
  const style = window.getComputedStyle(el);
  return style.display !== "none" && style.visibility !== "hidden" && style.opacity !== "0";
}

/** Inspect the live DOM around a composer shell to guard against collapsing over active text, attachments, quotes, dictation, or open menus. */
export function probeComposerDomGuard(container: HTMLElement | null): ComposerDomGuardSnapshot {
  if (typeof document === "undefined" || !container) {
    return {
      isDomFocused: false,
      hasOpenPopover: false,
      isDictating: false,
      hasUnsyncedNativeValue: false,
      hasStagedContent: false,
    };
  }
  const active = document.activeElement;
  const isDomFocused = Boolean(active && container.contains(active));

  let hasUnsyncedNativeValue = false;
  const textareas = container.querySelectorAll("textarea");
  for (const ta of textareas) {
    if (ta.value.trim().length > 0) {
      hasUnsyncedNativeValue = true;
      break;
    }
  }
  if (!hasUnsyncedNativeValue) {
    const editables = container.querySelectorAll('[contenteditable="true"]');
    for (const ed of editables) {
      if ((ed.textContent ?? "").trim().length > 0) {
        hasUnsyncedNativeValue = true;
        break;
      }
    }
  }

  // Match real Composer staged-content markers: populated attachments/files, quote bars, forwards, pasted blocks, and skill/context chips.
  const hasStagedContent = Boolean(
    container.querySelector(
      "[data-composer-attachments] > *, [data-quotes], [data-forwards], [data-composer-staged], [data-composer-image-expanded]",
    ),
  );

  const isDictating = Boolean(container.querySelector('[data-dictating="true"], [aria-pressed="true"][data-composer-mic]'));

  // Only treat menus/listboxes as blocking this composer when owned by or anchored from inside this composer
  // (or when a modal dialog is open over the workspace), so another split pane's menu never blocks this pane.
  let hasOpenPopover = false;
  const hasOwnExpandedTrigger = Boolean(container.querySelector('[aria-expanded="true"][aria-haspopup]'));
  const localPopovers = container.querySelectorAll('[role="menu"], [role="listbox"], [role="dialog"]');
  for (const pop of localPopovers) {
    if (isElementVisible(pop)) {
      hasOpenPopover = true;
      break;
    }
  }
  if (!hasOpenPopover && (hasOwnExpandedTrigger || isDomFocused)) {
    const portalPopovers = document.querySelectorAll('[role="menu"], [role="listbox"]');
    for (const pop of portalPopovers) {
      if (isElementVisible(pop)) {
        hasOpenPopover = true;
        break;
      }
    }
  }
  if (!hasOpenPopover) {
    const dialogs = document.querySelectorAll('[role="dialog"][aria-modal="true"]');
    for (const dlg of dialogs) {
      if (isElementVisible(dlg)) {
        hasOpenPopover = true;
        break;
      }
    }
  }

  return {
    isDomFocused,
    hasOpenPopover,
    isDictating,
    hasUnsyncedNativeValue,
    hasStagedContent,
  };
}
