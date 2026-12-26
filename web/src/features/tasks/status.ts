// A task's status in words for the Tasks pages and the trays (#24266): the hub's Core phase, and for an idle task why it
// is idle, so work an Agent already did does not read "not started". An older hub sends no `idle`: the phase alone, as
// before.
import { t } from "../../i18n";
import { stateName, type WaitReason } from "../../lib/state-labels";
import { parseCoreTaskIdleReason, parseCoreTaskPhase, type CoreTaskIdleReason } from "../../lib/task-core-wire";
import { parseTaskWaitKind, type CoreTaskWait } from "../../lib/task-wait-wire";
import { statusWord } from "../../lib/todo-wait-reason";
import type { Todo, TodoStatus, TodoTone } from "../../lib/todos";
import type { TaskSummary } from "./types";

/** What the status words read of a task. */
export type TaskStatus = Pick<TaskSummary, "phase" | "idle">;

/** The status the hub sends with a to-do: the task's own, the one the Tasks page has for it, never a subtask's that leads
 *  its row. Undefined from a hub before `task_phase`: the caller then says what it can of the task's Agents. */
export function todoTaskStatus(todo: Pick<Todo, "task_phase" | "task_idle"> | undefined): TaskStatus | undefined {
  if (!todo?.task_phase) return undefined;
  return { phase: todo.task_phase, idle: todo.task_phase === "idle" && todo.task_idle ? { reason: todo.task_idle } : undefined };
}

/** The colour of the status's words in the trays' rows: Needs-you blue, red for a start that failed. */
export function taskStatusTone({ phase, idle }: TaskStatus): string {
  return phase === "needs_you" ? "text-status-needs-ink" : phase === "idle" && idle?.reason === "start_failed" ? "text-red" : "text-ink-2";
}

/** The status's words and tone for the lists that draw both as lib/todo-wait-reason.ts todoLook gives them (a space's to-dos,
 *  the to-do picker, Overview's follow-ups, the sidebar's By to-do rows); `own` is the list's own, for a hub before
 *  `task_phase`. */
export function todoStatusLook(todo: Todo, own: () => { label: string; tone: TodoTone }): { label: string; tone: TodoTone } {
  const hub = todoTaskStatus(todo);
  if (!hub) return own();
  const { phase, idle } = hub;
  const tone = phase === "needs_you" ? "attention" : phase === "working" ? "amber" : idle?.reason === "start_failed" ? "red"
    : phase === "done" || phase === "cancelled" ? "off" : "idle";
  return { label: taskStatusLabel(hub), tone };
}

/** What the hub's status leaves out of a to-do's Agent, for the line beside it in those lists: a usage limit, a turn cut off,
 *  what a wait is for. Nothing from an older hub, whose lists say it in their own word. */
export function todoStatusCue(todo: Todo, status: TodoStatus, wait: WaitReason | undefined): string | undefined {
  const hub = todoTaskStatus(todo);
  const says = status === "usage_limit" || status === "interrupted" || status === "failed" || (wait && wait !== "owner" && wait !== "unknown");
  const word = hub && says ? statusWord(status, wait) : undefined;
  return word === (hub && taskStatusLabel(hub)) ? undefined : word;
}

/** The words for each reason: the shared state names where one exists (lib/state-labels.ts), the plain idle phase for
 *  a task nobody has started, and the Tasks page's own words for the rest. */
function idleWords(reason: CoreTaskIdleReason): string {
  switch (reason) {
    case "not_started":
      return t("tasks-core.phase_idle");
    case "queued":
      return stateName("queued");
    case "start_failed":
      return stateName("failed");
    case "finished":
      return stateName("follow_up");
    case "stopped":
      return t("tasks-core.idle_stopped");
    case "computer_offline":
      return t("tasks-core.idle_computer_offline");
  }
}

/** Why an idle task is idle, in words; undefined for any other phase, a hub that does not say, or a reason this build
 *  does not know. */
export function taskIdleText(task: TaskStatus): string | undefined {
  if (task.phase !== "idle" || !task.idle) return undefined;
  const reason = parseCoreTaskIdleReason(task.idle.reason);
  return typeof reason === "string" ? idleWords(reason) : undefined;
}

/** The task's status label: why it is idle when the hub says, else its phase. A phase this build does not know, from a
 *  newer hub, says Unknown: it is not known to be at work. */
export function taskStatusLabel(task: TaskStatus): string {
  const idle = taskIdleText(task);
  if (idle) return idle;
  const phase = parseCoreTaskPhase(task.phase);
  return typeof phase === "string" ? t(`tasks-core.phase_${phase}`) : stateName("unknown");
}

/** A second line for a row whose status the row does not spell out (the workspace rail): why it is idle, except
 *  "not started", which is what a plain idle row already means. */
export function taskIdleCue(task: TaskStatus | undefined): string | undefined {
  if (!task || task.idle?.reason === "not_started") return undefined;
  return taskIdleText(task);
}

/** What a waiting task waits for, in words (#26743): the task blocking it when the hub names one ("Blocked by Organize
 *  the test data", "… and 2 more"), else the hub's own reason, else the words for the kind of wait. */
export function taskWaitWords(wait: CoreTaskWait | undefined): string {
  if (!wait) return "";
  const by = (wait.blocked_by ?? []).filter((p) => p.title.trim());
  if (by.length === 1) return t("tasks-core.blocked_by", { title: by[0].title.trim() });
  if (by.length > 1) return t("tasks-core.blocked_by_more", { title: by[0].title.trim(), count: by.length - 1 });
  const reason = wait.reason?.trim();
  if (reason) return reason;
  const kind = parseTaskWaitKind(wait.kind);
  return t(`tasks-core.wait_${typeof kind === "string" ? kind : "unknown"}`);
}
