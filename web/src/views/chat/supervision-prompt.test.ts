// @vitest-environment node
import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { parseSupervisionPrompt, readSupervisionPrompt, supervisionFallbackText } from "./supervision-prompt";

function golden(name: string) {
  return readFileSync(new URL(`../../../../server/internal/assistant/testdata/prompts/${name}.golden`, import.meta.url), "utf8");
}

describe("supervision prompt", () => {
  it.each(["en", "zh-Hans", "ja"])("reads the real %s estimate with a language-neutral task frame", (lang) => {
    expect(parseSupervisionPrompt(golden("estimate_due." + lang))).toEqual([expect.objectContaining({
      id: "todo_example", title: "Example task", signal: "estimate_due", estimatedMinutes: 30,
      sections: [],
    })]);
  });

  it("reads every task in a mixed digest and keeps each report, question and piece of evidence with its task", () => {
    const rows = parseSupervisionPrompt(golden("supervise.digest"))!;
    expect(rows).toHaveLength(12);
    expect(rows[0]).toMatchObject({ signal: "needs_you", sections: [{ kind: "question", text: "- 用哪个分支？（选项：main / dev）" }] });
    expect(rows[1]).toMatchObject({ signal: "report", machine: "box", session: "e5f6a7b8", sections: [
      { kind: "report", text: "要不要先停写？\n停写约 2 分钟" },
      { kind: "evidence", text: "- https://github.com/o/r/pull/902" },
    ] });
    expect(rows[2].sections.at(-1)).toEqual({ kind: "latest", text: "A 先灰度，B 直接全量。选哪个？" });
  });

  it("keeps the links and the failures behind the criteria, which the card leaves out, in its evidence", () => {
    const [task, ...others] = parseSupervisionPrompt(golden("supervision_card"))!;
    expect(others).toEqual([]);
    const evidence = task.sections.filter(({ kind }) => kind === "evidence").map(({ text }) => text).join("\n");
    expect(evidence).toContain("the deploy key was refused");
    expect(evidence).toContain("https://example.com/o/r/runs/report(2)");
    // Its words have this one only inside a context block, which the card takes out.
    expect(evidence).toContain("deploy failed: 403 from the registry");
    expect(task.sections.filter(({ kind }) => kind === "report").map(({ text }) => text)).toEqual(["Tests are running.", "The deploy stops."]);
    expect(evidence).toContain("UI suite rerun: 40 passed");
    expect(task.sections.map(({ text }) => text).join("\n")).not.toContain("[met] CI is green");
  });

  it("reads the computer and the session of an entry whatever section is behind its reason", () => {
    const letter = golden("supervision_checked_card");
    const without = letter.replace(/\n {3}验收标准：未记录/gu, ""); // then the delivery evidence, which is no section here, is next
    expect(without).not.toBe(letter);
    for (const raw of [letter, without]) {
      const rows = parseSupervisionPrompt(raw)!;
      expect(rows.map(({ machine, session }) => [machine, session])).toEqual([
        ["Example computer", "1234abcd"], ["Example computer", "2345bcde"], ["Example computer", "3456cdef"],
      ]);
      expect(rows[2].sections).toEqual([{ kind: "report", text: "The reports are moved." }, { kind: "evidence", text: expect.stringContaining("- https://example.com/o/r/pull/7") }]);
    }
    // A computer alone, and an entry with neither.
    const [first, second] = parseSupervisionPrompt(without.replace(" session_id=1234abcd", "").replace(/；在 Example computer session_id=2345bcde/u, ""))!;
    expect([first.machine, first.session, second.machine, second.session]).toEqual(["Example computer", undefined, undefined, undefined]);
  });

  describe("the computer and the session at the end of a reason", () => {
    const old = "The last attempt stopped；在 Earlier computer session_id=0123cdef";
    const own = "；在 Example computer session_id=2345bcde；已返工 1 轮";
    const letter = (reason: string, ...sections: string[]) => ["📋 督办：你派出去的任务有 1 个要你处理", "（这是 Persona 的督办消息，不是用户发的。）",
      '<persona-supervision level="triage" />', "", `1. 任务「Tidy the docs」（todo_2，signal=review）：待逐项复核，不代表完成${reason}`, ...sections].join("\n");
    const read = (raw: string) => parseSupervisionPrompt(raw)!.map(({ machine, session }) => [machine, session]);

    it("are the current ones, not an earlier session that the reason tells of before", () => {
      const card = golden("supervision_checked_card");
      const raw = card.replace("The Agent repeated one call 12 times.", old);
      expect(raw).not.toBe(card);
      const rows = [["Example computer", "1234abcd"], ["Example computer", "2345bcde"], ["Example computer", "3456cdef"]];
      expect(read(raw)).toEqual(rows);
      expect(read(raw.replace(/\n {3}验收标准：未记录/gu, ""))).toEqual(rows);
      const start = stored(raw, { bytes: raw.slice(raw.indexOf("1. 任务"), raw.indexOf("\n\n3. 任务")).length * 3 }); // cut in the last task
      expect(readSupervisionPrompt(start)?.stored).toBe(true);
      expect(read(start).slice(0, 2)).toEqual(rows.slice(0, 2));
      expect(parseSupervisionPrompt(raw)!.map(({ sections }) => sections)).toEqual(parseSupervisionPrompt(card)!.map(({ sections }) => sections));
    });

    it.each([
      "验收标准：未记录", "验收标准用 task_get 取原文", "验收标准用 todo_get 取原文", "前置结果：", "交付证据（自动核验，未核实不代表通过）：",
      "納品の確認結果（自動確認。未確認は合格に含めません）：", "Delivery evidence (automatic; unverified is not a pass):",
    ])("are read up to the section “%s”, whose words are none of the reason", (heading) => {
      const section = ["   " + heading, "   - " + old];
      expect(read(letter(own, ...section))).toEqual([["Example computer", "2345bcde"]]);
      expect(read(letter(`（${old}\nThe docs are tidy）` + own, ...section))).toEqual([["Example computer", "2345bcde"]]);
      // Both are of one place: what the server did not write is not taken from an earlier line or a later section.
      expect(read(letter(`（${old}\nThe docs are tidy）；在 Example computer`, ...section))).toEqual([["Example computer", undefined]]);
      expect(read(letter(`（${old}\nThe docs are tidy）`, ...section))).toEqual([[undefined, undefined]]);
    });

    describe("in a digest that was cut", () => {
      const none = [undefined, undefined], current = ["Example computer", "2345bcde"];
      /** The stored digest whose kept start ends right before, or with `through` right behind, the first `text`. */
      const cut = (raw: string, text: string, through = false) => {
        const from = raw.indexOf("1. 任务"), at = raw.indexOf(text, from);
        expect(at).toBeGreaterThan(from);
        const start = stored(raw, { bytes: new TextEncoder().encode(raw.slice(from, at + (through ? text.length : 0))).length });
        expect(readSupervisionPrompt(start)?.stored).toBe(true);
        return read(start);
      };
      const reason = `（The build failed.\n${old}\nThe docs are tidy）` + own;
      const second = "2. 任务「Second task」（todo_two，signal=stalled，链接 https://example.com/todos/todo_two）：40 分钟没有进展；在 Example computer session_id=3456cdef";

      it("are not read while the reason may go on behind the cut", () => {
        const raw = letter(reason, "   验收标准：未记录", "   它说：", "   All tidy.");
        // The second line ends with an earlier session, the third has the current one, and the cut is in the third.
        for (const text of ["are tidy", "computer session_id=2345", "2345bcde", "；已返工", "\n   验收标准", "标准：未记录"]) expect(cut(raw, text)).toEqual([none]);
        // The line before the cut one ends with an earlier session, be it the first line of the reason or a later one.
        expect(cut(letter(`；${old}\nThe docs are tidy` + own), "docs are tidy")).toEqual([none]);
        expect(cut(letter(`（It stopped twice.\n${old}\n\nThe docs are tidy）` + own), "docs are tidy")).toEqual([none]);
        // A list in the reason is not the next task.
        for (const list of ["2. 「Tests」 are missing", "\n3. 「Tests」 are missing"]) expect(cut(letter(`（${old}\n${list}）` + own), "are missing")).toEqual([none]);
      });

      it("are read once a section is known to have begun, also by the cut line itself", () => {
        const raw = letter(reason, "   验收标准：未记录", "   它说：", "   All tidy.");
        for (const text of ["未记录", "\n   它说：", "它说：", "tidy."]) expect(cut(raw, text)).toEqual([current]);
        for (const heading of ["它说：", "前置结果：", "交付证据（自动核验，未核实不代表通过）："]) {
          expect(cut(letter(reason, "   " + heading, "   - " + old), heading, true)).toEqual([current]);
          expect(cut(letter(reason, "   " + heading, "   - " + old), "session_id=0123cdef\nThe")).toEqual([none]);
        }
      });

      it("are read of every task before the one that was cut", () => {
        const raw = letter(reason, "", second, "").replace("有 1 个", "有 2 个");
        expect(read(raw)).toEqual([current, ["Example computer", "3456cdef"]]);
        for (const text of ["Second task", "todo_two", "/todos/todo_two）"]) expect(cut(raw, text)).toEqual([current]);
        for (const text of ["分钟没有", "3456cdef"]) expect(cut(raw, text)).toEqual([current, none]);
        expect(cut(raw, "任务「Second")).toEqual([none]);
      });

      it("are read of a task with several signals by the same rule", () => {
        const raw = letter("", "   - signal=report：Agent 主动向你汇报：进度", "").replace("，signal=review）：待逐项复核，不代表完成", "）：\n   - signal=review：待逐项复核，不代表完成" + reason + "\n");
        expect(read(raw)).toEqual([current]);
        expect(cut(raw, "are tidy")).toEqual([none]);
        expect(cut(raw, "主动向你汇报")).toEqual([current]);
      });
    });
  });

  it("keeps the contents of multiple held cards and omits their model-facing routing metadata", () => {
    const rows = parseSupervisionPrompt(golden("supervise.ask"))!;
    expect(rows[0].sections).toEqual([
      { kind: "question", text: "- 用哪个分支？（选项：main / feat/x）" },
      { kind: "question", text: "允许运行 Bash：git push" },
      { kind: "latest", text: "改好了，要推到远端" },
    ]);
  });

  it("skips quoted requests and returned files while preserving report line breaks and evidence", () => {
    const base = golden("estimate_due.en").split("   最初的要求")[0];
    const raw = [
      '<persona-context kind="message-source" title="">',
      '{"kind":"supervision","relay_id":"relay-example"}',
      "</persona-context>",
      base.trimEnd(),
      "   最初的要求（2026-12-01 用户原话）：> Comment 1 > Selected text: > > First line > > Second line（只引了开头，全文见 todo_get）",
      "   它说：",
      "   > Before",
      "   > After",
      "",
      "   **Checked**",
      "   它给的证据：",
      "   - https://example.com/checks",
      "   它交回的文件（已经放到你这台电脑上，直接读；不要让它贴内容）：",
      "   - preview.png：/tmp/fictional-preview.png",
      "   Agent 最后说的：",
      "   Ready to review",
    ].join("\r\n");
    const multiline = raw.replace("> Comment 1 > Selected text: > > First line > > Second line", "> Comment 1\r\n   > Selected text:\r\n   > > First line\r\n   > > Second line");
    for (const prompt of [raw, multiline]) {
      expect(parseSupervisionPrompt(prompt)?.[0].sections).toEqual([
        { kind: "report", text: "> Before\n> After\n\n**Checked**" },
        { kind: "evidence", text: "- https://example.com/checks" },
        { kind: "latest", text: "Ready to review" },
      ]);
    }
  });

  it("uses safe web links and preserves the usable metadata when a link is unsafe", () => {
    const base = golden("estimate_due.zh-Hans").split("1. 任务")[0];
    const raw = base + "1. 任务「Example」（todo_demo，signal=idle+report，链接 https://example.com/todos/todo_demo，来源对话：「Release planning」（dir-42），链接 https://me:secret@example.com/persona/dir-42）：；在 Demo box session_id=beefbeef";
    const parse = (s: string) => parseSupervisionPrompt(s)?.[0];
    const fields = {
      id: "todo_demo", url: "https://example.com/todos/todo_demo", signal: "idle", session: "beefbeef", machine: "Demo box",
      origin: { id: "dir-42", title: "Release planning", url: undefined },
    };
    expect(parse(raw)).toMatchObject(fields);
    // The task's audience (#29360) sits between the signal and the links. It is routing metadata for the model, not shown.
    const withAudience = parse(raw.replace("signal=idle+report，", "signal=idle+report，audience=human，"));
    expect(withAudience).toMatchObject(fields);
    expect(JSON.stringify(withAudience)).not.toContain("audience");
    expect(parse(raw.replace("https://example.com/todos/todo_demo", "javascript:alert(1)"))?.url).toBeUndefined();
    expect(parse(raw.replace("https://example.com/todos/todo_demo", "//example.com/todos/todo_demo"))?.url).toBeUndefined();
  });

  it("returns the PR evidence for a merge without the acceptance instructions", () => {
    const base = golden("estimate_due.en").split("1. 任务")[0];
    const raw = base + "1. 任务「Example」（todo_demo，signal=pr_merged）：（Delivery PR https://github.com/example/repo/pull/42 has merged. Verify done_when independently: call task_review(accepted)）";
    expect(parseSupervisionPrompt(raw)?.[0].sections).toEqual([
      { kind: "evidence", text: "- https://github.com/example/repo/pull/42" },
    ]);
  });

  it("falls back for ordinary injected messages, user lookalikes and incomplete task batches", () => {
    const prompt = golden("estimate_due.en");
    const unrelated = '<persona-context kind="message-source" title="">\n{"kind":"conversation"}\n</persona-context>\n';
    const user = unrelated.replace('"kind":"conversation"', '"author":"user"');
    expect(parseSupervisionPrompt(unrelated + prompt)).toBeUndefined();
    expect(parseSupervisionPrompt(user + prompt)).toBeUndefined();
    expect(parseSupervisionPrompt("An ordinary task message\n<persona-supervision level=\"triage\" />")).toBeUndefined();
    expect(parseSupervisionPrompt(prompt.replace("有 1 个", "有 2 个"))).toBeUndefined();
    expect(parseSupervisionPrompt(prompt.replace("1. 任务", "2. 任务"))).toBeUndefined();
  });
});

const EVENT_ID = "event_0123456789abcdef0123456789abcdef";
const PROVENANCE = '<persona-context kind="message-source" title="">\n{"kind":"supervision","relay_id":"relay-example"}\n</persona-context>\n';

function utf8Prefix(text: string, limit: number): string {
  const bytes = new TextEncoder().encode(text);
  if (bytes.length <= limit) return text;
  let end = limit;
  while (end > 0 && (bytes[end] & 0xc0) === 0x80) end--;
  return new TextDecoder().decode(bytes.slice(0, end));
}

/** What a conversation holds for a digest the server stored (event_payload_relay.go budgetSupervisionEvent and
 *  event_payload.go summarizeSystemEvent): its provenance block, its header, and a summary whose excerpt is the start
 *  of the rest, cut at `bytes`. Go escapes <, > and & in JSON; so does this. */
function stored(digest: string, { bytes = 512, source = "supervision" } = {}): string {
  const marker = digest.indexOf("<persona-supervision level=");
  let end = digest.indexOf("\n", marker);
  if (digest.startsWith("\n<persona-supervision-round />", end)) end = digest.indexOf("\n", end + 1);
  const header = digest.slice(0, end);
  const summary = JSON.stringify({
    title: header.split("\n")[0], source, status: "update", excerpt: utf8Prefix(digest.slice(end).trim(), bytes),
    event_id: EVENT_ID, expand_event: { id: EVENT_ID },
  }).replace(/</g, "\\u003c").replace(/>/g, "\\u003e").replace(/&/g, "\\u0026");
  return PROVENANCE + header + "\n\n" + summary;
}

const head = (count: number) => golden("estimate_due.zh-Hans").split("1. 任务")[0].replace("有 1 个", `有 ${count} 个`);
// The entry from the report in #29529, with made-up names: links, then the source conversation and its link.
const idleLine = "1. 任务「Example backend upgrade」（todo_0123456789abcdef，signal=idle+report，链接 https://example.com/todos/todo_0123456789abcdef，"
  + "来源对话：「Release planning」（agy-11111111-2222-3333-4444-555555555555），链接 https://example.com/persona/agy-11111111-2222-3333-4444-555555555555）："
  + "Agent 停下了，但没做完；停下前它主动向你汇报说做完了（同一轮，合成这一条）（没做完：没做完）；在 Demo box session_id=beefbeef";
const idleTask = {
  title: "Example backend upgrade", id: "todo_0123456789abcdef", url: "https://example.com/todos/todo_0123456789abcdef", signal: "idle",
  origin: { id: "agy-11111111-2222-3333-4444-555555555555", title: "Release planning", url: "https://example.com/persona/agy-11111111-2222-3333-4444-555555555555" },
};
const longReport = "   它说：\n" + Array.from({ length: 200 }, (_, i) => `   Finished step ${i + 1} of the upgrade.`).join("\n");

describe("supervision digests the server stored (#29529)", () => {
  it("reads the same task inline and stored, under a provenance block with a relay id, in the reported field order", () => {
    const inline = PROVENANCE + head(1) + idleLine + "\n   验收标准用 todo_get 取原文\n" + longReport;
    expect(readSupervisionPrompt(inline)).toMatchObject({ count: 1, stored: false, tasks: [{ ...idleTask, machine: "Demo box", session: "beefbeef" }] });

    expect(readSupervisionPrompt(stored(inline))).toMatchObject({ count: 1, stored: true, tasks: [{ ...idleTask, machine: "Demo box", session: "beefbeef" }] });

    // Cut inside the reason, the computer and session written at its end are not guessed from what is left.
    const atMachine = new TextEncoder().encode(inline.slice(inline.indexOf("1. 任务"), inline.indexOf("ox session_id"))).length;
    const prompt = readSupervisionPrompt(stored(inline, { bytes: atMachine }))!;
    expect(prompt).toMatchObject({ count: 1, stored: true, tasks: [idleTask] });
    expect(prompt.tasks[0].machine).toBeUndefined();
    expect(prompt.tasks[0].session).toBeUndefined();
    expect(prompt.tasks[0].sections).toEqual([]);
    expect(parseSupervisionPrompt(stored(inline, { bytes: atMachine }))).toEqual(prompt.tasks);
  });

  it("reads a whole entry's computer and session, and never a half link, report or entry", () => {
    const second = "2. 任务「Second task」（todo_two，signal=stalled，链接 https://example.com/todos/todo_two）：40 分钟没有进展";
    const inline = head(2) + idleLine + "\n   验收标准用 todo_get 取原文\n" + second + "\n" + longReport;
    const atSecondLink = new TextEncoder().encode(inline.slice(inline.indexOf("1. 任务"), inline.indexOf("todo_two）"))).length;
    const prompt = readSupervisionPrompt(stored(inline, { bytes: atSecondLink }))!;
    expect(prompt).toMatchObject({ count: 2, stored: true, tasks: [{ ...idleTask, machine: "Demo box", session: "beefbeef" }] });

    const withReport = head(1) + idleLine + "\n   它说：\n   See https://example.com/checks/12345 for the run\n" + longReport;
    const atHalfLink = new TextEncoder().encode(withReport.slice(withReport.indexOf("1. 任务"), withReport.indexOf("345 for"))).length;
    const cut = readSupervisionPrompt(stored(withReport, { bytes: atHalfLink }))!;
    expect(cut.tasks[0].sections).toEqual([]);
    expect(JSON.stringify(cut)).not.toContain("example.com/checks");
  });

  it("reads the start of the real mixed digest and counts every task", () => {
    const prompt = readSupervisionPrompt(stored(golden("supervise.digest")))!;
    expect(prompt.count).toBe(12);
    expect(prompt.stored).toBe(true);
    expect(prompt.tasks.length).toBeGreaterThan(0);
    expect(prompt.tasks.length).toBeLessThan(12);
    expect(prompt.tasks[0]).toMatchObject({ id: "todo_3", title: "整理材料", signal: "needs_you" });
  });

  it("leaves other stored events, unreadable starts and fresh-round markers to the right reader", () => {
    const inline = head(1) + idleLine + "\n" + longReport;
    expect(readSupervisionPrompt(stored(inline, { source: "conv-release" }))).toBeUndefined();
    expect(readSupervisionPrompt(stored(inline, { bytes: 40 }))).toBeUndefined();
    const fresh = golden("supervise.digest").replace('<persona-supervision level="triage" />', '<persona-supervision level="triage" />\n<persona-supervision-round />');
    expect(readSupervisionPrompt(stored(fresh))?.tasks[0]).toMatchObject({ id: "todo_3" });
  });
});

describe("grouped supervision entries (prompt_context_dedup)", () => {
  // assistant/supervise.md with PromptContextDedup and two signals for one task, as RenderSupervise writes it.
  const grouped = [
    "📋 督办：你派出去的任务有 2 个要你处理",
    "（这是 Persona 的督办消息，不是用户发的。你督办自己派出的任务。）",
    '<persona-supervision level="triage" />',
    "",
    "1. 任务「Example task」（todo_demo，链接 https://example.com/todos/todo_demo，来源对话：「Release planning」（dir-42），链接 https://example.com/persona/dir-42）：",
    "   - signal=idle+report：Agent 停下了，但没做完；停下前它主动向你汇报说做完了（同一轮，合成这一条）；在 Demo box session_id=beefbeef",
    "   验收标准用 todo_get 取原文",
    "   它说：",
    "   Finished the first part.",
    "",
    "   - signal=report：Agent 主动向你汇报：进度",
    "",
    "   它说：",
    "   Second update.",
    "",
    "2. 任务「Second task」（todo_two，signal=stalled，链接 https://example.com/todos/todo_two）：40 分钟没有进展",
    "   验收标准：未记录",
  ].join("\n");

  it("takes each grouped task's first signal, its computer and session, and keeps each signal's report", () => {
    expect(parseSupervisionPrompt(grouped)).toEqual([
      expect.objectContaining({
        title: "Example task", id: "todo_demo", signal: "idle", machine: "Demo box", session: "beefbeef",
        origin: { id: "dir-42", title: "Release planning", url: "https://example.com/persona/dir-42" },
        sections: [{ kind: "report", text: "Finished the first part." }, { kind: "report", text: "Second update." }],
      }),
      expect.objectContaining({ title: "Second task", id: "todo_two", signal: "stalled", sections: [] }),
    ]);
  });

  it("reads the computer and the session at the end of a first signal's reason of two lines, and none of a later signal's", () => {
    const own = "；在 Demo box session_id=beefbeef";
    const read = (raw: string) => parseSupervisionPrompt(raw)!.map(({ machine, session }) => [machine, session]);
    expect(read(grouped.replace(own, "（It repeated a call.\nThe build is done）" + own))).toEqual([["Demo box", "beefbeef"], [undefined, undefined]]);
    expect(read(grouped.replace(own, "（It stopped；在 Other box session_id=cafecafe\nThe build is done）" + own))).toEqual([["Demo box", "beefbeef"], [undefined, undefined]]);
    expect(read(grouped.replace(own, "").replace("汇报：进度", "汇报：进度；在 Other box session_id=cafecafe"))[0]).toEqual([undefined, undefined]);
  });

  it("does not read a task line without any signal", () => {
    expect(parseSupervisionPrompt(grouped.replace(/\n {3}- signal=idle\+report：[^\n]*/u, ""))).toBeUndefined();
  });
});

describe("supervisionFallbackText", () => {
  it("keeps the title and words and drops the envelope, context blocks and markers written for the model", () => {
    const raw = PROVENANCE + golden("supervise.digest").replace("1. 任务「整理材料」", "1. 任务「整理材料」 ?")
      .replace('<persona-supervision level="triage" />', '<persona-supervision level="triage" />\n<persona-supervision-round />')
      + '\n<persona-context kind="context" title="todo_3">\nmodel-only detail\n</persona-context>';
    const { title, body } = supervisionFallbackText(raw);
    expect(title).toBe("📋 督办：你派出去的任务有 12 个要你处理");
    expect(body.startsWith("1. 任务「整理材料」 ?")).toBe(true);
    expect(body).not.toMatch(/persona-|这是 Persona 的督办消息|model-only detail/);
  });

  it("keeps a stored summary line for its card and any other text whole, without markup", () => {
    const { title, body } = supervisionFallbackText(stored(head(1) + idleLine + "\n" + longReport, { bytes: 40 }));
    expect(title).toBe("📋 督办：你派出去的任务有 1 个要你处理");
    expect(body.startsWith('{"title":')).toBe(true);
    expect(supervisionFallbackText('Words\n<persona-supervision level="info" />\nmore')).toEqual({ title: undefined, body: "Words\nmore" });
  });
});

