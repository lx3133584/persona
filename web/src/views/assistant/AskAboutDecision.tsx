import { useRef, useState } from "react";
import { t } from "../../i18n";
import { api, credentialOwner, errorText } from "../../lib/api";
import { cardAction } from "../../lib/card-actions";
import { conversationPage } from "../../lib/conversation-page";
import { addQuote } from "../../lib/drafts";
import { mainConversationMachine } from "../../lib/feed-cache";
import { setRoute } from "../../lib/feed";
import { whenComposer } from "../../lib/links";
import { ownerHeaders, sameManager, shownManager } from "../../lib/manager-choice";
import { adoptedConversation, adoptConversation } from "../../lib/outbox";
import { navigate } from "../../lib/router";
import { getState } from "../../lib/store";
import { askOptions, taskReviewDecisionAsk, type Todo, type TodoAsk } from "../../lib/todos";
import type { AssistantInfo } from "../../lib/types";
import { hasFinePointer } from "../../lib/viewport";
import { toast } from "../../ui/atoms";

/** The decision text quoted into a discussion composer: question, every option with its consequence, the
 *  recommendation and the standing instruction to keep the decision open. Shared by Ask in main chat and
 *  Ask in direction chat. */
export function decisionDiscussionText(ask: TodoAsk): string {
  const options = askOptions(ask);
  return [
    ask.question || ask.verdict,
    "",
    ...options.map(({ label, leads_to }) => leads_to ? `- ${label}: ${leads_to}` : `- ${label}`),
    "",
    t("assistant-brief.recommend", { option: ask.recommend || options[0]?.label }),
    "",
    t("assistant-decisionrow.ask_discussion_context"),
  ].join("\n");
}

/** Where a question about a waiting card goes, and what it quotes. */
export interface CardQuestion {
  /** The task the card is about, and the assistant that keeps it. */
  task: Pick<Todo, "id" | "title" | "manager">;
  /** The card's words as the composer quotes them; undefined when there is nothing to ask about. */
  text: () => string | undefined;
  disabled: boolean;
  onOpenChat?: () => void;
}

/** Quotes a waiting card into a chat's composer and opens that chat: the main one, or conversation `direction`. The card
 *  keeps waiting; nothing is answered or sent. */
export function useAskInChat({ task, text, disabled, onOpenChat }: CardQuestion, direction?: string) {
  const [busy, setBusy] = useState(false);
  const opening = useRef(false);
  const open = async () => {
    const quoted = disabled || opening.current ? undefined : text();
    if (!quoted) return;
    opening.current = true;
    setBusy(true);
    const owner = credentialOwner();
    try {
      const assistant = await api<AssistantInfo>("/assistant", { headers: ownerHeaders(task.manager) });
      if (owner !== credentialOwner()) return;
      const sid = direction || assistant.main;
      const mid = direction ? directionMachine(assistant, direction) : mainConversationMachine(assistant);
      if (sid ? !mid : !sameManager(task.manager, shownManager())) throw new Error(t("chat-chatview.session_gone"));

      const key = sid ? `${mid}/${sid}` : "persona-new";
      addQuote(key, { task: { id: task.id, title: task.title.replace(/[\r\n]+/g, " ") }, text: quoted });
      if (sid && mid) {
        adoptConversation(task.manager, sid, mid);
        // The owner is switching the composer from an earlier task reply to this discussion.
        setRoute(sid, null);
        navigate(conversationPage(sid, mid, task.manager));
      } else {
        navigate({ name: "persona" });
      }
      onOpenChat?.();
      if (hasFinePointer()) whenComposer(key, (composer) => requestAnimationFrame(() => composer.focus()));
    } catch (e) {
      const error = errorText(e);
      if (owner === credentialOwner()) toast(direction ? t("assistant-decisionrow.ask_in_direction_failed", { error }) : t("assistant-decisionrow.ask_in_main_failed", { error }), "error");
    } finally {
      opening.current = false;
      setBusy(false);
    }
  };
  return { busy, run: () => void open() };
}

/** A direction conversation's computer exactly as PersonaAssistant.conversationHome resolves it: the assistant's own
 *  conversation row, a loaded session row, a hand-off this tab adopted, then the assistant machine. */
function directionMachine(assistant: AssistantInfo, sid: string): string | undefined {
  return assistant.conversations.find((c) => c.session_id === sid)?.machine_id?.trim()
    || Object.values(getState().sessions).flat().find((s) => s.session_id === sid)?.machine_id?.trim()
    || adoptedConversation(sid)?.machine?.trim()
    || assistant.machine_id || mainConversationMachine(assistant);
}

/** Whether a task decision is one to talk over: the owner's to make, with options to choose from. */
const discussable = (todo: Todo, ask?: TodoAsk) => Boolean(ask && askOptions(ask).length && taskReviewDecisionAsk(todo));

/** "Ask in main chat" for a task decision (#14880): quotes the decision into the main conversation's composer and opens it.
 *  A hook, so the decision card puts it in its ⋯ menu (#23314); `available` is false for decisions it does not apply to. */
export function useAskAboutDecision({ todo, ask, disabled, onOpenChat }: { todo: Todo; ask?: TodoAsk; disabled: boolean; onOpenChat?: () => void }) {
  const chat = useAskInChat({ task: todo, text: () => ask && decisionDiscussionText(ask), disabled, onOpenChat });
  return { ...chat, available: discussable(todo, ask) };
}

/** The direction conversation a card's `ask_in_direction` action names (the hub resolves it to a current leader
 *  conversation); "" when the hub offers no such destination. */
export function directionAskTarget(card: unknown): string {
  return cardAction(card, "ask_in_direction")?.target?.trim() || "";
}

/** "Ask in direction chat" for a direction-owned task decision: as {@link useAskAboutDecision}, in the direction leader
 *  conversation the hub names. */
export function useAskAboutDirection({ todo, ask, disabled, onOpenChat }: { todo: Todo; ask?: TodoAsk; disabled: boolean; onOpenChat?: () => void }) {
  const target = directionAskTarget(ask?.card);
  const chat = useAskInChat({ task: todo, text: () => ask && decisionDiscussionText(ask), disabled: disabled || !target, onOpenChat }, target);
  return { ...chat, available: Boolean(target) && discussable(todo, ask), target };
}
