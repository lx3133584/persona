import type { Todo } from "./todos";

const TODO_OPTIONAL_STRINGS =
  "part_of origin manager notes notes_preview priority project covered_by covered_by_title parent_title direction_id conversation_id effective_direction_id effective_direction_name plan_id inbox_item kind audience done_by done_reason cancelled_reason start_error stage stage_kind pr_url delivery_gate category_id lifecycle_state task_phase task_idle".split(" ");
const TODO_NULLABLE_STRINGS =
  "due_at due_date remind_at reminded_at cancelled_at reopened_at seen_at review_at expires_at last_reviewed_at restored_at someday_until".split(" ");
const TODO_OPTIONAL_RECORDS =
  "primary_wait delivery pr_status check thread responsible decision_review decision_later orphaned brief result_report role_pipeline repo_gate child_summary goal_review".split(" ");
const TODO_NESTED_CLEANERS: readonly [string, string, string?][] = [
  ["view", "phase section reason next_change_at label detail", "asks"],
  ["ask", "asked_at ask_conversation verdict outcome recommend why_owner", "options questions"],
  ["check", "reason verdict at"],
  ["repo_gate", "state"],
  ["result_report", "id state conversation reason"],
  ["orphaned", "reason lead"],
];

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value && typeof value === "object" && !Array.isArray(value));
}

function isString(value: unknown): value is string {
  return typeof value === "string";
}

function cleanArray<T>(value: unknown, keep: (item: unknown) => item is T): { changed: boolean; next: T[] | undefined } {
  if (!Array.isArray(value)) return { changed: true, next: undefined };
  const clean = value.filter(keep);
  return clean.length === value.length ? { changed: false, next: value as T[] } : { changed: true, next: clean };
}

function cleanRecordFields(
  rec: Record<string, unknown>,
  strKeys: string,
  recArrKeys?: string,
): Record<string, unknown> | undefined {
  let patch: Record<string, unknown> | undefined;
  for (const k of strKeys.split(" ")) {
    if (k && rec[k] !== undefined && !isString(rec[k])) (patch ??= {})[k] = undefined;
  }
  if (recArrKeys) {
    for (const k of recArrKeys.split(" ")) {
      if (rec[k] !== undefined) {
        const cleaned = cleanArray(rec[k], isPlainRecord);
        if (cleaned.changed) (patch ??= {})[k] = cleaned.next;
      }
    }
  }
  return patch ? { ...rec, ...patch } : undefined;
}

function cleanRecList(
  value: unknown,
  req: string,
  optStr: string,
  fix?: (rec: Record<string, unknown>) => Record<string, unknown> | undefined,
  fallback?: unknown[],
): { changed: boolean; next: unknown[] | undefined } {
  if (!Array.isArray(value)) return { changed: true, next: fallback };
  const reqKeys = req ? req.split(" ") : [];
  let changed = false;
  const out: unknown[] = [];
  for (const item of value) {
    if (
      !isPlainRecord(item)
      || reqKeys.some((k) => !isString(item[k]) || (k !== "target_ref" && !item[k] && k !== "machine_id" && k !== "session_id" && k !== "space" && k !== "url"))
    ) {
      changed = true;
      continue;
    }
    const base = (optStr && cleanRecordFields(item, optStr)) || item;
    const extra = fix?.(base);
    if (base !== item || extra) changed = true;
    out.push(extra ? { ...base, ...extra } : base);
  }
  return changed ? { changed: true, next: out } : { changed: false, next: value };
}

function isFiniteNumber(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value);
}

function normalizeWaitContact(raw: unknown): Record<string, unknown> | undefined {
  if (!isPlainRecord(raw) || !isString(raw.channel) || !raw.channel) return undefined;
  return cleanRecordFields(raw, "channel sender sent_at url request status") ?? raw;
}

function normalizeWaitWatch(raw: unknown): Record<string, unknown> | undefined {
  if (
    !isPlainRecord(raw)
    || !isString(raw.park_at)
    || !isString(raw.machine)
    || !isString(raw.command)
    || !isString(raw.trigger)
    || !isString(raw.risk)
    || !isFiniteNumber(raw.interval_s)
  ) {
    return undefined;
  }
  let patch: Record<string, unknown> | undefined;
  const setW = (k: string, v: unknown) => { (patch ??= {})[k] = v; };
  if (raw.match !== undefined && !isString(raw.match)) setW("match", undefined);
  if (raw.stopped !== undefined && typeof raw.stopped !== "boolean") setW("stopped", undefined);
  for (const nk of ["timeout_s", "exit_code", "max_wait_s", "stall_after_s"]) {
    if (raw[nk] !== undefined && !isFiniteNumber(raw[nk])) setW(nk, undefined);
  }
  if (raw.observation !== undefined) {
    if (!isPlainRecord(raw.observation)) {
      setW("observation", undefined);
    } else {
      const obs = raw.observation;
      let obsPatch: Record<string, unknown> | undefined;
      const setObs = (k: string, v: unknown) => { (obsPatch ??= {})[k] = v; };
      if (obs.checked_at !== undefined && !isString(obs.checked_at)) setObs("checked_at", undefined);
      if (obs.failures !== undefined && !isFiniteNumber(obs.failures)) setObs("failures", undefined);
      if (obs.hit !== undefined && typeof obs.hit !== "boolean") setObs("hit", undefined);
      if (obs.result !== undefined) {
        if (!isPlainRecord(obs.result) || !isFiniteNumber(obs.result.exit_code)) {
          setObs("result", undefined);
        } else {
          let rp = cleanRecordFields(obs.result, "output_hash summary");
          if (obs.result.matched !== undefined && typeof obs.result.matched !== "boolean") {
            rp = { ...(rp ?? obs.result), matched: undefined };
          }
          if (rp) setObs("result", rp);
        }
      }
      if (obs.failure !== undefined) {
        if (!isPlainRecord(obs.failure)) setObs("failure", undefined);
        else {
          const fp = cleanRecordFields(obs.failure, "code message");
          if (fp) setObs("failure", fp);
        }
      }
      if (obsPatch) setW("observation", { ...obs, ...obsPatch });
    }
  }
  return patch ? { ...raw, ...patch } : raw;
}

const WAIT_STRING_FIELDS =
  "waiting_on reason wake_condition wake_at until since url handoff_todo_id step deadline target source summary target_kind repo_id repo_key todo_id blocker_id";

function normalizeWaitRecord(raw: unknown): Record<string, unknown> | undefined {
  if (!isPlainRecord(raw) || !isString(raw.kind) || !raw.kind) return undefined;
  let nw = cleanRecordFields(raw, WAIT_STRING_FIELDS);
  const cur = nw ?? raw;
  const setW = (k: string, v: unknown) => { nw = { ...(nw ?? cur), [k]: v }; };
  if (cur.pr_blockers !== undefined) {
    const c = cleanArray(cur.pr_blockers, isString);
    if (c.changed) setW("pr_blockers", c.next);
  }
  if (cur.pr_number !== undefined && !isFiniteNumber(cur.pr_number)) setW("pr_number", undefined);
  if (cur.contact !== undefined) {
    const contact = normalizeWaitContact(cur.contact);
    if (contact !== cur.contact) setW("contact", contact);
  }
  if (cur.watch !== undefined) {
    const watch = normalizeWaitWatch(cur.watch);
    if (watch !== cur.watch) setW("watch", watch);
  }
  return nw ?? raw;
}

function normalizeRolePipeline(raw: unknown): Record<string, unknown> | undefined {
  if (!isPlainRecord(raw) || !isString(raw.state) || !raw.state || !Array.isArray(raw.stages)) {
    return undefined;
  }
  let changed = false;
  const stages: Record<string, unknown>[] = [];
  for (const item of raw.stages) {
    if (!isPlainRecord(item) || !isString(item.role) || !item.role) {
      changed = true;
      continue;
    }
    let stagePatch: Record<string, unknown> | undefined;
    const setStage = (k: string, v: unknown) => { (stagePatch ??= {})[k] = v; };
    if (!isString(item.id)) setStage("id", "");
    if (!isString(item.kind)) setStage("kind", "");
    if (item.runtime !== undefined && !isString(item.runtime)) setStage("runtime", undefined);
    for (const bk of ["done", "current", "sent_back"]) {
      if (item[bk] !== undefined && typeof item[bk] !== "boolean") setStage(bk, undefined);
    }
    if (item.verify_seats !== undefined) {
      if (!Array.isArray(item.verify_seats)) {
        setStage("verify_seats", undefined);
      } else {
        const seats: Record<string, unknown>[] = [];
        let seatChanged = false;
        for (const seat of item.verify_seats) {
          if (!isPlainRecord(seat) || !isString(seat.role) || !seat.role || !isString(seat.state) || !seat.state) {
            seatChanged = true;
            continue;
          }
          seats.push(seat);
        }
        if (seatChanged) setStage("verify_seats", seats);
      }
    }
    if (stagePatch) changed = true;
    stages.push(stagePatch ? { ...item, ...stagePatch } : item);
  }
  if (raw.stages.length > 0 && stages.length === 0) return undefined;

  let patch: Record<string, unknown> | undefined;
  const setRP = (k: string, v: unknown) => { (patch ??= {})[k] = v; };
  if (changed) setRP("stages", stages);
  if (!isFiniteNumber(raw.current)) setRP("current", 0);
  if (!isFiniteNumber(raw.total)) setRP("total", stages.length);
  if (!isFiniteNumber(raw.rework_rounds)) setRP("rework_rounds", 0);
  if (!isFiniteNumber(raw.max_rework_rounds)) setRP("max_rework_rounds", 0);
  if (!isString(raw.updated_at)) setRP("updated_at", "");
  for (const sk of ["last_head", "last_artifact", "last_finding"]) {
    if (raw[sk] !== undefined && !isString(raw[sk])) setRP(sk, undefined);
  }
  if (raw.last_swap !== undefined) {
    if (!isPlainRecord(raw.last_swap) || !isString(raw.last_swap.from_role) || !isString(raw.last_swap.to_role)) {
      setRP("last_swap", undefined);
    }
  }
  return patch ? { ...raw, ...patch } : raw;
}

/** Validates and normalizes an untrusted wire to-do object (shared by list and single-row detail reads) so one
 *  malformed row or evolving optional field can never throw inside tray/list projections. Loaded off the first screen. */
export function normalizeTodo(raw: unknown, label = "todo"): Todo | null {
  if (!isPlainRecord(raw) || !isString(raw.id) || !raw.id || (raw.done_at !== undefined && raw.done_at !== null && !isString(raw.done_at))) {
    console.warn(`Skipped malformed todo entry at ${label}`);
    return null;
  }
  let patch: Record<string, unknown> | undefined;
  const setField = (key: string, value: unknown) => { (patch ??= {})[key] = value; };
  for (const k of ["title", "created_at", "updated_at"]) if (!isString(raw[k])) setField(k, "");
  for (const k of TODO_OPTIONAL_STRINGS) if (raw[k] !== undefined && !isString(raw[k])) setField(k, undefined);
  for (const k of TODO_NULLABLE_STRINGS) if (raw[k] !== undefined && raw[k] !== null && !isString(raw[k])) setField(k, undefined);
  for (const k of ["quiet", "start_waiting", "stage_done"]) if (raw[k] !== undefined && typeof raw[k] !== "boolean") setField(k, undefined);
  for (const k of ["after", "prerequisite_blockers"]) if (raw[k] !== undefined) {
    const c = cleanArray(raw[k], isString);
    if (c.changed) setField(k, c.next);
  }
  for (const k of ["images", "lineage"]) if (raw[k] !== undefined) {
    const c = cleanArray(raw[k], isPlainRecord);
    if (c.changed) setField(k, c.next);
  }
  const listRules: readonly [string, string, string, ((rec: Record<string, unknown>) => Record<string, unknown> | undefined)?, unknown[]?][] = [
    ["other_prs", "url", ""],
    ["spaces", "machine_id space", ""],
    ["agents", "machine_id session_id", "title cwd agent start_error via source", (a) => {
      let e: Record<string, unknown> | undefined;
      if (!isString(a.linked_at)) (e ??= {}).linked_at = "";
      for (const k of ["released_at", "dismissed_at"]) if (a[k] !== undefined && a[k] !== null && !isString(a[k])) (e ??= {})[k] = undefined;
      return e;
    }, []],
    ["active_blockers", "id kind target_ref state", "target_title target_status", (b) => (b.attempts !== undefined && typeof b.attempts !== "number" ? { attempts: undefined } : undefined)],
    ["prerequisites", "todo_id", "title", (p) => (typeof p.done !== "boolean" ? { done: Boolean(p.done) } : undefined)],
  ];
  for (const [k, req, opt, fix, fb] of listRules) if (raw[k] !== undefined) {
    const c = cleanRecList(raw[k], req, opt, fix, fb);
    if (c.changed) setField(k, c.next);
  }
  if (raw.supervision !== undefined) {
    if (!isPlainRecord(raw.supervision)) setField("supervision", undefined);
    else {
      const sup = raw.supervision;
      let nextSup = cleanRecordFields(sup, "supervisor state goal", "reviews");
      const cur = nextSup ?? sup;
      const setSup = (k: string, v: unknown) => { nextSup = { ...(nextSup ?? cur), [k]: v }; };
      if (cur.progress !== undefined) {
        const p = isPlainRecord(cur.progress) ? cleanRecordFields(cur.progress, "kind text line") : undefined;
        if (!isPlainRecord(cur.progress) || p) setSup("progress", p);
      }
      if (cur.auto_review !== undefined) {
        const ar = isPlainRecord(cur.auto_review) ? cleanRecordFields(cur.auto_review, "state") : undefined;
        if (!isPlainRecord(cur.auto_review) || ar) setSup("auto_review", ar);
      }
      if (Array.isArray(cur.reviews)) {
        const c = cleanRecList(cur.reviews, "", "verdict note at waiting_on reason");
        if (c.changed) setSup("reviews", c.next);
      }
      if (cur.parked !== undefined) {
        if (!isPlainRecord(cur.parked)) setSup("parked", undefined);
        else {
          let np = cleanRecordFields(cur.parked, "reason until waiting_on");
          const ev = (np ?? cur.parked).evidence;
          if (ev !== undefined) {
            if (!isPlainRecord(ev)) {
              np = { ...(np ?? cur.parked), evidence: undefined };
            } else {
              let nev = cleanRecordFields(ev, "kind target url wake interaction_id recorded_by");
              const evCur = nev ?? ev;
              if (evCur.contact !== undefined) {
                const contact = normalizeWaitContact(evCur.contact);
                if (contact !== evCur.contact) nev = { ...evCur, contact };
              }
              if (nev) np = { ...(np ?? cur.parked), evidence: nev };
            }
          }
          const ho = (np ?? cur.parked).handoff;
          if (ho !== undefined) {
            if (!isPlainRecord(ho) || !isString(ho.todo_id) || !ho.todo_id) {
              np = { ...(np ?? cur.parked), handoff: undefined };
            } else {
              let hoPatch: Record<string, unknown> | undefined;
              if (!isString(ho.title)) (hoPatch ??= {}).title = "";
              if (!isString(ho.check)) (hoPatch ??= {}).check = "";
              if (hoPatch) np = { ...(np ?? cur.parked), handoff: { ...ho, ...hoPatch } };
            }
          }
          if (np) setSup("parked", np);
        }
      }
      if (nextSup) setField("supervision", nextSup);
    }
  }
  if (raw.wait !== undefined && raw.wait !== null) {
    const nw = normalizeWaitRecord(raw.wait);
    if (nw !== raw.wait) setField("wait", nw);
  }
  if (raw.primary_wait !== undefined && raw.primary_wait !== null) {
    const npw = normalizeWaitRecord(raw.primary_wait);
    if (npw !== raw.primary_wait) setField("primary_wait", npw);
  }
  for (const k of TODO_OPTIONAL_RECORDS) if (raw[k] !== undefined && raw[k] !== null && !isPlainRecord(raw[k])) setField(k, undefined);
  for (const [k, strKeys, arrKeys] of TODO_NESTED_CLEANERS) if (raw[k] !== undefined) {
    const val = raw[k];
    if (!isPlainRecord(val)) setField(k, undefined);
    else {
      const c = cleanRecordFields(val, strKeys, arrKeys);
      if (c) setField(k, c);
    }
  }
  const curView = (patch?.view ?? raw.view);
  if (isPlainRecord(curView) && curView.line !== undefined) {
    if (!isPlainRecord(curView.line)) {
      setField("view", { ...curView, line: undefined });
    } else {
      let linePatch: Record<string, unknown> | undefined;
      if (curView.line.key !== undefined && !isString(curView.line.key)) (linePatch ??= {}).key = undefined;
      if (curView.line.args !== undefined) {
        if (!isPlainRecord(curView.line.args)) {
          (linePatch ??= {}).args = undefined;
        } else {
          let argsChanged = false;
          const cleanArgs: Record<string, string> = {};
          for (const [ak, av] of Object.entries(curView.line.args)) {
            if (isString(av)) cleanArgs[ak] = av;
            else argsChanged = true;
          }
          if (argsChanged) (linePatch ??= {}).args = cleanArgs;
        }
      }
      if (linePatch) setField("view", { ...curView, line: { ...curView.line, ...linePatch } });
    }
  }
  const curReport = (patch?.result_report ?? raw.result_report);
  if (curReport !== undefined && (!isPlainRecord(curReport) || !isString(curReport.state) || !curReport.state)) {
    setField("result_report", undefined);
  }
  if (isPlainRecord(raw.thread)) {
    let tp = cleanRecordFields(raw.thread, "channel chat_id thread_id title");
    if ((tp ?? raw.thread).title !== undefined && !isString((tp ?? raw.thread).title)) {
      tp = { ...(tp ?? raw.thread), title: "" };
    } else if (!isString(raw.thread.title)) {
      tp = { ...(tp ?? raw.thread), title: "" };
    }
    if (tp) setField("thread", tp);
  }
  if (raw.role_pipeline !== undefined) {
    const cleanRP = normalizeRolePipeline(raw.role_pipeline);
    if (cleanRP !== raw.role_pipeline) setField("role_pipeline", cleanRP);
  }
  if (isPlainRecord(raw.pr_status)) {
    if (!isString(raw.pr_status.url)) setField("pr_status", undefined);
    else {
      const c = cleanRecordFields(raw.pr_status, "title head_oid state review checks checked_at");
      if (c) setField("pr_status", c);
    }
  }
  return (patch ? { ...raw, ...patch } : raw) as unknown as Todo;
}
