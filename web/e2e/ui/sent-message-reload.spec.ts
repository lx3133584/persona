// A message sent just before the page is loaded again: in no frame does the chat show without it, or with it twice,
// however long its computer takes to answer the first read (the page draws its cached copy of the chat meanwhile).
import { test, expect, AGENT_SESSION, AT, MACHINE, MAIN_SESSION } from "./fixtures/mock-hub";

const TEXT = "Book the quiet room for Friday";
const HISTORY = [
  { id: "h1", seq: 1, role: "user", kind: "text", text: "Earlier question", ts: "2026-11-28T07:00:00Z" },
  { id: "h2", seq: 2, role: "assistant", kind: "text", text: "Earlier answer.", ts: "2026-11-28T07:00:05Z" },
];
interface Frame { at: number; history: boolean; mine: number }
type Watched = Window & { frames: Frame[] };
const later = (ms: number) => new Promise((r) => setTimeout(r, ms));

for (const { chat, answered, rows } of [
  { chat: "main", answered: true, rows: 0 },
  { chat: "main", answered: false, rows: 0 },
  { chat: "agent", answered: true, rows: 0 },
  { chat: "agent", answered: false, rows: 600 },
]) {
  test(`a sent message stays through a reload (${chat}, ${answered ? "taken by the hub" : "still sending"}${rows ? ", session list late" : ""})`, async ({ page, openApp }) => {
    const session = chat === "main" ? MAIN_SESSION : { ...AGENT_SESSION, state: "idle", status: "idle" };
    const path = `/sessions/${MACHINE.id}/${session.session_id}`;
    const ids: string[] = [];
    let slow = false, copied = false;
    await openApp({ path: chat === "main" ? "/" : `/s/${MACHINE.id}/${session.session_id}`, features: ["client_msg_id"] });
    await page.route((url) => url.pathname.endsWith("/api/v1/sessions") || url.pathname.endsWith(path), async (route) => {
      if (slow) await later(rows);
      await route.fulfill({ json: route.request().url().includes(path) ? { session } : { sessions: [MAIN_SESSION, session] } }).catch(() => {});
    });
    await page.route(`**/api/v1${path}/items**`, async (route) => {
      if (slow) await later(1200);
      const copy = { id: "u3", seq: 3, role: "user", kind: "text", text: TEXT, ts: AT, client_msg_id: ids[0] };
      await route.fulfill({ json: { items: copied ? [...HISTORY, copy] : HISTORY, has_more: false } }).catch(() => {});
    });
    await page.route(`**/api/v1${path}/messages`, async (route) => {
      ids.push((route.request().postDataJSON() as { client_msg_id: string }).client_msg_id);
      if (answered) await route.fulfill({ json: { ok: true } }); // otherwise the reload cuts it off
    });
    await page.route("**/api/v1/ops/*", (route) => route.fulfill({ json: {
      id: ids[0], kind: "message", target: { path: `/api/v1${path}/messages` }, state: "done", delivered: "yes",
    } }));
    await page.addInitScript((text) => {
      const frames: Frame[] = (window as unknown as Watched).frames = [];
      const look = () => {
        const words = document.querySelector("main")?.innerText ?? "";
        frames.push({ at: Math.round(performance.now()), history: words.includes("Earlier answer."), mine: words.split(text).length - 1 });
        requestAnimationFrame(look);
      };
      requestAnimationFrame(look);
    }, TEXT);
    await page.reload();
    const main = page.locator("main");
    await expect(main).toContainText("Earlier answer.");
    const collapsed = main.locator("[data-composer-collapsed-bar]");
    if (await collapsed.isVisible()) await collapsed.click();
    await main.locator("textarea").first().fill(TEXT);
    const taken = answered ? page.waitForResponse(`**/api/v1${path}/messages`) : undefined;
    await main.getByTestId("composer-send").click();
    await expect.poll(() => ids.length).toBe(1);
    await taken;
    await expect(main.getByText(TEXT)).toHaveCount(1);

    slow = true;
    const first = page.waitForResponse(`**/api/v1${path}/items**`);
    await page.reload();
    await first;
    const answeredAt = await page.evaluate(() => performance.now());
    const watched = () => page.evaluate(() => (window as unknown as Watched).frames);
    await expect.poll(async () => (await watched()).filter((f) => f.at > answeredAt).length).toBeGreaterThan(20); // and drawn
    const frames = await watched();
    expect(frames.some((f) => f.history)).toBe(true);
    expect(frames.filter((f) => f.history && f.mine !== 1)).toEqual([]);

    // the transcript has it: the same one line
    copied = true; slow = false;
    await page.reload();
    await expect(main.getByText(TEXT)).toHaveCount(1);
    await expect.poll(() => page.evaluate(() => Object.keys(localStorage).filter((k) => k.includes("outbox-msg:")))).toEqual([]);
    await expect(main.getByText(TEXT)).toHaveCount(1);
    expect(ids).toHaveLength(1);
  });
}

// The hub kept the message to send later, and the row the page saved said so. The page draws that row at once, and it may be
// long out of date: it covers the message, but what the browser kept of it goes on once the hub's own row is in.
test("a row saved before the reload does not take away a message the hub has let go of since", async ({ page, openApp }) => {
  const path = `/sessions/${MACHINE.id}/${MAIN_SESSION.session_id}`, ids: string[] = [];
  let row: () => Promise<unknown> = async () => {};
  await openApp({ features: ["client_msg_id", "agent_message_hold"] });
  await page.route(`**/api/v1${path}/items**`, (route) => route.fulfill({ json: { items: HISTORY, has_more: false } }).catch(() => {}));
  await page.route(`**/api/v1${path}/messages`, (route) => { ids.push(route.request().postDataJSON().client_msg_id); }); // the reload cuts it off
  await page.route("**/api/v1/ops/*", (route) => route.fulfill({ json: {
    id: ids[0], kind: "message", target: { path: `/api/v1${path}/messages` }, state: "done", delivered: "later",
  } }));
  await page.route((url) => ["/api/v1/assistant", "/api/v1/sessions", `/api/v1${path}`].includes(url.pathname), async (route) => {
    await row();
    const asked = new URL(route.request().url()).pathname;
    await route.fulfill({ json: asked.endsWith("/assistant")
      ? { machine_id: MACHINE.id, main: MAIN_SESSION.session_id, conversations: [MAIN_SESSION], tasks: [], memory: [] }
      : asked.endsWith("/sessions") ? { sessions: [MAIN_SESSION] } : { session: MAIN_SESSION } }).catch(() => {});
  });
  await page.reload();
  const main = page.locator("main"), mine = main.locator("[data-user-bubble]").filter({ hasText: TEXT });
  await expect(main).toContainText("Earlier answer.");
  const collapsed = main.locator("[data-composer-collapsed-bar]");
  if (await collapsed.isVisible()) await collapsed.click();
  await main.locator("textarea").first().fill(TEXT);
  await main.getByTestId("composer-send").click();
  await expect.poll(() => ids.length).toBe(1);
  const saveRow = () => page.evaluate(({ sid, held }) => {
    let n = 0;
    for (const key of Object.keys(localStorage).filter((k) => k.includes("assistant-view:"))) {
      const view = JSON.parse(localStorage.getItem(key)!);
      for (const s of view.assistant?.conversations ?? []) if (s.session_id === sid) { s.undelivered = [held]; n++; }
      localStorage.setItem(key, JSON.stringify(view));
    }
    return n;
  }, { sid: MAIN_SESSION.session_id, held: { id: ids[0], text: TEXT, at: AT, state: "waiting", error: "Away" } });
  expect(await saveRow()).toBeGreaterThan(0);

  let answer!: () => void;
  const hold = () => { const held = new Promise<void>((done) => { answer = done; }); row = () => held; };
  hold();
  await page.reload();
  await expect(main.locator(`[data-undelivered="${ids[0]}"]`)).toBeVisible();
  await expect(mine).toHaveCount(1);
  await later(400);
  const kept = () => page.evaluate((id) => JSON.parse(localStorage.getItem(Object.keys(localStorage).find((k) => k.includes("outbox-msg:") && k.endsWith(id)) ?? "") ?? "{}"), ids[0]);
  expect((await kept()).held).toBe(true); // neither gone nor on its last minute
  answer();
  await expect(main.locator(`[data-outbox="${ids[0]}"]`)).toBeVisible();
  await expect(main.locator(`[data-undelivered="${ids[0]}"]`)).toHaveCount(0);
  await expect(mine).toHaveCount(1);
  await expect(main.getByRole("button", { name: "Retry", exact: true })).toHaveCount(0);
  const { held, acceptedAt } = await kept();
  expect(held).toBe(false);

  // Loaded again 50 seconds into its last minute, over a saved row that still lists it: that minute is not a new one.
  await saveRow();
  hold();
  await page.clock.setFixedTime(new Date(acceptedAt + 50_000));
  await page.reload();
  await expect(main.locator(`[data-undelivered="${ids[0]}"]`)).toBeVisible();
  await expect(mine).toHaveCount(1);
  await later(400);
  expect(await kept()).toMatchObject({ held: false, acceptedAt });
  answer();
  await expect(main.locator(`[data-outbox="${ids[0]}"]`)).toBeVisible();
  await expect(mine).toHaveCount(1);
  expect(await kept()).toMatchObject({ held: false, acceptedAt });
  await page.clock.setFixedTime(new Date(acceptedAt + 61_000));
  await page.reload();
  await expect(main).toContainText("Earlier answer.");
  await expect.poll(kept).toEqual({});
  await expect(mine).toHaveCount(0);
  expect(ids).toHaveLength(1);
});
