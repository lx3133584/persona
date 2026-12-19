// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import {
  canAutoCollapseComposer,
  probeComposerDomGuard,
  shouldDefaultCollapseComposer,
} from "./composer-collapse";

describe("composer-collapse guards", () => {
  it("never defaults to collapsed for active sessions on narrow screens, split panes, side panels, or desktop", () => {
    expect(
      shouldDefaultCollapseComposer({
        surfaceMode: "split",
        isNarrowViewport: false,
        isEmptyWelcome: false,
        hasDraftContent: false,
        needsImmediateInput: false,
      }),
    ).toBe(false);

    expect(
      shouldDefaultCollapseComposer({
        surfaceMode: "normal",
        isNarrowViewport: true,
        isEmptyWelcome: false,
        hasDraftContent: false,
        needsImmediateInput: false,
      }),
    ).toBe(false);

    expect(
      shouldDefaultCollapseComposer({
        surfaceMode: "side-panel",
        isNarrowViewport: false,
        isEmptyWelcome: false,
        hasDraftContent: false,
        needsImmediateInput: false,
      }),
    ).toBe(false);

    expect(
      shouldDefaultCollapseComposer({
        surfaceMode: "normal",
        isNarrowViewport: false,
        isEmptyWelcome: false,
        hasDraftContent: false,
        needsImmediateInput: false,
      }),
    ).toBe(false);
  });

  it("defaults to collapsed only when the session is closed and has no draft or immediate input", () => {
    expect(
      shouldDefaultCollapseComposer({
        surfaceMode: "side-panel",
        isNarrowViewport: false,
        isEmptyWelcome: false,
        hasDraftContent: false,
        needsImmediateInput: false,
        sessionClosed: true,
      }),
    ).toBe(true);

    expect(
      shouldDefaultCollapseComposer({
        surfaceMode: "normal",
        isNarrowViewport: false,
        isEmptyWelcome: false,
        hasDraftContent: false,
        needsImmediateInput: false,
        sessionClosed: true,
      }),
    ).toBe(true);

    expect(
      shouldDefaultCollapseComposer({
        surfaceMode: "split",
        isNarrowViewport: true,
        isEmptyWelcome: false,
        hasDraftContent: true,
        needsImmediateInput: false,
        sessionClosed: true,
      }),
    ).toBe(false);

    expect(
      shouldDefaultCollapseComposer({
        surfaceMode: "normal",
        isNarrowViewport: true,
        isEmptyWelcome: true,
        hasDraftContent: false,
        needsImmediateInput: true,
        sessionClosed: true,
      }),
    ).toBe(false);
  });

  it("forbids auto-collapse for any active session and allows it only when the session is closed without unsaved work", () => {
    const activeClean = {
      sessionClosed: false,
      hasDraftText: false,
      hasAttachmentsOrQuotes: false,
      isSubmittingOrLoading: false,
      isComposing: false,
      isDictating: false,
      hasOpenPopover: false,
      hasUnsyncedNativeValue: false,
      isDomFocused: true,
      allowIdleEmptyFocus: true,
    };
    expect(canAutoCollapseComposer(activeClean)).toBe(false);
    expect(canAutoCollapseComposer({ ...activeClean, isDomFocused: false })).toBe(false);

    const closedClean = { ...activeClean, sessionClosed: true };
    expect(canAutoCollapseComposer(closedClean)).toBe(true);
    expect(canAutoCollapseComposer({ ...closedClean, isDomFocused: false })).toBe(true);
    expect(canAutoCollapseComposer({ ...closedClean, hasDraftText: true })).toBe(false);
    expect(canAutoCollapseComposer({ ...closedClean, hasAttachmentsOrQuotes: true })).toBe(false);
    expect(canAutoCollapseComposer({ ...closedClean, isSubmittingOrLoading: true })).toBe(false);
    expect(canAutoCollapseComposer({ ...closedClean, isComposing: true })).toBe(false);
    expect(canAutoCollapseComposer({ ...closedClean, isDictating: true })).toBe(false);
    expect(canAutoCollapseComposer({ ...closedClean, hasOpenPopover: true })).toBe(false);
    expect(canAutoCollapseComposer({ ...closedClean, hasUnsyncedNativeValue: true })).toBe(false);
  });

  it("probes live DOM textarea content accurately", () => {
    const wrap = document.createElement("div");
    const ta = document.createElement("textarea");
    wrap.append(ta);
    document.body.append(wrap);
    expect(probeComposerDomGuard(wrap).hasUnsyncedNativeValue).toBe(false);
    ta.value = "unsynced draft";
    expect(probeComposerDomGuard(wrap).hasUnsyncedNativeValue).toBe(true);
    wrap.remove();
  });
});
