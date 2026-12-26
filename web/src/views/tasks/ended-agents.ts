// Which of a task's linked Agents the hub has no session of any more: archived, or gone. The page's sessions leave both out,
// as they do one that is not read yet, so an open task's page asks the hub for each by its id, as the app does
// (LinkedAgentRows.swift): the exact lookup answers with no row for either.
import { useEffect, useMemo, useState } from "react";
import { api } from "../../lib/api";
import { SESSIONS_LOOKUP_FEATURE } from "../../lib/runtime-list";
import { useStore } from "../../lib/store";
import type { SessionLookup, TodoAgent } from "../../lib/todos";
import type { Session } from "../../lib/types";
import { agentRefOf } from "./task-linked-agents";

const NONE: ReadonlySet<string> = new Set();

/** The refs (agentRefOf) of the `agents` that ended. Asked again with each read of the task; an answer stands until the next
 *  one, and a lookup that fails says nothing. Nothing is asked of a hub without the exact lookup, or for a closed task. */
export function useEndedAgents(agents: readonly TodoAgent[] | undefined, closed: boolean, lookup: SessionLookup): ReadonlySet<string> {
  const asks = useStore((s) => s.features.includes(SESSIONS_LOOKUP_FEATURE)) && !closed;
  const missing = useMemo(
    () => asks ? (agents ?? []).filter((a) => !a.released_at && !a.dismissed_at && !lookup(a.machine_id, a.session_id)) : [],
    [asks, agents, lookup],
  );
  const refs = missing.map(agentRefOf).join("\n");
  const [ended, setEnded] = useState(NONE);
  useEffect(() => {
    if (!missing.length) return;
    const controller = new AbortController();
    for (const agent of missing) {
      const ref = agentRefOf(agent);
      const query = new URLSearchParams({ summary: "1", limit: "1", machine_id: agent.machine_id, session_id: agent.session_id });
      api<{ sessions?: Session[] }>(`/sessions?${query}`, { signal: controller.signal }).then(({ sessions }) => {
        if (controller.signal.aborted || !sessions) return;
        const gone = !sessions.some((s) => s.machine_id === agent.machine_id && s.session_id === agent.session_id);
        setEnded((was) => {
          if (was.has(ref) === gone) return was;
          const next = new Set(was);
          if (gone) next.add(ref);
          else next.delete(ref);
          return next;
        });
      }).catch(() => undefined); // not known then: the next read of the task asks again
    }
    return () => controller.abort();
    // `missing` is a new list with every push about any session: the ones it names decide, and each read of the task (`agents`)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [refs, agents]);
  return ended;
}
