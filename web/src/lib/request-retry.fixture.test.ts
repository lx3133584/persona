// @vitest-environment jsdom
// The shared cases of asking the hub again through a gap (spec/fixtures/request-retry), played against the real api and
// Stop: how many requests go out, that a Stop's is one, and that it ends in its time.
import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api } from "./api";
import { interruptAgent } from "./interrupt-agent";
import { OP_HEADER } from "./ops";
import { sendToSession } from "./outbox";

type Meet = "unreachable" | { status: number; body: unknown };
interface Case { name: string; meets: Meet[]; tries: number; ok: boolean }
const fixture = JSON.parse(readFileSync(resolve(__dirname, "../../../spec/fixtures/request-retry/cases.json"), "utf8")) as {
  read_waits_ms: number[]; stop_limit_s: number; read: Case[];
  stop: { name: string; meet: Meet | "silence"; after_s?: number; end: string }[];
};

const fetcher = vi.fn();
async function answer(m: Meet) {
  if (m === "unreachable") throw new TypeError("Failed to fetch");
  return { ok: m.status < 400, status: m.status, text: async () => (typeof m.body === "string" ? m.body : JSON.stringify(m.body)) };
}
function hub(meets: Meet[]) {
  let n = 0;
  fetcher.mockReset().mockImplementation(async () => {
    const m = meets[n++];
    if (!m) throw new Error("one request more than the case has");
    return answer(m);
  });
}

/** Runs `ask` with its waits passing at once; whether it was answered, and when each request went out. */
async function play(ask: () => Promise<unknown>) {
  const start = Date.now(), at: number[] = [];
  const impl = fetcher.getMockImplementation()!;
  fetcher.mockImplementation((...args) => { at.push(Date.now() - start); return impl(...args); });
  const ok = ask().then(() => true, () => false);
  await vi.advanceTimersByTimeAsync(120_000);
  return { ok: await ok, at };
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubEnv("MODE", "production"); // a read's retries are off under Vitest
  vi.stubGlobal("fetch", fetcher);
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.unstubAllEnvs();
});

describe("a read through a gap", () => {
  it.each(fixture.read)("$name", async (c) => {
    hub(c.meets);
    const { ok, at } = await play(() => api("/sessions"));
    expect({ ok, tries: at.length }).toEqual({ ok: c.ok, tries: c.tries });
    let due = 0;
    expect(at).toEqual(at.map((_, i) => (due += i ? fixture.read_waits_ms[i - 1] : 0)));
  });
});

describe("Stop", () => {
  const stops = () => fetcher.mock.calls.filter(([url]) => String(url).endsWith("/interrupt"));
  const op = (n: number) => new Headers((stops()[n][1] as RequestInit).headers).get(OP_HEADER);
  const HOUR = 3_600_000;

  it.each(fixture.stop)("$name", async (c) => {
    fetcher.mockReset().mockImplementation((_url: string, init?: RequestInit) => new Promise((yes, no) => {
      init?.signal?.addEventListener("abort", () => no(init.signal!.reason));
      if (c.meet !== "silence") setTimeout(() => answer(c.meet as Meet).then(yes, no), (c.after_s ?? 0) * 1000);
    }));
    const start = Date.now();
    let over = Infinity;
    const end = interruptAgent("m1", c.name).then(() => "stopped", () => "failed").finally(() => { over = Date.now() - start; });
    await vi.advanceTimersByTimeAsync(HOUR);
    expect(await end).toBe(c.end);
    expect(over).toBeLessThanOrEqual(fixture.stop_limit_s * 1000);
    expect(over).toBeGreaterThanOrEqual((c.meet === "silence" ? fixture.stop_limit_s : c.after_s ?? 0) * 1000);
    expect(fetcher).toHaveBeenCalledOnce(); // no other try, whatever runs by then
    expect(op(0)).toBeTruthy();
  });

  it("asked twice while on its way is one Stop, and pressed again after it failed another", async () => {
    fetcher.mockReset().mockRejectedValue(new TypeError("Failed to fetch"));
    await Promise.allSettled([interruptAgent("m1", "twice"), interruptAgent("m1", "twice")]);
    expect(stops()).toHaveLength(1);
    await interruptAgent("m1", "twice").catch(() => {});
    expect(stops()).toHaveLength(2);
    expect(op(1)).not.toBe(op(0));
  });

  it("holds back no message written meanwhile", async () => {
    fetcher.mockReset().mockImplementation((url: string) => String(url).endsWith("/interrupt") ? new Promise(() => {}) : answer({ status: 200, body: { ok: true } }));
    void interruptAgent("m1", "then").catch(() => {});
    void sendToSession("m1", "then", { text: "Now write the notes" });
    await vi.advanceTimersByTimeAsync(100);
    expect(fetcher.mock.calls.map(([url]) => String(url).split("/").at(-1))).toEqual(["interrupt", "messages"]);
  });
});
