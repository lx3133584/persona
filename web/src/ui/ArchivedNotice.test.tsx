// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeAll, expect, it, vi } from "vitest";
import { initI18n, t } from "../i18n";
import { useArchived } from "../lib/agent-archives";
import { getState, reset, upsertSession } from "../lib/store";
import type { Session } from "../lib/types";
import ArchivedNotice from "./ArchivedNotice";

const archive = vi.hoisted(() => ({ restore: vi.fn(), real: false }));
vi.mock("../lib/agent-archives", async (original) => {
  const real = await original<typeof import("../lib/agent-archives")>();
  return { ...real, restoreAgent: (...args: Parameters<typeof real.restoreAgent>) => archive.real ? real.restoreAgent(...args) : archive.restore(...args) };
});
/** What the hub was asked, answered as the manager does: each archive takes only its own kind. */
const hub = vi.hoisted(() => ({ posted: [] as string[], conversations: new Set<string>(), refuse: false }));
vi.mock("../lib/api", async (original) => {
  const real = await original<typeof import("../lib/api")>();
  return { ...real, api: async (path: string, init?: { method?: string }) => {
    if (init?.method !== "POST") return path.startsWith("/assistant") ? { machine_id: "mac-1", conversations: [] } : { sessions: [], machines: [] };
    hub.posted.push(`/api/v1${path}`);
    const wrong = path.startsWith("/sessions/") && [...hub.conversations].some((id) => path.includes(id));
    if (wrong || hub.refuse) throw new real.ApiError(400, "not an agent session", {});
    return { ok: true };
  } };
});
const toast = vi.hoisted(() => vi.fn());
const said = () => toast.mock.lastCall?.slice(0, 2);
vi.mock("./atoms", async (original) => ({ ...(await original<typeof import("./atoms")>()), toast }));

interface SharedCase {
  name: string;
  input: { session: Session };
  expected: { notice: "conversation" | "agent" | null; restore: string | null };
}
const shared = JSON.parse(readFileSync(join(__dirname, "../../../spec/fixtures/archived-chat/cases.json"), "utf8")) as {
  texts: { conversation: Record<"en" | "zh-Hans" | "ja", string> }; cases: SharedCase[];
};
(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const languages = ["en", "ja", "zh-Hans"] as const;
// The words of every language are read here: a case's own time limit is then not spent on loading them.
beforeAll(async () => { for (const lang of languages) await initI18n(lang); }, 30_000);

it("keeps the archived notice and Restore action unchanged when loaded on demand", async () => {
  let finish!: () => void;
  archive.restore.mockReturnValue(new Promise<void>((resolve) => { finish = resolve; }));
  const host = document.createElement("div");
  document.body.append(host);
  const root = createRoot(host);
  const session = { machine_id: "mac", session_id: "archived-example" } as Session;
  try {
    act(() => root.render(<ArchivedNotice session={session} />));
    expect(host.querySelector("[data-archived-notice]")?.textContent).toContain(t("chat-closed.archived"));
    const button = host.querySelector<HTMLButtonElement>("button")!;
    expect(button.textContent).toContain(t("agents-archives.restore"));
    act(() => button.click());
    expect(archive.restore).toHaveBeenCalledWith(session, expect.anything());
    expect(button.getAttribute("aria-busy")).toBe("true");
    await act(async () => { finish(); });
    expect(button.getAttribute("aria-busy")).not.toBe("true");
    const reason = "Stopped because its to-do was completed.";
    act(() => root.render(<ArchivedNotice session={{ ...session, read_only_reason: reason }} />));
    expect(host.textContent).toContain(reason);
    expect(host.textContent).not.toContain(t("chat-closed.archived"));
    expect(host.querySelector("button")?.textContent).toContain(t("agents-archives.restore"));
  } finally {
    act(() => root.unmount());
    host.remove();
  }
});

/** The open chat's own rule for the notice (ChatView): the row the page holds, or what it knows is archived. */
function OpenChat({ mid, sid }: { mid: string; sid: string }) {
  const archived = useArchived(mid, sid);
  return archived ? <ArchivedNotice session={archived} /> : null;
}

afterEach(async () => {
  archive.real = false;
  hub.posted.length = 0;
  hub.conversations.clear();
  hub.refuse = false;
  toast.mockClear();
  reset();
  await initI18n("zh-Hans");
});

async function openShared(c: SharedCase) {
  archive.real = true;
  const session = structuredClone(c.input.session);
  if (session.assistant) hub.conversations.add(session.session_id);
  upsertSession(session);
  const host = document.createElement("div");
  document.body.append(host);
  const root = createRoot(host);
  await act(async () => root.render(<OpenChat mid={session.machine_id} sid={session.session_id} />));
  return { host, session, notice: () => host.querySelector("[data-archived-notice]"),
    done: () => { act(() => root.unmount()); host.remove(); } };
}

it.each(shared.cases)("shared case $name: the notice names the kind and Restore reaches its own archive", async (c) => {
  for (const lang of languages) {
    await initI18n(lang);
    const view = await openShared(c);
    const agentWords = t("chat-closed.archived");
    try {
      if (!c.expected.notice) {
        expect(view.notice()).toBeNull();
        continue;
      }
      const want = c.expected.notice === "conversation" ? shared.texts.conversation[lang] : agentWords;
      expect(view.notice()?.textContent, lang).toContain(want);
      if (c.expected.notice === "conversation") expect(view.notice()!.textContent).not.toMatch(/agent|エージェント/i);
      hub.posted.length = 0;
      await act(async () => view.host.querySelector<HTMLButtonElement>("button")!.click());
      expect(hub.posted, lang).toEqual([c.expected.restore]);
      expect(said(), lang).toEqual([expect.any(String), "ok"]);
      expect(getState().sessions[view.session.machine_id]?.find((row) => row.session_id === view.session.session_id)?.archived).not.toBe(true);
      expect(view.notice(), lang).toBeNull();
    } finally {
      view.done();
      reset();
    }
  }
});

it("says why a conversation was not restored and leaves a Restore that works", async () => {
  const c = shared.cases.find((one) => one.name === "archived_conversation")!;
  const view = await openShared(c);
  const restore = () => {
    const button = view.notice()?.querySelector<HTMLButtonElement>("button");
    if (!button) throw new Error("the notice has no Restore");
    return button;
  };
  hub.refuse = true;
  try {
    await act(async () => restore().click());
    expect(said()).toEqual([expect.stringContaining("恢复失败"), "error"]);
    expect(restore().textContent).toContain(t("agents-archives.restore"));
    expect(restore().disabled).toBe(false);
    expect(restore().getAttribute("aria-busy")).not.toBe("true");
    hub.refuse = false;
    await act(async () => restore().click());
    expect(hub.posted).toEqual([c.expected.restore, c.expected.restore]);
    expect(said()).toEqual([expect.any(String), "ok"]);
    expect(view.notice()).toBeNull();
  } finally {
    view.done();
  }
});
