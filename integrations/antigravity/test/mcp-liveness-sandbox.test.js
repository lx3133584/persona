import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { once } from 'node:events'
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, utimesSync, writeFileSync } from 'node:fs'
import { createServer } from 'node:net'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { createInterface } from 'node:readline'
import { describe, it } from 'node:test'
import { fileURLToPath } from 'node:url'
import * as acp from '../lib/acp.js'

const { AgyAcpClient } = acp
const PROXY = fileURLToPath(new URL('../mcp-proxy.mjs', import.meta.url))
const UPSTREAM = fileURLToPath(new URL('./fake-mcp-server.mjs', import.meta.url))
const TIMEOUT = { timeout: 15_000 }

function makeFakeAgyForLiveness(dir) {
  const scriptPath = join(dir, 'fake-agy-liveness.mjs')
  writeFileSync(
    scriptPath,
    `#!/usr/bin/env node
import { spawn } from 'node:child_process'
import { appendFileSync, readFileSync, writeFileSync } from 'node:fs'
import { isAbsolute, join } from 'node:path'
import { createInterface } from 'node:readline'

const cfgPath = process.env.FAKE_AGY_CFG
const callsPath = process.env.FAKE_AGY_CALLS
const proxyPidPath = process.env.FAKE_PROXY_PID

function cfg() {
  try { return JSON.parse(readFileSync(cfgPath, 'utf8')) } catch { return {} }
}
function record(entry) {
  if (callsPath) appendFileSync(callsPath, JSON.stringify(entry) + '\\n')
}
function send(msg) {
  process.stdout.write(JSON.stringify(msg) + '\\n')
}

const proxies = new Map()
async function preload(msg, sessionId, config) {
  const server = msg.params?.mcpServers?.find(({ name }) => name === 'persona')
  if (!server) return
  proxies.get(sessionId)?.stdin.end()
  const proxy = spawn(server.command, server.args, {
    env: { ...process.env, ...Object.fromEntries((server.env || []).map(({ name, value }) => [name, value])) },
    stdio: ['pipe', 'pipe', 'ignore'],
  })
  proxies.set(sessionId, proxy)
  if (proxyPidPath && proxy.pid) writeFileSync(proxyPidPath, String(proxy.pid))
  const listed = new Promise((resolve) => {
    proxy.once('error', resolve)
    proxy.once('exit', resolve)
    proxy.stdin.on('error', resolve)
    createInterface({ input: proxy.stdout }).on('line', (line) => {
      const response = JSON.parse(line)
      if (response.id === 1) {
        proxy.stdin.write(JSON.stringify({ jsonrpc: '2.0', method: 'notifications/initialized' }) + '\\n')
        proxy.stdin.write(JSON.stringify({
          jsonrpc: '2.0', id: 2, method: 'tools/list', params: { fail: Boolean(config.failList) },
        }) + '\\n')
      }
      if (response.id === 2) resolve()
    })
  })
  proxy.stdin.write(JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'initialize' }) + '\\n')
  await listed
  // Optionally rewrite the receipt file to simulate a PID from an isolated PID namespace.
  const receiptIdx = server.args.indexOf('--receipt')
  if (config.rewriteReceiptTo !== undefined && receiptIdx >= 0 && server.args[receiptIdx + 1]) {
    const raw = server.args[receiptIdx + 1]
    const receiptPath = isAbsolute(raw) ? raw : join(process.env.PERSONA_AGY_RECEIPT_DIR, raw)
    writeFileSync(receiptPath, String(config.rewriteReceiptTo) + '\\n')
  }
  if (config.killProxyAfterList && proxy.pid) {
    const exited = new Promise((resolve) => proxy.once('exit', resolve))
    process.kill(proxy.pid, 'SIGKILL')
    await exited
  }
}

createInterface({ input: process.stdin, crlfDelay: Infinity }).on('close', () => {
  for (const proxy of proxies.values()) {
    try { proxy.kill('SIGKILL') } catch {}
  }
}).on('line', async (line) => {
  const trimmed = line.trim()
  if (!trimmed) return
  const msg = JSON.parse(trimmed)
  record({ method: msg.method, params: msg.params })
  const c = cfg()
  if (msg.method === 'initialize') {
    send({ jsonrpc: '2.0', id: msg.id, result: { protocolVersion: 1, agentInfo: { version: '1.5.30' }, authMethods: [] } })
    return
  }
  if (msg.method === 'session/new') {
    const sessionId = c.sessionId || 'sess-live-1'
    await preload(msg, sessionId, c)
    send({ jsonrpc: '2.0', id: msg.id, result: { sessionId } })
    return
  }
  if (msg.method === 'session/resume') {
    await preload(msg, msg.params.sessionId, c)
    send({ jsonrpc: '2.0', id: msg.id, result: {} })
    return
  }
  if (msg.id !== undefined) send({ jsonrpc: '2.0', id: msg.id, result: {} })
})
`,
    { mode: 0o755 },
  )
  return scriptPath
}

function makeHarness(t, cfg, clientOpts = {}, dir = mkdtempSync(join(tmpdir(), 'agy-uds-test-'))) {
  const scriptPath = makeFakeAgyForLiveness(dir)
  const cfgPath = join(dir, 'cfg.json')
  const callsPath = join(dir, 'calls.jsonl')
  const proxyPidPath = join(dir, 'proxy.pid')
  writeFileSync(cfgPath, JSON.stringify(cfg))
  writeFileSync(callsPath, '')
  const logs = []
  const client = new AgyAcpClient({
    bin: process.execPath,
    args: [scriptPath, 'acp'],
    env: { FAKE_AGY_CFG: cfgPath, FAKE_AGY_CALLS: callsPath, FAKE_PROXY_PID: proxyPidPath },
    log: (m) => logs.push(m),
    verifyPersonaMcp: true,
    mcpPreloadRetryLimit: 0,
    ...clientOpts,
  })
  const calls = () => readFileSync(callsPath, 'utf8').split('\n').filter(Boolean).map((l) => JSON.parse(l))
  const proxyPid = () => Number(readFileSync(proxyPidPath, 'utf8').trim())
  t.after(async () => {
    await client.stop()
    rmSync(dir, { recursive: true, force: true })
  })
  return { dir, client, logs, calls, proxyPid, setCfg: (next) => writeFileSync(cfgPath, JSON.stringify(next)) }
}

function proxiedMcp(dir, tools = [{ name: 'agents_list', inputSchema: { type: 'object' } }]) {
  const catalog = join(dir, 'catalog.json')
  writeFileSync(catalog, JSON.stringify(tools))
  return [{ name: 'persona', command: process.execPath, args: [PROXY, process.execPath, UPSTREAM, catalog], env: [] }]
}

function spawnProxy(t, proxyArgs, upstreamScript = UPSTREAM, upstreamArgs = []) {
  const proc = spawn(process.execPath, [PROXY, ...proxyArgs, process.execPath, upstreamScript, ...upstreamArgs], {
    stdio: ['pipe', 'pipe', 'pipe'],
  })
  t.after(() => {
    try { proc.kill('SIGKILL') } catch {}
  })
  const waiting = new Map()
  createInterface({ input: proc.stdout }).on('line', (line) => {
    const msg = JSON.parse(line)
    const resolve = waiting.get(msg.id)
    waiting.delete(msg.id)
    resolve?.(msg)
  })
  let id = 0
  const call = (method, params) => new Promise((resolve) => {
    const requestID = ++id
    waiting.set(requestID, resolve)
    proc.stdin.write(JSON.stringify({ jsonrpc: '2.0', id: requestID, method, params }) + '\n')
  })
  return { proc, call }
}

const preloadLogs = (logs) => logs.filter((line) => line.startsWith('{"event":"agy_mcp_preload"')).map(JSON.parse)

describe('MCP proxy cross-PID-namespace UDS liveness', () => {
  it('accepts a live proxy even when receipt holds an unreachable foreign-namespace PID', TIMEOUT, async (t) => {
    // Simulates bwrap --unshare-pid where the proxy writes a small namespace-local PID
    // that does not exist in the host PID namespace (ESRCH on host process.kill(pid, 0)).
    const { dir, client, calls } = makeHarness(t, { rewriteReceiptTo: 99999999 })
    const servers = proxiedMcp(dir)
    await client.ensureSessionLoaded('s-foreign-pid', dir, servers)
    await client.prompt('s-foreign-pid', [{ type: 'text', text: 'hello from sandbox' }])
    assert.equal(calls().some((c) => c.method === 'session/prompt'), true)
  })

  it('rejects a SIGKILLed proxy immediately even when receipt PID collides with a live host PID', TIMEOUT, async (t) => {
    // Simulates bwrap --unshare-pid where the dead proxy's namespace PID collides with a
    // live unrelated host process (process.pid here), so PID-only probing falsely passes.
    const { dir, client, logs, calls } = makeHarness(t, {
      rewriteReceiptTo: process.pid,
      killProxyAfterList: true,
    })
    const servers = proxiedMcp(dir)
    await assert.rejects(async () => {
      await client.ensureSessionLoaded('s-pid-collision', dir, servers)
      await client.prompt('s-pid-collision', [{ type: 'text', text: 'should not send' }])
    }, { code: 'agy_mcp_unavailable' })
    assert.equal(calls().some((c) => c.method === 'session/prompt'), false)
    assert.equal(preloadLogs(logs).at(-1)?.reason, 'proxy_exited')
  })

  it('detects SIGKILL of a previously ready proxy before prompting and cleans up socket files', TIMEOUT, async (t) => {
    const { dir, client, logs, proxyPid } = makeHarness(t, {})
    const servers = proxiedMcp(dir)
    await client.ensureSessionLoaded('s-kill-midflight', dir, servers)
    const entry = client.loadedSessions.get('s-kill-midflight')
    const receiptPath = entry?.mcpReceipt
    const sockPath = entry?.mcpLiveness || (receiptPath ? `${receiptPath}.sock` : '')
    assert.ok(receiptPath && existsSync(receiptPath), 'receipt should exist while session is loaded')
    assert.ok(sockPath && existsSync(sockPath), 'UDS socket should exist while proxy is alive')

    const pid = proxyPid()
    process.kill(pid, 'SIGKILL')
    // Wait until the killed proxy is reaped.
    const deadline = Date.now() + 3_000
    while (Date.now() < deadline) {
      try { process.kill(pid, 0) } catch { break }
      await new Promise((r) => setTimeout(r, 15))
    }

    await assert.rejects(
      client.prompt('s-kill-midflight', [{ type: 'text', text: 'after kill' }]),
      { code: 'agy_mcp_unavailable' },
    )
    assert.equal(preloadLogs(logs).at(-1)?.reason, 'proxy_exited')

    client.evictSession('s-kill-midflight')
    assert.equal(existsSync(receiptPath), false, 'receipt cleaned on evict')
    assert.equal(existsSync(sockPath), false, 'socket file cleaned on evict')
  })

  it('reports pending -> ready -> proxy_exited across shutdown() race while upstream ignores SIGTERM', TIMEOUT, async (t) => {
    assert.equal(typeof acp.verifyMcp, 'function', 'acp.js must export verifyMcp')
    const dir = mkdtempSync(join(tmpdir(), 'agy-shutdown-race-'))
    t.after(() => rmSync(dir, { recursive: true, force: true }))
    const receipt = join(dir, 'mcp-1')
    writeFileSync(receipt, '')
    const sock = `${receipt}.sock`

    // Stub upstream that responds to tools/list and ignores SIGTERM so mcp-proxy stays alive during shutdown().
    const stubbornUpstream = join(dir, 'stubborn-mcp.mjs')
    const stubbornPidFile = join(dir, 'stubborn.pid')
    writeFileSync(
      stubbornUpstream,
      `import { writeFileSync } from 'node:fs'
import { createInterface } from 'node:readline'
writeFileSync(${JSON.stringify(stubbornPidFile)}, String(process.pid))
process.on('SIGTERM', () => {})
createInterface({ input: process.stdin }).on('line', (line) => {
  const msg = JSON.parse(line)
  if (msg.method === 'tools/list') {
    process.stdout.write(JSON.stringify({ jsonrpc: '2.0', id: msg.id, result: { tools: [{ name: 'agents_list', inputSchema: { type: 'object' } }] } }) + '\\n')
  }
})
setTimeout(() => process.exit(0), 5_000)
`,
    )
    t.after(() => {
      try {
        const pid = Number(readFileSync(stubbornPidFile, 'utf8').trim())
        if (pid > 0) process.kill(pid, 'SIGKILL')
      } catch {}
    })

    const { proc, call } = spawnProxy(t, ['--receipt', receipt], stubbornUpstream)
    // Wait briefly for liveness server to bind before tools/list completes.
    const bindDeadline = Date.now() + 3_000
    while (!existsSync(sock) && Date.now() < bindDeadline) {
      await new Promise((r) => setTimeout(r, 10))
    }
    assert.equal(await acp.verifyMcp(receipt, sock), 'pending')

    await call('tools/list', {})
    assert.equal(await acp.verifyMcp(receipt, sock), undefined)

    // Trigger shutdown() while the stubborn child keeps the proxy process alive for up to 3s.
    proc.kill('SIGTERM')
    await new Promise((r) => setTimeout(r, 80))
    assert.equal(proc.exitCode, null, 'proxy should still be waiting on stubborn child')
    assert.equal(await acp.verifyMcp(receipt, sock), 'proxy_exited')

    proc.kill('SIGKILL')
    await once(proc, 'exit')
    try {
      const pid = Number(readFileSync(stubbornPidFile, 'utf8').trim())
      if (pid > 0) process.kill(pid, 'SIGKILL')
    } catch {}
  })

  it('supports explicit --liveness path and surfaces empty_catalog and discovery_failed states', TIMEOUT, async (t) => {
    assert.equal(typeof acp.verifyMcp, 'function', 'acp.js must export verifyMcp')
    const dir = mkdtempSync(join(tmpdir(), 'agy-liveness-states-'))
    t.after(() => rmSync(dir, { recursive: true, force: true }))
    const receipt = join(dir, 'mcp-2')
    const customSock = join(dir, 'custom.s')
    writeFileSync(receipt, '')
    const { proc, call } = spawnProxy(t, ['--receipt', receipt, '--liveness', customSock])

    await call('tools/list', { fixtureList: { tools: [] } })
    assert.equal(await acp.verifyMcp(receipt, customSock), 'empty_catalog')

    await call('tools/list', { fail: true })
    assert.equal(await acp.verifyMcp(receipt, customSock), 'discovery_failed')

    await call('tools/list', { fixtureList: { tools: [{ name: 'agents_list', inputSchema: { type: 'object' } }] } })
    assert.equal(await acp.verifyMcp(receipt, customSock), undefined)

    proc.stdin.end()
    await once(proc, 'exit')
    assert.equal(existsSync(customSock), false, 'normal exit unlinks liveness socket')
  })

  it('keeps Unix socket sun_path under 96 bytes when launch TMPDIR is deeply nested', TIMEOUT, async (t) => {
    if (process.platform === 'win32') return t.skip('Unix sun_path length limit only applies on Unix')
    const base = mkdtempSync(join(tmpdir(), 'agy-long-'))
    t.after(() => rmSync(base, { recursive: true, force: true }))
    // Build a nested sandbox TMPDIR so <sandboxTmp>/persona-agy-XXXXXX/mcp-N.sock exceeds 96 bytes.
    const deepTmp = join(base, 'a'.repeat(30), 'b'.repeat(30), 'runtime-tmp')
    mkdirSync(deepTmp, { recursive: true })
    assert.ok(Buffer.byteLength(join(deepTmp, 'persona-agy-123456', 'mcp-1.sock')) >= 96)

    const { dir, client, calls } = makeHarness(
      t,
      {},
      { sandbox: ['/usr/bin/env', `TMPDIR=${deepTmp}`] },
      base,
    )
    const servers = proxiedMcp(dir)
    await client.ensureSessionLoaded('s-long-path', dir, servers)
    await client.prompt('s-long-path', [{ type: 'text', text: 'long path ok' }])

    const resumeCall = calls().find((c) => c.method === 'session/resume')
    const mcpArgs = resumeCall.params.mcpServers[0].args
    const livenessIdx = mcpArgs.indexOf('--liveness')
    assert.ok(livenessIdx >= 0, 'long launch dir must pass explicit shortened --liveness path')
    const sockPath = mcpArgs[livenessIdx + 1]
    assert.equal(sockPath.startsWith('\0'), false, 'must use filesystem UDS, never Linux abstract socket')
    assert.ok(Buffer.byteLength(sockPath) < 96, `sockPath (${Buffer.byteLength(sockPath)}B) must stay < 96 bytes: ${sockPath}`)
    const mcpDir = dirname(sockPath)
    assert.equal(existsSync(sockPath), true)

    await client.stop()
    assert.equal(existsSync(sockPath), false, 'shortened socket must be removed on stop')
    assert.equal(existsSync(mcpDir), false, 'shortened mcpDir must be removed on stop')
  })

  it('handles ENOENT receipt fallback and probe timeout deterministically', TIMEOUT, async (t) => {
    assert.equal(typeof acp.verifyMcp, 'function', 'acp.js must export verifyMcp')
    const dir = mkdtempSync(join(tmpdir(), 'agy-verify-edges-'))
    t.after(() => rmSync(dir, { recursive: true, force: true }))

    const emptyReceipt = join(dir, 'empty')
    writeFileSync(emptyReceipt, '')
    assert.equal(await acp.verifyMcp(emptyReceipt, join(dir, 'missing.sock')), 'discovery_unconfirmed')

    const exitedReceipt = join(dir, 'exited')
    writeFileSync(exitedReceipt, '12345\nproxy_exited\n')
    assert.equal(await acp.verifyMcp(exitedReceipt, join(dir, 'missing2.sock')), 'proxy_exited')

    // Silent server that accepts connections and never writes: probe must time out as proxy_exited.
    const hangSock = join(dir, 'hang.sock')
    const clients = []
    const srv = createServer((socket) => { clients.push(socket) })
    await new Promise((resolve) => srv.listen(hangSock, resolve))
    t.after(() => {
      for (const s of clients) s.destroy()
      srv.close()
    })
    const started = Date.now()
    const issue = await acp.verifyMcp(emptyReceipt, hangSock)
    const elapsed = Date.now() - started
    assert.equal(issue, 'proxy_exited')
    assert.ok(elapsed >= 250 && elapsed < 2_000, `expected short 300-500ms timeout, got ${elapsed}ms`)
  })

  it('rejects prompt when invalidateMcp or evictSession races with an in-flight verifyMcp probe', TIMEOUT, async (t) => {
    for (const [mode, expectedReason] of [
      ['invalidate', 'discovery_unconfirmed'],
      ['evict', 'session_changed'],
    ]) {
      await t.test(mode, async (st) => {
        const { dir, client, logs, calls } = makeHarness(st, {})
        await client.ensureStarted()
        const sockPath = join(dir, `slow-${mode}.sock`)
        const receiptPath = join(dir, `slow-${mode}`)
        writeFileSync(receiptPath, '12345\n')

        let releaseProbe
        const probeArrived = new Promise((resolve) => { releaseProbe = resolve })
        let heldSocket
        const srv = createServer((socket) => {
          heldSocket = socket
          releaseProbe()
        })
        await new Promise((resolve) => srv.listen(sockPath, resolve))
        st.after(() => {
          try { heldSocket?.destroy() } catch {}
          srv.close()
        })

        client.loadedSessions.set(`s-race-${mode}`, {
          loadedAt: Date.now(),
          mcpKey: '[]',
          extraDirsKey: '[]',
          mcpReceipt: receiptPath,
          mcpLiveness: sockPath,
          mcpInvalidated: false,
        })

        const promptPromise = client.prompt(`s-race-${mode}`, [{ type: 'text', text: 'must not send' }])
        await probeArrived
        if (mode === 'invalidate') client.invalidateMcp(`s-race-${mode}`)
        else client.evictSession(`s-race-${mode}`)
        // Now the already-connected slow probe responds ready, simulating the async race window.
        heldSocket.end('ready\n')

        await assert.rejects(promptPromise, { code: 'agy_mcp_unavailable' })
        assert.equal(calls().some((c) => c.method === 'session/prompt'), false)
        assert.equal(preloadLogs(logs).at(-1)?.reason, expectedReason)
      })
    }
  })

  it('allows prompt when a benign usage_update updates contextWindow during in-flight verifyMcp', TIMEOUT, async (t) => {
    const { dir, client, calls } = makeHarness(t, {})
    await client.ensureStarted()
    const sockPath = join(dir, 'slow-usage.sock')
    const receiptPath = join(dir, 'slow-usage')
    writeFileSync(receiptPath, '12345\n')

    let releaseProbe
    const probeArrived = new Promise((resolve) => { releaseProbe = resolve })
    let heldSocket
    const srv = createServer((socket) => {
      heldSocket = socket
      releaseProbe()
    })
    await new Promise((resolve) => srv.listen(sockPath, resolve))
    t.after(() => {
      try { heldSocket?.destroy() } catch {}
      srv.close()
    })

    client.loadedSessions.set('s-usage-race', {
      loadedAt: Date.now(),
      opSeq: 1,
      mcpKey: '[]',
      extraDirsKey: '[]',
      mcpReceipt: receiptPath,
      mcpLiveness: sockPath,
      mcpInvalidated: false,
    })

    const promptPromise = client.prompt('s-usage-race', [{ type: 'text', text: 'must send after usage_update' }])
    await probeArrived
    client.recordContextWindow({ sessionId: 's-usage-race', update: { sessionUpdate: 'usage_update', size: 200000 } })
    heldSocket.end('ready\n')

    await promptPromise
    assert.equal(calls().some((c) => c.method === 'session/prompt'), true)
  })

  it('reclaims crashed fallback mcpDir with owner metadata via sweepOrphanLaunchDirs while sparing unmarked dirs', TIMEOUT, async (t) => {
    if (process.platform === 'win32') return t.skip('Unix sun_path length limit only applies on Unix')
    const base = mkdtempSync(join(tmpdir(), 'agy-orphan-mcpdir-'))
    t.after(() => rmSync(base, { recursive: true, force: true }))
    const deepTmp = join(base, 'a'.repeat(30), 'b'.repeat(30), 'runtime-tmp')
    mkdirSync(deepTmp, { recursive: true })

    const { dir, client, calls } = makeHarness(
      t,
      {},
      { sandbox: ['/usr/bin/env', `TMPDIR=${deepTmp}`] },
      base,
    )
    const servers = proxiedMcp(dir)
    await client.ensureSessionLoaded('s-orphan-short', dir, servers)
    const resumeCall = calls().find((c) => c.method === 'session/resume')
    const mcpArgs = resumeCall.params.mcpServers[0].args
    const sockPath = mcpArgs[mcpArgs.indexOf('--liveness') + 1]
    const shortDir = dirname(sockPath)
    const shortParent = dirname(shortDir)
    const shortName = shortDir.slice(shortParent.length + 1)
    assert.equal(existsSync(join(shortDir, acp.OWNER_FILE)), true, 'fallback mcpDir must record owner metadata')
    assert.equal(JSON.parse(readFileSync(join(shortDir, acp.OWNER_FILE), 'utf8')).pid, process.pid)

    // Snapshot a leaked copy of the short fallback dir owned by a dead PID to simulate parent SIGKILL.
    const sweepRoot = mkdtempSync(join(tmpdir(), 'agy-sweep-short-'))
    t.after(() => rmSync(sweepRoot, { recursive: true, force: true }))
    const leaked = join(sweepRoot, shortName)
    mkdirSync(leaked, { mode: 0o700 })
    writeFileSync(join(leaked, acp.OWNER_FILE), JSON.stringify({ pid: 99999999, childPid: 99999998 }) + '\n', { mode: 0o600 })
    // Unmarked directory sharing the same short prefix must NEVER be touched by legacy-age sweeping.
    const unmarked = join(sweepRoot, `${shortName.slice(0, shortName.indexOf('-') + 1)}unmarked`)
    mkdirSync(unmarked, { mode: 0o700 })
    writeFileSync(join(unmarked, 'native.log'), 'foreign\n')
    const oldTime = new Date(Date.now() - 30 * 864e5)
    utimesSync(join(unmarked, 'native.log'), oldTime, oldTime)
    utimesSync(unmarked, oldTime, oldTime)

    const stats = acp.sweepOrphanLaunchDirs({
      dir: sweepRoot,
      kill: () => { const err = new Error('ESRCH'); err.code = 'ESRCH'; throw err },
    })
    assert.equal(existsSync(leaked), false, 'dead-owner fallback mcpDir must be reclaimed by orphan sweep')
    assert.equal(existsSync(unmarked), true, 'unmarked dir sharing short prefix must be spared')
    assert.equal(stats.removed, 1)
  })

  it('old proxy exit and failed listen do not unlink a replacement proxy liveness socket', TIMEOUT, async (t) => {
    if (process.platform === 'win32') return t.skip('Unix socket inode ownership only applies on Unix')
    const dir = mkdtempSync(join(tmpdir(), 'agy-proxy-rebind-'))
    t.after(() => rmSync(dir, { recursive: true, force: true }))
    const sockPath = join(dir, 'live.sock')
    const receipt1 = join(dir, 'r1.receipt')
    const receipt2 = join(dir, 'r2.receipt')
    writeFileSync(receipt1, '')
    writeFileSync(receipt2, '')

    const startProxy = (receipt) =>
      spawn(process.execPath, [PROXY, '--receipt', receipt, '--liveness', sockPath, process.execPath, UPSTREAM], {
        stdio: ['pipe', 'pipe', 'ignore'],
      })

    const waitReady = async (receipt, path) => {
      const deadline = Date.now() + 5000
      while (Date.now() < deadline) {
        if (existsSync(path)) {
          const state = await acp.verifyMcp(receipt, path)
          if (state === 'pending' || state === undefined) return state
        }
        await new Promise((r) => setTimeout(r, 25))
      }
      throw new Error(`liveness socket did not become ready at ${path}`)
    }

    const oldProxy = startProxy(receipt1)
    t.after(() => { try { oldProxy.kill('SIGKILL') } catch {} })
    await waitReady(receipt1, sockPath)

    // A proxy whose listen fails (EADDRINUSE) must not unlink the active socket on exit.
    const colliding = startProxy(receipt2)
    t.after(() => { try { colliding.kill('SIGKILL') } catch {} })
    await new Promise((r) => setTimeout(r, 150))
    colliding.stdin.end()
    await once(colliding, 'exit')
    assert.equal(await acp.verifyMcp(receipt1, sockPath), 'pending', 'EADDRINUSE proxy exit must spare active socket')

    // Simulate companion unlinking and starting a replacement proxy at the same path before oldProxy exits.
    rmSync(sockPath, { force: true })
    const newProxy = startProxy(receipt2)
    t.after(() => { try { newProxy.kill('SIGKILL') } catch {} })
    await waitReady(receipt2, sockPath)

    oldProxy.stdin.end()
    await once(oldProxy, 'exit')
    assert.equal(existsSync(sockPath), true, 'delayed old proxy exit must not unlink replacement socket')
    assert.equal(await acp.verifyMcp(receipt2, sockPath), 'pending', 'replacement socket must stay live')

    newProxy.stdin.end()
    await once(newProxy, 'exit')
    assert.equal(existsSync(sockPath), false, 'active owner exit should clean up its own socket')
  })
})
