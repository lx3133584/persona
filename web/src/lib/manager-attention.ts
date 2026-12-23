// What waits for the user at each assistant (docs/assistant/managers.md "Clients"): the switcher's count beside the other
// assistants and the dot on the sidebar's avatar. A count is the agents waiting and the cards of the assistant's own
// conversations, each from its counts view (lib/counts-view.ts waitingCount), plus the assistant's inbox items that need
// the user (`inbox_needs_you` of the roster; a hub without it: none). What an older assistant's view does not have is
// counted here from what the hub already pushes: sessions and cards carry their `manager`.
import { useMemo } from "react";
import type { AgentMutes } from "./agent-groups";
import { stateOf } from "./format";
import { requestHome, requestHomeMachine } from "./child-sessions";
import { supervisorHeld, supervisorHeldOnly } from "./supervisor-held";
import { useShownManager } from "./manager-choice";
import { installedManagers, ownerIn, switcherShowsSeveral, useRoster, type ManagerList } from "./managers";
import { isMuted } from "./session-actions";
import { directoryVisibleCards, useCompleteAgentSessions, useFullAgentSessions } from "./sessions";
import { currentCountsHub, servedCounts, waitingCount } from "./counts-view";
import { useStore } from "./store";
import type { Interaction, Session } from "./types";

const NO_MUTES: AgentMutes = { spaces: [], sessions: [] };

/** The agents waiting for the user, per manager id (the same rule on every client): a session of the manager that is
 *  not a quiet task's and not muted, with a pending card or in Needs you, counts once however many cards it has; a
 *  pending card on no session (a script's request) counts by itself. A card is muted as in the Inbox's list of agents
 *  waiting (lib/inbox.ts interactionMuted): its session, or its session's space, is. The assistant's own conversations
 *  count by their cards only, as the sidebar's Needs you leaves them out. */
export function waitingAgents(list: ManagerList, sessions: readonly Session[], interactions: readonly Interaction[], mutes: AgentMutes = NO_MUTES): Record<string, number> {
  return Object.fromEntries([...waitingRows(list, sessions, interactions, mutes)].map(([id, keys]) => [id, keys.size]));
}

/** waitingAgents' rows, per manager id: `<machine>/<session>`, or `card:<id>` for a card on no session, each with the
 *  card it was counted by (none: its state alone). */
function waitingRows(list: ManagerList, sessions: readonly Session[], interactions: readonly Interaction[], mutes: AgentMutes): Map<string, Map<string, string | undefined>> {
  const waiting = new Map<string, Map<string, string | undefined>>();
  const add = (manager: string | undefined, key: string, card?: string) => {
    const id = ownerIn(list, manager);
    if (!waiting.has(id)) waiting.set(id, new Map());
    const rows = waiting.get(id)!;
    if (!rows.has(key)) rows.set(key, card);
  };
  const keyOf = (mid: string, sid: string) => `${mid}/${sid}`;
  const scopedKey = (manager: string | undefined, key: string) => JSON.stringify([ownerIn(list, manager), key]);
  const byKey = new Map(sessions.map((s) => [scopedKey(s.manager, keyOf(s.machine_id, s.session_id)), s]));
  const counted = (s: Session) => !s.quiet && !isMuted(s, mutes);
  // an agent waiting only on cards its task's supervisor holds, and those cards, are not the user's yet (lib/supervisor-held.ts)
  const held = supervisorHeldOnly(interactions);
  for (const s of sessions) {
    if (s.assistant) continue;
    const key = keyOf(s.machine_id, s.session_id);
    const waits = s.view ? s.view.counted : counted(s) && stateOf(s) === "needs_you" && !held.has(key);
    if (waits) add(s.manager, key);
  }
  for (const ix of interactions) {
    if (ix.mirror_of || supervisorHeld(ix)) continue;
    if (!ix.session_id) {
      add(ix.manager, `card:${ix.id}`, ix.id);
      continue;
    }
    // a child session's card counts for its parent (#5120): one agent waiting, however many of its children ask
    const homeMid = requestHomeMachine(ix);
    const home = requestHome(ix);
    const key = keyOf(homeMid, home);
    const s = byKey.get(scopedKey(ix.manager, key));
    // a session not in the list (not read yet): muted by its own switch only, as interactionMuted does
    if (s?.view && !s.assistant) continue;
    if (s ? !counted(s) : isMuted({ machine_id: homeMid, session_id: home }, mutes)) continue;
    add(ix.manager, key, ix.id);
  }
  return waiting;
}

/** The Persona conversations of `sessions`, as `<machine>/<session>` with whose they are. */
function personaConversations(list: ManagerList, sessions: readonly Session[]): (manager: string | undefined, key: string) => boolean {
  const keys = new Set(sessions.filter((s) => s.assistant).map((s) => JSON.stringify([ownerIn(list, s.manager), `${s.machine_id}/${s.session_id}`])));
  return (manager, key) => keys.has(JSON.stringify([ownerIn(list, manager), key]));
}

/** The Persona conversations among waitingAgents: the ones of `sessions` with a card of their own. */
function personaConversationCards(list: ManagerList, sessions: readonly Session[], interactions: readonly Interaction[], mutes: AgentMutes): Record<string, number> {
  const isPersona = personaConversations(list, sessions);
  const cards = interactions.filter((ix) => ix.session_id && isPersona(ix.manager, `${requestHomeMachine(ix)}/${requestHome(ix)}`));
  return waitingAgents(list, sessions.filter((s) => s.assistant), cards, mutes);
}

/** Each installed assistant's count: what waits for the user there plus its inbox items that need the user (none where
 *  the roster has no `inbox_needs_you`). `served`: the counts its view has (lib/counts-view.ts servedCounts); a count it
 *  has not is made here. `conversations`: the complete list, which tells a Persona conversation's card from an Agent's
 *  (`sessions`, the Agents' list, has no Persona conversations). */
export function managerBadges(list: ManagerList, sessions: readonly Session[], interactions: readonly Interaction[], mutes: AgentMutes = NO_MUTES, served?: (manager: string) => ReturnType<typeof servedCounts>, conversations: readonly Session[] = sessions): Record<string, number> {
  const rows = waitingRows(list, sessions, interactions, mutes);
  const isPersona = personaConversations(list, conversations);
  let persona: Record<string, number> | undefined;
  return Object.fromEntries(installedManagers(list).map((m) => {
    const { agents, cards } = served?.(m.id) ?? {};
    const own = [...(rows.get(m.id) ?? [])];
    const ownAgents = own.filter(([key]) => !isPersona(m.id, key));
    const waiting = waitingCount(
      agents ?? { n: ownAgents.length, keys: ownAgents.flatMap(([, card]) => (card ? [{ id: `card:${card}` }] : [])) },
      cards ?? { n: agents ? (persona ??= personaConversationCards(list, conversations, interactions, mutes))[m.id] ?? 0 : own.length - ownAgents.length },
    );
    return [m.id, waiting + Math.max(0, m.inbox_needs_you ?? 0)];
  }));
}

const NONE: Record<string, number> = {};

/** Switcher badges and their complete session reads are enabled only when the switcher lists several assistants. */
export function useManagerBadges(): Record<string, number> {
  const roster = useRoster();
  const several = switcherShowsSeveral(roster);
  const { sessions } = useFullAgentSessions(several, true);
  const complete = useCompleteAgentSessions(several, true).sessions;
  const interactions = useStore((s) => directoryVisibleCards(s.interactions));
  const mutes = useStore((s) => s.mutes);
  const counts = useStore((s) => ({ views: s.countsViews, features: s.features }));
  return useMemo(() => (several ? managerBadges(roster, sessions, interactions, mutes,
    (id) => servedCounts(counts.views, currentCountsHub(), counts.features, roster, id), complete) : NONE),
  [several, roster, sessions, complete, interactions, mutes, counts]);
}

/** Whether the sidebar avatar shows a waiting dot. Returns false with one visible assistant because there is nobody
 *  else to switch to. */
export function useOthersWaiting(): boolean {
  const badges = useManagerBadges();
  const current = useShownManager();
  return Object.entries(badges).some(([id, n]) => id !== current && n > 0);
}
