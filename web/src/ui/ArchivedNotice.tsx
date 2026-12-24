import { useState } from "react";
import { t } from "../i18n";
import { formatArchiveSource } from "../lib/archive-source";
import { handlesInboxItem, restoreArchived } from "../lib/conversation-archives";
import type { Session } from "../lib/types";
import { Button } from "./atoms";
import { Icon } from "./icons";

/** An archived chat, an agent's or a Persona conversation: it is out of the lists until restored or used again. */
export default function ArchivedNotice({ session }: { session: Session }) {
  const [busy, setBusy] = useState(false);
  if (handlesInboxItem(session)) return null;
  const source = formatArchiveSource(session.archive_source);
  const headline = session.read_only_reason || t(session.assistant ? "chat-closed.archived_chat" : "chat-closed.archived");
  return <div role="status" data-archived-notice className="flex shrink-0 items-center gap-2 border-b border-line bg-inset px-3 py-2 text-xs text-ink-2">
    <Icon name="archive" size={13} className="shrink-0 text-ink-3" />
    <span className="min-w-0 flex-1 break-words">
      {headline}
      {source && <span data-archived-source className="text-ink-3">{" · "}{source}</span>}
    </span>
    <Button tone="quiet" icon="undo" busy={busy} onClick={() => { setBusy(true); void restoreArchived(session).finally(() => setBusy(false)); }}>{t("agents-archives.restore")}</Button>
  </div>;
}
