// Restoring an archived chat (docs/web/web.md "Archived agents"; shared cases in spec/fixtures/archived-chat). A Persona
// conversation and an Agent session are archived in separate ledgers: the Agent route refuses a conversation with 400.
import { api, enc, errorText } from "./api";
import { appArchiveDeps, restoreAgent } from "./agent-archives";
import { conversationListBucket } from "./conversation-origins";
import { sessionTitle } from "./format";
import { refreshAssistant, setConversationArchived } from "./store";
import { t } from "../i18n";
import type { Session } from "./types";

async function restoreConversation(s: Session): Promise<void> {
  try {
    await api(`/assistant/conversations/${enc(s.session_id)}/unarchive`, { method: "POST", json: {} });
    setConversationArchived(s.machine_id, s.session_id, false);
    appArchiveDeps.notify(t("conversation-menu.unarchived", { title: sessionTitle(s) }), "ok");
  } catch (e) {
    appArchiveDeps.notify(t("lib-agent-archives.restore_failed", { error: errorText(e) }), "error");
  }
  await refreshAssistant().catch(() => {});
}

/** A chat that handles an Inbox item. The hub marks it archived by where it comes from, pinned or not, to keep it out of
 *  Recent: nobody archived it, and a restore would change nothing. */
export function handlesInboxItem(s: Session): boolean {
  return Boolean(s.assistant) && (s.origin === "inbox" || conversationListBucket(s) === "inbox");
}

/** Brings an archived chat back through the archive that holds it. */
export async function restoreArchived(s: Session): Promise<void> {
  await (s.assistant ? restoreConversation(s) : restoreAgent(s, appArchiveDeps));
}
