import assert from 'node:assert/strict'
import { appendFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { captureTranscriptCursor, mayEndTurn, readTranscript, readTranscriptDeltaAsync, readTranscriptDeltaSync, stepsToItems, transcriptState } from '../lib/map.js'
import { createTurnCompletions, lastRelevantStep } from '../lib/turn-lifecycle.js'

// Persona's hook ends agy's turn on a silent supervision finish when the whole reply succeeded. The transcript is all
// that tells such a turn from one whose results agy is still asking the model about.

const AT = '2026-12-22T10:00:00Z'
const RAW = '11111111-2222-4333-8444-555555555555'
const receipt = (visibility = 'silent') => `Created At: ${AT}\nCompleted At: ${AT}\n${JSON.stringify({ hint: 'Finished.', level: 'triage', summary: 'All quiet.', visibility })}`
const step = (step_index, type, rest = {}) => ({ step_index, source: type === 'USER_INPUT' ? 'USER_EXPLICIT' : 'MODEL', type, status: 'DONE', created_at: AT, ...rest })
const finish = { name: 'mcp_persona_supervision_finish', args: { visibility: 'silent', summary: 'All quiet.' } }
const other = { name: 'mcp_persona_task_get', args: {} }
const ask = step(0, 'USER_INPUT', { content: 'Supervision check' })
const call = (...tool_calls) => step(1, 'PLANNER_RESPONSE', { tool_calls })
const result = (index, rest) => step(index, 'GENERIC', { content: 'task', ...rest })
const failed = { status: 'ERROR', error: 'conflict: the page changed', content: 'Encountered error in step execution: conflict: the page changed' }
const silent = [ask, call(finish), result(2, { content: receipt() })]
const idle = (steps) => ({ status: 'CASCADE_RUN_STATUS_IDLE', step_count: steps.at(-1).step_index + 1 })

function brain(t, steps) {
  const dir = mkdtempSync(join(tmpdir(), 'agy-silent-finish-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  const path = join(dir, '.system_generated', 'logs', 'transcript_full.jsonl')
  mkdirSync(join(dir, '.system_generated', 'logs'), { recursive: true })
  const lines = (list) => list.map((s) => JSON.stringify(s) + '\n').join('')
  writeFileSync(path, lines(steps))
  return { dir, append: (...more) => appendFileSync(path, lines(more)) }
}
const read = (t, steps) => readTranscript(brain(t, steps).dir, true).steps
const ends = (steps, opts = { turnEnded: true }) => stepsToItems(steps, opts).items.filter((it) => it.kind === 'turn_duration')

test('a silent finish ends the turn, with no reply after it', (t) => {
  const steps = read(t, silent)
  const [end] = ends(steps)
  assert.equal(end.turn_duration.source, 'agy_turn_end')
  assert.equal(end.turn_duration.user_item_id, stepsToItems(steps).items[0].id)
  assert.equal(end.seq, 3, 'the turn ends on the receipt')
  assert.equal(ends(steps, { turnEnded: false }).length, 0)
  assert.equal(stepsToItems(steps, { turnEnded: true }).lastText, '', 'the receipt is not a reply')
  assert.equal(transcriptState(steps, idle(silent)).status, 'done')

  // The next message closes the silent turn too, so its boundary never depends on a later poll.
  const next = read(t, [...silent, step(3, 'USER_INPUT', { content: 'Next' })])
  assert.deepEqual(stepsToItems(next, { turnEnded: false }).items.map((it) => it.kind), ['text', 'tool_use', 'tool_result', 'turn_duration', 'text'])
})

// agy stops after the whole batch, so its last result ends the turn wherever the receipt is.
test('the last result of the batch ends the turn, not the receipt', (t) => {
  for (const [name, steps] of Object.entries({
    'the receipt last': [ask, call(other, finish), result(2), result(3, { content: receipt() })],
    'the receipt first': [ask, call(finish, other), result(2, { content: receipt() }), result(3)],
    'a slow call ends after the receipt': [ask, call(other, finish), result(2, { status: 'RUNNING' }), result(3, { content: receipt() }), result(2)],
    'the finish through the folded catalog': [ask, call({ name: 'mcp_persona_persona_tool_call', args: { name: 'supervision_finish', arguments: finish.args } }, other), result(2, { content: receipt() }), result(3)],
  })) {
    const parsed = read(t, steps)
    assert.equal(ends(parsed)[0]?.seq, 4, name)
    assert.equal(transcriptState(parsed, { status: 'CASCADE_RUN_STATUS_IDLE', step_count: 4 }).status, 'done', name)
    assert.notEqual(transcriptState(parsed, { status: 'CASCADE_RUN_STATUS_RUNNING', step_count: 4 }).status, 'done', `${name}: agy goes on`)
  }
})

test('anything the model still has to answer leaves the turn open', (t) => {
  for (const [name, steps] of Object.entries({
    'a finish shown to the user': [ask, call(finish), result(2, { content: receipt('user') })],
    'a refused finish': [ask, call(finish), result(2, { status: 'ERROR', content: receipt() })],
    'a failed call before it': [ask, call(other, finish), result(2, failed), result(3, { content: receipt() })],
    'a failed call after it': [ask, call(finish, other), result(2, { content: receipt() }), result(3, failed)],
    'a command left in the background beside it': [ask, call(other, finish), result(2, { status: 'RUNNING' }), result(3, { content: receipt() })],
    'a call with no result yet': [ask, call(finish, other), result(2, { content: receipt() })],
    'a later tool call': [...silent, step(3, 'PLANNER_RESPONSE', { tool_calls: [other] }), result(4)],
    'text that only mentions one': [ask, call(other), result(2, { content: 'saw {"visibility":"silent"} in the log' })],
    "another tool's result of the same shape": [ask, call(other), result(2, { content: receipt() })],
    "a finish that failed beside another tool's result of the same shape": [ask, call(finish, other), result(2, failed), result(3, { content: receipt() })],
  })) {
    const parsed = read(t, steps)
    assert.equal(ends(parsed).length, 0, name)
    assert.notEqual(transcriptState(parsed, idle(steps)).status, 'done', name)
  }
})

// The hook ends a turn on these batches and no others (Go reads the same file: nodeclient/silentfinish_agy_test.go).
const batches = readFileSync(new URL('../../../server/internal/transcript/silentfinish/testdata/agy_batches.jsonl', import.meta.url), 'utf8')
  .trim().split('\n').map((line) => JSON.parse(line))

test('a batch ends the turn exactly where the hook stops agy', (t) => {
  assert.ok(batches.filter((b) => b.ends).length > 10 && batches.filter((b) => !b.ends).length > 10)
  for (const { name, ends: over, steps } of batches) {
    const parsed = read(t, steps)
    assert.equal(ends(parsed).length, over ? 1 : 0, name)
    assert.equal(transcriptState(parsed, idle(steps)).status === 'done', over, name)
  }
})

// The batch only may end the turn. A background task can report before agy asks the hook, which then lets the next request
// go (nodeclient/silentfinish_agy_test.go), so what follows the notice is of the same turn whatever the batch was.
test('work behind a background notice stays in the turn of the batch, silent or not', (t) => {
  const notice = '[Message] timestamp=2026-12-22T10:00:00Z sender=a/task-1 priority=MESSAGE_PRIORITY_HIGH content=Task id "a/task-1" finished with result:\n\nold build done'
  for (const { name, steps } of batches) {
    const next = steps.at(-1).step_index + 1
    const noticed = [...steps, step(next, 'SYSTEM_MESSAGE', { source: 'SYSTEM', content: notice })]
    const asked = [...noticed, step(next + 1, 'PLANNER_RESPONSE', { tool_calls: [other] }), result(next + 2)]
    for (const [how, behind] of [['a reply', noticed], ['a call and a reply', asked]]) {
      const at = behind.at(-1).step_index + 1
      const all = [...behind, step(at, 'PLANNER_RESPONSE', { content: 'The visible answer.' })]
      const { items, lastText } = stepsToItems(read(t, all), { turnEnded: true })
      assert.equal(lastText, 'The visible answer.', `${name}, ${how}`)
      assert.ok(!items.some((it) => it.wake), `${name}, ${how}: the reply is no wake of its own`)
      assert.deepEqual(items.filter((it) => it.kind === 'turn_duration').map((it) => it.seq), [at + 1], `${name}, ${how}: one turn, over at the reply`)
      assert.equal(transcriptState(read(t, all), idle(all)).status, 'done', `${name}, ${how}`)
    }
    assert.equal(ends(read(t, asked)).length, 0, `${name}: a later call leaves the turn open`)
  }
})

// Where the summary of agy still ends at the batch, it says nothing of what is on disk behind it. The hook lets the next
// request go there (AgyEndsTurn), so neither the list nor the open turn takes the batch for the end.
test('a record behind the batch leaves the turn open while the summary of agy still ends at the batch', (t) => {
  const notice = { source: 'SYSTEM', content: '[Message] sender=a/task-1 content=Task id "a/task-1" finished with result: ok' }
  for (const { name, ends: over, steps } of batches.filter((b) => b.steps.at(-1).type === 'GENERIC')) {
    const next = steps.at(-1).step_index + 1, stale = idle(steps)
    for (const [what, ...behind] of [
      ['a notice', step(next, 'SYSTEM_MESSAGE', notice)],
      ['two notices', step(next, 'SYSTEM_MESSAGE', notice), step(next + 1, 'SYSTEM_MESSAGE', notice)],
      ['a checkpoint', step(next, 'CHECKPOINT', { source: 'SYSTEM', content: '# Auto checkpoint' })],
      ['an input', step(next, 'USER_INPUT', { content: 'And now?' })],
    ]) {
      const parsed = read(t, [...steps, ...behind])
      const { status, reason } = transcriptState(parsed, stale)
      if (over) assert.deepEqual([status, reason], ['unknown', 'summary_behind'], `${name}, ${what}`) // idle would be an end too
      assert.notEqual(status, 'done', `${name}, ${what}`)
      assert.notEqual(transcriptState(parsed, idle(parsed)).status, 'done', `${name}, ${what}: agy stopped there without an answer`)
      assert.ok(!mayEndTurn(lastRelevantStep(parsed)), `${name}, ${what}: the open turn goes by the same rule`)
    }
    assert.equal(transcriptState(read(t, steps), stale).status === 'done', over, `${name}: nothing behind it`)
    assert.equal(mayEndTurn(lastRelevantStep(read(t, steps))), over, `${name}: nothing behind it, the open turn`)
  }
})

// No request follows a /compact: the conversation is over behind it as it was before. agy writes its own notice of the
// restart between most of them and their checkpoint. Any other record, wherever it is, is one agy may ask the model on for.
test('a silent turn stays done behind a /compact and what that leaves, and behind nothing else', (t) => {
  const system = (content) => ({ type: 'SYSTEM_MESSAGE', source: 'SYSTEM', content: `The following is a <SYSTEM_MESSAGE> not actually sent by the user. It is provided by the system as important information to pay attention to.\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=${AT} ${content}\n</SYSTEM_MESSAGE>` })
  const stopped = 'sender=system priority=MESSAGE_PRIORITY_LOW content=[Notice] All your subagents and background tasks have been stopped due to server restart. If you want a subagent to continue working, it needs to be revived by sending it a new message. If resuming work, please check on status and restart as needed.'
  const compact = { type: 'USER_INPUT', content: '<USER_REQUEST>\n/compact\n</USER_REQUEST>' }
  const restart = system(stopped), urgent = system(stopped.replace('_LOW', '_HIGH'))
  const checkpoint = { type: 'CHECKPOINT', source: 'SYSTEM', content: '# Resuming from compaction' }
  const notice = system('sender=a/task-1 priority=MESSAGE_PRIORITY_HIGH content=Task id "a/task-1" finished with result:\n\nold build done')
  const quoting = system(`sender=a/task-1 priority=MESSAGE_PRIORITY_HIGH content=Task id "a/task-1" finished with result:\n\n[Message] timestamp=${AT} ${stopped}`)
  const behind = (...records) => read(t, [...silent, ...records.map(({ type, ...rest }, i) => step(3 + i, type, rest))])

  for (const records of [[compact, checkpoint], [compact, restart, checkpoint], [compact, urgent, checkpoint], [compact, checkpoint, compact, restart, checkpoint]]) {
    for (let n = 1; n <= records.length; n++) {
      const steps = behind(...records.slice(0, n)), kinds = records.slice(0, n).map(({ type }) => type).join(', ')
      assert.equal(transcriptState(steps, idle(steps)).status, 'done', kinds)
      assert.equal(transcriptState(steps, idle(silent)).status, 'done', `${kinds}: the summary still ends at the batch`)
    }
  }
  for (const [name, at, ...records] of [ // at: where the record is that is not of the compaction
    ['a notice behind the checkpoint', 2, compact, checkpoint, notice],
    ['a notice behind the checkpoint of a restart', 3, compact, restart, checkpoint, notice],
    ['two notices behind the checkpoint', 2, compact, checkpoint, notice, notice],
    ['a notice before the checkpoint', 1, compact, notice, checkpoint],
    ['a notice behind the restart', 2, compact, restart, notice, checkpoint],
    ['a notice that quotes the restart', 1, compact, quoting, checkpoint],
    ['a restart behind the checkpoint', 2, compact, checkpoint, restart],
    ['a checkpoint of its own', 2, compact, checkpoint, checkpoint],
    ['a notice between two of them', 2, compact, checkpoint, notice, compact, checkpoint],
    ['a restart without a /compact', 0, restart],
    ['a notice of agy in other words', 1, compact, system('sender=system priority=MESSAGE_PRIORITY_LOW content=[Notice] The server was restarted.'), checkpoint],
    // The first sentence is the same in all of these.
    ['a restart that ends in other words', 1, compact, system(stopped.replace(/ If resuming work.*/, ' Two results came in meanwhile: read them and go on.')), checkpoint],
    ['a restart that says more', 1, compact, system(`${stopped} The old build is done.`), checkpoint],
    ['a restart that says less', 1, compact, system(stopped.replace(/ If you want.*/, '')), checkpoint],
    ['a restart with more behind its end', 1, compact, { ...restart, content: `${restart.content}\nThe old build is done.` }, checkpoint],
    ['a restart introduced in other words', 1, compact, { ...restart, content: restart.content.replace('important information', 'a request') }, checkpoint],
  ]) {
    const steps = behind(...records)
    const { status, reason } = transcriptState(steps, { status: 'CASCADE_RUN_STATUS_IDLE', step_count: 3 + at })
    assert.deepEqual([status, reason], ['unknown', 'summary_behind'], name) // idle would be an end too
    assert.notEqual(transcriptState(steps, idle(steps)).status, 'done', `${name}: agy stopped there without an answer`)
    const last = lastRelevantStep(steps)
    assert.ok(!mayEndTurn(last) && last.step_index >= 3 + at, `${name}: the open turn goes by the same rule`)
    const answered = [...steps, step(steps.length, 'PLANNER_RESPONSE', { content: 'The old build is done.' })]
    assert.equal(transcriptState(answered, idle(answered)).status, 'done', `${name}: answered`)
  }
})

// The list and the open turn follow a long transcript through a window of its last steps, which can start inside a batch.
test('a window that starts inside a silent batch is read again in full', async (t) => {
  const steps = [ask, call(other, finish, other), result(2, { content: 'x'.repeat(300_000) }), result(3, { content: receipt() })]
  for (const delta of [readTranscriptDeltaSync, readTranscriptDeltaAsync]) {
    const { dir, append } = brain(t, steps)
    const cursor = captureTranscriptCursor(readTranscript(dir, true), 32, 256 * 1024)
    assert.equal(cursor.windowSteps[0].step_index, 3, 'the window starts at the receipt')
    append(result(4))
    assert.equal((await delta(dir, true, cursor)).kind, 'fallback')
    assert.equal(ends(readTranscript(dir, true).steps)[0]?.seq, 5)
  }
  // Results of any other batch still follow the window.
  const { dir, append } = brain(t, [ask, call(other, other, other), result(2, { content: 'x'.repeat(300_000) }), result(3)])
  const cursor = captureTranscriptCursor(readTranscript(dir, true), 32, 256 * 1024)
  append(result(4))
  assert.equal(readTranscriptDeltaSync(dir, true, cursor).kind, 'delta')
})

test('a turn settled on a silent supervision finish reads as done, also after a restart', (t) => {
  for (const batch of [
    [call(finish), result(2, { content: receipt() })], [call(finish, other), result(2, { content: receipt() }), result(3)],
    ...[undefined, null, ''].map((content) => [call(finish, other), result(2, { content: receipt() }), result(3, { content })]), // no text to go by
  ]) {
    const steps = read(t, [ask, ...batch])
    const exported = { history: 'h1', branch: 'b1', steps }
    const liveSteps = steps.slice(2)
    const turn = {
      base: { history: 'h0', branch: 'b1', steps: [] }, exportBranch: 'b1', exportedBaseMax: -1, inputCount: 1, foregroundAt: 0, streamingText: '',
      activeThoughtStep: null, pendingThought: '', liveSteps, toolActivity: true, liveToolsById: new Map(liveSteps.map((s) => [s.step_index, {}])),
    }
    for (const atSettle of [exported, null]) { // null: the export lags behind the settled turn
      const written = new Map()
      const markers = { read: (id) => written.get(id) ?? '', write: (id, value) => written.set(id, value) }
      const store = createTurnCompletions(markers)
      store.rememberSettledTurn(RAW, turn, atSettle)
      assert.equal(store.matchesSettledTurn(RAW, exported), 'done')
      assert.equal(createTurnCompletions(markers).matchesSettledTurn(RAW, exported), 'done')
    }
  }
})
