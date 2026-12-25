// @vitest-environment jsdom
// The strip that updates a computer: a build known to be older goes at once, any other is asked about first, and a
// newer one is offered no update, only the way back by its name.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { Machine } from "../../lib/types";

const refresh = vi.fn(() => Promise.resolve());
vi.mock("../../lib/store", async (load) => ({ ...await load<typeof import("../../lib/store")>(), refresh }));

const { MachineDeploy } = await import("./MachineDeploy");

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLDivElement;
let root: Root;
let bodies: unknown[] = [];
const newer = "v0.22.0-126-g7e62c189c3", older = "v0.22.0-108-g5a5fb22349";
const button = (text: string) => [...document.body.querySelectorAll("button")].find((b) => b.textContent === text) ?? null;
const click = async (el: Element | null) => {
  expect(el).not.toBeNull();
  await act(async () => { (el as HTMLElement).click(); await new Promise((r) => setTimeout(r, 0)); });
};
const show = (fields: Partial<Machine>) => act(() => root.render(
  <MachineDeploy machine={{ id: "studio", name: "Studio Mac", online: true, kind: "ssh", can_deploy: true, node_version: newer, node_target: older, ...fields }} />,
));

beforeEach(() => {
  bodies = [];
  vi.stubGlobal("fetch", vi.fn((_url: string, init?: RequestInit) => {
    bodies.push(init?.body ? JSON.parse(String(init.body)) : undefined);
    return Promise.resolve(new Response(JSON.stringify({ ok: true }), { headers: { "Content-Type": "application/json" } }));
  }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
  document.body.innerHTML = "";
  vi.unstubAllGlobals();
});

it("updates an older build at once", async () => {
  show({ node_mismatch: true, node_build_order: "older" });
  await click(button("重新部署"));
  expect(bodies).toEqual([{ asks: true }]);
});

it("offers a newer build no update, and puts the older one back only after saying so", async () => {
  show({ node_mismatch: false, node_build_order: "newer" });
  expect(host.textContent).toContain("比 Persona 服务器新，不用更新");
  expect(button("重新部署")).toBeNull();
  await click(button("换回旧版"));
  expect(bodies).toEqual([]);
  expect(document.body.textContent).toContain("继续会换回较旧的 v0.22.0-108-g5a5fb22349");
  await click(button("取消"));
  expect(bodies).toEqual([]);
  await click(button("换回旧版"));
  await click(document.body.querySelector("[data-testid=replace-confirm]"));
  expect(bodies).toEqual([{ asks: true, confirmed: { node_version: newer, node_target: older } }]);
});

it("asks before replacing a build that may be the newer one", async () => {
  show({ node_mismatch: true, node_build_order: "unclear" });
  expect(host.textContent).toContain("版本不同，分不清哪个更新");
  await click(button("重新部署"));
  expect(bodies).toEqual([]);
  await click(document.body.querySelector("[data-testid=replace-confirm]"));
  expect(bodies).toEqual([{ asks: true, confirmed: { node_version: newer, node_target: older } }]);
});

it("sends the two builds it asked about, whatever they are by the time of the yes, and reads the computer again when refused", async () => {
  show({ node_mismatch: true, node_build_order: "unclear" });
  await click(button("重新部署"));
  show({ node_mismatch: true, node_build_order: "older", node_version: "v0.22.0-90-g1111111111", node_target: "v0.22.0-130-g2222222222" });
  const dialog = document.body.querySelector("[role=dialog]");
  expect(dialog?.textContent).toContain(newer);
  expect(dialog?.textContent).toContain(older);
  expect(dialog?.textContent).not.toContain("g2222222222");
  vi.mocked(fetch).mockImplementationOnce((_url, init) => {
    bodies.push(JSON.parse(String(init?.body)));
    return Promise.resolve(new Response(JSON.stringify({ error: "请刷新后重新确认", code: "node_builds_changed" }), { status: 409, headers: { "Content-Type": "application/json" } }));
  });
  refresh.mockClear();
  await click(document.body.querySelector("[data-testid=replace-confirm]"));
  expect(bodies).toEqual([{ asks: true, confirmed: { node_version: newer, node_target: older } }]);
  expect(refresh).toHaveBeenCalledOnce();
});

it("shows nothing once both run the same build", () => {
  show({ node_mismatch: false });
  expect(host.textContent).toBe("");
});
