// A task's linked Agent sessions as the Tasks page reads them (TaskDetailView's Agents section, the session pane and
// the tree's hover card, #30043): which are still on it, which are past, and which one the page shows first.
import { t } from "../../i18n";
import { stateName } from "../../lib/state-labels";
import { todoAgentState, type TodoAgent } from "../../lib/todos";
import type { AgentState, Session } from "../../lib/types";

type Lookup = (mid: string, sid: string) => Session | undefined;

export interface LinkedAgents {
  activeAgents: Array<{ agent: TodoAgent; state: AgentState }>;
  historyAgents: Array<{ agent: TodoAgent; pillLabel: string }>;
}

/** Which linked session the page shows first: the one that most needs a look. */
const OPEN_FIRST: readonly AgentState[] = ["needs_you", "working", "unread"];

export const agentRefOf = (agent: Pick<TodoAgent, "machine_id" | "session_id">): string => `${agent.machine_id}/${agent.session_id}`;

/**
 * A linked session stays in the active list while it is still there (working, needs you, unread or seen), in link
 * order, so a row never moves when its turn ends or the user reads it; the state is its pill. Released sessions,
 * stopped ones, and (on a done task) everything not running go to past sessions, and so do the `ended` ones (their refs,
 * ended-agents.ts): archived, or gone from the hub.
 */
export function splitLinkedAgents(agents: readonly TodoAgent[] | undefined, doneAt: string | null | undefined, lookup: Lookup, ended?: ReadonlySet<string>): LinkedAgents {
  const active: LinkedAgents["activeAgents"] = [];
  const history: LinkedAgents["historyAgents"] = [];
  for (const ag of agents ?? []) {
    if (ag.released_at || ag.dismissed_at) {
      history.push({ agent: ag, pillLabel: t("tasks-core.agent_released") });
      continue;
    }
    const session = lookup(ag.machine_id, ag.session_id);
    if (session) {
      const st = todoAgentState(ag, session, lookup);
      const running = st === "working" || st === "needs_you";
      if (st === "offline" || (doneAt && !running)) history.push({ agent: ag, pillLabel: stateName(st) });
      else active.push({ agent: ag, state: st });
    } else if (doneAt || ended?.has(agentRefOf(ag))) {
      history.push({ agent: ag, pillLabel: t("tasks-core.agent_ended") });
    } else {
      active.push({ agent: ag, state: "unknown" });
    }
  }
  return { activeAgents: active, historyAgents: history };
}

/**
 * Whether somebody is on the task, so that its page has Open and not Hand to Agent. `idle` is why the hub says the task is
 * idle: once it says that nobody works on it (`stopped`), an Agent whose row here cannot tell that it is gone (one that ended
 * on a model error, one not read) does not count; one at work, or waiting for the owner, does. One that ended is among the
 * past ones, whatever the hub says of the task. The app's `TaskLinkedAgents.attended`.
 */
export function attended({ activeAgents }: LinkedAgents, idle: string | undefined): boolean {
  return activeAgents.some(({ state }) => idle !== "stopped" || state === "working" || state === "needs_you");
}

/** The session the header's Open (and the session pane) goes to first: the one that most needs a look, else the first linked. */
export function primaryActiveAgent(activeAgents: LinkedAgents["activeAgents"]): TodoAgent | undefined {
  for (const want of OPEN_FIRST) {
    const hit = activeAgents.find((a) => a.state === want);
    if (hit) return hit.agent;
  }
  return activeAgents[0]?.agent;
}

/** The most recently linked of the past sessions. */
export function latestHistoryAgent(historyAgents: LinkedAgents["historyAgents"]): TodoAgent | undefined {
  let latest: TodoAgent | undefined;
  let latestAt = -Infinity;
  for (const { agent } of historyAgents) {
    const at = Date.parse(agent.linked_at || "") || 0;
    if (!latest || at >= latestAt) {
      latest = agent;
      latestAt = at;
    }
  }
  return latest;
}

/**
 * The Agent the session pane shows for a task: the one picked with Show here while it is still linked, else the
 * primary active one, else the latest past one; none when nothing was ever linked.
 */
export function paneAgentOf(linked: LinkedAgents, picked: string | undefined): TodoAgent | undefined {
  if (picked) {
    const hit = [...linked.activeAgents.map((a) => a.agent), ...linked.historyAgents.map((a) => a.agent)].find((a) => agentRefOf(a) === picked);
    if (hit) return hit;
  }
  return primaryActiveAgent(linked.activeAgents) ?? latestHistoryAgent(linked.historyAgents);
}

/** The state a folded session pane's toggle marks with its dot: needs you, working or finished and not looked at. */
export type PaneDotState = "needs_you" | "working" | "unread";

export function paneDotState(state: AgentState | undefined): PaneDotState | undefined {
  return state === "needs_you" || state === "working" || state === "unread" ? state : undefined;
}
