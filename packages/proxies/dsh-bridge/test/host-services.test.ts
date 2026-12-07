/**
 * Gian host services on the real Cordis host seam: one DSH MCP client per
 * descriptor is mounted on that session's own Agent scope (create, resume,
 * fork), nothing is mounted without a descriptor, the capability follows the
 * runtime's MCP client, and attach failures fail the session closed.
 */

import assert from 'node:assert/strict';
import { mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { Writable } from 'node:stream';

import { CordisDshHost } from '../src/cordis-host.js';
import { signHostBinding } from '../src/host-binding.js';
import {
  HOST_SERVICE_QUALIFIED_DSH_VERSIONS,
  hostServiceServerName,
  loadRuntimeMcpClient,
  parseHostServices,
  type BridgeHostService,
  type DshMcpClientModule,
} from '../src/host-services.js';
import { BridgeServer } from '../src/server.js';
import { BridgeWriter } from '../src/jsonrpc.js';
import { FakeDshRuntime } from '../src/fake-host.js';

const QUALIFIED = HOST_SERVICE_QUALIFIED_DSH_VERSIONS[0]!;

function wire(id: string, token: string, url = 'http://127.0.0.1:4321/internal/mcp') {
  return { id, protocol: 'mcp', transport: { type: 'streamable-http', url, headers: { Authorization: `Bearer ${token}` } } };
}

/** Descriptors carry null-prototype header maps; compare them as plain data. */
function plain(value: unknown): unknown {
  return value === undefined ? undefined : JSON.parse(JSON.stringify(value));
}

function service(token: string, id = 'gian'): BridgeHostService {
  return { id, url: 'http://127.0.0.1:4321/internal/mcp', headers: { Authorization: `Bearer ${token}` } };
}

/** A stand-in for `@deepseek-ai/dsh-mcp-client`: Config echoes its input. */
function fakeClient(): DshMcpClientModule {
  return {
    name: 'mcp-client',
    Config: (input: Record<string, unknown>) => ({ ...input }),
    apply: () => undefined,
  };
}

interface Mounted { agent: string; plugin: unknown; config: Record<string, unknown> }

/**
 * Minimal Cordis world: every Agent gets its own scoped context whose
 * `plugin()` records what was mounted on it (and can be made to fail).
 */
function cordisWorld(options: { failMount?: (config: Record<string, unknown>) => Error | null } = {}) {
  const mounted: Mounted[] = [];
  const disposed: string[] = [];
  const created: string[] = [];
  let counter = 0;
  const makeAgent = (nativeId: string) => {
    const agentCtx = {
      on: () => () => true,
      plugin: async (plugin: unknown, config: Record<string, unknown>) => {
        const failure = options.failMount?.(config) ?? null;
        if (failure) throw failure;
        mounted.push({ agent: nativeId, plugin, config });
        return {};
      },
    };
    const agent = {
      id: nativeId,
      status: 'idle' as const,
      session: { id: nativeId, header: { createdAt: 1_700_000_000_000 }, events: [] as unknown[] },
      ctx: agentCtx,
      cancel: () => undefined,
      whenIdle: async () => undefined,
      followup: () => undefined,
      steer: () => undefined,
      inject: () => undefined,
    };
    return { agent, agentCtx };
  };
  const finish = async (nativeId: string, setup: unknown) => {
    const { agent, agentCtx } = makeAgent(nativeId);
    // The real registry rolls the Agent back when setup rejects.
    try {
      await (setup as (ctx: unknown, agent: unknown) => Promise<void>)(agentCtx, agent);
    } catch (error) {
      disposed.push(nativeId);
      throw error;
    }
    return { agent, dispose: async () => { disposed.push(nativeId); } };
  };
  const ctx = {
    agents: {
      create: async (opts: { sessionId: string; setup: unknown }) => {
        created.push(opts.sessionId);
        counter += 1;
        return finish(opts.sessionId, opts.setup);
      },
      resume: async (opts: { resumeSessionId: string; setup: unknown }) => finish(opts.resumeSessionId, opts.setup),
    },
    llm: {
      listProviders: () => [{ id: 'deepseek' }],
      listModels: async () => [{ id: 'deepseek-flash', provider: 'deepseek' }],
    },
    on: () => () => true,
  };
  return { ctx, mounted, disposed, created, count: () => counter };
}

test('descriptor validation refuses malformed, unsafe, and duplicate entries', () => {
  assert.deepEqual(parseHostServices(undefined), []);
  assert.deepEqual(plain(parseHostServices([wire('gian', 'tok')])), [service('tok')]);
  assert.equal(Object.getPrototypeOf(parseHostServices([wire('gian', 'tok')])[0]!.headers), null);
  const bad: unknown[] = [
    'x',
    [{ id: 'gian', protocol: 'mcp', transport: { type: 'stdio', url: 'http://127.0.0.1/mcp' } }],
    [{ id: '', protocol: 'mcp', transport: { type: 'streamable-http', url: 'http://127.0.0.1/mcp' } }],
    [{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: 'ftp://127.0.0.1/mcp' } }],
    [{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: 'http://127.0.0.1/mcp', headers: { Authorization: 'Bearer a\r\nX-Evil: 1' } } }],
    [{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: 'http://127.0.0.1/mcp', headers: { 'Bad Name': 'v' } } }],
    [{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: 'http://127.0.0.1/mcp', headers: { a: 'x', A: 'y' } } }],
    [wire('gian', 'one'), wire('gian', 'two')],
  ];
  for (const [index, value] of bad.entries()) {
    assert.throws(() => parseHostServices(value), (error: unknown) => (
      error instanceof Error && !/Bearer|one|two/.test(error.message)
    ), `case ${index}`);
  }
  assert.equal(hostServiceServerName('gian'), 'gian');
  assert.match(hostServiceServerName('gian.tools'), /^gian_tools_[0-9a-f]{8}$/);
});

test('the bridge server hands each request its own descriptors', async () => {
  const runtime = new FakeDshRuntime();
  const server = new BridgeServer({
    host: runtime,
    writer: new BridgeWriter(new Writable({ write(_chunk, _encoding, callback) { callback(); } })),
  });
  await server.handle({ id: 'i', method: 'initialize', params: { protocol: { versions: ['1.0'] } } });
  await server.handle({ id: 'a', method: 'session.create', params: { sessionId: 'a', workspace: { cwd: '/w', roots: ['/w'] }, config: {}, hostServices: [wire('gian', 'token-a')] } });
  await server.handle({ id: 'b', method: 'session.create', params: { sessionId: 'b', workspace: { cwd: '/w', roots: ['/w'] }, config: {} } });
  await server.handle({ id: 'f', method: 'session.fork', params: { sessionId: 'a', newSessionId: 'f', anchor: { kind: 'head' }, hostServices: [wire('gian', 'token-f')] } });
  assert.deepEqual(plain(runtime.sessions.get('a')?.hostServices), [service('token-a')]);
  assert.deepEqual(plain(runtime.sessions.get('b')?.hostServices), []);
  assert.deepEqual(plain(runtime.sessions.get('f')?.hostServices), [service('token-f')]);
  await assert.rejects(server.handle({ id: 'x', method: 'session.create', params: { sessionId: 'x', workspace: { cwd: '/w', roots: ['/w'] }, config: {}, hostServices: [{ id: 'gian' }] } }));
  assert.equal(runtime.sessions.has('x'), false);
});

test('the capability is advertised only when the runtime MCP client is available', async () => {
  const world = cordisWorld();
  const withClient = new CordisDshHost(world.ctx as never, '0.1.12', undefined, { loadMcpClient: async () => fakeClient() });
  const without = new CordisDshHost(world.ctx as never, '0.1.12', undefined, { loadMcpClient: async () => null });
  const failing = new CordisDshHost(world.ctx as never, '0.1.12', undefined, { loadMcpClient: async () => { throw new Error('boom'); } });
  const caps = async (host: CordisDshHost) => ((await host.initialize()) as { capabilities: Record<string, number> }).capabilities;
  assert.equal((await caps(withClient))['integration.mcp.streamableHttp'], 1);
  assert.equal((await caps(without))['integration.mcp.streamableHttp'], undefined);
  assert.equal((await caps(failing))['integration.mcp.streamableHttp'], undefined);
});

test('each session mounts exactly its own MCP client on its own Agent', async () => {
  const world = cordisWorld();
  const client = fakeClient();
  const host = new CordisDshHost(world.ctx as never, '0.1.12', undefined, { loadMcpClient: async () => client });
  try {
    const a = await host.sessionCreate({ sessionId: 'a', cwd: '/w', roots: ['/w'], config: {}, hostServices: [service('token-a')] }) as { session: { nativeId: string } };
    const b = await host.sessionCreate({ sessionId: 'b', cwd: '/w', roots: ['/w'], config: {}, hostServices: [service('token-b')] }) as { session: { nativeId: string } };
    const c = await host.sessionCreate({ sessionId: 'c', cwd: '/w', roots: ['/w'], config: {} }) as { session: { nativeId: string } };
    assert.deepEqual(world.mounted.map(entry => [entry.agent, entry.config.headers]), [
      [a.session.nativeId, { Authorization: 'Bearer token-a' }],
      [b.session.nativeId, { Authorization: 'Bearer token-b' }],
    ]);
    assert.equal(world.mounted.some(entry => entry.agent === c.session.nativeId), false);
    for (const entry of world.mounted) {
      assert.equal(entry.plugin, client);
      assert.equal(entry.config.transport, 'streamable-http');
      assert.equal(entry.config.serverName, 'gian');
      assert.equal(entry.config.url, 'http://127.0.0.1:4321/internal/mcp');
      assert.equal(entry.config.failOnStartupError, true);
      assert.equal(typeof entry.config.startupTimeoutMs, 'number');
    }
    for (const result of [a, b, c]) assert.equal(JSON.stringify(result).includes('token-'), false);

    const fork = await host.sessionFork({ sessionId: 'a', newSessionId: 'a-fork', anchor: { kind: 'head' }, hostServices: [service('token-fork')] }) as { session: { nativeId: string } };
    const plainFork = await host.sessionFork({ sessionId: 'a', newSessionId: 'a-fork-2', anchor: { kind: 'head' } }) as { session: { nativeId: string } };
    assert.deepEqual(world.mounted.filter(entry => entry.agent === fork.session.nativeId).map(entry => entry.config.headers), [{ Authorization: 'Bearer token-fork' }]);
    assert.equal(world.mounted.some(entry => entry.agent === plainFork.session.nativeId), false);
  } finally {
    await host.dispose();
  }
});

test('a resumed Host-owned session mounts the descriptor sent with the resume', async () => {
  const key = 'binding-key';
  const world = cordisWorld();
  const host = new CordisDshHost(world.ctx as never, '0.1.12', key, { loadMcpClient: async () => fakeClient() });
  try {
    const nativeSessionId = 'session-owned';
    await host.sessionCreate({
      sessionId: 'gian-1',
      nativeSessionId,
      hostBindingProof: signHostBinding(key, { pluginId: 'ai.deepseek.harness', sessionId: 'gian-1', nativeSessionId, cwd: '/w' }),
      cwd: '/w',
      roots: ['/w'],
      config: {},
      hostServices: [service('lease-2')],
    });
    assert.deepEqual(world.mounted.map(entry => [entry.agent, entry.config.headers]), [
      [nativeSessionId, { Authorization: 'Bearer lease-2' }],
    ]);
    assert.equal(world.count(), 0, 'resume never creates a fresh native session');
  } finally {
    await host.dispose();
  }
});

test('an unavailable client refuses the session before any Agent exists', async () => {
  const world = cordisWorld();
  const host = new CordisDshHost(world.ctx as never, '0.1.12', undefined, { loadMcpClient: async () => null });
  try {
    await assert.rejects(
      host.sessionCreate({ sessionId: 'a', cwd: '/w', roots: ['/w'], config: {}, hostServices: [service('token-a')] }),
      (error: unknown) => (error as { domainCode?: string }).domainCode === 'CAPABILITY_NOT_SUPPORTED',
    );
    assert.deepEqual(world.created, []);
    // Sessions without descriptors are unaffected.
    await host.sessionCreate({ sessionId: 'b', cwd: '/w', roots: ['/w'], config: {} });
  } finally {
    await host.dispose();
  }
});

test('a failed attach rolls the Agent back and names no credential', async () => {
  const world = cordisWorld({
    failMount: config => new Error(
      `mcp-client(${String(config.serverName)}): initial connection or tool synchronization failed`,
      { cause: new Error(`HTTP 401 with ${JSON.stringify(config.headers)}`) },
    ),
  });
  const host = new CordisDshHost(world.ctx as never, '0.1.12', undefined, { loadMcpClient: async () => fakeClient() });
  try {
    await assert.rejects(
      host.sessionCreate({ sessionId: 'a', cwd: '/w', roots: ['/w'], config: {}, hostServices: [service('secret-token')] }),
      (error: unknown) => (
        (error as { domainCode?: string }).domainCode === 'RUNTIME_UNAVAILABLE'
        && /initial connection/.test((error as Error).message)
        && !(error as Error).message.includes('secret-token')
      ),
    );
    assert.equal(world.disposed.length, 1, 'the half-built Agent was disposed');
    await assert.rejects(host.sessionGet({ sessionId: 'a' }));
  } finally {
    await host.dispose();
  }
});

test('the runtime MCP client is taken from the running DSH install only', async (t) => {
  const root = await mkdtemp(join(tmpdir(), 'gian-dsh-mcp-client-'));
  t.after(async () => { await rm(root, { recursive: true, force: true }); });
  const modules = join(root, 'node_modules', '@deepseek-ai');
  const entry = join(modules, 'dsh', 'lib', 'bin.js');
  await mkdir(join(modules, 'dsh', 'lib'), { recursive: true });
  await writeFile(entry, '');
  await writeFile(join(modules, 'dsh', 'package.json'), JSON.stringify({ name: '@deepseek-ai/dsh', version: QUALIFIED }));
  const writeClient = async (version: string, source: string) => {
    await mkdir(join(modules, 'dsh-mcp-client', 'lib'), { recursive: true });
    await writeFile(join(modules, 'dsh-mcp-client', 'package.json'), JSON.stringify({
      name: '@deepseek-ai/dsh-mcp-client', version, type: 'module',
      exports: { '.': { default: './lib/index.js' }, './package.json': './package.json' },
    }));
    await writeFile(join(modules, 'dsh-mcp-client', 'lib', 'index.js'), source);
  };

  await writeClient(QUALIFIED, 'export const name = "mcp-client"; export function Config(x) { return x } export async function apply() {}\n');
  const loaded = await loadRuntimeMcpClient(entry, QUALIFIED);
  assert.equal(typeof loaded?.apply, 'function');
  assert.equal(typeof loaded?.Config, 'function');

  assert.equal(await loadRuntimeMcpClient(entry, '0.2.2-rc.3'), null, 'unqualified runtime');
  assert.equal(await loadRuntimeMcpClient(entry, null), null, 'unknown runtime');
  assert.equal(await loadRuntimeMcpClient(undefined, QUALIFIED), null, 'no entry');
  assert.equal(await loadRuntimeMcpClient(join(root, 'missing.js'), QUALIFIED), null, 'missing entry');
  await writeClient('0.2.2-rc.4', 'export function Config(x) { return x } export async function apply() {}\n');
  assert.equal(await loadRuntimeMcpClient(entry, QUALIFIED), null, 'client from another release');
});
