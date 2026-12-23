// @vitest-environment jsdom
// The shared cases of a reply draft (spec/fixtures/reply-draft): what Send sends, when it is off, and where its card is.
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const api = vi.hoisted(() => vi.fn());
vi.mock("../../lib/api", async (orig) => ({ ...(await orig<typeof import("../../lib/api")>()), api }));
import { ApiError } from "../../lib/api";
import { messageWaits } from "../../lib/assistant-entries";
import { getFeedState, type FeedItem } from "../../lib/feed";
import { replaceItem, resetInboxForTests, unsentReplies, type InboxItem } from "../../lib/inbox";
import { reset } from "../../lib/store";
import { t } from "../../i18n";
import { SuggestionCard } from "../inbox/InboxEvent";
import { HandoffCard } from "./HandoffCard";
import { FeedLineView } from "./Tasks";
import { NeedsYouBody } from "./TaskRows";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
const cases = JSON.parse(readFileSync(resolve(__dirname, "../../../../spec/fixtures/reply-draft/cases.json"), "utf8")) as {
  send: { name: string; earlier?: string[]; draft?: string; edits?: string[]; sends?: string; empty?: boolean; blank?: string }[];
  shown: { name: string; body: Record<string, unknown>; needs_you: boolean; chat: boolean }[];
};
const CHAT = "demo-main";
const card = (body: Record<string, unknown>): FeedItem => ({
  id: "demo-draft", conversation: CHAT, at: "2026-01-02T03:04:05Z", kind: "message", ref: "demo-inbox",
  body: { sender: "Example sender", chat: "Example chat", text: "When is the fix out?", ...body },
});

let root: Root;
let host: HTMLDivElement;
const posted = (route = "/reply") => api.mock.calls.filter(([path]) => String(path).endsWith(route)).map(([, o]) => (o as { json: { text?: string } }).json.text);
const type = (field: HTMLTextAreaElement, text: string) => act(() => {
  Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(field, text);
  field.dispatchEvent(new Event("input", { bubbles: true }));
});
async function show(node: React.ReactNode, item: FeedItem) {
  Object.assign(getFeedState(), { feeds: { [CHAT]: [item] }, later: {}, busy: {} });
  await act(async () => { root.render(node); });
}

beforeEach(() => {
  api.mockReset().mockImplementation(async (path: string) => (path.startsWith("/inbox?") ? { items: [], cursor: "c" } : path.startsWith("/inbox/") ? { id: "demo-inbox", title: "Example chat" } : { items: [] }));
  reset();
  resetInboxForTests();
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
});

describe("Send on a reply draft", () => {
  // a card has the one draft
  it.each(cases.send.filter((c) => !c.earlier))("$name", async (c) => {
    const item = card(c.draft === undefined ? {} : { draft: c.draft });
    await show(<NeedsYouBody item={{ kind: "message", key: `message:${item.id}`, at: item.at, item } as never} tray />, item);
    const field = await vi.waitFor(async () => {
      await act(async () => {});
      return host.querySelector("textarea") ?? Promise.reject(new Error("the draft is not up yet"));
    });
    for (const text of c.edits ?? []) type(field, text);
    const send = host.querySelector<HTMLButtonElement>('[data-testid="message-draft-send"]')!;
    expect(send.disabled).toBe(c.sends === undefined);
    if (c.blank) expect(host.textContent).toContain(c.blank);
    await act(async () => { send.click(); });
    await vi.waitFor(() => expect(posted()).toEqual(c.sends === undefined ? [] : [c.sends]));
  });
});

// The hub refuses one it cannot read the draft of, and says to open the draft again.
it("keeps the words of a reply that was refused when its card is opened again", async () => {
  const item = card({ draft: "It ships on 【date】." });
  const refusal = new ApiError(409, "Open the draft again and retry.", { code: "draft_blank", blank: "【release notes】", delivered: "none" });
  const answer = api.getMockImplementation()!;
  api.mockImplementation(async (path: string) => { if (String(path).endsWith("/reply")) throw refusal; return answer(path); });
  const open = async () => {
    await show(<NeedsYouBody item={{ kind: "message", key: `message:${item.id}`, at: item.at, item } as never} tray />, item);
    return vi.waitFor(async () => { await act(async () => {}); return host.querySelector("textarea") ?? Promise.reject(new Error("the draft is not up yet")); });
  };
  const send = () => act(async () => { host.querySelector<HTMLButtonElement>('[data-testid="message-draft-send"]')!.click(); });
  const again = async () => { act(() => root.unmount()); root = createRoot(host); return (await open()).value; };
  const words = "It ships on Friday, see 【release notes】.";
  type(await open(), words);
  await send();
  expect((await open()).value).toBe(words);
  expect(await again()).toBe(words);
  api.mockImplementation(answer);
  await send();
  expect(posted()).toEqual([words, words]);
  expect(unsentReplies.size).toBe(0);
});

// Confirm on a reply suggestion, on the item's card in the Inbox and on the hand-off card in the chat, with the words changed there.
describe.each(["the Inbox's", "the hand-off"])("Confirm on %s suggestion card", (where) => {
  it.each(cases.send.filter((c) => c.draft && !c.earlier))("$name", async (c) => {
    const suggestion = { version: 1, kind: "reply", text: c.draft!, conversation: { machine_id: "server", session_id: CHAT } };
    const item = { id: "demo-inbox", source: "example", kind: "dm", account: "demo", account_name: "Example", title: "Example chat", preview: "", count: 1, tier: "action",
      suggestion, handoffs: [{ machine_id: "server", session_id: CHAT, at: "2026-01-02T03:04:05Z" }] } as unknown as InboxItem;
    replaceItem(item);
    api.mockImplementation(async (path: string) => (path.startsWith("/inbox?") ? { items: [item], cursor: "c" } : item));
    const inbox = where === "the Inbox's";
    await act(async () => root.render(inbox ? <SuggestionCard item={item} suggestion={item.suggestion!} />
      : <HandoffCard item={{ id: "demo-handoff", conversation: CHAT, at: "2026-01-02T03:04:05Z", kind: "inbox_suggestion", ref: item.id, body: { ...suggestion, title: item.title, source: item.source } }} />));
    const button = (label: string) => [...host.querySelectorAll("button")].find((b) => b.textContent === label)!;
    if (inbox && c.edits) act(() => button(t("inbox-inboxevent.edit")).click());
    for (const text of c.edits ?? []) type(host.querySelector("textarea")!, text);
    const send = button(t("lib-inbox-events.send"));
    expect(send.disabled).toBe(c.sends === undefined);
    if (c.blank) expect(host.textContent).toContain(t(inbox ? "assistant-task-actions.draft_blank" : "lib-feed.draft_blank", { blank: c.blank }));
    await act(async () => { send.click(); });
    expect(posted("/suggestion")).toEqual(c.sends === undefined ? [] : [c.edits && c.sends]);
  });
});

describe("where a reply draft's card is", () => {
  it.each(cases.shown)("$name", async (c) => {
    const item = card({ draft: "It ships tonight.", ...c.body });
    expect(messageWaits(item)).toBe(c.needs_you);
    await show(<FeedLineView item={item} simplified />, item);
    if (c.chat) await vi.waitFor(async () => { await act(async () => {}); expect(host.textContent).not.toBe(""); });
    else expect(host.textContent).toBe("");
  });
});
