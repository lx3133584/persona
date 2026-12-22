import { describe, expect, it } from "vitest";
import { imeKey } from "./ime";

describe("imeKey", () => {
  const idle = { active: false };
  it("is the input method's while composing, on Safari's 229, on Process key, and during compositionstart..end", () => {
    expect(imeKey({ isComposing: true }, idle)).toBe(true);
    expect(imeKey({ keyCode: 229 }, idle)).toBe(true);
    expect(imeKey({ key: "Process", keyCode: 0 }, idle)).toBe(true);
    expect(imeKey({ keyCode: 13 }, { active: true })).toBe(true);
  });
  it("is the person's own key immediately once composition ends", () => {
    expect(imeKey({ keyCode: 13 }, idle)).toBe(false);
    expect(imeKey({ key: "Enter", keyCode: 13, isComposing: false }, { active: false })).toBe(false);
  });
});
