// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { MODULES } from "../modules";
import { parse, routePath } from "./router";

describe("stored Health conversations", () => {
  it("keeps the message target on a read-only conversation link", () => {
    const r = parse("/tracks/health/c1", "?at=u1%230");
    expect(r).toEqual({ name: "track", slug: "health", sid: "c1", at: "u1#0" });
    expect(routePath(r)).toBe("/tracks/health/c1?at=u1%230");
    expect(parse("/health/c1", "?at=u1%230")).toEqual({ name: "track", slug: "health", sid: "c1", at: "u1#0" });
  });

  it("does not offer a module, a new chat, records, or training pages", () => {
    expect(MODULES.some((m) => m.id === "health")).toBe(false);
    for (const path of ["/health", "/health/new", "/tracks/health", "/tracks/health/new", "/extension/-health-intake/pages", "/plugin/-health-intake/pages"]) {
      expect(parse(path).name, path).toBe("not-found");
    }
  });
});
