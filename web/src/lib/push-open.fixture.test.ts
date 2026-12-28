// spec/fixtures/push-open: what a tap on a push opens, the same on the web and the iPhone.
import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { pushUrl, readPushMessage } from "./sw-push";

interface PushOpenCase {
  name: string;
  push: Record<string, unknown>;
  opens: string;
  /** The same page with the view the web adds to it. */
  web_opens?: string;
}

const fixture = JSON.parse(readFileSync(new URL("../../../spec/fixtures/push-open/cases.json", import.meta.url), "utf8")) as { version: number; cases: PushOpenCase[] };

describe("spec/fixtures/push-open", () => {
  it("has the version this test reads", () => expect(fixture.version).toBe(1));

  for (const c of fixture.cases) {
    it(c.name, () => {
      if (c.web_opens) expect(c.web_opens.split("?")[0]).toBe(c.opens);
      expect(pushUrl(readPushMessage(c.push), "https://hub.example/")).toBe(`https://hub.example${c.web_opens ?? c.opens}`);
    });
  }
});
