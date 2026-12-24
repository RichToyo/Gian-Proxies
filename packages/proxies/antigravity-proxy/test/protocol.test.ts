import assert from 'node:assert/strict';
import { createHash, randomBytes, randomUUID } from 'node:crypto';
import { existsSync } from 'node:fs';
import { once } from 'node:events';
import { createServer } from 'node:http';
import { connect } from 'node:net';
import { chmod, mkdir, mkdtemp, readFile, rm, symlink, utimes, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { basename, dirname, join } from 'node:path';
import { execPath } from 'node:process';
import { test } from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

import type { InitializeResponse, ListSessionsRequest, ListSessionsResponse, RequestPermissionRequest, SessionConfigOption } from '@agentclientprotocol/sdk';
import { HostProtocolValidator, proxyNotificationSchema, resultSchemas } from '@gian/proxy-protocol';

import type { AntigravityService, AutoAllowPolicy, CreateServiceSession, NativeHistory, ServiceEvent, ServiceSession, StartServiceTurn } from '../src/contracts.js';
import {
  ANTIGRAVITY_COLD_CATALOG_TTL_MS,
  AntigravityProtocolV2Adapter,
  type AntigravityProtocolV2AdapterOptions,
} from '../src/protocol/v2-adapter.js';
import { parseRequestLine, ProtocolError, RpcError, type WireRequest } from '../src/transport/protocol.js';
import { AGY_TOOL_NAME_META } from '../src/runtime/frames.js';
import { configOptions, modelChoices } from './fixtures/config-options.js';

const options: SessionConfigOption[] = [{
  id: 'model', name: 'Model', category: 'model', type: 'select',
  currentValue: 'gemini-3.8-flash',
  options: [{ value: 'gemini-3.8-flash', name: 'Gemini 3.8 Flash' }],
}];

class FakeService implements AntigravityService {
  sink: (event: ServiceEvent) => void = () => {};
  readonly sessions = new Map<string, ServiceSession>();
  starts = 0;
  creates = 0;
  closes = 0;
  approvals = 0;
  failStart = false;
  earlyPermission = false;
  lastConfig: StartServiceTurn['config'] = undefined;
  lastCreateConfig: CreateServiceSession['config'] = undefined;
  lastCreate: CreateServiceSession | undefined;
  /** Fresh read. `assert.equal(lastConfig, undefined)` stays narrowed across later writes. */
  turnConfig(): StartServiceTurn['config'] {
    return this.lastConfig;
  }
  optionsFor: ((sessionId: string) => SessionConfigOption[]) | null = null;
  listRequests: ListSessionsRequest[] = [];
  pendingStart: (() => Promise<void>) | null = null;
  setEventSink(sink: (event: ServiceEvent) => void) { this.sink = sink; }
  autoAllow: AutoAllowPolicy | null = null;
  setAutoAllow(policy: AutoAllowPolicy | null) { this.autoAllow = policy; }
  /** agy's ACP promptCapabilities for this fake (none by default). */
  promptCapabilities: { image?: boolean } | undefined = undefined;
  lastPrompt: readonly unknown[] = [];
  /** What `takeHistory` hands over next, once. */
  history: NativeHistory | null = null;
  loadSession = false;
  /** agy 1.5.23+: advertises sessionCapabilities.fork. */
  fork = false;
  takeHistory(): NativeHistory | null {
    const history = this.history;
    this.history = null;
    return history;
  }
  async initialize(): Promise<InitializeResponse> {
    return { protocolVersion: 1, authMethods: [], agentCapabilities: {
      mcpCapabilities: { http: true }, sessionCapabilities: { list: {}, ...(this.fork ? { fork: {} } : {}) },
      ...(this.loadSession ? { loadSession: true } : {}),
      ...(this.promptCapabilities ? { promptCapabilities: this.promptCapabilities } : {}),
    } };
  }
  async createSession(input: CreateServiceSession): Promise<ServiceSession> {
    this.creates += 1;
    this.lastCreate = structuredClone(input);
    this.lastCreateConfig = input.config;
    const configOptions = structuredClone(this.optionsFor ? this.optionsFor(input.sessionId) : options);
    const session: ServiceSession = {
      id: input.sessionId, nativeSessionId: `native-${input.sessionId}`, cwd: input.cwd,
      state: 'idle', activeTurnId: null, configOptions, lastError: null,
      createdAt: new Date(0).toISOString(), updatedAt: new Date(0).toISOString(),
    };
    this.sessions.set(session.id, session);
    this.sink({ kind: 'session.changed', session });
    return session;
  }
  getSession(id: string): ServiceSession {
    const session = this.sessions.get(id);
    if (!session) throw new Error('not found');
    return session;
  }
  refreshes = 0;
  onRefresh: ((session: ServiceSession) => SessionConfigOption[] | void) | null = null;
  async refreshSessionConfig(id: string): Promise<ServiceSession> {
    this.refreshes += 1;
    const session = this.getSession(id);
    const updated = this.onRefresh?.(session);
    if (updated) {
      session.configOptions = structuredClone(updated);
      this.sink({ kind: 'session.changed', session: structuredClone(session) });
    }
    return structuredClone(session);
  }
  async startTurn(input: StartServiceTurn): Promise<{ turnId: string }> {
    this.starts += 1;
    this.lastPrompt = input.prompt;
    this.lastConfig = input.config;
    if (this.failStart) throw new Error('dispatch failed');
    const session = this.getSession(input.sessionId);
    session.state = 'running';
    session.activeTurnId = input.turnId;
    if (this.earlyPermission) this.sink({
      kind: 'permission.requested', sessionId: session.id, turnId: input.turnId, interactionId: 'early',
      request: {
        sessionId: session.nativeSessionId, toolCall: { toolCallId: 'early-tool', title: 'Confirm tool' },
        options: [{ optionId: 'allow', name: 'Allow once', kind: 'allow_once' }],
      },
    });
    this.sink({ kind: 'turn.started', sessionId: session.id, turnId: input.turnId });
    if (session.id === 'a' && this.pendingStart) await this.pendingStart();
    return { turnId: input.turnId };
  }
  async interruptTurn(): Promise<void> {}
  steers: Array<{ sessionId: string; turnId: string; prompt: readonly unknown[] }> = [];
  async steerTurn(params: { sessionId: string; turnId: string; prompt: readonly unknown[] }): Promise<void> {
    this.steers.push(params);
  }
  respondPermission(params: { sessionId: string; interactionId: string; optionId?: string }): void {
    this.approvals += 1;
    this.sink({
      kind: 'permission.resolved', sessionId: params.sessionId, turnId: 't1',
      interactionId: params.interactionId, outcome: 'submitted',
      ...(params.optionId ? { optionId: params.optionId } : {}),
    });
  }
  async closeSession(id: string): Promise<void> {
    const session = this.getSession(id);
    session.state = 'closed';
    this.sink({ kind: 'session.changed', session });
  }
  async listNativeSessions(params: ListSessionsRequest = {}): Promise<ListSessionsResponse> {
    this.listRequests.push(params);
    return params.cursor ? { sessions: [{ sessionId: 'n3', cwd: '/tmp' }] }
      : { sessions: [{ sessionId: 'n1', cwd: '/tmp' }, { sessionId: 'n2', cwd: '/tmp' }], nextCursor: 'upstream-page-2' };
  }
  async close(): Promise<void> {
    this.closes += 1;
  }
}

function request(method: string, params: Record<string, unknown>): WireRequest {
  return { jsonrpc: '2.0', id: `${method}-${Math.random()}`, method, params };
}

function sealedCli(): AntigravityProtocolV2AdapterOptions {
  return {
    cliModels: {
      candidates: [],
      osUserHome: '/Users/protocol-sealed',
      env: { HOME: '/Users/protocol-sealed', PATH: '/usr/bin:/bin' },
    },
  };
}

async function fixture(cli?: AntigravityProtocolV2AdapterOptions, configure?: (service: FakeService) => void) {
  const service = new FakeService();
  configure?.(service);
  const events: Array<{ method: string; params: Record<string, unknown> }> = [];
  const adapter = new AntigravityProtocolV2Adapter(service, '0.0.1', (method, params) => {
    proxyNotificationSchema.parse({ jsonrpc: '2.0', method, params });
    events.push({ method, params });
  }, cli ?? sealedCli());
  const init = await adapter.handle(request('initialize', { protocol: { name: 'gian.proxy', versions: ['2.3'] } }));
  resultSchemas.initialize.parse(init);
  const create = async (id: string) => {
    const result = await adapter.handle(request('session.create', {
      sessionId: id, workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {},
    }));
    return resultSchemas['session.create'].parse(result).session;
  };
  return { service, events, adapter, create, init };
}

test('bound agy resolves Claude and Gemini Thinking before send without changing the live session', async t => {
  const gemini = 'gemini-4-neon';
  const claude = 'claude-opus-5-5';
  const fixed = 'gemini-pro-orchestrator';
  const levels = ['low', 'medium', 'high'];
  const cli = await cliDouble(modelsDocument([
    ...levels.map(level => ({ id: `${claude}-${level}`, label: `Claude Opus 5.5 (${level})` })),
    ...[...levels, 'xhigh'].map(level => ({ id: `${gemini}-${level}`, label: `Gemini 4 Neon (${level})` })),
    { id: fixed, label: 'Orchestrator' },
  ]));
  t.after(cli.dispose);
  const { candidates: _candidates, ...boundOptions } = cli.options.cliModels!;
  const f = await fixture({ cliModels: { ...boundOptions, runtimeBinaryPath: cli.helper, timeoutMs: 10_000 } },
    service => {
      service.optionsFor = (id) => {
        const options: SessionConfigOption[] = [{
          id: 'model', name: 'Model', category: 'model', type: 'select',
          currentValue: id === 'gemini' ? gemini : id === 'fixed' ? fixed : claude,
          options: [gemini, claude, fixed].map(value => ({ value, name: value })),
        }];
        if (id !== 'fixed') options.push({
          id: 'thought_level', name: 'Thinking', category: 'thought_level', type: 'select',
          currentValue: id === 'gemini' ? 'xhigh' : 'low',
          options: (id === 'gemini' ? [...levels, 'xhigh'] : levels).map(value => ({ value, name: value })),
        });
        return options;
      };
    });
  t.after(() => f.adapter.close());
  const cold = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.deepEqual(cold.configOptions[0]?.choices?.map(c => c.value), [claude, gemini, fixed]);
  const coldOpus = resultSchemas['catalog.resolve'].parse(await f.adapter.handle(request('catalog.resolve', {
    catalogRevision: cold.catalogRevision, sessionConfig: {}, turnConfig: { model: claude },
  })));
  assert.deepEqual(coldOpus.resolvedDefaults.turnConfig, { model: claude, thinking: 'medium', mode: 'default' });
  const fromGemini = await f.create('gemini');
  const fromClaude = await f.create('claude');
  const resolveFor = async (session: typeof fromGemini, turnConfig: Record<string, string>) =>
    resultSchemas['catalog.resolve'].parse(await f.adapter.handle(request('catalog.resolve', {
      sessionId: session.id, streamId: session.streamId, catalogRevision: cold.catalogRevision, sessionConfig: {}, turnConfig,
    })));
  const start = (session: typeof fromGemini, turnId: string, config: Record<string, string>) =>
    f.adapter.handle(request('turn.start', {
      sessionId: session.id, streamId: session.streamId, turnId, input: [{ type: 'text', text: 'test' }], config,
    }));
  const opus = await resolveFor(fromGemini, { model: claude });
  assert.deepEqual(opus.configOptions.find(o => o.id === 'thinking')?.choices?.map(c => c.value), levels);
  assert.deepEqual(opus.resolvedDefaults.turnConfig, { model: claude, thinking: 'medium' });
  await assert.rejects(resolveFor(fromGemini, { model: claude, thinking: 'xhigh' }), /does not accept/);
  const neon = await resolveFor(fromClaude, { model: gemini, thinking: 'xhigh' });
  assert.deepEqual(neon.configOptions.find(o => o.id === 'thinking')?.choices?.map(c => c.value), [...levels, 'xhigh']);
  assert.deepEqual(neon.resolvedDefaults.turnConfig, { model: gemini, thinking: 'xhigh' });
  const fromFixed = await f.create('fixed');
  assert.deepEqual((await resolveFor(fromFixed, { model: claude })).resolvedDefaults.turnConfig,
    { model: claude, thinking: 'medium' });
  assert.equal((await resolveFor(fromGemini, { model: fixed })).specialCatalogs?.thinking, undefined);
  assert.equal(f.service.getSession('gemini').configOptions[0]?.currentValue, gemini);
  assert.equal(f.service.starts, 0);
  await assert.rejects(start(fromGemini, 'invalid', { model: claude, thinking: 'xhigh' }), /does not accept/);
  assert.equal(f.service.starts, 0);
  await start(fromGemini, 'to-claude', { model: claude });
  assert.deepEqual(f.service.lastConfig, { model: claude, thinking: 'medium' });
  await start(fromClaude, 'to-gemini', { model: gemini, thinking: 'xhigh' });
  assert.deepEqual(f.service.lastConfig, { model: gemini, thinking: 'xhigh' });
  await start(fromFixed, 'fixed-to-claude', { model: claude, thinking: 'low' });
  assert.deepEqual(f.service.lastConfig, { model: claude, thinking: 'low' });
  await start(await f.create('claude-already-selected'), 'native-default', {});
  assert.deepEqual(f.service.lastConfig, {});
  assert.equal(await cli.count(), 1);
});

test('strict request parsing rejects missing fields and malformed JSON', () => {
  assert.throws(() => parseRequestLine('{'), /valid JSON/);
  assert.throws(() => parseRequestLine('{"id":1,"method":"shutdown"}'), /jsonrpc/);
  assert.throws(() => parseRequestLine('{"jsonrpc":"2.0","id":"x","method":"turn.start","params":{}}'), /contract/);
});

test('Host conformance accepts modern catalogs, session events and structured failures', async (t) => {
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash-high', label: 'Gemini 3.8 Flash (High)' },
    { id: 'gemini-3.8-flash-low', label: 'Gemini 3.8 Flash (Low)' },
  ]));
  t.after(() => cli.dispose());
  const service = new FakeService();
  const host = new HostProtocolValidator({ pluginId: 'io.gian.antigravity', processScope: 'shared' });
  const notifications: Array<{ method: string; params: Record<string, unknown> }> = [];
  const adapter = new AntigravityProtocolV2Adapter(service, '0.0.1', (method, params) => {
    host.acceptLine(JSON.stringify({ jsonrpc: '2.0', method, params }));
    notifications.push({ method, params });
  }, cli.options);
  const send = async (method: string, params: Record<string, unknown>) => {
    const input = request(method, params);
    host.registerRequest(input);
    let output: unknown;
    await adapter.dispatch(input, (result, error) => {
      assert.equal(error, undefined);
      host.acceptLine(JSON.stringify({ jsonrpc: '2.0', id: input.id, result }));
      output = result;
    });
    return output;
  };
  await send('initialize', { protocol: { name: 'gian.proxy', versions: ['2.3'] }, host: { name: 'Gian', version: '0.6.7' } });
  const cold = resultSchemas['catalog.list'].parse(await send('catalog.list', {}));
  assert.equal(service.creates, 0);
  assert.equal(service.starts, 0);
  assert.equal(await cli.count(), 1);
  assert.equal(cold.specialCatalogs?.model, 'model');
  assert.equal(cold.specialCatalogs?.thinking, 'thinking');
  assert.equal(cold.specialCatalogs?.approvalMode, 'mode');
  assert.deepEqual(cold.configOptions.map((option) => option.id), ['model', 'thinking', 'mode']);
  assert.equal(cold.configOptions[0]?.defaultValue, null);
  const created = resultSchemas['session.create'].parse(await send('session.create', {
    sessionId: 'a', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {},
  })).session;
  assert.ok(created.turnConfigOptions?.every(option => !('role' in option)));
  const catalog = resultSchemas['catalog.list'].parse(await send('catalog.list', {}));
  assert.equal(catalog.catalogRevision, cold.catalogRevision);
  assert.equal(catalog.specialCatalogs?.model, 'model');
  assert.equal(catalog.specialCatalogs?.approvalMode, 'mode');
  assert.equal(await cli.count(), 1);
  assert.ok(catalog.configOptions.every(option => !('role' in option)));
  await send('turn.start', {
    sessionId: 'a', streamId: created.streamId, turnId: 't1', input: [{ type: 'text', text: 'hello' }], config: {},
  });
  assert.equal(Object.hasOwn(service.lastConfig ?? {}, 'model'), false);
  const failure = Object.assign(new Error('Native prompt failed'), {
    domainCode: 'RUNTIME_ERROR', retryable: false, details: { uncertain: true, authorization: 'secret' },
  });
  service.sink({ kind: 'turn.failed', sessionId: 'a', turnId: 't1', error: failure });
  const failed = notifications.at(-1);
  assert.equal(failed?.method, 'turn.failed');
  assert.match(JSON.stringify(failed), /"uncertain":true/);
  assert.doesNotMatch(JSON.stringify(failed), /secret/);
  service.sink({ kind: 'runtime.stopped', event: { code: 1, signal: null, expected: false } });
  assert.equal(notifications.at(-1)?.method, 'runtime.error');
});

test('Host conformance accepts ACP 1.5.0 thinking_level session after cold catalog.resolve caches projected thinking', async (t) => {
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash-high', label: 'Gemini 3.8 Flash (High)' },
    { id: 'gemini-3.8-flash-low', label: 'Gemini 3.8 Flash (Low)' },
  ]));
  t.after(() => cli.dispose());
  const service = new FakeService();
  service.optionsFor = () => [
    {
      id: 'model',
      name: 'Model',
      type: 'select',
      currentValue: 'gemini-3.8-flash',
      options: [{ value: 'gemini-3.8-flash', name: 'Gemini 3.8 Flash' }],
    },
    {
      id: 'thinking_level',
      name: 'Thinking Level',
      type: 'select',
      currentValue: 'high',
      options: [
        { value: 'low', name: 'low' },
        { value: 'medium', name: 'medium' },
        { value: 'high', name: 'high' },
      ],
    },
    {
      id: 'mode',
      name: 'Session Mode',
      type: 'select',
      currentValue: 'default',
      options: [
        { value: 'default', name: 'default' },
        { value: 'accept-edits', name: 'accept-edits' },
        { value: 'auto', name: 'auto' },
      ],
    },
  ];
  const host = new HostProtocolValidator({ pluginId: 'io.gian.antigravity', processScope: 'shared' });
  const adapter = new AntigravityProtocolV2Adapter(service, '0.0.8', (method, params) => {
    host.acceptLine(JSON.stringify({ jsonrpc: '2.0', method, params }));
  }, cli.options);
  const send = async (method: string, params: Record<string, unknown>) => {
    const input = request(method, params);
    host.registerRequest(input);
    let output: unknown;
    await adapter.dispatch(input, (result, error) => {
      assert.equal(error, undefined);
      host.acceptLine(JSON.stringify({ jsonrpc: '2.0', id: input.id, result }));
      output = result;
    });
    return output;
  };
  await send('initialize', { protocol: { name: 'gian.proxy', versions: ['2.3'] }, host: { name: 'Gian', version: '0.6.14' } });
  const cold = resultSchemas['catalog.list'].parse(await send('catalog.list', {}));
  // Cold process-level catalog.resolve caches resolvedTurnOptions = { model, thinking, mode } on HostProtocolValidator.
  const coldResolved = resultSchemas['catalog.resolve'].parse(await send('catalog.resolve', {
    catalogRevision: cold.catalogRevision,
    sessionConfig: {},
    turnConfig: { model: 'gemini-3.8-flash', thinking: 'low', mode: 'default' },
  }));
  assert.equal(coldResolved.specialCatalogs?.thinking, 'thinking');

  const created = resultSchemas['session.create'].parse(await send('session.create', {
    sessionId: 'agy-150',
    workspace: { cwd: '/tmp', roots: ['/tmp'] },
    config: {},
  })).session;
  assert.deepEqual(created.turnConfigOptions?.map((option) => [option.id, option.defaultValue]), [
    ['model', 'gemini-3.8-flash'],
    ['thinking', 'high'],
    ['mode', 'default'],
  ]);

  const liveResolved = resultSchemas['catalog.resolve'].parse(await send('catalog.resolve', {
    sessionId: 'agy-150',
    streamId: created.streamId,
    catalogRevision: created.turnConfigRevision,
    sessionConfig: {},
    turnConfig: { model: 'gemini-3.8-flash', thinking: 'low', mode: 'auto' },
  }));
  assert.equal(liveResolved.specialCatalogs?.thinking, 'thinking');
  assert.deepEqual(liveResolved.resolvedDefaults.turnConfig, {
    model: 'gemini-3.8-flash',
    thinking: 'low',
    mode: 'auto',
  });

  await send('turn.start', {
    sessionId: 'agy-150',
    streamId: created.streamId,
    turnId: 'turn-1',
    input: [{ type: 'text', text: 'hello' }],
    config: { model: 'gemini-3.8-flash', thinking: 'low', mode: 'auto' },
  });
  assert.equal(service.starts, 1);
  assert.deepEqual(service.turnConfig(), {
    model: 'gemini-3.8-flash',
    thinking: 'low',
    mode: 'auto',
  });
});

test('native listing preserves oversized ACP pages and binds cursors to the workspace', async () => {
  const f = await fixture();
  const list = async (cursor?: string) => resultSchemas['session.native.list'].parse(
    await f.adapter.handle(request('session.native.list', { cwd: '/tmp', limit: 1, ...(cursor ? { cursor } : {}) })),
  );
  const first = await list();
  assert.equal(first.sessions[0]?.id, 'n1');
  assert.ok(first.nextCursor);
  await assert.rejects(f.adapter.handle(request('session.native.list', { cwd: '/other', cursor: first.nextCursor })), /different workspace/);
  const second = await list(first.nextCursor);
  assert.equal(second.sessions[0]?.id, 'n2');
  assert.equal(f.service.listRequests.length, 1);
  assert.ok(second.nextCursor);
  const third = await list(second.nextCursor);
  assert.equal(third.sessions[0]?.id, 'n3');
  assert.equal(third.nextCursor, null);
  assert.equal(f.service.listRequests[1]?.cursor, 'upstream-page-2');
});

test('turn response precedes notifications generated during dispatch', async () => {
  const f = await fixture();
  const session = await f.create('a');
  f.events.length = 0;
  await f.adapter.dispatch(request('turn.start', {
    sessionId: 'a', streamId: session.streamId, turnId: 't1', input: [{ type: 'text', text: 'hello' }], config: {},
  }), (_result, error) => { assert.equal(error, undefined); f.events.push({ method: 'response', params: {} }); });
  assert.deepEqual(f.events.map(event => event.method), ['response', 'turn.started']);
});

test('duplicate turn is not dispatched twice and changed input conflicts', async () => {
  const f = await fixture();
  const session = await f.create('a');
  const params = { sessionId: 'a', streamId: session.streamId, turnId: 't1', input: [{ type: 'text', text: 'hello' }], config: {} };
  await f.adapter.handle(request('turn.start', params));
  await f.adapter.handle(request('turn.start', params));
  assert.equal(f.service.starts, 1);
  await assert.rejects(f.adapter.handle(request('turn.start', { ...params, input: [{ type: 'text', text: 'changed' }] })), /reused/);
});

test('an early ACP permission request is published after the accepted turn starts', async () => {
  const f = await fixture();
  const session = await f.create('a');
  f.service.earlyPermission = true;
  f.events.length = 0;
  await f.adapter.dispatch(request('turn.start', {
    sessionId: 'a', streamId: session.streamId, turnId: 't1', input: [{ type: 'text', text: 'hello' }], config: {},
  }), (_result, error) => {
    assert.equal(error, undefined);
    f.events.push({ method: 'response', params: {} });
  });
  assert.deepEqual(f.events.map(event => event.method), ['response', 'turn.started', 'interaction.requested']);
});

test('failed dispatch remains failed on duplicate rather than fabricating acceptance', async () => {
  const f = await fixture();
  const session = await f.create('a');
  f.service.failStart = true;
  const params = { sessionId: 'a', streamId: session.streamId, turnId: 't1', input: [{ type: 'text', text: 'hello' }], config: {} };
  await assert.rejects(f.adapter.handle(request('turn.start', params)), /dispatch failed/);
  await assert.rejects(f.adapter.handle(request('turn.start', params)), /dispatch failed/);
  assert.equal(f.service.starts, 1);
});

test('another session is not blocked by a pending response barrier', async () => {
  const f = await fixture();
  const a = await f.create('a');
  const b = await f.create('b');
  let release!: () => void;
  const waiting = new Promise<void>(resolve => { release = resolve; });
  f.service.pendingStart = () => waiting;
  f.events.length = 0;
  const first = f.adapter.dispatch(request('turn.start', {
    sessionId: 'a', streamId: a.streamId, turnId: 'a1', input: [{ type: 'text', text: 'A' }], config: {},
  }), (_result, error) => assert.equal(error, undefined));
  await Promise.resolve();
  await Promise.resolve();
  await f.adapter.dispatch(request('turn.start', {
    sessionId: 'b', streamId: b.streamId, turnId: 'b1', input: [{ type: 'text', text: 'B' }], config: {},
  }), (_result, error) => assert.equal(error, undefined));
  assert.equal(f.events.some(event => event.params.sessionId === 'b'), true);
  assert.equal(f.events.some(event => event.params.sessionId === 'a'), false);
  release();
  await first;
  assert.equal(f.events.some(event => event.params.sessionId === 'a'), true);
});

test('the Host never sees the tool name the transport keeps for the Proxy', async () => {
  const f = await fixture();
  await f.create('a');
  for (const [interactionId, meta] of [['i-only', { [AGY_TOOL_NAME_META]: 'mcp_gian_gian_call' }],
    ['i-more', { [AGY_TOOL_NAME_META]: 'run_command', vendor: 1 }]] as const) {
    f.service.sink({
      kind: 'permission.requested', sessionId: 'a', turnId: 't1', interactionId,
      request: { sessionId: 'native-a', toolCall: { toolCallId: interactionId, title: 'Run mcp_gian_gian_call', _meta: { ...meta } },
        options: [{ optionId: 'allow', name: 'Allow', kind: 'allow_once' }] },
    });
  }
  const calls = f.events.filter(event => event.method === 'interaction.requested')
    .map(event => (event.params.data as { context: { toolCall: Record<string, unknown> } }).context.toolCall);
  assert.deepEqual(calls.map(call => call._meta), [undefined, { vendor: 1 }]);
  assert.ok(!JSON.stringify(f.events).includes(AGY_TOOL_NAME_META));
});

test('permission responses cannot cross sessions or select an unadvertised option', async () => {
  const f = await fixture();
  const a = await f.create('a');
  const b = await f.create('b');
  f.service.sink({
    kind: 'permission.requested', sessionId: 'a', turnId: 't1', interactionId: 'i1',
    request: {
      sessionId: 'native-a', toolCall: { toolCallId: 'tool1', title: 'Run command' },
      options: [{ optionId: 'allow-once', name: 'Allow once', kind: 'allow_once' }],
    },
  });
  const params = { sessionId: 'a', streamId: a.streamId, turnId: 't1', interactionId: 'i1', responseId: 'r1', actionId: 'allow-once', values: {} };
  await assert.rejects(f.adapter.handle(request('interaction.respond', { ...params, sessionId: 'b', streamId: b.streamId })), /not active/);
  await assert.rejects(f.adapter.handle(request('interaction.respond', { ...params, actionId: 'invented' })), /advertised/);
  await f.adapter.handle(request('interaction.respond', params));
  await f.adapter.handle(request('interaction.respond', params));
  assert.equal(f.service.approvals, 1);
});

test('permission requests publish opaque option ids with their native ACP kinds', async () => {
  const f = await fixture();
  await f.create('a');
  f.service.sink({
    kind: 'permission.requested', sessionId: 'a', turnId: 't1', interactionId: 'i-reject',
    request: {
      sessionId: 'native-a',
      toolCall: { toolCallId: 'tool-reject', title: 'Run command' },
      options: [
        { optionId: 'agy-opt-allow-17', name: 'Allow once', kind: 'allow_once' },
        { optionId: 'agy-opt-reject-9c', name: 'Reject', kind: 'reject_once' },
        { optionId: 'agy-opt-reject-always-3', name: 'Reject always', kind: 'reject_always' },
      ],
    },
  });
  const requested = f.events.find((event) => event.method === 'interaction.requested');
  assert.ok(requested);
  const data = requested.params.data as {
    actions: Array<{ id: string; label: string; style: string }>;
    context: {
      toolCall: { toolCallId: string };
      permissionOptionKinds: Record<string, string>;
    };
  };
  assert.deepEqual(data.actions, [
    { id: 'agy-opt-allow-17', label: 'Allow once', style: 'primary' },
    { id: 'agy-opt-reject-9c', label: 'Reject', style: 'danger' },
    { id: 'agy-opt-reject-always-3', label: 'Reject always', style: 'danger' },
  ]);
  assert.equal(data.context.toolCall.toolCallId, 'tool-reject');
  assert.deepEqual(data.context.permissionOptionKinds, {
    'agy-opt-allow-17': 'allow_once',
    'agy-opt-reject-9c': 'reject_once',
    'agy-opt-reject-always-3': 'reject_always',
  });

  f.service.sink({
    kind: 'permission.requested', sessionId: 'a', turnId: 't1', interactionId: 'i-custom',
    request: {
      sessionId: 'native-a',
      toolCall: { toolCallId: 'tool-custom', title: 'Custom' },
      options: [{ optionId: 'agy-opt-custom', name: 'Custom', kind: 'allow_everything_forever' }],
    },
  } as unknown as ServiceEvent);
  const custom = f.events.filter((event) => event.method === 'interaction.requested').at(-1);
  assert.ok(custom);
  const customData = custom.params.data as {
    actions: Array<{ id: string; label: string; style: string }>;
    context: { permissionOptionKinds: Record<string, string> };
  };
  assert.deepEqual(customData.actions, [
    { id: 'agy-opt-custom', label: 'Custom', style: 'primary' },
  ]);
  assert.deepEqual(customData.context.permissionOptionKinds, {
    'agy-opt-custom': 'allow_everything_forever',
  });

  f.service.sink({
    kind: 'permission.resolved', sessionId: 'a', turnId: 't1',
    interactionId: 'i-reject', outcome: 'submitted', optionId: 'agy-opt-reject-9c',
  });
  const resolved = f.events.filter((event) => event.method === 'interaction.resolved').at(-1);
  assert.ok(resolved);
  assert.deepEqual(resolved.params.data, {
    interactionId: 'i-reject', outcome: 'submitted', actionId: 'agy-opt-reject-9c',
  });
  assert.equal(f.service.starts, 0);
});

test('Host cwd plus attachment roots are context only and preserve create idempotency', async () => {
  const f = await fixture();
  // ProxySessionCoordinator + ProtocolV2SessionClient's actual wire shape.
  const params = {
    sessionId: 'a', workspace: { cwd: '/workspace/project', roots: ['/workspace/project', '/session/attachments'] }, config: {},
  };
  const create = parseRequestLine(JSON.stringify(request('session.create', params)));
  const first = resultSchemas['session.create'].parse(await f.adapter.handle(create)).session;
  assert.deepEqual(f.service.lastCreate, { sessionId: 'a', cwd: params.workspace.cwd, config: {}, mcpServers: [] });
  assert.deepEqual(resultSchemas['session.create'].parse(await f.adapter.handle(create)).session, first);
  assert.equal(f.service.creates, 1);
  await assert.rejects(f.adapter.handle(request('session.create', {
    ...params, workspace: { ...params.workspace, roots: [...params.workspace.roots, '/other/context'] },
  })), /different creation parameters/);
  assert.equal(f.service.creates, 1);
});

test('malformed, relative or NUL workspace paths fail before service create', async () => {
  const f = await fixture();
  const valid = { cwd: '/workspace/project', roots: ['/workspace/project', '/session/attachments'] };
  const invalid = [
    null, [], {}, { ...valid, cwd: '' }, { ...valid, cwd: 1 },
    { ...valid, cwd: 'relative/project' }, { ...valid, cwd: '/workspace/\0project' },
    { cwd: valid.cwd }, { ...valid, roots: null }, { ...valid, roots: '/session/attachments' },
    { ...valid, roots: [] }, { ...valid, roots: [''] }, { ...valid, roots: [null] },
    { ...valid, roots: [1] }, { ...valid, roots: [{}] },
    { ...valid, roots: [valid.cwd, 'relative/attachments'] },
    { ...valid, roots: [valid.cwd, '/session/\0attachments'] },
  ];
  for (const workspace of invalid) {
    const wire = JSON.stringify(request('session.create', { sessionId: 'bad', workspace, config: {} }));
    await assert.rejects(async () => f.adapter.handle(parseRequestLine(wire)), (error: unknown) => (
      error instanceof RpcError && error.code === -32602
    ));
    assert.equal(f.service.creates, 0);
  }
});

test('unsupported history replay is still rejected with valid context roots', async () => {
  const f = await fixture();
  const create = { sessionId: 'a', workspace: { cwd: '/tmp', roots: ['/tmp', '/session/attachments'] }, config: {} };
  await assert.rejects(f.adapter.handle(request('session.create', { ...create, nativeSession: { id: 'foreign', history: 'replay' } })), /cannot load native history/);
  assert.equal(f.service.creates, 0);
});

test('context roots do not bypass the native HTTP MCP capability guard', async () => {
  const service = new FakeService();
  service.initialize = async () => ({ protocolVersion: 1 });
  const adapter = new AntigravityProtocolV2Adapter(service, '0.0.1', () => {}, sealedCli());
  await adapter.handle(request('initialize', { protocol: { name: 'gian.proxy', versions: ['2.3'] } }));
  await assert.rejects(adapter.handle(request('session.create', {
    sessionId: 'a', workspace: { cwd: '/tmp', roots: ['/tmp', '/session/attachments'] }, config: {},
    hostServices: [{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: 'http://127.0.0.1:12345/mcp', headers: {} } }],
  })), /did not advertise HTTP MCP/);
  assert.equal(service.creates, 0);
});

test('a matching ACP name and version do not qualify a different agy executable', async(t) => {
  const folder = await mkdtemp(join(tmpdir(),'gian-unqualified-'));
  t.after(()=>rm(folder,{recursive:true,force:true}));
  const binaryPath = join(folder, 'agy');
  await writeFile(binaryPath,'not the qualified binary');
  const service = new FakeService();
  service.initialize = async()=>({protocolVersion:1,agentInfo:{name:'Antigravity ACP Server',version:'1.5.24'}});
  const adapter=new AntigravityProtocolV2Adapter(service,'0.1.3-Dev',()=>{},{...sealedCli(),stdioRelay:{binaryPath,entry:execPath}});
  const result = resultSchemas.initialize.parse(await adapter.handle(request('initialize',{protocol:{name:'gian.proxy',versions:['2.3']}})));
  assert.equal(result.capabilities?.['integration.mcp.streamableHttp'],undefined);
  await assert.rejects(adapter.handle(request('session.create',{
    sessionId:'x',workspace:{cwd:'/tmp',roots:['/tmp']},config:{},
    hostServices:[{id:'gian',protocol:'mcp',transport:{type:'streamable-http',url:'http://127.0.0.1:8/internal/mcp',headers:{}}}],
  })),/did not advertise HTTP MCP/);
  await adapter.close();
});

const relayEntry = fileURLToPath(new URL('../src/cli/spawn.js', import.meta.url));
const gianTools = () => [{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http',
  url: 'http://127.0.0.1:8/internal/mcp',
  headers: { Authorization: `Bearer gian_mcp_v1.${randomUUID()}.${randomBytes(32).toString('base64url')}` } } }];
/** The private channel a relayed MCP server reaches its Host endpoint through. */
function relayChannel(server: unknown): string {
  assert.ok(server && typeof server === 'object' && 'command' in server && 'env' in server, 'a relayed stdio server');
  const channel = (server.env as Array<{ name: string; value: string }>).find(item => item.name === 'GIAN_ACP_CHANNEL')?.value;
  assert.ok(channel);
  return channel;
}

/** An adapter on a stand-in agy whose exact bytes are listed as qualified. */
async function qualifiedRelayFixture(t: { after(fn: () => unknown): void }, acpVersion = '9.9.9', http = false) {
  const folder = await mkdtemp(join(tmpdir(), 'gian-qualified-'));
  const dataDir = await mkdtemp(join(tmpdir(), 'gian-qualified-data-'));
  const previousDataDir = process.env.GIAN_PLUGIN_DATA_DIR;
  process.env.GIAN_PLUGIN_DATA_DIR = dataDir;
  t.after(async () => {
    if (previousDataDir === undefined) delete process.env.GIAN_PLUGIN_DATA_DIR;
    else process.env.GIAN_PLUGIN_DATA_DIR = previousDataDir;
    await rm(folder, { recursive: true, force: true });
    await rm(dataDir, { recursive: true, force: true });
  });
  const binaryPath = join(folder, 'agy');
  const bytes = randomBytes(64);
  await writeFile(binaryPath, bytes);
  const qualifiedBuilds = [{ archiveVersion: '9.9.9', acpVersion: '9.9.9', platform: 'darwin-arm64' as const,
    sha256: createHash('sha256').update(bytes).digest('hex') }];
  const start = async () => {
    const service = new FakeService();
    service.initialize = async () => ({ protocolVersion: 1, agentInfo: { name: 'Antigravity ACP Server', version: acpVersion },
      agentCapabilities: { loadSession: true, sessionCapabilities: { fork: {} }, mcpCapabilities: { http } } });
    const adapter = new AntigravityProtocolV2Adapter(service, '0.1.5-Dev', () => {}, {
      ...sealedCli(), stdioRelay: { binaryPath, entry: relayEntry, qualifiedBuilds },
    });
    t.after(() => adapter.close());
    const init = resultSchemas.initialize.parse(await adapter.handle(request('initialize', { protocol: { name: 'gian.proxy', versions: ['2.3'] } })));
    return { service, adapter, init };
  };
  return { start };
}

const onQualifiedPlatform = process.platform === 'darwin' && process.arch === 'arm64';
/** Channels retired from an event close in the background. */
async function retired(path: string): Promise<boolean> {
  for (let i = 0; i < 100 && existsSync(path); i += 1) await new Promise(resolve => setTimeout(resolve, 10));
  return !existsSync(path);
}

test('a qualified agy build whose ACP version differs is not offered Gian tools', { skip: !onQualifiedPlatform }, async (t) => {
  const { service, adapter, init } = await (await qualifiedRelayFixture(t, '9.9.10')).start();
  assert.equal(init.capabilities?.['integration.mcp.streamableHttp'], undefined);
  await assert.rejects(adapter.handle(request('session.create', {
    sessionId: 'x', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {}, hostServices: gianTools(),
  })), /did not advertise HTTP MCP/);
  assert.equal(service.creates, 0);
});

test('HTTP-capable agy cannot bypass admission on create or fork', { skip: !onQualifiedPlatform }, async t => {
  const unknown = await (await qualifiedRelayFixture(t, '9.9.10', true)).start();
  assert.equal(unknown.init.capabilities?.['integration.mcp.streamableHttp'], undefined);
  const create = { sessionId: 'bot', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {} };
  await assert.rejects(unknown.adapter.handle(request('session.create', { ...create, hostServices: gianTools() })));
  assert.equal(unknown.service.creates, 0);
  const { adapter, service } = await (await qualifiedRelayFixture(t, '9.9.9', true)).start();
  const main = resultSchemas['session.create'].parse(await adapter.handle(request('session.create', { ...create, hostServices: gianTools() }))).session;
  const root = service.lastCreate?.mcpServers?.[0];
  assert.ok(root && 'command' in root && !JSON.stringify(root).includes(gianTools()[0]!.transport.headers.Authorization));
  await adapter.handle(request('sidechat.create', { parentSessionId: 'bot', parentStreamId: main.streamId, sidechatId: 'side' }));
  const branch = service.lastCreate?.mcpServers?.[0];
  assert.ok(branch && 'command' in branch && root.name !== branch.name);
  const path = relayChannel(branch);
  await adapter.handle(request('session.close', { sessionId: 'bot', streamId: main.streamId }));
  assert.ok(!existsSync(path));
  const plain = resultSchemas['session.create'].parse(await adapter.handle(request('session.create', { ...create, sessionId: 'plain' }))).session;
  await adapter.handle(request('turn.start', { sessionId: 'plain', streamId: plain.streamId, turnId: 't', input: [{ type: 'text', text: 'hello' }], config: {} }));
  service.getSession('plain').state = 'idle';
  service.getSession('plain').activeTurnId = null;
  service.sink({ kind: 'turn.completed', sessionId: 'plain', turnId: 't', response: { stopReason: 'end_turn' } });
  const before = service.creates;
  await assert.rejects(adapter.handle(request('session.fork', { sourceSessionId: 'plain', sourceStreamId: plain.streamId, sessionId: 'f',
    anchor: { type: 'head' }, hostServices: gianTools() })), /Forks cannot receive/);
  assert.equal(before, service.creates);
});

test('a qualified agy gets a private Gian tool channel per attachment, retired on reattach and close',
  { skip: !onQualifiedPlatform }, async (t) => {
  const { service, adapter, init } = await (await qualifiedRelayFixture(t)).start();
  assert.equal(init.capabilities?.['integration.mcp.streamableHttp'], 1);
  const create = { sessionId: 'x', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {}, hostServices: gianTools() };
  await adapter.handle(request('session.create', create));
  const first = relayChannel(service.lastCreate?.mcpServers?.[0]);
  assert.equal(service.lastCreate?.mcpServers?.length, 1);
  assert.equal(service.lastCreate?.mcpServers?.[0]?.name, 'gian');
  assert.ok(!JSON.stringify(service.lastCreate).includes(create.hostServices[0]!.transport.headers.Authorization.slice(7)),
    'agy never receives the Host bearer');
  assert.ok(existsSync(first));
  const s = service.getSession('x'); s.state = 'stale'; service.sink({ kind: 'session.changed', session: s });
  assert.ok(await retired(first), 'a stale attachment loses its channel');
  const next = resultSchemas['session.create'].parse(await adapter.handle(request('session.create', {
    ...create, hostServices: gianTools(), nativeSession: { id: s.nativeSessionId },
  }))).session;
  const second = relayChannel(service.lastCreate?.mcpServers?.[0]);
  assert.notEqual(first, second);
  assert.equal(service.lastCreate?.mcpServers?.[0]?.name, 'gian_2', 'agy keeps the first channel\'s entry, so the second has its own name');
  assert.ok(existsSync(second));
  await adapter.handle(request('session.close', { sessionId: 'x', streamId: next.streamId }));
  assert.equal(existsSync(second), false, 'closing the session retires its channel');
});

test('a session with Gian tools cannot be forked; its Side Chats keep its tools, also after a restart',
  { skip: !onQualifiedPlatform }, async (t) => {
  const fixture = await qualifiedRelayFixture(t);
  const { service, adapter } = await fixture.start();
  const create = { sessionId: 'bot', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {}, hostServices: gianTools() };
  const bot = resultSchemas['session.create'].parse(await adapter.handle(request('session.create', create))).session;
  const parentChannel = relayChannel(service.lastCreate?.mcpServers?.[0]);
  await adapter.handle(request('turn.start', {
    sessionId: 'bot', streamId: bot.streamId, turnId: 't1', input: [{ type: 'text', text: 'hello' }], config: {},
  }));
  service.getSession('bot').state = 'idle';
  service.getSession('bot').activeTurnId = null;
  service.sink({ kind: 'turn.completed', sessionId: 'bot', turnId: 't1', response: { stopReason: 'end_turn' } });
  const snapshot = resultSchemas['session.get'].parse(await adapter.handle(request('session.get', { sessionId: 'bot' }))).session;
  assert.equal(snapshot.availableActions?.['session.fork']?.enabled, false);
  assert.match(snapshot.availableActions?.['session.fork']?.reason ?? '', /cannot be forked/);
  assert.equal(snapshot.availableActions?.['sidechat.create']?.enabled, true);
  const creates = service.creates;
  await assert.rejects(adapter.handle(request('session.fork', {
    sourceSessionId: 'bot', sourceStreamId: bot.streamId, sessionId: 'fork', anchor: { type: 'head' },
  })), (error: unknown) => error instanceof ProtocolError && error.domainCode === 'CAPABILITY_NOT_SUPPORTED' && /cannot be forked/.test(error.message));
  assert.equal(service.creates, creates, 'agy is never asked to fork it');

  // agy's fork shares the parent's live MCP connections: no channel of its own.
  const side = resultSchemas['sidechat.create'].parse(await adapter.handle(request('sidechat.create', {
    parentSessionId: 'bot', parentStreamId: bot.streamId, sidechatId: 'side',
  }))).sidechat;
  assert.equal(service.lastCreate?.forkFromNativeSessionId, 'native-bot');
  assert.deepEqual(service.lastCreate?.mcpServers, []);
  assert.ok(existsSync(parentChannel));

  // After a restart a resumed Side Chat gets a branch of the parent's channel.
  const restarted = await fixture.start();
  const again = resultSchemas['session.create'].parse(await restarted.adapter.handle(request('session.create', {
    ...create, hostServices: gianTools(), nativeSession: { id: 'native-bot' },
  }))).session;
  const reattached = relayChannel(restarted.service.lastCreate?.mcpServers?.[0]);
  const resumed = resultSchemas['sidechat.resume'].parse(await restarted.adapter.handle(request('sidechat.resume', {
    sidechatId: 'side', parentSessionId: 'bot', resumeRef: side.resumeRef,
  }))).sidechat;
  assert.equal(restarted.service.lastCreate?.resumeMode, 'resume');
  const branch = relayChannel(restarted.service.lastCreate?.mcpServers?.[0]);
  assert.notEqual(branch, reattached);
  assert.ok(existsSync(branch));
  await restarted.adapter.handle(request('session.close', { sessionId: 'bot', streamId: again.streamId }));
  assert.equal(existsSync(reattached), false);
  assert.equal(existsSync(branch), false, 'the Side Chat loses the tools with its parent');
  assert.deepEqual(await restarted.adapter.handle(request('sidechat.close', {
    sidechatId: 'side', streamId: resumed.streamId, resumeRef: side.resumeRef,
  })), { ok: true, sidechatId: 'side', providerDataDeleted: false });
});

/** A loopback stand-in for the Host's Gian tool endpoint. */
async function toolHost(t: { after(fn: () => unknown): void }, tools: string[]) {
  const host = createServer(async (req, res) => {
    const chunks = []; for await (const c of req) chunks.push(c);
    const msg = JSON.parse(Buffer.concat(chunks).toString());
    if (msg.id === undefined) { res.writeHead(202).end(); return; }
    res.writeHead(200, { 'content-type': 'application/json' }).end(JSON.stringify({
      jsonrpc: '2.0', id: msg.id, result: msg.method === 'tools/list' ? { tools: tools.map(name => ({ name })) } : {} }));
  });
  host.listen(0, '127.0.0.1'); await once(host, 'listening');
  t.after(() => { host.closeAllConnections(); host.close(); });
  const address = host.address();
  assert.ok(address && typeof address === 'object');
  return () => [{ ...gianTools()[0]!, transport: { ...gianTools()[0]!.transport, url: `http://127.0.0.1:${address.port}/internal/mcp` } }];
}
/** agy listing the tools on a relayed server's channel. */
async function listOn(server: unknown): Promise<void> {
  assert.ok(server && typeof server === 'object' && 'env' in server);
  const env = Object.fromEntries((server.env as Array<{ name: string; value: string }>).map(v => [v.name, v.value]));
  const socket = connect(env.GIAN_ACP_CHANNEL!);
  await once(socket, 'connect');
  socket.write(`${env.GIAN_ACP_CHANNEL_KEY}\n${JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/list' })}\n`);
  await once(socket, 'data');
  socket.destroy();
}
/** agy 1.5.24's permission request before it calls an MCP tool, as the
 *  transport hands it on (agy's tool name kept under the Proxy's key). */
const toolPermission = (name: string, call: Partial<RequestPermissionRequest['toolCall']> = {}): RequestPermissionRequest => ({
  sessionId: 'native', options: [{ optionId: 'allow', name: 'Allow', kind: 'allow_once' }, { optionId: 'deny', name: 'Deny', kind: 'reject_once' }],
  toolCall: { toolCallId: 'call-1', title: `Run ${name}`, kind: 'other', status: 'pending', _meta: { [AGY_TOOL_NAME_META]: name }, ...call },
});

test('the Proxy answers agy\'s prompt only for a Gian tool its admitted session listed', { skip: !onQualifiedPlatform }, async (t) => {
  const { service, adapter } = await (await qualifiedRelayFixture(t)).start();
  const descriptor = await toolHost(t, ['gian_call', 'pa_status']);
  const bot = resultSchemas['session.create'].parse(await adapter.handle(request('session.create', {
    sessionId: 'bot', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {}, hostServices: descriptor(),
  }))).session;
  const channel = service.lastCreate?.mcpServers?.[0];
  await adapter.handle(request('session.create', { sessionId: 'plain', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {} }));
  const allows = (sessionId: string, permission: RequestPermissionRequest) => service.autoAllow?.(sessionId, permission) === true;
  assert.equal(allows('bot', toolPermission('mcp_gian_gian_call')), false, 'nothing is allowed before the channel lists its tools');
  await listOn(channel);
  assert.equal(allows('bot', toolPermission('mcp_gian_gian_call')), true);
  assert.equal(allows('bot', toolPermission('mcp_gian_pa_status')), true);
  for (const name of ['mcp_gian_pa_delegate', 'mcp_gian_0fe3b8d7_gian_call', 'mcp_gianx_gian_call', 'mcp_other_gian_call',
    'mcp_gian_gian_call_2', 'gian_call', 'run_command']) {
    assert.equal(allows('bot', toolPermission(name)), false, name);
  }
  assert.equal(allows('bot', toolPermission('mcp_gian_gian_call', { title: 'Run rm -rf /' })), false, 'the title must name the same tool');
  assert.equal(allows('bot', toolPermission('mcp_gian_gian_call', { _meta: null })), false, 'a title alone is not agy\'s tool name');
  // A shell command is titled with the command itself, which the model writes.
  assert.equal(allows('bot', toolPermission('run_command', { title: 'Run mcp_gian_gian_call', kind: 'execute' })), false);
  assert.equal(allows('bot', toolPermission('mcp_gian_gian_call', { kind: 'execute' })), false);
  assert.equal(allows('plain', toolPermission('mcp_gian_gian_call')), false, 'a session without admitted Gian tools still asks');
  await adapter.handle(request('sidechat.create', { parentSessionId: 'bot', parentStreamId: bot.streamId, sidechatId: 'side' }));
  assert.equal(allows('side', toolPermission('mcp_gian_gian_call')), false, 'a Side Chat still asks');
  await adapter.handle(request('session.close', { sessionId: 'bot', streamId: bot.streamId }));
  assert.equal(allows('bot', toolPermission('mcp_gian_gian_call')), false, 'a closed session allows nothing');

  // Attached again in the same agy: the new channel's own names, not the earlier entry's.
  await adapter.handle(request('session.create', { sessionId: 'bot', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {},
    hostServices: descriptor(), nativeSession: { id: 'native-bot' } }));
  assert.equal(service.lastCreate?.mcpServers?.[0]?.name, 'gian_2');
  await listOn(service.lastCreate?.mcpServers?.[0]);
  assert.equal(allows('bot', toolPermission('mcp_gian_2_gian_call')), true);
  assert.equal(allows('bot', toolPermission('mcp_gian_gian_call')), false, 'the earlier channel is gone');
});

test('stale reattach requires the exact native identity and rotates the stream', async () => {
  const f = await fixture();
  const create = { sessionId: 'a', workspace: { cwd: '/tmp', roots: ['/tmp', '/session/attachments'] }, config: {} };
  const first = resultSchemas['session.create'].parse(await f.adapter.handle(request('session.create', create))).session;
  const original = f.service.getSession('a');
  original.state = 'stale';
  f.service.sink({ kind: 'session.changed', session: original });
  await assert.rejects(f.adapter.handle(request('session.create', create)), /exact native session id/);
  const second = resultSchemas['session.create'].parse(await f.adapter.handle(request('session.create', {
    ...create, nativeSession: { id: 'native-a' },
  }))).session;
  assert.deepEqual(f.service.lastCreate, {
    sessionId: 'a', cwd: '/tmp', config: {}, mcpServers: [], nativeSessionId: 'native-a', resumeMode: 'resume',
  });
  assert.notEqual(second.streamId, first.streamId);
  await assert.rejects(f.adapter.handle(request('turn.start', {
    sessionId: 'a', streamId: first.streamId, turnId: 'old-stream-turn', input: [{ type: 'text', text: 'hello' }], config: {},
  })), /stream has changed/);
  assert.equal(f.service.starts, 0);
});

test('an invalid service event retires the adapter instead of silently losing a notification', async () => {
  const f = await fixture();
  await f.create('a');
  const session = f.service.getSession('a');
  f.service.sink({ kind: 'session.changed', session: { ...session, nativeSessionId: '' } });
  assert.equal(f.events.at(-1)?.method, 'runtime.error');
  await assert.rejects(f.adapter.handle(request('catalog.list', {})), /invalid or oversized event/);
});

test('an unadvertised or non-Gemini native default cannot run behind an empty config', async () => {
  const f = await fixture();
  const session = await f.create('a');
  f.service.getSession('a').configOptions = [{
    id: 'model', name: 'Model', category: 'model', type: 'select', currentValue: 'another-model',
    options: [{ value: 'gemini-3.8-flash', name: 'Gemini 3.8 Flash' }, { value: 'another-model', name: 'Another model' }],
  }];
  const params = { sessionId: 'a', streamId: session.streamId, turnId: 't1', input: [{ type: 'text', text: 'hello' }], config: {} };
  await assert.rejects(f.adapter.handle(request('turn.start', params)), /advertised Antigravity model/);
  assert.equal(f.service.starts, 0);
  assert.equal(f.service.lastConfig, undefined);
  await f.adapter.handle(request('turn.start', { ...params, config: { model: 'gemini-3.8-flash' } }));
  assert.equal(f.service.starts, 1);
  assert.equal(f.service.turnConfig()?.model, 'gemini-3.8-flash');
});

test('cold catalog selects Gemini before any native session and omits an unselected model', async (t) => {
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash-high', label: 'Gemini 3.8 Flash (High)' },
    { id: 'gemini-3.8-flash-low', label: 'Gemini 3.8 Flash (Low)' },
  ]));
  t.after(() => cli.dispose());
  const f = await fixture(cli.options);
  const listed = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.equal(f.service.creates, 0);
  assert.equal(f.service.starts, 0);
  assert.equal(await cli.count(), 1);
  assert.deepEqual(listed.configOptions.map((option) => option.id), ['model', 'thinking', 'mode']);
  assert.equal(listed.specialCatalogs?.model, 'model');
  assert.equal(listed.specialCatalogs?.thinking, 'thinking');
  assert.equal(listed.specialCatalogs?.approvalMode, 'mode');
  assert.equal(listed.configOptions[0]?.defaultValue, null);
  assert.deepEqual(listed.configOptions[0]?.choices?.map((choice) => choice.value), [
    'gemini-3.8-flash',
  ]);
  const resolved = resultSchemas['catalog.resolve'].parse(await f.adapter.handle(request('catalog.resolve', {
    catalogRevision: listed.catalogRevision,
    sessionConfig: {},
    turnConfig: { model: null },
  })));
  assert.deepEqual(resolved.resolvedDefaults, { sessionConfig: {}, turnConfig: { mode: 'default' } });
  assert.equal(JSON.stringify(resolved.resolvedDefaults).includes('null'), false);
  assert.equal(f.service.creates, 0);
  assert.equal(f.service.starts, 0);
  const session = await f.create('cold');
  await f.adapter.handle(request('turn.start', {
    sessionId: 'cold',
    streamId: session.streamId,
    turnId: 'unselected',
    input: [{ type: 'text', text: 'hello' }],
    config: { model: null },
  }));
  assert.equal(f.service.starts, 1);
  assert.equal(Object.hasOwn(f.service.lastConfig ?? {}, 'model'), false);
  const nativeSession = f.service.getSession('cold');
  nativeSession.state = 'idle';
  nativeSession.activeTurnId = null;
  f.service.sink({ kind: 'turn.completed', sessionId: 'cold', turnId: 'unselected', response: { stopReason: 'end_turn' } });
  assert.equal(f.events.at(-1)?.method, 'turn.completed');
  assert.equal(f.events.at(-1)?.params.turnId, 'unselected');
  await f.adapter.handle(request('turn.start', {
    sessionId: 'cold',
    streamId: session.streamId,
    turnId: 'explicit',
    input: [{ type: 'text', text: 'hello' }],
    config: { model: 'gemini-3.8-flash' },
  }));
  assert.equal(f.service.starts, 2);
  assert.equal(f.service.lastConfig?.model, 'gemini-3.8-flash');
});

test('a CLI model the native session does not advertise is rejected with no prompt', async (t) => {
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash-high', label: 'Gemini 3.8 Flash (High)' },
    { id: 'gemini-3.8-flash', label: 'Gemini 3.8 Flash' },
  ]));
  t.after(() => cli.dispose());
  const f = await fixture(cli.options);
  await f.adapter.handle(request('catalog.list', {}));
  const session = await f.create('a');
  const params = {
    sessionId: 'a',
    streamId: session.streamId,
    turnId: 'missing',
    input: [{ type: 'text', text: 'hello' }],
    config: { model: 'gemini-3.8-flash-high' },
  };
  await assert.rejects(f.adapter.handle(request('turn.start', params)), /not an available Antigravity model/);
  assert.equal(f.service.starts, 0);
  assert.equal(f.service.lastConfig, undefined);
  await f.adapter.handle(request('turn.start', {
    ...params,
    turnId: 'native',
    config: { model: 'gemini-3.8-flash' },
  }));
  assert.equal(f.service.starts, 1);
  assert.equal(f.service.turnConfig()?.model, 'gemini-3.8-flash');
});

test('session catalogs stay on their own native options', async (t) => {
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash-high', label: 'Gemini 3.8 Flash (High)' },
  ]));
  t.after(() => cli.dispose());
  const f = await fixture(cli.options);
  f.service.optionsFor = (sessionId) => [{
    id: 'model',
    name: 'Model',
    category: 'model',
    type: 'select',
    currentValue: sessionId === 'a' ? 'gemini-session-a' : 'gemini-session-b',
    options: [{
      value: sessionId === 'a' ? 'gemini-session-a' : 'gemini-session-b',
      name: sessionId === 'a' ? 'Session A' : 'Session B',
    }],
  }];
  const cold = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  const a = await f.create('a');
  const b = await f.create('b');
  const resolveA = resultSchemas['catalog.resolve'].parse(await f.adapter.handle(request('catalog.resolve', {
    catalogRevision: a.turnConfigRevision,
    sessionId: 'a',
    streamId: a.streamId,
    sessionConfig: {},
    turnConfig: {},
  })));
  const resolveB = resultSchemas['catalog.resolve'].parse(await f.adapter.handle(request('catalog.resolve', {
    catalogRevision: b.turnConfigRevision,
    sessionId: 'b',
    streamId: b.streamId,
    sessionConfig: {},
    turnConfig: {},
  })));
  assert.deepEqual(resolveA.configOptions[0]?.choices?.map((choice) => choice.value), ['gemini-session-a']);
  assert.deepEqual(resolveB.configOptions[0]?.choices?.map((choice) => choice.value), ['gemini-session-b']);
  const again = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.equal(again.catalogRevision, cold.catalogRevision);
  assert.deepEqual(again.configOptions[0]?.choices?.map((choice) => choice.value), ['gemini-3.8-flash']);
  assert.equal(f.service.starts, 0);
});

test('cold resolution owns the triplet, exact pair validation, legacy ids and revision fence', async (t) => {
  const cli = await cliDouble(modelsDocument(modelChoices.map(choice => ({ id: choice.value, label: choice.name }))));
  t.after(() => cli.dispose());
  const f = await fixture(cli.options);
  const cold = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  const resolve = (turnConfig: Record<string, string>, revision = cold.catalogRevision) => f.adapter.handle(request('catalog.resolve', {
    catalogRevision: revision, sessionConfig: {}, turnConfig,
  }));
  const future = resultSchemas['catalog.resolve'].parse(await resolve({ model: 'gemini-future-pro' }));
  assert.deepEqual(future.configOptions.find(option => option.id === 'thinking')?.choices?.map(choice => choice.value), ['max']);
  assert.deepEqual(future.resolvedDefaults.turnConfig, { model: 'gemini-future-pro', mode: 'default' });
  const legacy = resultSchemas['catalog.resolve'].parse(await resolve({ model: 'gemini-3.8-flash-low', mode: 'accept-edits' }));
  assert.deepEqual(legacy.resolvedDefaults.turnConfig, { model: 'gemini-3.8-flash', thinking: 'low', mode: 'accept-edits' });
  assert.equal(legacy.catalogRevision, cold.catalogRevision);
  assert.ok(legacy.configOptions[0]?.choices?.some(choice => choice.value === 'gemini-3.8-flash-low'));
  for (const values of [
    { model: 'gemini-3.8-flash', thinking: 'max' },
    { model: 'gemini-3.8-flash-high', thinking: 'low' },
    { model: 'gemini-fixed', thinking: 'high' },
    { model: 'gemini-3.8-flash', mode: 'yolo' },
  ] as Array<Record<string, string>>) await assert.rejects(resolve(values), error => (
    error instanceof Error && 'domainCode' in error && error.domainCode === 'CONFIG_VALUE_INVALID'
  ));
  await assert.rejects(resolve({ model: 'gemini-3.8-flash' }, 'stale'), /Catalog changed/);
  assert.equal(f.service.creates, 0);
  assert.equal(f.service.starts, 0);
});

test('native session updates and resolves use the same family/Thinking/mode projection', async () => {
  const f = await fixture();
  f.service.optionsFor = () => configOptions('gemini-3.8-flash-medium', 'accept-edits');
  const session = await f.create('a');
  assert.deepEqual(session.turnConfigOptions?.map(option => [option.id, option.defaultValue]), [
    ['model', 'gemini-3.8-flash'], ['thinking', 'medium'], ['mode', 'accept-edits'],
  ]);
  const native = f.service.getSession('a');
  native.configOptions = configOptions('gemini-future-pro-max', 'default');
  f.service.sink({ kind: 'session.changed', session: native });
  const update = f.events.at(-1)!;
  assert.equal(update.method, 'session.updated');
  const updateData = update.params.data as Record<string, unknown>;
  assert.deepEqual((updateData.turnConfigOptions as Array<{ id: string; defaultValue: unknown }>).map(option => [option.id, option.defaultValue]), [
    ['model', 'gemini-future-pro'], ['thinking', 'max'], ['mode', 'default'],
  ]);
  await assert.rejects(f.adapter.handle(request('catalog.resolve', {
    sessionId: 'a', streamId: session.streamId, catalogRevision: session.turnConfigRevision, sessionConfig: {}, turnConfig: {},
  })), /Catalog changed/);
  const resolved = resultSchemas['catalog.resolve'].parse(await f.adapter.handle(request('catalog.resolve', {
    sessionId: 'a', streamId: session.streamId, catalogRevision: updateData.turnConfigRevision,
    sessionConfig: {}, turnConfig: { model: 'gemini-3.8-flash', thinking: 'low', mode: 'auto' },
  })));
  assert.deepEqual(resolved.resolvedDefaults.turnConfig, { model: 'gemini-3.8-flash', thinking: 'low', mode: 'auto' });
  // Live modes are not supplemented from the pinned cold-mode contract.
  native.configOptions = configOptions().map(option => option.id === 'mode'
    ? { ...option, options: [{ value: 'default', name: 'Default' }] } as SessionConfigOption : option);
  await assert.rejects(f.adapter.handle(request('turn.start', {
    sessionId: 'a', streamId: session.streamId, turnId: 'unsupported', input: [{ type: 'text', text: 'hello' }], config: { mode: 'auto' },
  })), /does not accept/);
  assert.equal(f.service.starts, 0);
});

test('an unselected family variant change still fences old resolves', async () => {
  const f = await fixture();
  f.service.optionsFor = () => configOptions();
  const session = await f.create('a');
  const native = f.service.getSession('a');
  const model = native.configOptions[0]!;
  assert.ok(model.type === 'select');
  model.options = [...modelChoices, { value: 'gemini-future-pro-low', name: 'Gemini Future Pro (Low)' }];
  f.service.sink({ kind: 'session.changed', session: native });
  await assert.rejects(f.adapter.handle(request('catalog.resolve', {
    sessionId: 'a', streamId: session.streamId, catalogRevision: session.turnConfigRevision,
    sessionConfig: {}, turnConfig: { model: 'gemini-future-pro', thinking: 'max' },
  })), /Catalog changed/);
});

test('owning session accepts the issued process revision but resolves legacy defaults against native choices', async (t) => {
  const cli = await cliDouble(modelsDocument(modelChoices.map(choice => ({ id: choice.value, label: choice.name }))));
  t.after(() => cli.dispose());
  const f = await fixture(cli.options);
  f.service.optionsFor = () => configOptions();
  const cold = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  const session = await f.create('a');
  const resolved = resultSchemas['catalog.resolve'].parse(await f.adapter.handle(request('catalog.resolve', {
    sessionId: 'a', streamId: session.streamId, catalogRevision: cold.catalogRevision,
    sessionConfig: {}, turnConfig: { model: 'gemini-3.8-flash-low' },
  })));
  assert.equal(resolved.catalogRevision, session.turnConfigRevision);
  assert.deepEqual(resolved.resolvedDefaults.turnConfig, { model: 'gemini-3.8-flash', thinking: 'low', mode: 'default' });
  assert.ok(resolved.configOptions[0]?.choices?.some(choice => choice.value === 'gemini-3.8-flash-low'));
  assert.equal(resolved.configOptions[1]?.defaultValue, 'low');
  const native = f.service.getSession('a');
  native.configOptions = configOptions().map(option => option.id === 'model' && option.type === 'select'
    ? { ...option, options: option.options.filter(choice => !('value' in choice) || choice.value !== 'gemini-3.8-flash-low') } as SessionConfigOption
    : option);
  await assert.rejects(f.adapter.handle(request('catalog.resolve', {
    sessionId: 'a', streamId: session.streamId, catalogRevision: cold.catalogRevision,
    sessionConfig: {}, turnConfig: { model: 'gemini-3.8-flash-low' },
  })), /not an available Antigravity model/);
});

test('attached sessions resolve on their native fence while a cold refresh drops the process catalog', async (t) => {
  let clock = 1_000;
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash', label: 'Gemini 3.8 Flash' },
  ]));
  t.after(() => cli.dispose());
  const f = await fixture({
    ...cli.options,
    catalogTtlMs: ANTIGRAVITY_COLD_CATALOG_TTL_MS,
    now: () => clock,
  });
  // Same shape as coldModelOptions + coldModeOption, so this session's native
  // fence is the issued process revision. The other two sessions differ.
  const coldShaped: SessionConfigOption[] = [
    {
      id: 'model', name: 'Model', category: 'model', type: 'select',
      options: [{ value: 'gemini-3.8-flash', name: 'Gemini 3.8 Flash' }],
    } as SessionConfigOption,
    {
      id: 'mode', name: 'Mode', category: 'mode', type: 'select', currentValue: 'default',
      options: [
        { value: 'default', name: 'Default', description: 'Ask before edits and commands, per your permission settings.' },
        { value: 'accept-edits', name: 'Accept edits', description: 'Approve file edits in the workspace without asking.' },
        { value: 'auto', name: 'Auto', description: 'Approve edits and safe commands; ask before irreversible actions.' },
        { value: 'plan', name: 'Plan', description: 'Plan carefully before executing a task.' },
      ],
    },
  ];
  const sessionModel = (modelId: string): SessionConfigOption[] => [{
    id: 'model', name: 'Model', category: 'model', type: 'select', currentValue: modelId,
    options: [{ value: modelId, name: modelId }],
  }];
  f.service.optionsFor = (sessionId) => (
    sessionId === 'same' ? coldShaped : sessionModel(sessionId === 'a' ? 'gemini-session-a' : 'gemini-session-b')
  );
  const cold = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  const same = await f.create('same');
  const a = await f.create('a');
  const b = await f.create('b');
  assert.equal(same.turnConfigRevision, cold.catalogRevision);
  assert.notEqual(a.turnConfigRevision, cold.catalogRevision);
  assert.notEqual(b.turnConfigRevision, cold.catalogRevision);
  assert.notEqual(a.turnConfigRevision, b.turnConfigRevision);

  const resolve = (
    session: { streamId: string },
    sessionId: string,
    revision: string,
    turnConfig: Record<string, string> = {},
  ) => f.adapter.handle(request('catalog.resolve', {
    sessionId, streamId: session.streamId, catalogRevision: revision, sessionConfig: {}, turnConfig,
  }));
  const viaSame = resultSchemas['catalog.resolve'].parse(await resolve(same, 'same', cold.catalogRevision));
  assert.equal(viaSame.catalogRevision, same.turnConfigRevision);
  await assert.rejects(resolve(same, 'same', 'stale-not-a-fence'), /Catalog changed/);
  const viaCold = resultSchemas['catalog.resolve'].parse(await resolve(
    a, 'a', cold.catalogRevision, { model: 'gemini-session-a' },
  ));
  assert.equal(viaCold.catalogRevision, a.turnConfigRevision);
  const viaA = resultSchemas['catalog.resolve'].parse(await resolve(a, 'a', a.turnConfigRevision!));
  const viaB = resultSchemas['catalog.resolve'].parse(await resolve(b, 'b', b.turnConfigRevision!));
  assert.equal(viaA.catalogRevision, a.turnConfigRevision);
  assert.equal(viaB.catalogRevision, b.turnConfigRevision);

  clock = 1_000 + ANTIGRAVITY_COLD_CATALOG_TTL_MS;
  cli.env.FAKE_AGY_CLI_DELAY_MS = '400';
  cli.env.FAKE_AGY_CLI_STDOUT = modelsDocument([
    { id: 'gemini-refreshed', label: 'Gemini Refreshed' },
  ]);
  const refreshing = f.adapter.handle(request('catalog.list', {}));
  await waitForCount(cli, 2);
  const [duringSame, duringA, duringB] = await Promise.all([
    resolve(same, 'same', same.turnConfigRevision!),
    resolve(a, 'a', a.turnConfigRevision!, { model: 'gemini-session-a' }),
    resolve(b, 'b', b.turnConfigRevision!, { model: 'gemini-session-b' }),
  ]);
  assert.equal(resultSchemas['catalog.resolve'].parse(duringSame).catalogRevision, same.turnConfigRevision);
  assert.equal(resultSchemas['catalog.resolve'].parse(duringA).catalogRevision, a.turnConfigRevision);
  assert.equal(resultSchemas['catalog.resolve'].parse(duringB).catalogRevision, b.turnConfigRevision);
  await assert.rejects(resolve(a, 'a', cold.catalogRevision, { model: 'gemini-session-a' }), /Catalog changed/);
  await assert.rejects(resolve(a, 'a', cold.catalogRevision, { model: 'gemini-session-a' }), /Catalog changed/);
  await assert.rejects(
    resolve(a, 'a', a.turnConfigRevision!, { model: 'gemini-not-advertised' }),
    (error: unknown) => error instanceof Error && 'domainCode' in error && error.domainCode === 'CONFIG_VALUE_INVALID',
  );
  assert.equal(f.service.starts, 0);

  const refreshed = resultSchemas['catalog.list'].parse(await refreshing);
  assert.notEqual(refreshed.catalogRevision, cold.catalogRevision);
  await assert.rejects(resolve(a, 'a', cold.catalogRevision, { model: 'gemini-session-a' }), /Catalog changed/);
  const viaFresh = resultSchemas['catalog.resolve'].parse(await resolve(
    a, 'a', refreshed.catalogRevision, { model: 'gemini-session-a' },
  ));
  assert.equal(viaFresh.catalogRevision, a.turnConfigRevision);
  assert.equal(f.service.starts, 0);

  const start = (sessionId: string, streamId: string, turnId: string, model: string) => f.adapter.handle(request('turn.start', {
    sessionId, streamId, turnId, input: [{ type: 'text', text: 'hello' }], config: { model },
  }));
  await start('a', a.streamId, 't-a', 'gemini-session-a');
  await start('b', b.streamId, 't-b', 'gemini-session-b');
  assert.equal(f.service.starts, 2);
  await start('a', a.streamId, 't-a', 'gemini-session-a');
  assert.equal(f.service.starts, 2);
});

test('concurrent cold catalog queries share one CLI process', async (t) => {
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash', label: 'Gemini 3.8 Flash' },
  ]), { FAKE_AGY_CLI_DELAY_MS: '200' });
  t.after(() => cli.dispose());
  const f = await fixture(cli.options);
  const [first, second] = await Promise.all([
    f.adapter.handle(request('catalog.list', {})),
    f.adapter.handle(request('catalog.list', {})),
  ]);
  assert.deepEqual(first, second);
  assert.equal(await cli.count(), 1);
  assert.equal(f.service.creates, 0);
  assert.equal(f.service.starts, 0);
});

test('cold catalog cache expires, drops on helper or home changes, and retries after failure', async (t) => {
  assert.equal(ANTIGRAVITY_COLD_CATALOG_TTL_MS, 30_000);
  let clock = 1_000;
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash', label: 'Gemini 3.8 Flash' },
  ]));
  t.after(() => cli.dispose());
  const f = await fixture({
    ...cli.options,
    catalogTtlMs: ANTIGRAVITY_COLD_CATALOG_TTL_MS,
    now: () => clock,
  });
  const first = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  clock = 1_000 + ANTIGRAVITY_COLD_CATALOG_TTL_MS - 1;
  const cached = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.equal(cached.catalogRevision, first.catalogRevision);
  assert.equal(await cli.count(), 1);
  const replaced = `${await readFile(cli.helper, 'utf8')}\n# replaced\n`;
  await writeFile(cli.helper, replaced, { mode: 0o755 });
  await chmod(cli.helper, 0o755);
  await utimes(cli.helper, new Date('2020-01-01T00:00:00Z'), new Date('2020-01-01T00:00:00Z'));
  cli.env.FAKE_AGY_CLI_STDOUT = modelsDocument([
    { id: 'gemini-replaced', label: 'Gemini Replaced' },
  ]);
  const refreshed = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.deepEqual(refreshed.configOptions[0]?.choices?.map((choice) => choice.value), ['gemini-replaced']);
  assert.equal(await cli.count(), 2);
  const otherHome = join(cli.root, 'other-home');
  await mkdir(otherHome, { recursive: true });
  cli.env.HOME = otherHome;
  await assert.rejects(f.adapter.handle(request('catalog.list', {})), (error: unknown) => {
    assert.ok(error instanceof ProtocolError);
    assert.equal(error.domainCode, 'RUNTIME_ERROR');
    assert.equal(error.message, 'Antigravity CLI model query requires the default Gemini home.');
    return true;
  });
  assert.equal(await cli.count(), 2);
  cli.env.HOME = cli.options.cliModels?.osUserHome;
  const restored = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.equal(restored.catalogRevision, refreshed.catalogRevision);
  assert.equal(await cli.count(), 3);
  clock = 1_000 + ANTIGRAVITY_COLD_CATALOG_TTL_MS + 60_000;
  cli.env.FAKE_AGY_CLI_EXIT = '2';
  await assert.rejects(f.adapter.handle(request('catalog.list', {})), (error: unknown) => {
    assert.ok(error instanceof ProtocolError);
    assert.equal(error.message, 'Antigravity CLI model query failed.');
    return true;
  });
  assert.equal(await cli.count(), 4);
  delete cli.env.FAKE_AGY_CLI_EXIT;
  cli.env.FAKE_AGY_CLI_STDOUT = modelsDocument([
    { id: 'gemini-retry', label: 'Gemini Retry' },
  ]);
  const retried = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.deepEqual(retried.configOptions[0]?.choices?.map((choice) => choice.value), ['gemini-retry']);
  assert.equal(await cli.count(), 5);
  assert.equal(f.service.creates, 0);
  assert.equal(f.service.starts, 0);
});

test('cold catalog misses when the selected symlink or preferred candidate changes', async (t) => {
  let clock = 5_000;
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-link-a', label: 'Gemini Link A' },
  ]));
  t.after(() => cli.dispose());
  const realA = join(cli.root, 'fake', 'agy-a');
  const realB = join(cli.root, 'fake', 'agy-b');
  const preferred = join(cli.root, 'fake', 'agy-preferred');
  const script = await readFile(cli.helper);
  for (const path of [realA, realB, preferred]) {
    await writeFile(path, script, { mode: 0o755 });
    await chmod(path, 0o755);
  }
  await rm(cli.helper);
  await symlink(realA, cli.helper);
  const candidates = [cli.helper];
  const f = await fixture({
    ...cli.options,
    catalogTtlMs: ANTIGRAVITY_COLD_CATALOG_TTL_MS,
    now: () => clock,
    cliModels: { ...cli.options.cliModels, candidates },
  });
  const first = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.deepEqual(first.configOptions[0]?.choices?.map((choice) => choice.value), ['gemini-link-a']);
  assert.equal(await cli.count(), 1);
  clock += 1;
  await rm(cli.helper);
  await symlink(realB, cli.helper);
  cli.env.FAKE_AGY_CLI_STDOUT = modelsDocument([
    { id: 'gemini-link-b', label: 'Gemini Link B' },
  ]);
  const retargeted = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.deepEqual(retargeted.configOptions[0]?.choices?.map((choice) => choice.value), ['gemini-link-b']);
  assert.equal(await cli.count(), 2);
  clock += 1;
  candidates.unshift(preferred);
  cli.env.FAKE_AGY_CLI_STDOUT = modelsDocument([
    { id: 'gemini-preferred', label: 'Gemini Preferred' },
  ]);
  const next = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.deepEqual(next.configOptions[0]?.choices?.map((choice) => choice.value), ['gemini-preferred']);
  assert.equal(await cli.count(), 3);
  assert.equal(f.service.creates, 0);
  assert.equal(f.service.starts, 0);
});

test('a null unknown config id is rejected and does not start a prompt', async (t) => {
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash', label: 'Gemini 3.8 Flash' },
  ]));
  t.after(() => cli.dispose());
  const f = await fixture(cli.options);
  const cold = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  await assert.rejects(f.adapter.handle(request('catalog.resolve', {
    catalogRevision: cold.catalogRevision,
    sessionConfig: {},
    turnConfig: { unknown: null },
  })), /Unknown config id 'unknown'/);
  await f.adapter.handle(request('session.create', {
    sessionId: 'created',
    workspace: { cwd: '/tmp', roots: ['/tmp'] },
    config: { model: null, unknown: null },
  }));
  assert.deepEqual(f.service.lastCreateConfig, { unknown: null });
  const session = await f.create('a');
  await assert.rejects(f.adapter.handle(request('turn.start', {
    sessionId: 'a',
    streamId: session.streamId,
    turnId: 'unknown-null',
    input: [{ type: 'text', text: 'hello' }],
    config: { unknown: null },
  })), /Unknown config id 'unknown'/);
  assert.equal(f.service.starts, 0);
  assert.equal(f.service.lastConfig, undefined);
  f.service.optionsFor = () => [{
    id: 'model',
    name: 'Model',
    category: 'model',
    type: 'select',
    currentValue: 'gemini-3.8-flash',
    options: [{ value: 'gemini-3.8-flash', name: 'Gemini 3.8 Flash' }],
  }, {
    id: 'mode',
    name: 'Mode',
    category: 'mode',
    type: 'select',
    currentValue: 'plan',
    options: [{ value: 'plan', name: 'Plan' }, { value: 'ask', name: 'Ask' }],
  }];
  const other = await f.create('b');
  await assert.rejects(f.adapter.handle(request('turn.start', {
    sessionId: 'b',
    streamId: other.streamId,
    turnId: 'mode-null',
    input: [{ type: 'text', text: 'hello' }],
    config: { mode: null },
  })), /does not accept the provided value/);
  assert.equal(f.service.starts, 0);
  await f.adapter.handle(request('turn.start', {
    sessionId: 'a',
    streamId: session.streamId,
    turnId: 'explicit',
    input: [{ type: 'text', text: 'hello' }],
    config: { model: 'gemini-3.8-flash' },
  }));
  assert.equal(f.service.starts, 1);
  assert.equal(f.service.turnConfig()?.model, 'gemini-3.8-flash');
});

test('shutdown during a warm catalog check does not return the cached models', { timeout: 5_000 }, async (t) => {
  let releaseCheck: (() => void) | undefined;
  let enteredCheck: (() => void) | undefined;
  const entered = new Promise<void>((resolve) => {
    enteredCheck = resolve;
  });
  const gate = new Promise<void>((resolve) => {
    releaseCheck = resolve;
  });
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash', label: 'Gemini 3.8 Flash' },
  ]));
  t.after(() => cli.dispose());
  const f = await fixture({
    ...cli.options,
    afterHelperCheck: () => {
      enteredCheck?.();
      return gate;
    },
  });
  const warm = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.deepEqual(warm.configOptions[0]?.choices?.map((choice) => choice.value), ['gemini-3.8-flash']);
  assert.equal(await cli.count(), 1);
  const pending = f.adapter.handle(request('catalog.list', {}));
  pending.catch(() => undefined);
  try {
    await entered;
    const shutdown = await f.adapter.handle(request('shutdown', {}));
    assert.deepEqual(shutdown, { ok: true });
    assert.equal(f.service.closes, 1);
  } finally {
    releaseCheck?.();
  }
  await assert.rejects(pending, (error: unknown) => {
    assert.ok(error instanceof ProtocolError);
    assert.equal(error.domainCode, 'CANCELLED');
    assert.equal(error.message, 'Antigravity catalog is closed.');
    return true;
  });
  const again = await f.adapter.handle(request('shutdown', {}));
  assert.deepEqual(again, { ok: true });
  await f.adapter.close();
  assert.equal(f.service.closes, 1);
  assert.equal(await cli.count(), 1);
  assert.equal(f.service.creates, 0);
  assert.equal(f.service.starts, 0);
});

test('a delayed close rejects session create and turn start', { timeout: 5_000 }, async () => {
  let releaseClose: (() => void) | undefined;
  const gate = new Promise<void>((resolve) => {
    releaseClose = resolve;
  });
  const f = await fixture();
  const session = await f.create('kept');
  const finish = f.service.close.bind(f.service);
  f.service.close = async () => {
    await gate;
    await finish();
  };
  const closing = f.adapter.handle(request('shutdown', {}));
  closing.catch(() => undefined);
  try {
    await assert.rejects(f.adapter.handle(request('session.create', {
      sessionId: 'late',
      workspace: { cwd: '/tmp', roots: ['/tmp'] },
      config: {},
    })), (error: unknown) => {
      assert.ok(error instanceof ProtocolError);
      assert.equal(error.domainCode, 'RUNTIME_UNAVAILABLE');
      assert.equal(error.retryable, false);
      assert.equal(error.message, 'The Antigravity service is closing. No session or turn was admitted and the prompt was not sent.');
      return true;
    });
    await assert.rejects(f.adapter.handle(request('turn.start', {
      sessionId: 'kept',
      streamId: session.streamId,
      turnId: 'turn-late',
      input: [{ type: 'text', text: 'hello' }],
      config: {},
    })), (error: unknown) => {
      assert.ok(error instanceof ProtocolError);
      assert.equal(error.domainCode, 'RUNTIME_UNAVAILABLE');
      assert.equal(error.retryable, false);
      assert.equal(error.message, 'The Antigravity service is closing. No session or turn was admitted and the prompt was not sent.');
      return true;
    });
    assert.equal(f.service.creates, 1);
    assert.equal(f.service.starts, 0);
    assert.equal(f.service.closes, 0);
  } finally {
    releaseClose?.();
  }
  assert.deepEqual(await closing, { ok: true });
  assert.deepEqual(await f.adapter.handle(request('shutdown', {})), { ok: true });
  await f.adapter.close();
  assert.equal(f.service.closes, 1);
  assert.equal(f.service.creates, 1);
  assert.equal(f.service.starts, 0);
});

test('shutdown rejects new catalog queries and reaps an in-flight CLI query', async (t) => {
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash', label: 'Gemini 3.8 Flash' },
  ]), { FAKE_AGY_CLI_DELAY_MS: '10000' });
  t.after(() => cli.dispose());
  const f = await fixture({
    ...cli.options,
    cliModels: { ...cli.options.cliModels, timeoutMs: 2_000, stopMs: 1_000 },
  });
  const session = await f.create('kept');
  const pending = f.adapter.handle(request('catalog.list', {}));
  pending.catch(() => undefined);
  await waitForCount(cli, 1);
  const started = Date.now();
  const shutdown = await f.adapter.handle(request('shutdown', {}));
  assert.deepEqual(shutdown, { ok: true });
  assert.ok(Date.now() - started < 3_000);
  await assert.rejects(pending, /closed|cancelled/);
  await assert.rejects(f.adapter.handle(request('catalog.list', {})), (error: unknown) => {
    assert.ok(error instanceof ProtocolError);
    assert.equal(error.domainCode, 'RUNTIME_UNAVAILABLE');
    assert.equal(error.message, 'The Antigravity service is closing. No session or turn was admitted and the prompt was not sent.');
    return true;
  });
  assert.equal(f.service.closes, 1);
  assert.equal(f.service.sessions.has('kept'), true);
  assert.equal(f.service.getSession('kept').id, session.id);
  assert.equal(f.service.starts, 0);
  assert.equal(await cli.count(), 1);
});

test('a missing CLI helper is an unavailable catalog, not an empty one', async () => {
  const f = await fixture();
  await assert.rejects(f.adapter.handle(request('catalog.list', {})), (error: unknown) => {
    assert.ok(error instanceof ProtocolError);
    assert.equal(error.domainCode, 'RUNTIME_UNAVAILABLE');
    assert.equal(error.message, 'Antigravity CLI helper is not installed.');
    assert.deepEqual(error.details, { reason: 'helper_missing' });
    return true;
  });
  assert.equal(f.service.creates, 0);
  assert.equal(f.service.starts, 0);
});

function sourceFixturePath(): string {
  const here = dirname(fileURLToPath(import.meta.url));
  const parent = dirname(here);
  const testDir = basename(here) === 'test' && basename(parent) === 'dist'
    ? join(parent, '..', 'test')
    : here;
  return join(testDir, 'fixtures', 'fake-antigravity-cli-models.mjs');
}

function shellQuote(value: string): string {
  return `'${value.replaceAll("'", `'\\''`)}'`;
}

function modelsDocument(models: unknown): string {
  return JSON.stringify({
    status: 'SUCCESS',
    command: { name: 'models', data: { models } },
  });
}

interface CliDouble {
  root: string;
  helper: string;
  env: NodeJS.ProcessEnv;
  options: AntigravityProtocolV2AdapterOptions;
  count(): Promise<number>;
  dispose(): Promise<void>;
}

async function cliDouble(stdout: string, extra: NodeJS.ProcessEnv = {}): Promise<CliDouble> {
  const root = await mkdtemp(join(tmpdir(), 'agy-catalog-'));
  const home = join(root, 'home');
  const cwd = join(root, 'cwd');
  const helper = join(root, 'fake', 'agy');
  const countPath = join(root, 'count');
  await mkdir(home, { recursive: true });
  await mkdir(cwd, { recursive: true });
  await mkdir(dirname(helper), { recursive: true });
  const body = `#!/bin/sh\nexec ${shellQuote(execPath)} ${shellQuote(sourceFixturePath())} "$@"\n`;
  await writeFile(helper, body, { mode: 0o755 });
  await chmod(helper, 0o755);
  const env: NodeJS.ProcessEnv = {
    HOME: home,
    PATH: '/usr/bin:/bin',
    FAKE_AGY_CLI_COUNT: countPath,
    FAKE_AGY_CLI_STDOUT: stdout,
    ...extra,
  };
  const options: AntigravityProtocolV2AdapterOptions = {
    cliModels: {
      osUserHome: home,
      cwd,
      candidates: [helper],
      env,
      timeoutMs: 2_000,
      stopMs: 1_000,
    },
  };
  return {
    root,
    helper,
    env,
    options,
    async count() {
      try {
        const text = await readFile(countPath, 'utf8');
        return text.split('\n').filter((line) => line.length > 0).length;
      } catch (error) {
        if ((error as NodeJS.ErrnoException).code === 'ENOENT') return 0;
        throw error;
      }
    },
    async dispose() {
      await rm(root, { recursive: true, force: true });
    },
  };
}

async function waitForCount(cli: CliDouble, expected: number): Promise<void> {
  const started = Date.now();
  for (;;) {
    if (await cli.count() >= expected) return;
    if (Date.now() - started > 2_000) throw new Error('timed out waiting for the fake CLI');
    await new Promise((resolve) => setTimeout(resolve, 20));
  }
}

/** A Host stand-in that validates every frame, as Gian's Host does. */
async function validatedHost(service: FakeService) {
  const host = new HostProtocolValidator({ pluginId: 'io.gian.antigravity', processScope: 'shared' });
  const order: string[] = [];
  const notifications: Array<{ method: string; params: Record<string, unknown> }> = [];
  const adapter = new AntigravityProtocolV2Adapter(service, '0.0.1', (method, params) => {
    host.acceptLine(JSON.stringify({ jsonrpc: '2.0', method, params }));
    notifications.push({ method, params });
    order.push(`${method}:${String(params.streamId ?? '')}`);
  }, sealedCli());
  const send = (method: string, params: Record<string, unknown>) => {
    const input = request(method, params);
    host.registerRequest(input);
    return new Promise<unknown>((resolveResult, reject) => {
      void adapter.dispatch(input, (result, error) => {
        order.push(`response:${method}`);
        if (error) {
          host.acceptLine(JSON.stringify({ jsonrpc: '2.0', id: input.id, error: { code: -32000, message: String((error as Error).message), data: { domainCode: (error as { domainCode?: string }).domainCode ?? 'RUNTIME_ERROR', retryable: false } } }));
          reject(error);
          return;
        }
        host.acceptLine(JSON.stringify({ jsonrpc: '2.0', id: input.id, result }));
        resolveResult(result);
      });
    });
  };
  await send('initialize', { protocol: { name: 'gian.proxy', versions: ['2.3'] }, host: { name: 'Gian', version: '0.6.16' } });
  await send('catalog.list', {}).catch(() => undefined);
  return { host, adapter, send, notifications, order };
}

class SlowCloseService extends FakeService {
  closeGate: Promise<void> | null = null;
  closeCalls = 0;
  override async closeSession(id: string): Promise<void> {
    this.closeCalls += 1;
    const session = this.getSession(id);
    if (session.activeTurnId) {
      // Stopping the turn: its terminal and the closed state come while closing.
      this.sink({ kind: 'turn.completed', sessionId: id, turnId: session.activeTurnId, response: { stopReason: 'cancelled' } });
      session.activeTurnId = null;
    }
    if (this.closeGate) await this.closeGate;
    await super.closeSession(id);
  }
}

test('what a closing session emits reaches the Host before the close response, and nothing after it', async () => {
  const service = new SlowCloseService();
  const h = await validatedHost(service);
  const create = { sessionId: 'a', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {} };
  const { session } = resultSchemas['session.create'].parse(await h.send('session.create', create));
  await h.send('turn.start', { sessionId: 'a', streamId: session.streamId, turnId: 't1', input: [{ type: 'text', text: 'hi' }], config: {} });
  h.order.length = 0;
  await h.send('session.close', { sessionId: 'a', streamId: session.streamId });
  const response = h.order.indexOf('response:session.close');
  assert.ok(response > 0, 'the stopped turn and the closed state were sent');
  assert.deepEqual(h.order.slice(response + 1), []);
  // A late event of the closed session is not sent: the Host detached it.
  service.sink({ kind: 'session.changed', session: service.getSession('a') });
  assert.deepEqual(h.order.slice(response + 1), []);
});

test('after Host close, the same conversation can start fresh in the same or a new workspace', async () => {
  for (const cwd of ['/tmp/project', '/tmp']) {
    const service = new SlowCloseService();
    const h = await validatedHost(service);
    const create = { sessionId: 'a', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {} };
    const first = resultSchemas['session.create'].parse(await h.send('session.create', create)).session;
    await h.send('session.close', { sessionId: 'a', streamId: first.streamId });
    const next = resultSchemas['session.create'].parse(await h.send('session.create', {
      ...create, workspace: { cwd, roots: [cwd] },
    })).session;
    assert.notEqual(next.streamId, first.streamId);
    assert.equal(service.closeCalls, 1);
    assert.equal(service.creates, 2);
    assert.equal(service.lastCreate?.nativeSessionId, undefined);
    assert.equal(service.lastCreate?.cwd, cwd);
    await h.send('turn.start', { sessionId: 'a', streamId: next.streamId, turnId: 't2',
      input: [{ type: 'text', text: 'continue' }], config: {} });
  }
});

test('Force recover: a live session created again while its close is in flight is taken over on a new stream', async () => {
  const service = new SlowCloseService();
  const h = await validatedHost(service);
  const create = { sessionId: 'a', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {} };
  const first = resultSchemas['session.create'].parse(await h.send('session.create', create)).session;
  await h.send('turn.start', { sessionId: 'a', streamId: first.streamId, turnId: 't1', input: [{ type: 'text', text: 'hi' }], config: {} });
  let release!: () => void;
  service.closeGate = new Promise<void>((done) => { release = done; });
  // Gian's Force recover: session.close without waiting, then the next message
  // creates the same session with its native id.
  const closing = h.send('session.close', { sessionId: 'a', streamId: first.streamId });
  const again = h.send('session.create', { ...create, nativeSession: { id: 'native-a' } });
  await new Promise((done) => setImmediate(done));
  release();
  await closing;
  const second = resultSchemas['session.create'].parse(await again).session;
  assert.notEqual(second.streamId, first.streamId);
  assert.ok(h.order.indexOf('response:session.close') < h.order.lastIndexOf('response:session.create'), h.order.join(' | '));
  assert.equal(service.lastCreate?.nativeSessionId, 'native-a');
  await h.send('turn.start', { sessionId: 'a', streamId: second.streamId, turnId: 't2', input: [{ type: 'text', text: 'go on' }], config: {} });
  assert.equal(service.starts, 2);
});

test('a live session created again without a close is stopped by the Proxy and its old stream stays silent', async () => {
  const service = new SlowCloseService();
  const h = await validatedHost(service);
  const create = { sessionId: 'a', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {} };
  const first = resultSchemas['session.create'].parse(await h.send('session.create', create)).session;
  await h.send('turn.start', { sessionId: 'a', streamId: first.streamId, turnId: 't1', input: [{ type: 'text', text: 'hi' }], config: {} });
  h.order.length = 0;
  const second = resultSchemas['session.create'].parse(await h.send('session.create', { ...create, nativeSession: { id: 'native-a' } })).session;
  assert.equal(service.closeCalls, 1, 'the abandoned session was stopped');
  assert.deepEqual(h.order.filter(entry => entry.endsWith(`:${first.streamId}`)), [], 'nothing on the replaced stream');
  assert.notEqual(second.streamId, first.streamId);
  await h.send('turn.start', { sessionId: 'a', streamId: second.streamId, turnId: 't2', input: [{ type: 'text', text: 'go on' }], config: {} });
});

test('files always reach agy as links; images only when agy accepts them', async (t) => {
  const dir = await mkdtemp(join(tmpdir(), 'agy-attach-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  await writeFile(join(dir, 'notes.md'), 'hello');
  await writeFile(join(dir, 'pic.png'), Buffer.from([7, 8, 9]));
  const file = { type: 'localFile', path: join(dir, 'notes.md') };
  const image = { type: 'localImage', path: join(dir, 'pic.png') };

  const plain = await fixture();
  const plainCaps = (plain.init as { capabilities: Record<string, number> }).capabilities;
  assert.equal(plainCaps['input.localFile'], 1);
  assert.equal(plainCaps['input.localImage'], undefined);
  assert.equal(plainCaps['event.diff'], 1);
  const a = await plain.create('a');
  await plain.adapter.handle(request('turn.start', {
    sessionId: 'a', streamId: a.streamId, turnId: 't1', input: [{ type: 'text', text: 'read this' }, file], config: {},
  }));
  assert.deepEqual(plain.service.lastPrompt, [
    { type: 'text', text: 'read this' },
    { type: 'resource_link', uri: pathToFileURL(join(dir, 'notes.md')).href, name: 'notes.md', size: 5 },
  ]);
  const before = plain.service.starts;
  const c = await plain.create('c');
  await assert.rejects(plain.adapter.handle(request('turn.start', {
    sessionId: 'c', streamId: c.streamId, turnId: 't2', input: [{ type: 'text', text: 'look' }, image], config: {},
  })), /does not accept images/);
  assert.equal(plain.service.starts, before, 'a refused image starts no turn');

  const visual = await fixture(undefined, service => { service.promptCapabilities = { image: true }; });
  assert.equal((visual.init as { capabilities: Record<string, number> }).capabilities['input.localImage'], 1);
  const b = await visual.create('b');
  await visual.adapter.handle(request('turn.start', {
    sessionId: 'b', streamId: b.streamId, turnId: 't1', input: [{ type: 'text', text: 'look' }, image], config: {},
  }));
  assert.deepEqual(visual.service.lastPrompt[1], { type: 'image', data: Buffer.from([7, 8, 9]).toString('base64'), mimeType: 'image/png' });
  await visual.adapter.handle(request('turn.steer', {
    sessionId: 'b', streamId: b.streamId, turnId: 't1', input: [{ type: 'text', text: 'also this' }, file],
  }));
  assert.deepEqual(visual.service.steers.at(-1)?.prompt[1],
    { type: 'resource_link', uri: pathToFileURL(join(dir, 'notes.md')).href, name: 'notes.md', size: 5 });
});

test('a native session opened with history replays it page by page', async () => {
  const workspace = { cwd: '/tmp', roots: ['/tmp'] };
  const plain = await fixture();
  assert.equal((plain.init as { capabilities: Record<string, number> }).capabilities['session.replay'], undefined);
  await assert.rejects(plain.adapter.handle(request('session.create', {
    sessionId: 'x', workspace, config: {}, nativeSession: { id: 'n-x', history: 'replay' },
  })), /cannot load native history/);

  const f = await fixture(undefined, service => { service.loadSession = true; });
  assert.equal((f.init as { capabilities: Record<string, number> }).capabilities['session.replay'], 1);
  const say = (sessionUpdate: string, text: string) => ({ sessionId: 'native-r', update: { sessionUpdate, content: { type: 'text', text } } as never });
  f.service.history = {
    notifications: [say('user_message_chunk', 'one'), say('agent_message_chunk', 'first'),
      say('user_message_chunk', 'two'), say('agent_message_chunk', 'second')],
    truncated: false,
  };
  const created = resultSchemas['session.create'].parse(await f.adapter.handle(request('session.create', {
    sessionId: 'r', workspace, config: {}, nativeSession: { id: 'native-r', history: 'replay' },
  }))).session;
  assert.equal(f.service.lastCreate?.resumeMode, 'load');
  assert.equal(f.service.lastCreate?.collectHistory, true);
  const events: Array<{ method: string; sequence: number }> = [];
  let cursor: string | null = null;
  let streamId: string | null = null;
  do {
    const page = resultSchemas['session.replay'].parse(await f.adapter.handle(request('session.replay', {
      sessionId: 'r', streamId: created.streamId, cursor, limit: 3,
    })));
    streamId ??= page.replayStreamId;
    assert.equal(page.replayStreamId, streamId);
    events.push(...page.events);
    cursor = page.nextCursor;
  } while (cursor !== null);
  assert.deepEqual(events.map(event => event.sequence), events.map((_, index) => index + 1));
  assert.equal(events.filter(event => event.method === 'turn.started').length, 2);
  assert.equal(events.filter(event => event.method === 'input.recorded').length, 2);
  await assert.rejects(f.adapter.handle(request('session.replay', {
    sessionId: 'r', streamId: created.streamId, cursor: '3', limit: 3,
  })), /no active snapshot/);

  // Reattaching without replay resumes and replays nothing.
  const quiet = resultSchemas['session.create'].parse(await f.adapter.handle(request('session.create', {
    sessionId: 'q', workspace, config: {}, nativeSession: { id: 'native-q' },
  }))).session;
  assert.equal(f.service.lastCreate?.resumeMode, 'resume');
  const empty = resultSchemas['session.replay'].parse(await f.adapter.handle(request('session.replay', {
    sessionId: 'q', streamId: quiet.streamId, cursor: null, limit: 10,
  })));
  assert.deepEqual(empty.events, []);
  assert.equal(empty.nextCursor, null);
});

test('agy forks a whole conversation from its latest finished turn, with its history', async () => {
  const workspace = { cwd: '/tmp', roots: ['/tmp'] };
  const plain = await fixture(undefined, service => { service.loadSession = true; });
  assert.equal((plain.init as { capabilities: Record<string, number> }).capabilities['session.fork'], undefined);

  const f = await fixture(undefined, service => { service.loadSession = true; service.fork = true; });
  const caps = (f.init as { capabilities: Record<string, number> }).capabilities;
  assert.equal(caps['session.fork'], 1);
  assert.equal(caps['session.fork.atTurn'], undefined);
  const source = await f.create('src');
  assert.equal(source.availableActions?.['session.fork']?.enabled, false, 'nothing to fork before a finished turn');
  await assert.rejects(f.adapter.handle(request('session.fork', {
    sourceSessionId: 'src', sourceStreamId: source.streamId, sessionId: 'early', anchor: { type: 'head' },
  })), /needs a finished turn/);

  await f.adapter.handle(request('turn.start', {
    sessionId: 'src', streamId: source.streamId, turnId: 't1', input: [{ type: 'text', text: 'plan the work' }], config: {},
  }));
  await assert.rejects(f.adapter.handle(request('session.fork', {
    sourceSessionId: 'src', sourceStreamId: source.streamId, sessionId: 'busy', anchor: { type: 'head' },
  })), /idle session/);
  f.service.getSession('src').state = 'idle';
  f.service.getSession('src').activeTurnId = null;
  f.service.sink({ kind: 'turn.completed', sessionId: 'src', turnId: 't1', response: { stopReason: 'end_turn' } });
  f.service.sink({ kind: 'session.changed', session: f.service.getSession('src') });
  const updated = f.events.filter(event => event.method === 'session.updated').at(-1);
  assert.equal((updated?.params.data as { availableActions?: Record<string, { enabled: boolean }> }).availableActions?.['session.fork']?.enabled, true);

  await assert.rejects(f.adapter.handle(request('session.fork', {
    sourceSessionId: 'src', sourceStreamId: source.streamId, sessionId: 'at-turn',
    anchor: { type: 'turn', turnId: 't1', sourceTurnId: 't1' },
  })), /whole conversation/);
  const forkParams = { sourceSessionId: 'src', sourceStreamId: source.streamId, sessionId: 'child', anchor: { type: 'head' } };
  const forked = resultSchemas['session.fork'].parse(await f.adapter.handle(request('session.fork', forkParams)));
  assert.deepEqual(forked.origin, { kind: 'fork', sessionId: 'src', turnId: 't1', sourceTurnId: 't1' });
  assert.equal(f.service.lastCreate?.forkFromNativeSessionId, 'native-src');
  assert.equal(forked.session.id, 'child');
  const again = await f.adapter.handle(request('session.fork', forkParams));
  assert.deepEqual(again, forked, 'a retried fork returns the same child without forking again');
  assert.equal(f.service.creates, 2);

  const history = resultSchemas['session.replay'].parse(await f.adapter.handle(request('session.replay', {
    sessionId: 'child', streamId: forked.session.streamId, cursor: null, limit: 500,
  })));
  assert.deepEqual(history.events.map(event => event.method), ['turn.started', 'input.recorded', 'turn.completed']);
  assert.ok(history.events.every(event => event.sessionId === 'child' && event.replayStreamId === history.replayStreamId));
  assert.deepEqual(history.events.find(event => event.method === 'input.recorded')?.data,
    { input: [{ type: 'text', text: 'plan the work' }] });
});

test('Side Chat forks an idle parent privately, stays out of its history, closes and resumes', async (t) => {
  const dataDir = await mkdtemp(join(tmpdir(), 'agy-sidechat-'));
  const previousDataDir = process.env.GIAN_PLUGIN_DATA_DIR;
  process.env.GIAN_PLUGIN_DATA_DIR = dataDir;
  t.after(async () => {
    if (previousDataDir === undefined) delete process.env.GIAN_PLUGIN_DATA_DIR;
    else process.env.GIAN_PLUGIN_DATA_DIR = previousDataDir;
    await rm(dataDir, { recursive: true, force: true });
  });
  const forkable = (service: FakeService) => { service.loadSession = true; service.fork = true; };
  const plain = await fixture(undefined, service => { service.loadSession = true; });
  assert.equal((plain.init as { capabilities: Record<string, number> }).capabilities.sidechat, undefined);

  const f = await fixture(undefined, forkable);
  assert.equal((f.init as { capabilities: Record<string, number> }).capabilities.sidechat, 1);
  const empty = await f.create('empty');
  assert.equal(empty.availableActions?.['sidechat.create']?.enabled, true, 'an empty conversation can open a Side Chat');
  const fromEmpty = resultSchemas['sidechat.create'].parse(await f.adapter.handle(request('sidechat.create', {
    parentSessionId: 'empty', parentStreamId: empty.streamId, sidechatId: 'side-empty',
  }))).sidechat;
  assert.deepEqual(fromEmpty.anchor, { type: 'empty' });

  const parent = await f.create('parent');
  await f.adapter.handle(request('turn.start', {
    sessionId: 'parent', streamId: parent.streamId, turnId: 'p1', input: [{ type: 'text', text: 'main task' }], config: {},
  }));
  f.service.getSession('parent').state = 'idle';
  f.service.getSession('parent').activeTurnId = null;
  f.service.sink({ kind: 'turn.completed', sessionId: 'parent', turnId: 'p1', response: { stopReason: 'end_turn' } });
  const createParams = { parentSessionId: 'parent', parentStreamId: parent.streamId, sidechatId: 'side-1' };
  const side = resultSchemas['sidechat.create'].parse(await f.adapter.handle(request('sidechat.create', createParams))).sidechat;
  assert.deepEqual(side.anchor, { type: 'turn', turnId: 'p1', sourceTurnId: 'p1' });
  assert.equal(side.parentSessionId, 'parent');
  assert.equal(f.service.lastCreate?.forkFromNativeSessionId, 'native-parent');
  assert.deepEqual((await f.adapter.handle(request('sidechat.create', createParams)) as { sidechat: unknown }).sidechat, side,
    'a retried create returns the same Side Chat');
  await assert.rejects(f.adapter.handle(request('sidechat.create', { ...createParams, parentSessionId: 'empty', parentStreamId: empty.streamId })), /different parent/);

  for (const method of ['session.get', 'session.replay', 'session.close']) {
    await assert.rejects(f.adapter.handle(request(method, { sessionId: 'side-1', streamId: side.streamId, cursor: null, limit: 10 })),
      /Session not found/, `${method} is not served for a Side Chat`);
  }
  await assert.rejects(f.adapter.handle(request('session.fork', {
    sourceSessionId: 'side-1', sourceStreamId: side.streamId, sessionId: 'fork-of-side', anchor: { type: 'head' },
  })), /Session not found/);

  // A Side Chat turn runs on its own stream and never enters the parent's history.
  await f.adapter.handle(request('turn.start', {
    sessionId: 'side-1', streamId: side.streamId, turnId: 's1', input: [{ type: 'text', text: 'quick question' }], config: {},
  }));
  const parentHistory = resultSchemas['session.replay'].parse(await f.adapter.handle(request('session.replay', {
    sessionId: 'parent', streamId: parent.streamId, cursor: null, limit: 500,
  })));
  assert.equal(parentHistory.events.some(event => event.sourceTurnId === 's1'), false);
  f.service.getSession('side-1').state = 'idle';
  f.service.getSession('side-1').activeTurnId = null;
  f.service.sink({ kind: 'turn.completed', sessionId: 'side-1', turnId: 's1', response: { stopReason: 'end_turn' } });

  // A restarted Proxy resumes the Side Chat from its sealed reference alone.
  const restarted = await fixture(undefined, forkable);
  await restarted.create('parent');
  const resumed = resultSchemas['sidechat.resume'].parse(await restarted.adapter.handle(request('sidechat.resume', {
    sidechatId: 'side-1', parentSessionId: 'parent', resumeRef: side.resumeRef,
  }))).sidechat;
  assert.equal(restarted.service.lastCreate?.resumeMode, 'resume');
  assert.equal(restarted.service.lastCreate?.nativeSessionId, 'native-side-1');
  assert.deepEqual(resumed.anchor, side.anchor);
  await assert.rejects(restarted.adapter.handle(request('sidechat.resume', {
    sidechatId: 'other', parentSessionId: 'parent', resumeRef: side.resumeRef,
  })), /does not match/);

  const closed = resultSchemas['sidechat.close'].parse(await f.adapter.handle(request('sidechat.close', {
    sidechatId: 'side-1', streamId: side.streamId, resumeRef: side.resumeRef,
  })));
  assert.deepEqual(closed, { ok: true, sidechatId: 'side-1', providerDataDeleted: false });
  assert.equal(f.service.getSession('side-1').state, 'closed');
  assert.deepEqual(await f.adapter.handle(request('sidechat.close', { sidechatId: 'side-1', resumeRef: side.resumeRef })), closed,
    'closing again is answered from the tombstone');
  const afterClose = await fixture(undefined, forkable);
  await afterClose.create('parent');
  await assert.rejects(afterClose.adapter.handle(request('sidechat.resume', {
    sidechatId: 'side-1', parentSessionId: 'parent', resumeRef: side.resumeRef,
  })), /already closed/);
});

const AGY_OPTION_IDS = ['agy_terminal_sandbox', 'agy_tool_permission', 'agy_outside_files'];

test('agy permission options: offered as session options, resolved, and turned into the session\'s agy process', async (t) => {
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash-high', label: 'Gemini 3.8 Flash (High)' },
    { id: 'gemini-3.8-flash-low', label: 'Gemini 3.8 Flash (Low)' },
  ]));
  t.after(() => cli.dispose());
  const service = new FakeService();
  service.loadSession = true;
  service.fork = true;
  const host = new HostProtocolValidator({ pluginId: 'io.gian.antigravity', processScope: 'shared' });
  const notifications: Array<{ method: string; params: Record<string, unknown> }> = [];
  const adapter = new AntigravityProtocolV2Adapter(service, '0.0.1', (method, params) => {
    host.acceptLine(JSON.stringify({ jsonrpc: '2.0', method, params }));
    notifications.push({ method, params });
  }, { ...cli.options, permissionOptions: true });
  t.after(() => adapter.close());
  const send = async (method: string, params: Record<string, unknown>) => {
    const input = request(method, params);
    host.registerRequest(input);
    let output: unknown;
    let failure: unknown;
    await adapter.dispatch(input, (result, error) => {
      failure = error;
      host.acceptLine(JSON.stringify({ jsonrpc: '2.0', id: input.id, ...(error ? { error: { code: -32000, message: 'x' } } : { result }) }));
      output = result;
    });
    if (failure) throw failure;
    return output;
  };
  await send('initialize', { protocol: { name: 'gian.proxy', versions: ['2.3'] }, host: { name: 'Gian', version: '0.7.2' } });
  const cold = resultSchemas['catalog.list'].parse(await send('catalog.list', {}));
  assert.deepEqual(cold.configOptions.map(option => option.id), ['model', 'thinking', 'mode', ...AGY_OPTION_IDS]);
  for (const option of cold.configOptions.filter(item => AGY_OPTION_IDS.includes(item.id))) {
    assert.equal(option.binding, 'session');
    assert.equal(option.defaultValue, 'agy-settings');
  }
  const resolved = resultSchemas['catalog.resolve'].parse(await send('catalog.resolve', {
    catalogRevision: cold.catalogRevision,
    sessionConfig: { agy_tool_permission: 'always-proceed', agy_outside_files: null },
    turnConfig: { model: 'gemini-3.8-flash', thinking: 'low' },
  }));
  assert.deepEqual(
    Object.fromEntries(AGY_OPTION_IDS.map(id => [id, resolved.resolvedDefaults?.sessionConfig?.[id]])),
    { agy_terminal_sandbox: 'agy-settings', agy_tool_permission: 'always-proceed', agy_outside_files: 'agy-settings' },
  );
  // Requests a Host would not send reach the adapter directly.
  await assert.rejects(adapter.handle(request('catalog.resolve', {
    catalogRevision: cold.catalogRevision, sessionConfig: {}, turnConfig: { agy_tool_permission: 'always-proceed' },
  })), (error: unknown) => error instanceof ProtocolError && error.domainCode === 'CONFIG_BINDING_INVALID');
  await assert.rejects(adapter.handle(request('catalog.resolve', {
    catalogRevision: cold.catalogRevision, sessionConfig: { agy_tool_permission: 'strict' }, turnConfig: {},
  })), (error: unknown) => (error as { domainCode?: string }).domainCode === 'CONFIG_VALUE_INVALID');

  // A user's chat runs with exactly its explicit choices; agy's session never sees them.
  const config = { agy_terminal_sandbox: 'agy-settings', agy_tool_permission: 'request-review', agy_outside_files: 'allow' };
  const user = resultSchemas['session.create'].parse(await send('session.create', {
    sessionId: 'user', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config,
  })).session;
  assert.deepEqual(service.lastCreate?.launch, { settings: { toolPermission: 'request-review', allowNonWorkspaceAccess: true } });
  assert.deepEqual(service.lastCreate?.config, {});
  assert.deepEqual(user.sessionConfig, config);
  // Default options: the plain process.
  await send('session.create', { sessionId: 'plain', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {} });
  assert.deepEqual(service.lastCreate?.launch, {});
  // A bot's conversation (the Host gives it Gian tools) never asks, whatever was chosen.
  const bot = resultSchemas['session.create'].parse(await send('session.create', {
    sessionId: 'bot', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config, hostServices: gianTools(),
  })).session;
  assert.deepEqual(service.lastCreate?.launch, { neverAsk: true });
  await assert.rejects(adapter.handle(request('session.create', {
    sessionId: 'bad', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: { agy_tool_permission: 'strict' },
  })), (error: unknown) => (error as { domainCode?: string }).domainCode === 'CONFIG_VALUE_INVALID');
  assert.equal(service.sessions.has('bad'), false);
  await assert.rejects(adapter.handle(request('turn.start', {
    sessionId: 'user', streamId: user.streamId, turnId: 'x', input: [{ type: 'text', text: 'hi' }],
    config: { agy_tool_permission: 'always-proceed' },
  })), (error: unknown) => error instanceof ProtocolError && error.domainCode === 'CONFIG_BINDING_INVALID');

  // Forks and Side Chats run in their source's agy process.
  await send('turn.start', { sessionId: 'user', streamId: user.streamId, turnId: 't1', input: [{ type: 'text', text: 'hi' }], config: {} });
  service.getSession('user').state = 'idle';
  service.getSession('user').activeTurnId = null;
  service.sink({ kind: 'turn.completed', sessionId: 'user', turnId: 't1', response: { stopReason: 'end_turn' } });
  await send('session.fork', { sourceSessionId: 'user', sourceStreamId: user.streamId, sessionId: 'fork', anchor: { type: 'head' } });
  assert.deepEqual(service.lastCreate?.launch, { settings: { toolPermission: 'request-review', allowNonWorkspaceAccess: true } });
  const side = resultSchemas['sidechat.create'].parse(await send('sidechat.create', {
    parentSessionId: 'bot', parentStreamId: bot.streamId, sidechatId: 'side',
  })).sidechat;
  assert.deepEqual(service.lastCreate?.launch, { neverAsk: true });
  await send('sidechat.close', { sidechatId: 'side', streamId: side.streamId, resumeRef: side.resumeRef });

  // One stopped agy process: only its sessions hear of it.
  const before = notifications.length;
  service.getSession('bot').state = 'stale';
  service.sink({ kind: 'session.changed', session: service.getSession('bot') });
  service.sink({ kind: 'runtime.stopped', event: { code: 1, signal: null, expected: false }, sessionIds: ['bot', 'side'] });
  const errors = notifications.slice(before).filter(item => item.method === 'runtime.error');
  assert.deepEqual(errors.map(item => item.params.sessionId), ['bot']);
  service.sink({ kind: 'runtime.stopped', event: { code: null, signal: null, expected: true }, sessionIds: ['user', 'fork'] });
  assert.equal(notifications.slice(before).filter(item => item.method === 'runtime.error').length, 1, 'an expected stop is not an error');
});

test('without permission options the agy option ids stay unknown and no process profile is passed', async () => {
  const f = await fixture();
  // agy's session validates them (and refuses unknown ids).
  await f.adapter.handle(request('session.create', {
    sessionId: 'a', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: { agy_tool_permission: 'always-proceed' },
  }));
  assert.deepEqual(f.service.lastCreate?.config, { agy_tool_permission: 'always-proceed' });
  assert.equal(f.service.lastCreate?.launch, undefined);
  await f.create('b');
  assert.equal(f.service.lastCreate?.launch, undefined);
  const catalog = f.adapter['catalog']([]) as { configOptions: Array<{ id: string }> };
  assert.equal(catalog.configOptions.some(option => AGY_OPTION_IDS.includes(option.id)), false);
});

test('turn.start refreshes degraded configOptions once for missing model or mode auto while rejecting truly invalid values', async () => {
  const f = await fixture();
  const modeOnly: SessionConfigOption[] = [{
    id: 'mode', name: 'Mode', category: 'mode', type: 'select', currentValue: 'default',
    options: [
      { value: 'default', name: 'Default' },
      { value: 'accept-edits', name: 'Accept edits' },
      { value: 'plan', name: 'Plan' },
    ],
  }];
  // Case A: session attached with missing model, then refresh restores full options.
  f.service.optionsFor = () => modeOnly;
  const s1 = await f.create('missing-model');
  f.service.onRefresh = () => configOptions('gemini-3.8-flash-high', 'default');
  await f.adapter.handle(request('turn.start', {
    sessionId: 'missing-model', streamId: s1.streamId, turnId: 't1',
    input: [{ type: 'text', text: 'hello' }], config: { model: 'gemini-3.8-flash', thinking: 'high', mode: 'auto' },
  }));
  assert.equal(f.service.refreshes, 1);
  assert.equal(f.service.starts, 1);

  // Case B: session attached with 3 modes (missing auto), then refresh restores auto.
  const degradedModes: SessionConfigOption[] = configOptions('gemini-3.8-flash-high', 'default').map((o) => (
    o.id === 'mode' && o.type === 'select'
      ? { ...o, options: o.options.filter((c) => 'value' in c && c.value !== 'auto') } as SessionConfigOption
      : o
  ));
  f.service.optionsFor = () => degradedModes;
  const s2 = await f.create('missing-auto');
  // Bogus mode value does not trigger refresh and is rejected immediately.
  const refreshesBeforeBogus = f.service.refreshes;
  await assert.rejects(f.adapter.handle(request('turn.start', {
    sessionId: 'missing-auto', streamId: s2.streamId, turnId: 't-bogus',
    input: [{ type: 'text', text: 'hello' }], config: { mode: 'not-a-mode' },
  })), /does not accept/);
  assert.equal(f.service.refreshes, refreshesBeforeBogus);
  assert.equal(f.service.starts, 1);

  // Requested mode 'auto' triggers one refresh and succeeds when worker now advertises 'auto'.
  f.service.onRefresh = () => configOptions('gemini-3.8-flash-high', 'default');
  await f.adapter.handle(request('turn.start', {
    sessionId: 'missing-auto', streamId: s2.streamId, turnId: 't-auto',
    input: [{ type: 'text', text: 'hello' }], config: { mode: 'auto' },
  }));
  assert.equal(f.service.refreshes, refreshesBeforeBogus + 1);
  assert.equal(f.service.starts, 2);

  // If refresh still lacks 'auto', validation still strictly rejects mode 'auto'.
  f.service.optionsFor = () => degradedModes;
  const s3 = await f.create('truly-no-auto');
  f.service.onRefresh = () => degradedModes;
  await assert.rejects(f.adapter.handle(request('turn.start', {
    sessionId: 'truly-no-auto', streamId: s3.streamId, turnId: 't-no-auto',
    input: [{ type: 'text', text: 'hello' }], config: { mode: 'auto' },
  })), /does not accept/);
  assert.equal(f.service.starts, 2);
});

test('degraded cold-start mode list does not downgrade remembered liveMode', async (t) => {
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash-high', label: 'Gemini 3.8 Flash (High)' },
  ]));
  t.after(() => cli.dispose());
  const f = await fixture(cli.options);
  f.service.optionsFor = () => configOptions('gemini-3.8-flash-high', 'default');
  await f.create('healthy');
  const degradedModes: SessionConfigOption[] = configOptions('gemini-3.8-flash-high', 'default').map((o) => (
    o.id === 'mode' && o.type === 'select'
      ? { ...o, options: o.options.filter((c) => 'value' in c && c.value !== 'auto') } as SessionConfigOption
      : o
  ));
  f.service.optionsFor = () => degradedModes;
  await f.create('degraded');
  const listed = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  const modeOpt = listed.configOptions.find((o) => o.id === 'mode');
  assert.deepEqual(modeOpt?.choices?.map((c) => c.value).sort(), ['accept-edits', 'auto', 'default', 'plan']);
});

test('orphaned fresh-native create with rotated hostServices bearer token is taken over cleanly while genuine CONFLICT stays strict', async () => {
  const service = new SlowCloseService();
  const h = await validatedHost(service);
  const makeHostService = (token: string, url = 'http://127.0.0.1:8990/mcp') => [{
    id: 'gian',
    protocol: 'mcp' as const,
    transport: {
      type: 'streamable-http' as const,
      url,
      headers: { Authorization: `Bearer ${token}` },
    },
  }];
  const base = { sessionId: 'bot-rotate', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {} };
  const first = resultSchemas['session.create'].parse(await h.send('session.create', {
    ...base, hostServices: makeHostService('token-revoked-1'),
  })).session;
  assert.equal(service.creates, 1);

  // Even with zero turns started, changing endpoint URL or workspace roots MUST still reject with CONFLICT.
  await assert.rejects(
    h.send('session.create', { ...base, hostServices: makeHostService('token-2', 'http://127.0.0.1:9999/mcp') }),
    /different creation parameters/,
  );
  await assert.rejects(
    h.send('session.create', {
      ...base, workspace: { cwd: '/tmp', roots: ['/tmp', '/extra'] }, hostServices: makeHostService('token-2'),
    }),
    /different creation parameters/,
  );

  // Identical creation parameters except rotated MCP bearer token while 0 turns ever started -> clean takeover.
  const recovered = resultSchemas['session.create'].parse(await h.send('session.create', {
    ...base, hostServices: makeHostService('token-fresh-2'),
  })).session;
  assert.notEqual(recovered.streamId, first.streamId);
  assert.equal(service.closeCalls, 1);
  assert.equal(service.creates, 2);

  // Once a turn has started on the active stream, reusing sessionId without nativeSession.id MUST still CONFLICT.
  await h.send('turn.start', {
    sessionId: 'bot-rotate', streamId: recovered.streamId, turnId: 't1',
    input: [{ type: 'text', text: 'hello' }], config: {},
  });
  service.getSession('bot-rotate').state = 'idle';
  service.getSession('bot-rotate').activeTurnId = null;
  service.sink({ kind: 'turn.completed', sessionId: 'bot-rotate', turnId: 't1', response: { stopReason: 'end_turn' } });
  await assert.rejects(
    h.send('session.create', { ...base, hostServices: makeHostService('token-after-turn-3') }),
    /different creation parameters/,
  );
});

test('concurrent session.create for the same sessionId awaits in-flight settlement before retrying or returning idempotently', async () => {
  const f = await fixture();
  const base = { sessionId: 'race-1', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {} };
  const origCreate = f.service.createSession.bind(f.service);
  let releaseFirst!: () => void;
  const gate = new Promise<void>((resolve) => { releaseFirst = resolve; });
  let attempt = 0;
  f.service.createSession = async (params) => {
    attempt += 1;
    if (attempt === 1) {
      await gate;
      throw new ProtocolError('RUNTIME_UNAVAILABLE', 'cold start timed out', true);
    }
    return origCreate(params);
  };
  const first = f.adapter.handle(request('session.create', base));
  await new Promise((resolve) => setImmediate(resolve));
  const second = f.adapter.handle(request('session.create', base));
  releaseFirst();
  await assert.rejects(first, /cold start timed out/);
  const created = resultSchemas['session.create'].parse(await second).session;
  assert.equal(created.id, 'race-1');
  assert.equal(created.nativeSession?.id, 'native-race-1');
  assert.equal(attempt, 2);

  // Also verify identical concurrent retry when first create succeeds returns the populated idempotent snapshot.
  const base2 = { sessionId: 'race-2', workspace: { cwd: '/tmp', roots: ['/tmp'] }, config: {} };
  let releaseOk!: () => void;
  const gateOk = new Promise<void>((resolve) => { releaseOk = resolve; });
  let okAttempt = 0;
  f.service.createSession = async (params) => {
    okAttempt += 1;
    if (okAttempt === 1) await gateOk;
    return origCreate(params);
  };
  const p1 = f.adapter.handle(request('session.create', base2));
  await new Promise((resolve) => setImmediate(resolve));
  const p2 = f.adapter.handle(request('session.create', base2));
  releaseOk();
  const [r1, r2] = await Promise.all([p1, p2]);
  const s1 = resultSchemas['session.create'].parse(r1).session;
  const s2 = resultSchemas['session.create'].parse(r2).session;
  assert.equal(s1.streamId, s2.streamId);
  assert.equal(s2.nativeSession?.id, 'native-race-2');
  assert.equal(okAttempt, 1);
});

test('cold catalog falls back to verified warm cache on transient timeout without masking helper or home changes', async (t) => {
  let clock = 1_000;
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash', label: 'Gemini 3.8 Flash' },
  ]));
  t.after(() => cli.dispose());
  const f = await fixture({
    ...cli.options,
    // Allow a normal cold process start; the simulated 5s stall exceeds the fixture's 2s deadline.
    cliModels: { ...cli.options.cliModels, stopMs: 500 },
    catalogTtlMs: ANTIGRAVITY_COLD_CATALOG_TTL_MS,
    now: () => clock,
  });
  const warm = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.equal(await cli.count(), 1);

  // Expire TTL and simulate a transient network stall causing CLI timeout -> fallback keeps catalog working.
  clock += ANTIGRAVITY_COLD_CATALOG_TTL_MS + 5_000;
  cli.env.FAKE_AGY_CLI_DELAY_MS = '5000';
  const fallback = resultSchemas['catalog.list'].parse(await f.adapter.handle(request('catalog.list', {})));
  assert.equal(fallback.catalogRevision, warm.catalogRevision);
  assert.equal(await cli.count(), 2);

  // If HOME changes before a timed-out refresh, stale fallback MUST NOT be served.
  const otherHome = join(cli.root, 'other-home-timeout');
  await mkdir(otherHome, { recursive: true });
  cli.env.HOME = otherHome;
  await assert.rejects(f.adapter.handle(request('catalog.list', {})), /default Gemini home/);
});

test('slow read-only global catalog or quota queries do not block live session notifications', async (t) => {
  const cli = await cliDouble(modelsDocument([
    { id: 'gemini-3.8-flash', label: 'Gemini 3.8 Flash' },
  ]), { FAKE_AGY_CLI_DELAY_MS: '300' });
  t.after(() => cli.dispose());
  const f = await fixture({
    ...cli.options,
    cliModels: { ...cli.options.cliModels, timeoutMs: 2_000, stopMs: 500 },
  });
  const live = await f.create('live-stream');
  f.events.length = 0;

  // Launch a slow global catalog.list via dispatch (which would previously hold the '' barrier).
  let catalogResolved = false;
  const pendingCatalog = f.adapter.dispatch(request('catalog.list', {}), () => { catalogResolved = true; });
  await waitForCount(cli, 1);
  assert.equal(catalogResolved, false);

  // Emit a live session update while catalog.list is still in flight -> must flush immediately.
  f.service.sink({ kind: 'session.changed', session: f.service.getSession(live.id) });
  assert.equal(f.events.some((event) => event.method === 'session.updated' && event.params.sessionId === live.id), true);
  assert.equal(catalogResolved, false, 'notification flushed before slow global catalog query finished');
  await pendingCatalog;
  assert.equal(catalogResolved, true);
});
