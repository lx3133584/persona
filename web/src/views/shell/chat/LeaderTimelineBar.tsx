import { useEffect, useRef, useState, type RefObject } from "react";
import { t } from "../../../i18n";
import { api, sessionPath } from "../../../lib/api";
import { navRailTicks } from "../../../lib/nav-rail";
import type { ChatLine } from "../../../lib/turns";
import type { Session } from "../../../lib/types";
import { validUserInputIndex } from "../../../lib/user-input-index";
import { Button, cx, IconButton, toast } from "../../../ui/atoms";
import { firstLineSeq } from "../../chat/AutoFreshSegmentNotice";
import type { IndexedJump } from "../../chat/ChatNavRail";
import type { Transcript } from "../../chat/useTranscript";

export interface LeaderTimelineBarProps {
  /** Loaded lines: routine rounds counted here stay out of the first-screen bundle. */
  lines: readonly ChatLine[];
  /** Whether automated/routine rounds are expanded chronologically ("Full log") instead of folded ("Focused"). */
  expanded: boolean;
  /** Collapse routine automated rounds into compact inline summaries (Focused view). */
  collapse: () => void;
  /** Expand all automated rounds chronologically (Full activity log). */
  expand: () => void;
  /** Dismiss the bar when the conversation header can restore it. */
  onDismiss?: () => void;
  /** The transcript, and how a line of it is brought into view (the navigation rail's jump). */
  scroller?: RefObject<HTMLElement | null>;
  onJump?: (lineId: string, indexed?: IndexedJump) => unknown;
  /** Whose messages the hub's index lists, for those before the loaded lines. */
  session?: Session;
  transcript?: Pick<Transcript, "history" | "beforeClear" | "reload">;
}

/** The owner's last loaded message above the first row that starts on screen, so pressing again goes one further back;
 *  undefined when there is none loaded. The rail beside the chat needs three messages and a wide pane; this is the way back
 *  on a phone, and in a conversation that is mostly background rounds, whose rows stand for their first round here. */
export function previousOwnMessage(lines: readonly ChatLine[], scroller: HTMLElement): string | undefined {
  const order = new Map(lines.map((line, i) => [line.id, i])), top = scroller.getBoundingClientRect().top;
  let from = lines.length;
  for (const row of scroller.querySelectorAll<HTMLElement>("[data-line], [data-background-fold-line]")) {
    const at = order.get(row.dataset.line ?? row.dataset.backgroundFoldLine!);
    if (at === undefined) continue;
    from = at;
    if ((row.dataset.line ? row.firstElementChild ?? row : row).getBoundingClientRect().top >= top) break;
    from++;
  }
  return navRailTicks([...lines]).findLast((tick) => order.get(tick.id)! < from)?.id;
}

/** The owner's last message before the loaded lines (`oldest`: the first one's seq), from the hub's index of their inputs. */
async function earlierOwnMessage(session: Session, oldest: number, { history, beforeClear, reload }: NonNullable<LeaderTimelineBarProps["transcript"]>, signal: AbortSignal): Promise<IndexedJump | undefined> {
  const index = await api<unknown>(`${sessionPath(session.machine_id, session.session_id)}/items?user_inputs=1&meta_only=1${beforeClear ? "&include_before_clear=1" : ""}`, { signal });
  if (!validUserInputIndex(index)) throw new Error("incomplete user input index");
  if (history && index.history && index.history !== history) {
    reload();
    throw new Error("history changed");
  }
  const input = index.inputs.findLast((it) => it.seq < oldest);
  return input && { input, history: index.history, historyChanged: reload };
}

export function leaderTimelineLabels() {
  return {
    focused: t("chat-leader-view.focused"),
    fullLog: t("chat-leader-view.full_log"),
    showBar: t("chat-leader-view.show_bar"),
    hideBar: t("chat-leader-view.hide_bar"),
  };
}

/** Lightweight Focused / Full log switcher for direction leader conversations; lazy-loaded so first screen costs 0 B. */
export default function LeaderTimelineBar({ lines, expanded, collapse, expand, onDismiss, scroller, onJump, session, transcript }: LeaderTimelineBarProps) {
  const [looking, setLooking] = useState(false);
  const reading = useRef<AbortController>(undefined);
  useEffect(() => () => reading.current?.abort(), [session?.machine_id, session?.session_id]);
  const goBack = async () => {
    const loaded = scroller?.current && previousOwnMessage(lines, scroller.current);
    if (loaded) return void onJump?.(loaded);
    if (!session || !transcript) return void toast(t("chat-navrail.target_failed"), "error");
    const { signal } = reading.current = new AbortController();
    setLooking(true);
    try {
      const found = await earlierOwnMessage(session, lines[0] ? firstLineSeq(lines[0]) : Infinity, transcript, signal);
      if (signal.aborted) return;
      if (found) onJump?.(`seg:${found.input.id}`, found);
      else toast(t("chat-leader-view.no_previous_own"));
    } catch {
      if (!signal.aborted) toast(t("chat-navrail.target_failed"), "error");
    } finally {
      setLooking(false);
    }
  };
  let foldedCount = 0, automatedCount = 0, core = 0;
  for (const line of lines) {
    if (line.kind === "supervision") {
      automatedCount++;
      if (line.foldCategory !== undefined) foldedCount++;
      else if (!line.activity) core++;
    } else if (line.kind === "segment" && (line.seg.user?.compactAutomated || line.seg.user?.injected?.kind === "task_notice")) {
      automatedCount++;
      core++;
    } else core++;
  }
  const onlyFolded = foldedCount > 0 && core === 0;
  const status = automatedCount === 0
    ? t("chat-leader-view.no_automated")
    : !expanded
      ? (foldedCount > 0 ? t("chat-leader-view.folded_count", { count: foldedCount }) : t("chat-leader-view.attention_count", { count: automatedCount }))
      : t("chat-leader-view.showing_count", { count: automatedCount });

  return (
    <div
      data-testid="leader-timeline-bar"
      data-leader-view-mode={expanded ? "full" : "focused"}
      className="shrink-0 border-b border-line bg-surface"
    >
      <div className="mx-auto flex w-full max-w-(--chat-stream-max) items-center gap-2 px-5 py-1.5 sm:px-8">
        <div
          role="group"
          aria-label={t("chat-leader-view.view_aria")}
          className="inline-flex shrink-0 items-center gap-0.5 rounded-control bg-inset p-0.5"
        >
          <Button
            size="sm"
            tone={!expanded ? "secondary" : "quiet"}
            aria-pressed={!expanded}
            testId="leader-view-focused"
            onClick={collapse}
            className={cx("touch-hit", !expanded ? "text-ink" : "text-ink-2")}
          >
            {t("chat-leader-view.focused")}
          </Button>
          <Button
            size="sm"
            tone={expanded ? "secondary" : "quiet"}
            aria-pressed={expanded}
            testId="leader-view-full"
            onClick={expand}
            className={cx("touch-hit", expanded ? "text-ink" : "text-ink-2")}
          >
            {t("chat-leader-view.full_log")}
          </Button>
        </div>
        <span
          data-testid="leader-timeline-status"
          className="min-w-0 flex-1 truncate text-right text-xs text-ink-3 tabular-nums"
          title={status}
        >
          {status}
        </span>
        {onJump && (
          <IconButton
            icon="arrow-up"
            label={t("chat-leader-view.previous_own")}
            testId="leader-previous-own"
            disabled={looking}
            onClick={() => void goBack()}
            iconSize={14}
          />
        )}
        {onDismiss && (
          <IconButton
            icon="x"
            label={t("chat-leader-view.dismiss_bar")}
            testId="leader-timeline-dismiss"
            onClick={onDismiss}
            iconSize={14}
          />
        )}
      </div>
      {onlyFolded && !expanded && (
        <div className="mx-auto w-full max-w-(--chat-stream-max) px-5 pb-2 sm:px-8">
          <p data-testid="leader-only-folded-hint" className="text-xs leading-relaxed text-ink-3">
            {t("chat-leader-view.only_folded_hint")}
          </p>
        </div>
      )}
    </div>
  );
}
