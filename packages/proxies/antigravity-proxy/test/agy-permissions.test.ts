import assert from 'node:assert/strict';
import { test } from 'node:test';

import type { InitializeResponse, ListSessionsResponse } from '@agentclientprotocol/sdk';

import type {
  AutoAllowPolicy, CreateServiceSession, NativeHistory, ServiceEvent, ServiceSession, StartServiceTurn,
} from '../src/contracts.js';
import {
  AGY_OUTSIDE_FILES_OPTION, AGY_SANDBOX_OPTION, AGY_SETTINGS, AGY_TOOL_PERMISSION_OPTION,
  agyLaunchKey, agyLaunchProfile, agyPermissionOptions, agySettingsFromConfig, PLAIN_AGY_LAUNCH_KEY, splitAgyConfig,
  type AgyLaunchProfile,
} from '../src/core/agy-options.js';
import { ConfigValidationError } from '../src/core/catalog.js';
import { AntigravityLaneRouter, type AgyLaneService } from '../src/core/lanes.js';

test('the three Antigravity options default to the user\'s own agy settings', () => {
  const options = agyPermissionOptions();
  assert.deepEqual(options.map(option => option.id), [AGY_SANDBOX_OPTION, AGY_TOOL_PERMISSION_OPTION, AGY_OUTSIDE_FILES_OPTION]);
  assert.deepEqual(options.map(option => option.displayName), ['Terminal sandbox', 'Tool permission', 'Files outside the project']);
  for (const option of options) {
    assert.equal(option.binding, 'session');
    assert.equal(option.control, 'select');
    assert.equal(option.required, false);
    assert.equal(option.role, undefined);
    assert.equal(option.defaultValue, AGY_SETTINGS);
    assert.equal(option.choices?.[0]?.value, AGY_SETTINGS);
    assert.equal(option.choices?.[0]?.displayName, 'Use my agy settings');
  }
  assert.deepEqual(options[0]?.choices?.map(choice => choice.value), [AGY_SETTINGS, 'on', 'off']);
  assert.deepEqual(options[1]?.choices?.map(choice => [choice.value, choice.displayName]), [
    [AGY_SETTINGS, 'Use my agy settings'],
    ['request-review', 'Ask'],
    ['proceed-in-sandbox', 'Run sandboxed without asking'],
    ['always-proceed', 'Never ask'],
  ]);
  assert.deepEqual(options[2]?.choices?.map(choice => [choice.value, choice.displayName]), [
    [AGY_SETTINGS, 'Use my agy settings'], ['ask', 'Ask'], ['allow', 'Allow'],
  ]);
  // agy's `strict` is not offered.
  assert.equal(options[1]?.choices?.some(choice => choice.value === 'strict'), false);
});

test('only explicit choices become agy settings', () => {
  assert.deepEqual(agySettingsFromConfig({}), {});
  assert.deepEqual(agySettingsFromConfig({
    [AGY_SANDBOX_OPTION]: AGY_SETTINGS, [AGY_TOOL_PERMISSION_OPTION]: null, [AGY_OUTSIDE_FILES_OPTION]: AGY_SETTINGS,
  }), {});
  assert.deepEqual(agySettingsFromConfig({
    [AGY_SANDBOX_OPTION]: 'on', [AGY_TOOL_PERMISSION_OPTION]: 'always-proceed', [AGY_OUTSIDE_FILES_OPTION]: 'allow',
  }), { enableTerminalSandbox: true, toolPermission: 'always-proceed', allowNonWorkspaceAccess: true });
  assert.deepEqual(agySettingsFromConfig({ [AGY_SANDBOX_OPTION]: 'off', [AGY_OUTSIDE_FILES_OPTION]: 'ask' }), {
    enableTerminalSandbox: false, allowNonWorkspaceAccess: false,
  });
  for (const values of [
    { [AGY_TOOL_PERMISSION_OPTION]: 'strict' },
    { [AGY_SANDBOX_OPTION]: true },
    { [AGY_OUTSIDE_FILES_OPTION]: 'yes' },
  ]) {
    assert.throws(() => agySettingsFromConfig(values), (error: unknown) => (
      error instanceof ConfigValidationError && error.domainCode === 'CONFIG_VALUE_INVALID'
    ));
  }
});

test('a bot conversation never asks, whatever the options; other chats get exactly their choices', () => {
  const chosen = { [AGY_TOOL_PERMISSION_OPTION]: 'request-review', [AGY_OUTSIDE_FILES_OPTION]: 'ask' };
  assert.deepEqual(agyLaunchProfile(chosen, true), { neverAsk: true });
  assert.deepEqual(agyLaunchProfile({}, true), { neverAsk: true });
  assert.deepEqual(agyLaunchProfile(chosen, false), {
    settings: { toolPermission: 'request-review', allowNonWorkspaceAccess: false },
  });
  assert.deepEqual(agyLaunchProfile({ [AGY_SANDBOX_OPTION]: AGY_SETTINGS }, false), {});
  assert.throws(() => agyLaunchProfile({ [AGY_TOOL_PERMISSION_OPTION]: 'strict' }, true), ConfigValidationError);
  assert.deepEqual(splitAgyConfig({ model: 'gemini-x', [AGY_SANDBOX_OPTION]: 'on' }), {
    native: { model: 'gemini-x' }, agy: { [AGY_SANDBOX_OPTION]: 'on' },
  });
});

test('equal launch profiles share a key in any order; the plain one is empty', () => {
  assert.equal(agyLaunchKey(undefined), PLAIN_AGY_LAUNCH_KEY);
  assert.equal(agyLaunchKey({ settings: {} }), PLAIN_AGY_LAUNCH_KEY);
  assert.equal(
    agyLaunchKey({ settings: { toolPermission: 'always-proceed', enableTerminalSandbox: true } }),
    agyLaunchKey({ settings: { enableTerminalSandbox: true, toolPermission: 'always-proceed' } }),
  );
  assert.notEqual(agyLaunchKey({ neverAsk: true }), PLAIN_AGY_LAUNCH_KEY);
  assert.notEqual(agyLaunchKey({ settings: { enableTerminalSandbox: true } }), agyLaunchKey({ settings: { enableTerminalSandbox: false } }));
});

class LaneDouble implements AgyLaneService {
  sink: (event: ServiceEvent) => void = () => {};
  autoAllow: AutoAllowPolicy | null = null;
  readonly sessions = new Map<string, ServiceSession>();
  readonly calls: string[] = [];
  initializes = 0;
  closes = 0;
  releases = 0;
  failCreate = false;
  constructor(readonly profile: AgyLaunchProfile) {}
  setEventSink(sink: (event: ServiceEvent) => void) { this.sink = sink; }
  setAutoAllow(policy: AutoAllowPolicy | null) { this.autoAllow = policy; }
  async initialize(): Promise<InitializeResponse> {
    this.initializes += 1;
    return { protocolVersion: 1, authMethods: [], agentCapabilities: {} };
  }
  async createSession(input: CreateServiceSession): Promise<ServiceSession> {
    this.calls.push(`create:${input.sessionId}`);
    assert.equal('launch' in input, false);
    if (this.failCreate) throw new Error('attach failed');
    const session: ServiceSession = {
      id: input.sessionId, nativeSessionId: `native-${input.sessionId}`, cwd: input.cwd, state: 'idle',
      activeTurnId: null, configOptions: [], lastError: null, createdAt: '', updatedAt: '',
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
  async startTurn(input: StartServiceTurn) { this.calls.push(`turn:${input.sessionId}`); return { turnId: input.turnId }; }
  async interruptTurn(sessionId: string) { this.calls.push(`interrupt:${sessionId}`); }
  async steerTurn(params: { sessionId: string }) { this.calls.push(`steer:${params.sessionId}`); }
  respondPermission(params: { sessionId: string }) { this.calls.push(`respond:${params.sessionId}`); }
  async closeSession(id: string) { this.calls.push(`close:${id}`); }
  takeHistory(sessionId: string): NativeHistory | null { this.calls.push(`history:${sessionId}`); return null; }
  async listNativeSessions(): Promise<ListSessionsResponse> { this.calls.push('list'); return { sessions: [] }; }
  async releaseIdle() { this.releases += 1; }
  async close() { this.closes += 1; }
}

function routerFixture() {
  const lanes: LaneDouble[] = [];
  const events: ServiceEvent[] = [];
  const router = new AntigravityLaneRouter((profile) => {
    const lane = new LaneDouble(profile);
    lanes.push(lane);
    return lane;
  });
  router.setEventSink(event => events.push(event));
  const laneOf = (profile: AgyLaunchProfile) => lanes.find(lane => agyLaunchKey(lane.profile) === agyLaunchKey(profile));
  return { router, lanes, events, laneOf };
}

const ASK: AgyLaunchProfile = { settings: { toolPermission: 'request-review' } };
const BOT: AgyLaunchProfile = { neverAsk: true };

test('each launch profile runs in an agy process of its own and every call reaches the session\'s', async () => {
  const { router, lanes, laneOf } = routerFixture();
  const policy: AutoAllowPolicy = () => false;
  router.setAutoAllow(policy);
  await router.initialize();
  assert.equal(lanes.length, 1);
  assert.deepEqual(lanes[0]?.profile, {});
  await router.createSession({ sessionId: 'user-1', cwd: '/tmp', launch: ASK });
  await router.createSession({ sessionId: 'user-2', cwd: '/tmp', launch: { settings: { toolPermission: 'request-review' } } });
  await router.createSession({ sessionId: 'bot', cwd: '/tmp', launch: BOT });
  await router.createSession({ sessionId: 'plain', cwd: '/tmp' });
  assert.equal(router.laneCount, 3);
  assert.deepEqual(laneOf(ASK)?.calls, ['create:user-1', 'create:user-2']);
  assert.deepEqual(laneOf(BOT)?.calls, ['create:bot']);
  assert.deepEqual(laneOf({})?.calls, ['create:plain']);
  for (const lane of lanes) assert.equal(lane.autoAllow, policy);
  await router.startTurn({ sessionId: 'bot', turnId: 't', prompt: [] });
  await router.steerTurn({ sessionId: 'bot', turnId: 't', prompt: [] });
  router.respondPermission({ sessionId: 'user-2', interactionId: 'i', optionId: 'allow' });
  await router.interruptTurn('user-1', 't');
  router.takeHistory('user-1');
  await router.closeSession('bot');
  await router.listNativeSessions();
  assert.equal(router.getSession('user-2').id, 'user-2');
  assert.deepEqual(laneOf(BOT)?.calls, ['create:bot', 'turn:bot', 'steer:bot', 'close:bot']);
  assert.deepEqual(laneOf(ASK)?.calls.slice(2), ['respond:user-2', 'interrupt:user-1', 'history:user-1']);
  assert.deepEqual(laneOf({})?.calls, ['create:plain', 'list']);
  assert.throws(() => router.getSession('missing'), /not attached/);
  assert.equal(router.takeHistory('missing'), null);
  await router.initialize(BOT);
  assert.equal(laneOf(BOT)?.initializes, 1);
  await router.close();
  assert.deepEqual(lanes.map(lane => lane.closes), [1, 1, 1]);
  await assert.rejects(() => router.createSession({ sessionId: 'late', cwd: '/tmp', launch: { settings: { enableTerminalSandbox: true } } }), /closing/);
});

test('a stopped agy process names only its own sessions', async () => {
  const { router, events, laneOf } = routerFixture();
  await router.createSession({ sessionId: 'user', cwd: '/tmp' });
  await router.createSession({ sessionId: 'bot-a', cwd: '/tmp', launch: BOT });
  await router.createSession({ sessionId: 'bot-b', cwd: '/tmp', launch: BOT });
  events.length = 0;
  laneOf(BOT)?.sink({ kind: 'runtime.stopped', event: { code: 1, signal: null, expected: false } });
  assert.deepEqual(events, [{
    kind: 'runtime.stopped', event: { code: 1, signal: null, expected: false }, sessionIds: ['bot-a', 'bot-b'],
  }]);
  // A session re-created in another process no longer belongs to the first.
  await router.createSession({ sessionId: 'bot-a', cwd: '/tmp' });
  events.length = 0;
  const stale = laneOf(BOT)!.getSession('bot-a');
  laneOf(BOT)?.sink({ kind: 'session.changed', session: { ...stale, state: 'stale' } });
  laneOf(BOT)?.sink({ kind: 'turn.started', sessionId: 'bot-a', turnId: 'old' });
  laneOf(BOT)?.sink({ kind: 'runtime.stopped', event: { code: 0, signal: null, expected: true } });
  assert.deepEqual(events, [{ kind: 'runtime.stopped', event: { code: 0, signal: null, expected: true }, sessionIds: ['bot-b'] }]);
});

test('a process started only for a session that failed to attach is stopped; the plain one stays', async () => {
  const { router, laneOf } = routerFixture();
  await router.initialize();
  laneOf({})!.failCreate = true;
  await assert.rejects(() => router.createSession({ sessionId: 'a', cwd: '/tmp' }), /attach failed/);
  assert.equal(laneOf({})?.releases, 0);
  await router.initialize(ASK);
  laneOf(ASK)!.failCreate = true;
  await assert.rejects(() => router.createSession({ sessionId: 'b', cwd: '/tmp', launch: ASK }), /attach failed/);
  assert.equal(laneOf(ASK)?.releases, 1);
  laneOf(ASK)!.failCreate = false;
  await router.createSession({ sessionId: 'c', cwd: '/tmp', launch: ASK });
  assert.equal(laneOf(ASK)?.releases, 1);
});
