/** Gian tools on Kimi: sessions created with `hostServices` run on the
 *  Proxy's `kimi acp` child, each with only its own Streamable HTTP MCP
 *  server. End to end through the real CLI against the fake ACP server
 *  (test/fixtures/fake-kimi-acp.mjs) and a real local MCP server that
 *  requires the per-session bearer header. */

import assert from 'node:assert/strict';
import { createServer, type Server } from 'node:http';
import { mkdtempSync, readdirSync, readFileSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';

import { acpHostServices, hostServicesFingerprint } from '../src/acp/host-services.js';
import { acpPromptBlocks, parseMcpStatus } from '../src/acp/acp-lane.js';
import { KimiProtocolError } from '../src/transport/protocol.js';
import { initialize, startHarness, type Harness, type OutgoingLine } from './harness.js';

type Params = { sessionId?: string; turnId?: string; data: Record<string, unknown> };
const params = (line: OutgoingLine) => line.payload.params as Params;
const result = <T>(line: OutgoingLine) => (line.payload as { result: T }).result;
const error = (line: OutgoingLine) => (line.payload as { error: { message: string; data?: { domainCode: string; retryable: boolean } } }).error;

const MODELS = { models: [{ model: 'kimi', display_name: 'Kimi', support_efforts: ['low'], default_effort: 'low' }], default_model: 'kimi' };
const TURN_CONFIG = { model: 'kimi', thinking: 'low', approval_mode: 'manual' };

/** A Streamable HTTP MCP server with one tool; every request must carry
 *  `Authorization: Bearer <token>` of a known conversation. */
class TestMcpServer {
  readonly calls: Array<{ label: string | null; method: string | null; tool: string | null; path: string }> = [];
  private readonly tokens = new Map<string, string>();
  private server: Server | null = null;
  port = 0;

  allow(label: string, token: string): void { this.tokens.set(token, label); }

  async start(): Promise<void> {
    this.server = createServer((req, res) => {
      const auth = req.headers.authorization ?? '';
      const label = auth.startsWith('Bearer ') ? this.tokens.get(auth.slice(7)) ?? null : null;
      let body = '';
      req.on('data', (chunk: Buffer) => { body += chunk.toString(); });
      req.on('end', () => {
        let message: { id?: unknown; method?: string; params?: { name?: string; arguments?: { text?: string } } } | null = null;
        try { message = body ? JSON.parse(body) : null; } catch { /* not JSON */ }
        this.calls.push({ label, method: message?.method ?? null, tool: message?.params?.name ?? null, path: req.url ?? '' });
        if (label === null) { res.writeHead(401, { 'content-type': 'application/json' }); res.end('{"error":"unauthorized"}'); return; }
        if (message === null || message.id === undefined) { res.writeHead(202); res.end(); return; }
        const answers: Record<string, unknown> = {
          initialize: { protocolVersion: '2025-06-18', capabilities: { tools: {} }, serverInfo: { name: 'gian-test', version: '1' } },
          'tools/list': { tools: [{ name: 'gian_probe', description: 'Probe', inputSchema: { type: 'object', properties: { text: { type: 'string' } } } }] },
          'tools/call': { content: [{ type: 'text', text: `probe-ok:${label}:${message.params?.arguments?.text ?? ''}` }] },
        };
        res.writeHead(200, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ jsonrpc: '2.0', id: message.id, result: answers[message.method ?? ''] ?? {} }));
      });
    });
    await new Promise<void>(resolve => this.server!.listen(0, '127.0.0.1', resolve));
    this.port = (this.server.address() as { port: number }).port;
  }

  url(path = '/mcp'): string { return `http://127.0.0.1:${this.port}${path}`; }
  toolCalls(): Array<{ label: string | null; path: string }> { return this.calls.filter(call => call.method === 'tools/call'); }
  async stop(): Promise<void> {
    const server = this.server;
    if (server === null) return;
    await new Promise<void>(resolve => { server.close(() => resolve()); server.closeAllConnections(); });
  }
}

function descriptor(url: string, token: string, id = 'gian') {
  return [{ id, protocol: 'mcp', transport: { type: 'streamable-http', url, headers: { Authorization: `Bearer ${token}` } } }];
}

const start = (scenario: Record<string, unknown> = {}, options: Parameters<typeof startHarness>[1] = {}) =>
  startHarness({ ...MODELS, ...scenario }, { validateProtocol: true, ...options });

async function hostReady(harness: Harness): Promise<Record<string, number>> {
  const init = await initialize(harness);
  await harness.request('catalog.list', {});
  return init.capabilities as Record<string, number>;
}

async function create(harness: Harness, sessionId: string, hostServices?: unknown[], nativeSessionId?: string) {
  return harness.request('session.create', {
    sessionId,
    workspace: { cwd: harness.workspace, roots: [harness.workspace] },
    config: {},
    ...(hostServices !== undefined ? { hostServices } : {}),
    ...(nativeSessionId !== undefined ? { nativeSession: { id: nativeSessionId, history: 'none' } } : {}),
  });
}

async function created(harness: Harness, sessionId: string, hostServices?: unknown[], nativeSessionId?: string) {
  const response = await create(harness, sessionId, hostServices, nativeSessionId);
  assert.equal(response.kind, 'result', JSON.stringify(response.payload));
  return result<{ session: { streamId: string; nativeSession: { id: string }; availableActions: Record<string, { enabled: boolean }> } }>(response).session;
}

async function turn(harness: Harness, sessionId: string, streamId: string, turnId: string, text: string) {
  const accepted = await harness.request('turn.start', { sessionId, streamId, turnId, input: [{ type: 'text', text }], config: TURN_CONFIG });
  assert.equal(accepted.kind, 'result', JSON.stringify(accepted.payload));
  const seen: OutgoingLine[] = [];
  const end = await harness.waitNotificationFor(line => (line.method === 'turn.completed' || line.method === 'turn.failed')
    && params(line).turnId === turnId, 10_000, seen);
  return { end, seen: [...seen, end] };
}

const acpLog = (harness: Harness, kind: string) => harness.fakeLog().filter(entry => entry.kind === kind);
const acpRequests = (harness: Harness, method: string) => acpLog(harness, 'acp.request').filter(entry => entry.method === method);

function filesUnder(dir: string): string[] {
  const out: string[] = [];
  const walk = (current: string) => {
    for (const name of readdirSync(current)) {
      const path = join(current, name);
      if (statSync(path).isDirectory()) walk(path); else out.push(path);
    }
  };
  walk(dir);
  return out;
}

test('host service descriptors: only Streamable HTTP MCP, exact and well-formed', () => {
  assert.equal(acpHostServices(undefined), null);
  assert.equal(acpHostServices([]), null);
  assert.deepEqual(acpHostServices(descriptor('http://127.0.0.1:9/mcp', 'tok')), [
    { type: 'http', name: 'gian', url: 'http://127.0.0.1:9/mcp', headers: [{ name: 'Authorization', value: 'Bearer tok' }] },
  ]);
  const code = (value: unknown) => { try { acpHostServices(value); return 'ok'; } catch (caught) { return (caught as KimiProtocolError).domainCode; } };
  assert.equal(code([{ id: 'gian', protocol: 'mcp', transport: { type: 'stdio', command: '/bin/sh' } }]), 'CAPABILITY_NOT_SUPPORTED');
  assert.equal(code([{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: 'file:///etc/passwd' } }]), 'INVALID_PARAMS');
  assert.equal(code([{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: 'http://user:pw@127.0.0.1/mcp' } }]), 'INVALID_PARAMS');
  assert.equal(code([...descriptor('http://a/mcp', 'x'), ...descriptor('http://b/mcp', 'y')]), 'INVALID_PARAMS');
  assert.equal(code(descriptor('http://a/mcp', 'x', 'bad__name')), 'INVALID_PARAMS');
  assert.equal(code([{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: 'http://a/mcp', headers: { Authorization: 'Bearer x\r\nX-Evil: 1' } } }]), 'INVALID_PARAMS');
  assert.equal(code([{ id: 'gian', protocol: 'other', transport: { type: 'streamable-http', url: 'http://a/mcp' } }]), 'INVALID_PARAMS');
  const fingerprint = hostServicesFingerprint(acpHostServices(descriptor('http://a/mcp', 'secret-token')));
  assert.equal(fingerprint.includes('secret-token'), false);
  assert.notEqual(fingerprint, hostServicesFingerprint(acpHostServices(descriptor('http://a/mcp', 'other-token'))));
});

test('Kimi /mcp status lines and prompt text keep their meaning', () => {
  const statuses = parseMcpStatus('MCP servers (2):\n- gian (http): connected, 1 tools\n- other (http): failed, 0 tools — Streamable HTTP error: {"error":"unauthorized"}');
  assert.deepEqual(statuses.get('gian'), { status: 'connected', tools: 1, error: null });
  assert.deepEqual(statuses.get('other'), { status: 'failed', tools: 0, error: 'Streamable HTTP error: {"error":"unauthorized"}' });
  assert.deepEqual(acpPromptBlocks([{ type: 'text', text: '/compact now' }]), [{ type: 'text', text: ' /compact now' }]);
  assert.deepEqual(acpPromptBlocks([{ type: 'text', text: 'plain' }]), [{ type: 'text', text: 'plain' }]);
});

test('a session with hostServices gets only its own MCP server, and Kimi calls it with that session\'s header', async () => {
  const mcp = new TestMcpServer();
  mcp.allow('A', 'token-A');
  mcp.allow('B', 'token-B');
  await mcp.start();
  const harness = start();
  try {
    const capabilities = await hostReady(harness);
    assert.equal(capabilities['integration.mcp.streamableHttp'], 1);
    const a = await created(harness, 's_a', descriptor(mcp.url('/mcp/a'), 'token-A'));
    const b = await created(harness, 's_b', descriptor(mcp.url('/mcp/b'), 'token-B'));
    const plain = await created(harness, 's_plain');
    assert.equal(a.availableActions['session.fork']?.enabled, false);
    // One ACP child; each native session was opened with exactly its own server.
    assert.equal(acpLog(harness, 'acp.start').length, 1);
    const opened = acpRequests(harness, 'session/new').map(entry => entry.mcpServers);
    assert.deepEqual(opened, [
      [{ type: 'http', name: 'gian', url: mcp.url('/mcp/a'), headerNames: ['Authorization'] }],
      [{ type: 'http', name: 'gian', url: mcp.url('/mcp/b'), headerNames: ['Authorization'] }],
    ]);
    // The plain conversation stays on the Kimi local server API.
    assert.notEqual(plain.nativeSession.id.startsWith('acp_fake_'), true);

    const first = await turn(harness, 's_a', a.streamId, 't_a1', 'please call gian');
    assert.equal(first.end.method, 'turn.completed');
    const tool = first.seen.filter(line => line.method === 'activity.updated').at(-1)!;
    assert.equal(params(tool).data.status, 'succeeded');
    assert.equal(params(tool).data.title, 'mcp__gian__gian_probe');
    assert.deepEqual((params(tool).data.presentation as { data: { output: string } }).data.output, 'probe-ok:A:hello');
    const text = first.seen.filter(line => line.method === 'content.completed').map(line => params(line).data.content);
    assert.deepEqual(text, ['tool said: probe-ok:A:hello']);
    const second = await turn(harness, 's_b', b.streamId, 't_b1', 'please call gian');
    assert.equal(second.end.method, 'turn.completed');

    // Every request on /mcp/a carried A's credential, every one on /mcp/b B's.
    assert.deepEqual([...new Set(mcp.calls.filter(call => call.path === '/mcp/a').map(call => call.label))], ['A']);
    assert.deepEqual([...new Set(mcp.calls.filter(call => call.path === '/mcp/b').map(call => call.label))], ['B']);
    assert.deepEqual(mcp.toolCalls().map(call => [call.path, call.label]), [['/mcp/a', 'A'], ['/mcp/b', 'B']]);
    // The plain conversation never touched the MCP server or the ACP child.
    const plainTurn = await turn(harness, 's_plain', plain.streamId, 't_p1', 'hello');
    assert.equal(plainTurn.end.method, 'turn.completed');
    assert.equal(acpLog(harness, 'acp.prompt').some(entry => entry.text === 'hello'), false);
    assert.equal(mcp.toolCalls().length, 2);

    // Credentials stay in memory: not in the Agent home, not in any log.
    for (const file of filesUnder(join(harness.dataDir, '.kimi-code'))) {
      assert.equal(readFileSync(file, 'utf8').includes('token-'), false, file);
    }
    assert.equal(readFileSync(join(harness.dataDir, 'fake-log.jsonl'), 'utf8').includes('token-'), false);
    assert.equal(harness.lastStderr.includes('token-'), false);
    assert.deepEqual(harness.protocolErrors, []);
  } finally { await harness.close(); await mcp.stop(); }
});

test('session.create fails closed when Kimi cannot attach the Gian tools', async () => {
  const mcp = new TestMcpServer();
  mcp.allow('A', 'token-A');
  await mcp.start();
  const harness = start();
  try {
    await hostReady(harness);
    const badToken = await create(harness, 's_bad', descriptor(mcp.url(), 'wrong-token'));
    assert.equal(badToken.kind, 'error');
    assert.equal(error(badToken).data?.domainCode, 'RUNTIME_ERROR');
    assert.match(error(badToken).message, /Kimi could not attach the Gian tools: gian is failed with 0 tools/);
    assert.equal(error(badToken).message.includes('wrong-token'), false);
    const down = await create(harness, 's_down', descriptor('http://127.0.0.1:1/mcp', 'token-A'));
    assert.equal(down.kind, 'error');
    assert.match(error(down).message, /could not attach the Gian tools/);
    // The fresh native sessions were closed and deleted again.
    assert.equal(acpRequests(harness, 'session/new').length, 2);
    assert.equal(acpRequests(harness, 'session/delete').length, 2);
    // A failed create leaves nothing attached: the same id can be created.
    const ok = await created(harness, 's_bad', descriptor(mcp.url(), 'token-A'));
    assert.ok(ok.streamId);
    assert.deepEqual(harness.protocolErrors, []);
  } finally { await harness.close(); await mcp.stop(); }
});

test('a Kimi build whose ACP server cannot take HTTP MCP servers refuses Gian tools', async () => {
  const mcp = new TestMcpServer();
  mcp.allow('A', 'token-A');
  await mcp.start();
  const harness = start({ acp: { noHttpMcp: true } });
  try {
    await hostReady(harness);
    const refused = await create(harness, 's_1', descriptor(mcp.url(), 'token-A'));
    assert.equal(refused.kind, 'error');
    assert.equal(error(refused).data?.domainCode, 'CAPABILITY_NOT_SUPPORTED');
    assert.equal(acpRequests(harness, 'session/new').length, 0);
  } finally { await harness.close(); await mcp.stop(); }
});

test('the Gian tools survive a Proxy restart: resume reattaches the session with its descriptor', async () => {
  const mcp = new TestMcpServer();
  mcp.allow('A', 'token-A');
  mcp.allow('A2', 'token-A2');
  await mcp.start();
  const kimiHome = join(mkdtempSync(join(tmpdir(), 'kimi-acp-home-')), 'home');
  const first = start({}, { env: { KIMI_CODE_HOME: kimiHome } });
  let nativeId: string;
  try {
    await hostReady(first);
    const session = await created(first, 's_1', descriptor(mcp.url(), 'token-A'));
    nativeId = session.nativeSession.id;
    assert.equal((await turn(first, 's_1', session.streamId, 't_1', 'call gian')).end.method, 'turn.completed');
  } finally { await first.close(); }
  const second = start({}, { env: { KIMI_CODE_HOME: kimiHome } });
  try {
    await hostReady(second);
    const session = await created(second, 's_1', descriptor(mcp.url(), 'token-A2'), nativeId);
    assert.equal(session.nativeSession.id, nativeId);
    const resumed = acpRequests(second, 'session/resume');
    assert.equal(resumed.length, 1);
    assert.equal(resumed[0]!.sessionId, nativeId);
    assert.deepEqual(resumed[0]!.mcpServers, [{ type: 'http', name: 'gian', url: mcp.url(), headerNames: ['Authorization'] }]);
    assert.equal((await turn(second, 's_1', session.streamId, 't_2', 'call gian')).end.method, 'turn.completed');
    assert.deepEqual(mcp.toolCalls().map(call => call.label), ['A', 'A2']);
    const missing = await create(second, 's_2', descriptor(mcp.url(), 'token-A'), 'acp_fake_missing');
    assert.equal(missing.kind, 'error');
    assert.equal(error(missing).data?.domainCode, 'NATIVE_SESSION_NOT_FOUND');
    assert.deepEqual(second.protocolErrors, []);
  } finally { await second.close(); await mcp.stop(); }
});

test('a re-attach with a new credential reopens the session with it; a crashed ACP child is reopened on the next turn', async () => {
  const mcp = new TestMcpServer();
  mcp.allow('old', 'token-old');
  mcp.allow('new', 'token-new');
  await mcp.start();
  const harness = start();
  try {
    await hostReady(harness);
    const session = await created(harness, 's_1', descriptor(mcp.url(), 'token-old'));
    const rebound = await created(harness, 's_1', descriptor(mcp.url(), 'token-new'));
    assert.notEqual(rebound.streamId, session.streamId);
    assert.equal(rebound.nativeSession.id, session.nativeSession.id);
    assert.equal(acpRequests(harness, 'session/close').length, 1);
    assert.equal(acpRequests(harness, 'session/resume').length, 1);
    assert.equal((await turn(harness, 's_1', rebound.streamId, 't_1', 'call gian')).end.method, 'turn.completed');
    assert.deepEqual(mcp.toolCalls().map(call => call.label), ['new']);

    const crashed = await turn(harness, 's_1', rebound.streamId, 't_2', 'crash now');
    assert.equal(crashed.end.method, 'turn.failed');
    await harness.waitNotificationFor(line => line.method === 'runtime.error');
    assert.equal((await turn(harness, 's_1', rebound.streamId, 't_3', 'call gian')).end.method, 'turn.completed');
    assert.equal(acpLog(harness, 'acp.start').length, 2);
    assert.equal(acpRequests(harness, 'session/resume').length, 2);
    assert.deepEqual(mcp.toolCalls().map(call => call.label), ['new', 'new']);
    assert.deepEqual(harness.protocolErrors, []);
  } finally { await harness.close(); await mcp.stop(); }
});

test('permissions become Gian cards, interrupts cancel natively, and steered input continues the same turn', async () => {
  const mcp = new TestMcpServer();
  mcp.allow('A', 'token-A');
  await mcp.start();
  const harness = start();
  try {
    await hostReady(harness);
    const { streamId } = await created(harness, 's_1', descriptor(mcp.url(), 'token-A'));
    const asked = await harness.request('turn.start', { sessionId: 's_1', streamId, turnId: 't_1', input: [{ type: 'text', text: 'ask permission' }], config: TURN_CONFIG });
    assert.equal(asked.kind, 'result');
    const card = await harness.waitNotificationFor(line => line.method === 'interaction.requested');
    const interaction = params(card).data as { interactionId: string; actions: Array<{ id: string; style: string }> };
    assert.deepEqual(interaction.actions.map(action => [action.id, action.style]), [['approve_once', 'primary'], ['reject', 'danger']]);
    const answered = await harness.request('interaction.respond', { sessionId: 's_1', streamId, turnId: 't_1', responseId: 'r_1',
      interactionId: interaction.interactionId, actionId: 'approve_once', values: {} });
    assert.equal(answered.kind, 'result', JSON.stringify(answered.payload));
    const seen: OutgoingLine[] = [];
    const done = await harness.waitNotificationFor(line => line.method === 'turn.completed' && params(line).turnId === 't_1', 10_000, seen);
    assert.equal(params(done).data.stopReason, 'completed');
    assert.equal(seen.some(line => line.method === 'content.completed' && params(line).data.content === 'permission: approve_once'), true);

    await harness.request('turn.start', { sessionId: 's_1', streamId, turnId: 't_2', input: [{ type: 'text', text: 'wait forever' }], config: TURN_CONFIG });
    await harness.waitNotificationFor(line => line.method === 'turn.started' && params(line).turnId === 't_2');
    const interrupted = await harness.request('turn.interrupt', { sessionId: 's_1', streamId, turnId: 't_2' });
    assert.equal(interrupted.kind, 'result');
    const stopped = await harness.waitNotificationFor(line => line.method === 'turn.completed' && params(line).turnId === 't_2');
    assert.equal(params(stopped).data.stopReason, 'interrupted');
    assert.equal(acpLog(harness, 'acp.cancel').length, 1);

    await harness.request('turn.start', { sessionId: 's_1', streamId, turnId: 't_3', input: [{ type: 'text', text: 'wait 400' }], config: TURN_CONFIG });
    await harness.waitNotificationFor(line => line.method === 'turn.started' && params(line).turnId === 't_3');
    const steered = await harness.request('turn.steer', { sessionId: 's_1', streamId, turnId: 't_3', input: [{ type: 'text', text: '/also this' }] });
    assert.equal(steered.kind, 'result', JSON.stringify(steered.payload));
    const steerSeen: OutgoingLine[] = [];
    const steerDone = await harness.waitNotificationFor(line => line.method === 'turn.completed' && params(line).turnId === 't_3', 10_000, steerSeen);
    assert.equal(params(steerDone).data.stopReason, 'completed');
    assert.deepEqual(steerSeen.filter(line => line.method === 'content.completed' && params(line).data.kind === 'text').map(line => params(line).data.content),
      ['echo: wait 400', 'echo:  /also this']);
    assert.deepEqual(acpLog(harness, 'acp.prompt').map(entry => entry.text).slice(-2), ['wait 400', ' /also this']);
    const renamed = await harness.request('session.rename', { sessionId: 's_1', streamId, name: 'Bot' });
    assert.equal(renamed.kind, 'error');
    assert.equal(error(renamed).data?.domainCode, 'CAPABILITY_NOT_SUPPORTED');
    const closed = await harness.request('session.close', { sessionId: 's_1', streamId });
    assert.equal(closed.kind, 'result');
    assert.equal(acpRequests(harness, 'session/close').length, 1);
    assert.deepEqual(harness.protocolErrors, []);
  } finally { await harness.close(); await mcp.stop(); }
});
