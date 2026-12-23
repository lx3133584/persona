// The view-owned automatic draft cache is reset between test files just like the headless Inbox stores.
import { beforeEach } from "vitest";
import { generatedReplies, heldDrafts } from "./draft-cache";

beforeEach(() => {
  generatedReplies.clear();
  heldDrafts.clear();
});
