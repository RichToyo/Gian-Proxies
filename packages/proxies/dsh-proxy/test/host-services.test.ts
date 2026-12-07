/**
 * Gian host services (Streamable HTTP MCP descriptors) on the DSH Proxy:
 * the capability follows the Bridge, each session's descriptor reaches the
 * Bridge for that session only, and a closed conversation can be re-created
 * in the same shared Proxy with a fresh descriptor (Host resume after a
 * lease rotation). Zero model calls.
 */

import { strict as assert } from 'node:assert';
import { test } from 'node:test';

import { HostProtocolValidator, signNativeSessionHostBinding } from '@gian/proxy-protocol';

import { DshV2Adapter } from '../src/protocol/v2-adapter.js';
import { PLUGIN_ID } from '../src/core/service.js';

const MCP_CAP = 'integration.mcp.streamableHttp';
const BINDING_KEY = 'host-services-test-binding-key';

interface Call { method: string; params: Record<string, unknown> }

function fakeBridge(options: { hostServices?: boolean } = {}) {
  const calls: Call[] = [];
  const listeners = new Set<(n: Call) => void>();
  let native = 0;
  const sessions = new Map<string, string>();
  return {
    calls,
    onNotification(listener: (n: Call) => void) {
      listeners.add(listener);
      return () => listeners.delete(listener);
    },
    async request(method: string, params: Record<string, unknown>): Promise<Record<string, unknown>> {
      calls.push({ method, params: structuredClone(params) });
      switch (method) {
        case 'initialize':
          return {
            protocol: { name: 'gian.dsh.bridge', version: '1.0' },
            runtime: { id: 'deepseek-harness', version: '0.2.2-rc.5', sessionFormatVersion: 4 },
            capabilities: {
              'session.fork': 1,
              interaction: 1,
              ...(options.hostServices === false ? {} : { [MCP_CAP]: 1 }),
            },
          };
        case 'catalog.list':
        case 'catalog.resolve':
          return {
            catalogRevision: 'fake-1',
            providers: [{ id: 'deepseek', label: 'DeepSeek' }],
            models: [{ id: 'deepseek-chat', provider: 'deepseek', label: 'DeepSeek Chat' }],
            resolvedDefaults: { sessionConfig: {}, turnConfig: {} },
          };
        case 'session.create': {
          const nativeSession = params.nativeSession as { id?: string } | undefined;
          const nativeId = nativeSession?.id ?? `native-${++native}`;
          sessions.set(String(params.sessionId), nativeId);
          return { session: { id: params.sessionId, nativeId, state: 'idle', createdAt: new Date().toISOString() } };
        }
        case 'session.fork': {
          const nativeId = `native-${++native}`;
          sessions.set(String(params.newSessionId), nativeId);
          return { session: { id: params.newSessionId, nativeId, cwd: '/tmp/p', roots: ['/tmp/p'], createdAt: new Date().toISOString() } };
        }
        case 'session.close':
          sessions.delete(String(params.sessionId));
          return { ok: true };
        case 'shutdown':
          return { ok: true };
        default:
          throw new Error(`fake bridge: unexpected ${method}`);
      }
    },
    push(method: string, params: Record<string, unknown>) {
      for (const listener of listeners) listener({ method, params });
    },
  };
}

function descriptor(token: string, id = 'gian') {
  return {
    id,
    protocol: 'mcp',
    transport: { type: 'streamable-http', url: 'http://127.0.0.1:4321/internal/mcp', headers: { Authorization: `Bearer ${token}` } },
  };
}

async function initialized(bridge: ReturnType<typeof fakeBridge>, version: '2.1' | '2.3' = '2.3') {
  const adapter = new DshV2Adapter(bridge as never, { pluginVersion: '0.4.1', hostBindingKey: BINDING_KEY });
  adapter.setEmitSink(() => undefined);
  // A 2.2+ Proxy consults the Bridge at initialize only with a Runtime.
  const previous = process.env.GIAN_RUNTIME_BIN;
  process.env.GIAN_RUNTIME_BIN = '/opt/dsh/node_modules/@deepseek-ai/dsh/lib/bin.js';
  let init;
  try {
    init = await adapter.dispatch({
      id: 'init',
      method: 'initialize',
      params: { protocol: { name: 'gian.proxy', versions: [version] }, host: { name: 'Gian', version: '0.7.1' } },
    });
  } finally {
    if (previous === undefined) delete process.env.GIAN_RUNTIME_BIN;
    else process.env.GIAN_RUNTIME_BIN = previous;
  }
  assert.equal(init.ok, true);
  return { adapter, capabilities: (init.result as { capabilities: Record<string, number> }).capabilities };
}

function create(adapter: DshV2Adapter, sessionId: string, extra: Record<string, unknown> = {}) {
  return adapter.dispatch({
    id: `create-${sessionId}-${Math.random()}`,
    method: 'session.create',
    params: { sessionId, workspace: { cwd: '/tmp/p', roots: ['/tmp/p'] }, config: {}, ...extra },
  });
}

test('integration.mcp.streamableHttp is declared exactly when the Bridge verified it', async () => {
  for (const version of ['2.1', '2.3'] as const) {
    assert.equal((await initialized(fakeBridge(), version)).capabilities[MCP_CAP], 1, version);
    assert.equal((await initialized(fakeBridge({ hostServices: false }), version)).capabilities[MCP_CAP], undefined, version);
  }
});

test('each session forwards only its own descriptor to the Bridge and never echoes it', async () => {
  const bridge = fakeBridge();
  const { adapter } = await initialized(bridge);
  const a = await create(adapter, 'conv-a', { hostServices: [descriptor('token-a')] });
  const b = await create(adapter, 'conv-b', { hostServices: [descriptor('token-b')] });
  const c = await create(adapter, 'conv-c');
  assert.equal(a.ok && b.ok && c.ok, true);
  const creates = bridge.calls.filter(call => call.method === 'session.create');
  assert.deepEqual(creates.map(call => call.params.hostServices), [
    [descriptor('token-a')],
    [descriptor('token-b')],
    undefined,
  ]);
  for (const outcome of [a, b, c]) {
    assert.equal(JSON.stringify(outcome.result).includes('token-'), false, 'results never carry credentials');
  }
});

test('invalid or duplicate descriptors are refused before the Bridge sees them', async () => {
  const bridge = fakeBridge();
  const { adapter } = await initialized(bridge);
  const cases: unknown[] = [
    'not-an-array',
    [{ id: 'gian', protocol: 'mcp', transport: { type: 'stdio', url: 'http://127.0.0.1:1/mcp' } }],
    [{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: 'file:///etc/passwd' } }],
    [{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: 'http://127.0.0.1:1/mcp', headers: { A: 1 } } }],
    [descriptor('one'), descriptor('two')],
  ];
  for (const [index, hostServices] of cases.entries()) {
    const outcome = await create(adapter, `bad-${index}`, { hostServices });
    assert.equal(outcome.ok, false, `case ${index}`);
    assert.equal(outcome.error?.data?.domainCode, 'INVALID_PARAMS', `case ${index}`);
  }
  assert.equal(bridge.calls.some(call => call.method === 'session.create'), false);
});

test('without the Bridge capability a descriptor is refused, never silently dropped', async () => {
  const bridge = fakeBridge({ hostServices: false });
  const { adapter } = await initialized(bridge);
  const outcome = await create(adapter, 'conv-a', { hostServices: [descriptor('token-a')] });
  assert.equal(outcome.error?.data?.domainCode, 'CAPABILITY_NOT_SUPPORTED');
  assert.equal(bridge.calls.some(call => call.method === 'session.create'), false);
});

test('a fork child gets only the descriptor sent with the fork', async () => {
  const bridge = fakeBridge();
  const { adapter } = await initialized(bridge);
  const parent = await create(adapter, 'conv-a', { hostServices: [descriptor('token-a')] });
  const streamId = (parent.result as { session: { streamId: string } }).session.streamId;
  // The fork anchor needs a completed native turn on the source.
  bridge.push('session.event', { sessionId: 'conv-a', nativeSeq: 0, type: 'turn/start', data: { turn: 0 } });
  bridge.push('session.event', { sessionId: 'conv-a', nativeSeq: 1, type: 'turn/end', data: { turn: 0, reason: { kind: 'completed' } } });
  const plain = await adapter.dispatch({ id: 'fork-1', method: 'session.fork', params: { sourceSessionId: 'conv-a', sourceStreamId: streamId, sessionId: 'fork-1', anchor: { type: 'head' } } });
  const withOwn = await adapter.dispatch({ id: 'fork-2', method: 'session.fork', params: { sourceSessionId: 'conv-a', sourceStreamId: streamId, sessionId: 'fork-2', anchor: { type: 'head' }, hostServices: [descriptor('token-fork')] } });
  assert.equal(plain.ok, true, JSON.stringify(plain.error));
  assert.equal(withOwn.ok, true, JSON.stringify(withOwn.error));
  const forks = bridge.calls.filter(call => call.method === 'session.fork');
  assert.equal(forks[0]?.params.hostServices, undefined);
  assert.deepEqual(forks[1]?.params.hostServices, [descriptor('token-fork')]);
});

test('a closed conversation re-attaches in the same Proxy with its new descriptor', async () => {
  const bridge = fakeBridge();
  const { adapter } = await initialized(bridge);
  const first = await create(adapter, 'conv-a', { hostServices: [descriptor('lease-1')] });
  const session = (first.result as { session: { streamId: string; nativeSession: { id: string } } }).session;
  const closed = await adapter.dispatch({ id: 'close', method: 'session.close', params: { sessionId: 'conv-a', streamId: session.streamId } });
  assert.equal(closed.ok, true);

  // The Host revoked the old lease on close; the next attach carries a new one.
  const resumed = await create(adapter, 'conv-a', {
    nativeSession: {
      id: session.nativeSession.id,
      history: 'none',
      hostBindingProof: signNativeSessionHostBinding(BINDING_KEY, {
        pluginId: PLUGIN_ID, sessionId: 'conv-a', nativeSessionId: session.nativeSession.id, cwd: '/tmp/p',
      }),
    },
    hostServices: [descriptor('lease-2')],
  });
  assert.equal(resumed.ok, true, JSON.stringify(resumed.error));
  const again = (resumed.result as { session: { streamId: string; state: string; nativeSession: { id: string } } }).session;
  assert.notEqual(again.streamId, session.streamId);
  assert.equal(again.state, 'idle');
  assert.equal(again.nativeSession.id, session.nativeSession.id);
  const creates = bridge.calls.filter(call => call.method === 'session.create');
  assert.equal(creates.length, 2, 'the re-attach reaches the Bridge');
  assert.deepEqual(creates[1]?.params.hostServices, [descriptor('lease-2')]);
  assert.equal((creates[1]?.params.nativeSession as { id: string }).id, session.nativeSession.id);
});

test('an identical retry of a live create stays idempotent and a changed descriptor conflicts', async () => {
  const bridge = fakeBridge();
  const { adapter } = await initialized(bridge);
  const first = await create(adapter, 'conv-a', { hostServices: [descriptor('lease-1')] });
  const retry = await create(adapter, 'conv-a', { hostServices: [descriptor('lease-1')] });
  assert.equal(retry.ok, true);
  assert.equal(
    (retry.result as { session: { streamId: string } }).session.streamId,
    (first.result as { session: { streamId: string } }).session.streamId,
  );
  const changed = await create(adapter, 'conv-a', { hostServices: [descriptor('lease-2')] });
  assert.equal(changed.error?.data?.domainCode, 'CONFLICT');
  assert.equal(bridge.calls.filter(call => call.method === 'session.create').length, 1);
});

test('HostProtocolValidator accepts hostServices once the capability is declared', async () => {
  const validator = new HostProtocolValidator({ pluginId: PLUGIN_ID });
  const bridge = fakeBridge();
  const adapter = new DshV2Adapter(bridge as never, { pluginVersion: '0.4.1' });
  adapter.setEmitSink((method, params) => validator.acceptLine(JSON.stringify({ jsonrpc: '2.0', method, params })));
  const send = async (id: string, method: string, params: Record<string, unknown>) => {
    validator.registerRequest({ jsonrpc: '2.0', id, method, params });
    const outcome = await adapter.dispatch({ id, method, params });
    validator.acceptLine(JSON.stringify(outcome.ok
      ? { jsonrpc: '2.0', id, result: outcome.result }
      : { jsonrpc: '2.0', id, error: outcome.error }));
    return outcome;
  };
  await send('init', 'initialize', { protocol: { name: 'gian.proxy', versions: ['2.1'] }, host: { name: 'Gian', version: '0.7.1' } });
  await send('cat', 'catalog.list', {});
  const created = await send('create', 'session.create', {
    sessionId: 's_1',
    workspace: { cwd: '/tmp/p', roots: ['/tmp/p'] },
    config: {},
    hostServices: [descriptor('token-1')],
  });
  assert.equal(created.ok, true, JSON.stringify(created.error));
});
