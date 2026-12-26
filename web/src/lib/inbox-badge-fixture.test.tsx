// @vitest-environment jsdom
// The number on the Inbox's entries (spec/fixtures/inbox/badge.json): the roster's until this page's own list is read, and
// again while its last read failed. The iPhone replays the same cases (apple/PersonaTests/InboxCountsFixtureTests.swift).
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import fixture from "../../../spec/fixtures/inbox/badge.json";
import { needFullInbox, reloadInbox, resetInboxForTests, useInboxBadge } from "./inbox";
import { setRoster } from "./managers";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
let host: HTMLDivElement;
let root: Root;
let answer: () => Promise<Response>;

beforeEach(() => {
  vi.stubGlobal("fetch", vi.fn((url: string) => (String(url).includes("/inbox") ? answer() : Promise.resolve(new Response("{}")))));
  host = document.createElement("div");
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  resetInboxForTests();
  setRoster(null);
  vi.unstubAllGlobals();
});

function Badge() {
  return <>{useInboxBadge() ?? "none"}</>;
}

describe("spec/fixtures/inbox/badge.json", () => {
  it("is the inbox_badge operation", () => expect(fixture.operation).toBe("inbox_badge"));
  it.each(fixture.cases.map((c) => [c.name, c] as const))("%s", async (_name, { input, expected }) => {
    setRoster({ default: "assistant", managers: [{ id: "assistant", name: "Assistant", online: true, ...(input.roster === null ? {} : { inbox_unread_needs_you: input.roster }) }] });
    const list = async () => new Response(JSON.stringify({ items: input.items }), { headers: { "Content-Type": "application/json" } });
    needFullInbox();
    let over = () => {};
    const left = new Promise<void>((done) => { over = done; });
    answer = input.list === "reading" ? async () => { await left; return new Response("", { status: 503 }); } : list;
    act(() => root.render(<Badge />));
    const read = reloadInbox().catch(() => {});
    if (input.list !== "reading") await act(async () => read);
    if (input.list === "failed") {
      answer = async () => new Response("", { status: 503 });
      await act(async () => reloadInbox().catch(() => {}));
    }
    expect(host.textContent).toBe(String(expected.badge ?? "none"));
    await act(async () => { over(); await read; });
  });
});
