// A start queued behind a full agy pool says how many of the computer's slots are used. Those words move, and go, with no
// write to the task, so while a Tasks page shows them the hub's pushes have it read again, at most every
// QUEUED_WAIT_GAP. What shows no such wait reads on opening and refresh alone, as before.
import { useEffect } from "react";
import { onTodoReadsChanged } from "../../lib/todo-read-changes";
import type { TaskSummary } from "../../features/tasks";

export const QUEUED_WAIT_GAP = 2000;

/** Whether the task's start is queued with words for what it waits for. */
export function saysQueuedWait(task: Pick<TaskSummary, "idle" | "wait"> | undefined): boolean {
  return task?.idle?.reason === "queued" && Boolean(task.wait);
}

/** Calls reread on the hub's pushes while shown is true; reread must be stable. */
export function useQueuedWaitReads(shown: boolean, reread: () => void): void {
  useEffect(() => {
    if (!shown) return;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const off = onTodoReadsChanged(() => {
      timer ??= setTimeout(() => {
        timer = undefined;
        reread();
      }, QUEUED_WAIT_GAP);
    });
    return () => {
      off();
      clearTimeout(timer);
    };
  }, [shown, reread]);
}
