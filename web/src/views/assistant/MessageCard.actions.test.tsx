// @vitest-environment jsdom
// What a waiting reply draft does beside Send: it leaves Needs you when the hub or the Inbox says its message was dealt
// with, it can be turned down with a reason, and it can be asked about in a chat. Everything goes through the card's UI.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { credentialOwner } from "../../lib/api";

const api = vi.hoisted(() => vi.fn());
const toast = vi.hoisted(() => vi.fn());
vi.mock("../../lib/api", async (orig) => ({ ...(await orig<typeof import("../../lib/api")>()), api }));
vi.mock("../../ui/atoms", async (orig) => ({ ...(await orig<typeof import("../../ui/atoms")>()), toast }));
import { ApiError } from "../../lib/api";
import { assistantEntries, messageWaits } from "../../lib/assistant-entries";
import { getQuotes, setQuotes } from "../../lib/drafts";
import { getFeedState, receiveFeedItems, useFeed, type FeedItem } from "../../lib/feed";
import { followFiledDrafts } from "../../lib/feed-actions";
import { getInbox, resetInboxForTests, type InboxItem } from "../../lib/inbox";
import { resetManagerChoice } from "../../lib/manager-choice";
import { getState, reset } from "../../lib/store";
import type { Todo } from "../../lib/todos";
import { NeedsYouBody } from "./TaskRows";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
const CHAT = "demo-main";
const todo = { id: "demo-task", title: "Fix the export", agents: [], created_at: "2026-11-10T07:00:00Z", manager: "assistant" } as unknown as Todo;
const OFFERS = ["later", "dismiss", "reject", "ask_in_main"].map((key) => ({ key }));
const draftCard = (body: Record<string, unknown> = {}): FeedItem => ({
  id: "demo-draft", conversation: CHAT, at: "2026-11-10T08:00:00Z", kind: "message", ref: "demo-inbox",
  body: { todo_id: todo.id, sender: "Example sender", chat: "Example chat", text: "When is the fix out?", draft: "It is in progress.", card: { card_class: "confirm_send", actions: OFFERS }, ...body },
});
const inboxItem = (patch: Partial<InboxItem> = {}) => ({ id: "demo-inbox", title: "Example chat", manager: "assistant", ...patch }) as InboxItem;

let root: Root;
let host: HTMLDivElement;
let closed: number;
/** What the hub answers to a write, by the end of its path; reads get plain defaults. */
let answers: Record<string, () => unknown>;
let served: FeedItem[];
const writes = () => api.mock.calls.filter(([, o]) => (o as { method?: string } | undefined)?.method === "POST").map(([path, o]) => ({ path, json: (o as { json?: unknown }).json, headers: (o as { headers?: unknown }).headers }));
const stored = () => getFeedState().feeds[CHAT][0];
const waiting = () => assistantEntries({ conversation: CHAT, todos: [], sessions: [], interactions: [], plans: {}, feed: getFeedState().feeds[CHAT] ?? [], deferred: getFeedState().later }).needsYou.map((x) => x.key);
const button = (name: string) => [...document.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent?.trim() === name);
const menuItem = (name: string) => {
  if (!document.querySelector('[role="menuitem"]')) act(() => host.querySelector<HTMLButtonElement>('button[aria-label="更多操作"]')?.click());
  return [...document.querySelectorAll<HTMLButtonElement>('[role="menuitem"]')].find((b) => b.textContent?.startsWith(name));
};
const click = (el: HTMLElement | undefined) => {
  if (!el) throw new Error("nothing to click");
  return act(async () => { el.click(); });
};
const type = (el: HTMLTextAreaElement, value: string) => act(() => {
  Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(el, value);
  el.dispatchEvent(new Event("input", { bubbles: true }));
});

function Tray() {
  const feed = useFeed((s) => s.feeds[CHAT] ?? []);
  return <>{feed.filter((it) => messageWaits(it)).map((item) => <NeedsYouBody key={item.id} item={{ kind: "message", key: `message:${item.id}`, at: item.at, item } as never} onOpenChat={() => { closed++; }} tray />)}</>;
}

async function open(card = draftCard()) {
  served = [card];
  Object.assign(getFeedState(), { feeds: { [CHAT]: [card] }, later: {}, busy: {} });
  Object.assign(getState(), { todos: [todo] });
  await act(async () => {
    root.render(<Tray />);
    await import("./MessageDraft");
  });
  await vi.waitFor(async () => {
    await act(async () => {});
    expect(button("发送")).toBeDefined();
  });
}

beforeEach(() => {
  credentialOwner();
  answers = {};
  closed = 0;
  api.mockReset().mockImplementation(async (path: string, opts?: { method?: string }) => {
    if (opts?.method === "POST") {
      const answer = Object.entries(answers).find(([end]) => path.endsWith(end))?.[1];
      if (!answer) throw new Error(`unexpected write ${path}`);
      return answer();
    }
    if (path.startsWith("/inbox?")) return { items: [], cursor: "c" };
    if (path.startsWith("/inbox/demo-inbox")) return inboxItem();
    if (path === "/assistant") return { main: "main-chat", machine_id: "main-node", conversations: [{ session_id: "main-chat", machine_id: "main-node" }, { session_id: "dir-chat", machine_id: "dir-node" }] };
    if (path.includes("/feed")) return { items: served };
    return {};
  });
  toast.mockReset();
  reset();
  resetInboxForTests();
  resetManagerChoice();
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
  for (const key of ["main-node/main-chat", "dir-node/dir-chat"]) setQuotes(key, []);
  resetManagerChoice();
  vi.restoreAllMocks();
});

const refuse = (code: string) => () => { throw new ApiError(409, "Synthetic conflict", { code, error: "Synthetic conflict" }); };

describe("a draft whose message was dealt with elsewhere", () => {
  it("leaves Needs you when Don't handle is refused with a conflict", async () => {
    await open();
    answers["/dismiss"] = refuse("task_draft_stale");
    await click(menuItem("不处理"));
    expect(waiting()).toEqual([]);
    expect(host.querySelector("textarea")).toBeNull();
    expect(stored().body?.sent_at).toBeUndefined();
    expect(toast.mock.calls.filter(([, tone]) => tone === "error")).toEqual([]);
  });

  it("leaves Needs you when Send is refused because the message was handled", async () => {
    await open();
    answers["/reply"] = refuse("inbox_item_done");
    await click(button("发送"));
    expect(waiting()).toEqual([]);
    expect(stored().body?.sent_at).toBeUndefined();
  });

  it("stays away for good when a newer draft took its place, whatever later reads call it", async () => {
    await open();
    answers["/dismiss"] = refuse("task_draft_stale");
    await click(menuItem("不处理"));
    receiveFeedItems([draftCard()]); // its message is still open, so the hub sends the old card as a waiting one
    expect(waiting()).toEqual([]);
    receiveFeedItems([{ ...draftCard(), id: "demo-newer" }]);
    expect(waiting()).toEqual(["message:demo-newer"]);
  });

  it("waits again when a message Send found handled is back in the Inbox, and not before the list here knew", async () => {
    await open();
    const list = (items: InboxItem[]) => act(() => { Object.assign(getInbox(), { items, history: [] }); followFiledDrafts(CHAT); });
    list([inboxItem()]);
    served = [draftCard({ filed_at: "2026-11-10T09:00:00Z" })];
    answers["/reply"] = refuse("inbox_item_done");
    await click(button("发送"));
    list([inboxItem()]); // behind the hub: not back, only not told yet
    expect(waiting()).toEqual([]);
    list([]); // merged into another row
    expect(waiting()).toEqual([]);
    list([inboxItem()]); // the merge was undone
    expect(waiting()).toEqual(["message:demo-draft"]);
  });

  it("keeps the card when Send is refused for something the owner can change", async () => {
    await open();
    answers["/reply"] = refuse("inbox_cannot_reply");
    await click(button("发送"));
    expect(waiting()).toEqual(["message:demo-draft"]);
    expect(toast).toHaveBeenCalledWith(expect.stringContaining("Synthetic conflict"), "error");
  });

  it("shows what really became of it once the feed is read again", async () => {
    await open();
    answers["/dismiss"] = refuse("task_draft_stale");
    served = [draftCard({ sent_at: "2026-11-10T08:05:00Z", sent: "Sent from another device" })];
    await click(menuItem("不处理"));
    await vi.waitFor(() => expect(stored().body?.sent).toBe("Sent from another device"));
    expect(waiting()).toEqual([]);
  });

  it("follows its Inbox item: filed here takes the card away, back in the Inbox brings it back", async () => {
    await open();
    Object.assign(getInbox(), { items: [inboxItem({ done_at: "2026-11-10T08:03:00Z" })] });
    act(() => followFiledDrafts(CHAT));
    expect(stored().body?.filed_at).toBe("2026-11-10T08:03:00Z");
    expect(waiting()).toEqual([]);
    Object.assign(getInbox(), { items: [inboxItem()] });
    act(() => followFiledDrafts(CHAT));
    expect(stored().body?.filed_at).toBeUndefined();
    expect(waiting()).toEqual(["message:demo-draft"]);
  });

  it("offers no Undo when the declined card's message can no longer be replied to", async () => {
    await open();
    answers["/dismiss"] = () => ({ dismissal_id: "receipt", item: draftCard({ dismissed_at: "2026-11-10T08:04:00Z", dismissal_id: "receipt", filed_at: "2026-11-10T08:03:00Z" }) });
    await click(menuItem("不处理"));
    expect(toast).toHaveBeenCalledWith("已设为不处理，草稿未发送", "ok", undefined);
  });
});

describe("turning a draft down with a reason", () => {
  const reasonField = () => host.querySelector<HTMLTextAreaElement>('[data-testid="message-draft-reject"] textarea')!;

  it("sends the owner's words with the card through the Inbox's rewrite, and the card leaves", async () => {
    await open();
    await click(menuItem("拒绝并说明原因"));
    expect(button("退回重写")!.disabled).toBe(true);
    type(reasonField(), "  Say which release has it.  ");
    answers["/suggestion"] = () => inboxItem();
    await click(button("退回重写"));
    expect(writes()).toEqual([{ path: "/inbox/demo-inbox/suggestion", headers: { "X-Persona-Manager": "assistant" },
      json: { version: 0, action: "instruct", text: "Say which release has it.", card: "demo-draft" } }]);
    expect(waiting()).toEqual([]);
    expect(stored().body?.dismissal_id).toBeUndefined();
    expect(stored().body?.reject_reason).toBe("Say which release has it.");
    expect(toast).toHaveBeenCalledWith("理由已交给 AI，重写好会出一张新卡", "ok");
  });

  it("keeps the card and the words when the hub did not take them", async () => {
    await open();
    await click(menuItem("拒绝并说明原因"));
    type(reasonField(), "Too vague.");
    answers["/suggestion"] = () => { throw new ApiError(422, "The AI is off", { code: "inbox_agent_off", error: "The AI is off" }); };
    await click(button("退回重写"));
    expect(waiting()).toEqual(["message:demo-draft"]);
    expect(reasonField().value).toBe("Too vague.");
    expect(toast).toHaveBeenCalledWith(expect.stringContaining("The AI is off"), "error");
    await click(button("取消"));
    expect(button("发送")).toBeDefined();
    expect(writes()).toHaveLength(1);
  });

  it("puts the card away when a newer draft already took its place", async () => {
    await open();
    await click(menuItem("拒绝并说明原因"));
    type(reasonField(), "Too vague.");
    answers["/suggestion"] = refuse("task_draft_stale");
    await click(button("退回重写"));
    expect(waiting()).toEqual([]);
    expect(stored().body?.reject_reason).toBeUndefined();
  });

  it("is not offered by a hub that does not declare it", async () => {
    await open(draftCard({ card: { card_class: "confirm_send", actions: [{ key: "later" }, { key: "dismiss" }] } }));
    expect(menuItem("不处理")).toBeDefined();
    expect(menuItem("拒绝并说明原因")).toBeUndefined();
    expect(menuItem("问问怎么回事")).toBeUndefined();
  });
});

describe("asking about a draft", () => {
  const quoted = (key: string) => getQuotes(key).list;

  it("takes the message, the edited draft and the task to the main chat and leaves the card waiting", async () => {
    await open();
    type(host.querySelector<HTMLTextAreaElement>("textarea")!, "It ships on Friday.");
    await click(menuItem("问问怎么回事"));
    await vi.waitFor(() => expect(quoted("main-node/main-chat")).toHaveLength(1));
    const [quote] = quoted("main-node/main-chat");
    expect(quote.task).toEqual({ id: todo.id, title: todo.title });
    for (const words of ["Example sender · Example chat", "When is the fix out?", "It ships on Friday."]) expect(quote.text).toContain(words);
    expect(quote.text).not.toContain("It is in progress.");
    expect(writes()).toEqual([]);
    expect(waiting()).toEqual(["message:demo-draft"]);
    expect(closed).toBe(1);
  });

  it("quotes the whole message the draft answers, not the beginning the card shows", async () => {
    const original = `When is the fix out?\n${"Some background about the release. ".repeat(40)}Only if the migration was rehearsed first.`;
    await open(draftCard({ text: "When is the fix out?", original }));
    // the item has moved on to another message since
    act(() => getInbox().items.splice(0, getInbox().items.length, inboxItem({ preview: "Never mind." })));
    await click(menuItem("问问怎么回事"));
    await vi.waitFor(() => expect(quoted("main-node/main-chat")).toHaveLength(1));
    const [{ text }] = quoted("main-node/main-chat");
    expect(text).toContain(original);
    expect(text).not.toContain("只有开头");
    expect(text).not.toContain("Never mind.");
  });

  it("says so when the card has only the beginning of the message", async () => {
    await open();
    await click(menuItem("问问怎么回事"));
    await vi.waitFor(() => expect(quoted("main-node/main-chat")).toHaveLength(1));
    expect(quoted("main-node/main-chat")[0].text).toContain("对方原话（Example sender · Example chat），这里只有开头：\nWhen is the fix out?");
  });

  it("quotes no message when nobody can tell which one the draft answers", async () => {
    await open(draftCard({ text: "", sender: undefined }));
    expect(host.textContent).not.toContain("对方说");
    await click(menuItem("问问怎么回事"));
    await vi.waitFor(() => expect(quoted("main-node/main-chat")).toHaveLength(1));
    const [{ text }] = quoted("main-node/main-chat");
    expect(text).not.toContain("对方原话");
    expect(text).toMatch(/^[^\n]+\nIt is in progress\.\n/);
  });

  it("goes to the direction's chat the hub names, and only then", async () => {
    await open();
    expect(menuItem("问问怎么回事")).toBeDefined();
    expect(menuItem("在方向对话里问")).toBeUndefined();
    act(() => root.unmount());
    root = createRoot(host);
    await open(draftCard({ card: { card_class: "confirm_send", actions: [...OFFERS, { key: "ask_in_direction", target: "dir-chat" }] } }));
    document.querySelectorAll('[role="menu"]').forEach((m) => m.remove());
    await click(menuItem("在方向对话里问"));
    await vi.waitFor(() => expect(quoted("dir-node/dir-chat")).toHaveLength(1));
    expect(quoted("main-node/main-chat")).toEqual([]);
    expect(writes()).toEqual([]);
    expect(waiting()).toEqual(["message:demo-draft"]);
  });
});
