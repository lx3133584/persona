// Content below a direction’s disclosure, loaded only when opened.
import { memo, useMemo, useState } from "react";
import { t } from "../i18n";
import {
  filedSessionRoute,
  filedSessionStanding,
  filedSessionTitle,
  orderFiledSessions,
} from "../lib/direction-sessions";
import { directionAgentNodes, directionTaskNode } from "../lib/direction-agent-tree";
import { DIRECTION_STATE_TONE, directionStateName, type Direction, type DirectionFiledSession, type DirectionTask } from "../lib/direction-tree";
import { href, type Route } from "../lib/router";
import { stateName } from "../lib/state-labels";
import { useStore } from "../lib/store";
import type { Session } from "../lib/types";
import { Collapse, cx, SidebarFoldChevron } from "../ui/atoms";
import { Icon } from "../ui/icons";
import { useRpgRoleIcons } from "../ui/RpgRoleIcon";
import { StatusMark } from "../ui/StatusMark";
import type { GoFn, RegFn } from "./SidebarParts";
import { SidebarFooterLink } from "./shell/navigation/SidebarRows";
import { NAV_CONVERSATION_DIRECTION_DETAILS } from "./sidebar-placements";
import { ConversationAgentRow, TreeTodoRows } from "./SidebarTree";

interface SidebarDirectionFiledProps {
  directionId: string;
  hasTasks: boolean;
  showDirectionDetails?: boolean;
  sessions: readonly DirectionFiledSession[];
  agentSessions: readonly Session[];
  reg: RegFn;
  hover: (k: string | null) => void;
  go: GoFn;
}

const NO_CONVERSATIONS: readonly Session[] = [];

const SidebarDirectionFiled = memo(function SidebarDirectionFiled({
  directionId,
  hasTasks,
  showDirectionDetails = true,
  sessions,
  agentSessions,
  reg,
  hover,
  go,
}: SidebarDirectionFiledProps) {
  const conversations = useStore((s) => s.assistant?.conversations ?? NO_CONVERSATIONS);
  const rpgIcons = useRpgRoleIcons();
  const liveByKey = useMemo(
    () => new Map(agentSessions.map((s) => [`${s.machine_id}/${s.session_id}`, s])),
    [agentSessions],
  );
  const ordered = useMemo(() => orderFiledSessions(sessions), [sessions]);
  const detailRoute: Route = { name: "todos", direction: directionId };
  const viewAllKey = `d:${directionId}:all`;

  return (
    <>
      {ordered.length > 0 && (
        <div data-direction-filed-list={directionId} className={cx("flex flex-col gap-px", hasTasks && "mt-1 border-t border-line/70 pt-1")}>
          {ordered.map((s) => {
            const key = `${s.machine_id}/${s.session_id}`;
            const rowK = `d:${directionId}:f:${key}`;
            const live = liveByKey.get(key) ?? conversations.find((c) => c.session_id === s.session_id);
            const route = filedSessionRoute(s, live, conversations);
            const title = filedSessionTitle(s, live, t("direction-sessions.agent_fallback"));
            const standing = filedSessionStanding(s, live?.state);
            const word = standing.kind === "state" ? stateName(standing.state) : "";
            const tone = standing.kind === "state"
              ? standing.state === "needs_you"
                ? "text-status-needs-ink"
                : standing.state === "working"
                  ? "text-orange"
                  : "text-ink-3"
              : "text-ink-3";
            return (
              <a
                key={key}
                ref={reg(rowK)}
                href={href(route)}
                onClick={go(route)}
                onMouseEnter={() => hover(rowK)}
                data-direction-filed={key}
                aria-label={word ? `${title}, ${word}` : title}
                className="relative z-10 flex min-h-[var(--sidebar-row)] items-center gap-2 rounded-control py-1 sidebar-branch-start sidebar-direction-end text-tree-row text-ink transition-colors focus-visible:outline-2 focus-visible:outline-accent"
              >
                {rpgIcons && <rpgIcons.RpgRoleIcon role={rpgIcons.sessionRpgRole(live)} size={18} />}
                <StatusMark state={standing.dot} size="sm" label={false} />
                <span className="min-w-0 flex-1 truncate">{title}</span>
                {word && (
                  <span className={cx("shrink-0 text-submeta font-medium whitespace-nowrap", tone)}>
                    {word}
                  </span>
                )}
              </a>
            );
          })}
        </div>
      )}
      {showDirectionDetails && (
        <SidebarFooterLink
          ref={reg(viewAllKey)}
          href={href(detailRoute)}
          onClick={go(detailRoute)}
          onMouseEnter={() => hover(viewAllKey)}
          data-direction-view-all={directionId}
          data-ui-placement={NAV_CONVERSATION_DIRECTION_DETAILS}
          align="branch"
          label={t("external-sources.direction_details")}
        />
      )}
    </>
  );
});

function SidebarDirectionFoldedTodos({
  directionId,
  mode,
  tasks,
  count,
  hasActive,
  reg,
  hover,
  go,
}: {
  directionId: string;
  mode: "pinned" | "main" | "conversation";
  tasks: readonly DirectionTask[];
  count: number;
  hasActive: boolean;
  reg: RegFn;
  hover: (k: string | null) => void;
  go: GoFn;
}) {
  const [open, setOpen] = useState(false);
  if (count <= 0) return null;
  const allTodosRoute: Route = mode === "pinned"
    ? { name: "todos", direction: directionId }
    : mode === "main"
      ? { name: "todos", view: "list" }
      : { name: "todos", view: "list", conversation: directionId };
  const allTodosKey = `d:${directionId}:folded:all`;
  return (
    <div data-direction-folded={directionId} className={cx("flex flex-col gap-px", hasActive && "mt-1 border-t border-line/70 pt-1")}>
      <button
        type="button"
        data-direction-folded-toggle={directionId}
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
        className="sidebar-row relative z-10 flex min-w-0 items-center gap-1.5 rounded-control px-2 text-left text-submeta font-medium text-ink-3 transition-colors hover:bg-hover hover:text-ink-2 focus-visible:outline-2 focus-visible:outline-accent [@media(pointer:coarse)]:min-h-11"
      >
        <SidebarFoldChevron open={open} size={9} className="shrink-0 opacity-80" />
        <span className="min-w-0 flex-1 truncate">{t("sidebar.waiting_and_todos", { count })}</span>
      </button>
      <Collapse open={open} sidebarFold>
        <div className="flex flex-col gap-px pl-3" inert={!open || undefined}>
          {tasks.map((task) => {
            const route: Route = { name: "todos", id: task.id };
            const rowK = `d:${directionId}:folded:${task.id}`;
            const label = directionStateName(task.state, task.wait_kind);
            return (
              <a
                key={task.id}
                ref={reg(rowK)}
                href={href(route)}
                onClick={go(route)}
                onMouseEnter={() => hover(rowK)}
                data-direction-folded-task={task.id}
                className="sidebar-row relative z-10 flex min-w-0 items-center gap-1.5 rounded-control px-2 text-tree-row text-ink-2 transition-colors hover:bg-hover hover:text-ink focus-visible:outline-2 focus-visible:outline-accent [@media(pointer:coarse)]:min-h-11"
              >
                <Icon name="todo" size={12} className="shrink-0 text-ink-3" />
                <span className="min-w-0 flex-1 truncate">{task.title}</span>
                {task.subtask_count && task.subtask_count > 0 ? (
                  <span className="shrink-0 text-submeta tabular-nums text-ink-3">{t("sidebar.subtask_count", { count: task.subtask_count })}</span>
                ) : null}
                <span className={cx("shrink-0 whitespace-nowrap text-submeta", DIRECTION_STATE_TONE[task.state])}>{label}</span>
              </a>
            );
          })}
          <a
            ref={reg(allTodosKey)}
            href={href(allTodosRoute)}
            onClick={go(allTodosRoute)}
            onMouseEnter={() => hover(allTodosKey)}
            data-direction-folded-all={directionId}
            className="sidebar-row relative z-10 flex min-w-0 items-center gap-1.5 rounded-control px-2 text-submeta text-ink-3 transition-colors hover:bg-hover hover:text-ink-2 focus-visible:outline-2 focus-visible:outline-accent [@media(pointer:coarse)]:min-h-11"
          >
            <span className="min-w-0 flex-1 truncate">{t("sidebar.view_all_todos")}</span>
            <Icon name="chevronRight" size={11} className="shrink-0 text-ink-3" />
          </a>
        </div>
      </Collapse>
    </div>
  );
}

export default function SidebarDirectionContents({ node, mode, agentSessions, showDetailLink, showDirectionDetails = true, isHiddenFiledSession, reg, hover, go, onNavigate }: Pick<SidebarDirectionFiledProps, "agentSessions" | "reg" | "hover" | "go"> & { node: Direction; mode: "pinned" | "main" | "conversation"; showDetailLink: boolean; showDirectionDetails?: boolean; isHiddenFiledSession?: (filed: Pick<DirectionFiledSession, "machine_id" | "session_id" | "assistant">) => boolean; onNavigate?: () => void }) {
  const visibleSessions = useMemo(() => {
    const list = node.sessions ?? [];
    return isHiddenFiledSession ? list.filter((s) => !isHiddenFiledSession(s)) : list;
  }, [node.sessions, isHiddenFiledSession]);
  const { todos, direct } = useMemo(() => {
    const sessions = new Map(agentSessions.map((s) => [`${s.machine_id}/${s.session_id}`, s]));
    const placed = new Set<string>();
    const todos = (node.tasks ?? []).map((td) => directionTaskNode(td, sessions, placed, { keyPrefix: "direction:task:", folded: true, standIns: true }));
    const direct = mode === "pinned" ? [] : directionAgentNodes(orderFiledSessions(visibleSessions), sessions, placed, true);
    return { todos, direct };
  }, [agentSessions, mode, node.tasks, visibleSessions]);
  const foldedTasks = node.folded_tasks ?? [];
  const foldedCount = node.folded_count ?? foldedTasks.length;
  const row = { keyPrefix: `d:${node.id}:`, reg, hover, go };
  return <>
    {todos.map((td) => td.leadSession && td.todoId && td.taskState !== "waiting" && td.taskState !== "planned" && td.taskState !== "queued" ? (
      <ConversationAgentRow key={td.key} session={td.leadSession} todo={{ id: td.todoId, title: td.name }} needsYou={td.taskState === "needs_you"} subtaskCount={td.subtaskCount} {...row} />
    ) : (
      <TreeTodoRows key={td.key} td={td} alignDirectionEnd={mode === "pinned"} activeKey="" onNavigate={onNavigate} {...row} />
    ))}
    {direct.map(({ key, session }) => <ConversationAgentRow key={key} session={session} {...row} />)}
    <SidebarDirectionFoldedTodos directionId={node.id} mode={mode} tasks={foldedTasks} count={foldedCount} hasActive={todos.length > 0 || direct.length > 0} reg={reg} hover={hover} go={go} />
    {showDetailLink && <SidebarDirectionFiled directionId={node.id} hasTasks={todos.length > 0 || foldedCount > 0} showDirectionDetails={showDirectionDetails} sessions={visibleSessions} agentSessions={agentSessions} reg={reg} hover={hover} go={go} />}
  </>;
}
