// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import { api } from "./api";
import { usePanelQuotas } from "./panel-quotas";
import { type LauncherQuotaAnswer, weeklyQuota } from "./quota";

const usage = vi.hoisted(() => ({
  accounts: [{
    id: "one", provider: "codex", name: "Example one", sampled_at: "2026-12-23T05:59:00Z", local: true,
    windows: [
      { label: "5h", window_minutes: 300, used_percent: 10, resets_at: "2099-01-01T00:00:00Z" },
      { label: "7d", window_minutes: 10080, used_percent: 60, resets_at: "2099-01-01T00:00:00Z" },
    ],
  }],
}));
vi.mock("./usage-windows", async (original) => ({ ...(await original<typeof import("./usage-windows")>()), useUsageWindows: () => usage.accounts }));
vi.mock("./api", async (original) => ({ ...(await original<typeof import("./api")>()), api: vi.fn() }));

/** What the panel has for `codex`, a launcher with no gateway, once the hub has answered. */
async function panel(answer: LauncherQuotaAnswer): Promise<LauncherQuotaAnswer | undefined> {
  vi.mocked(api).mockResolvedValue(answer);
  let got: LauncherQuotaAnswer | undefined;
  const providers = [{ id: "codex" }];
  const launchers = [{ name: "codex", agent: "codex", source: "path" }];
  function Probe() {
    got = usePanelQuotas("desk", providers, launchers).codex;
    return null;
  }
  const root = createRoot(document.createElement("div"));
  await act(async () => root.render(<Probe />));
  await act(async () => root.unmount());
  return got;
}

it("shows the week the hub says for a subscription launcher, as iOS does, over the windows this page read", async () => {
  (globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  const told = await panel({ unsupported: true, weekly: { label: "7d", remaining_percent: 5, level: "danger" } });
  expect(weeklyQuota(told)).toMatchObject({ remaining: 5, tone: "red" });
  expect(told?.quota?.budget?.map((w) => w.label)).toEqual(["5h", "7d"]);
  // An older hub says none: the page's own reading.
  expect(weeklyQuota(await panel({ unsupported: true }))).toMatchObject({ remaining: 40, tone: "accent" });
});
