/** Gian tools (Host `hostServices`) on ZCode: the capability the Host waits
 *  for, the session-scoped HTTP MCP entries ZCode receives (with headers),
 *  and that every attach, restore and fork ends with a session runtime
 *  built with exactly the credential the Host sent. The fake app-server
 *  mirrors ZCode 0.17.1: `mcpServers` count only when a runtime is built. */

import { test } from 'node:test';
import { strict as assert } from 'node:assert';

import { startHarness, type Harness } from './harness.js';

const WS = { cwd: '/tmp/zcode-ws', roots: ['/tmp/zcode-ws'] };
const URL = 'http://127.0.0.1:4555/mcp/session';

function gian(token: string | null): Record<string, unknown> {
  return {
    id: 'gian',
    protocol: 'mcp',
    transport: {
      type: 'streamable-http',
      url: URL,
      ...(token === null ? {} : { headers: { Authorization: `Bearer ${token}` } }),
    },
  };
}

function entry(token: string | null): Record<string, unknown> {
  return {
    name: 'gian',
    type: 'http',
    url: URL,
    headers: token === null ? [] : [{ name: 'Authorization', value: `Bearer ${token}` }],
    isolation: 'session',
  };
}

async function initialize(harness: Harness): Promise<Record<string, unknown>> {
  const response = await harness.request('initialize', {
    protocol: { name: 'gian.proxy', versions: ['2.3'] },
    host: { name: 'Gian', version: '0.0.0-test' },
  });
  assert.equal(response.kind, 'result', JSON.stringify(response.payload));
  return (response.payload as { result: Record<string, unknown> }).result;
}

type Session = { id: string; streamId: string; nativeSession: { id: string } };

async function create(harness: Harness, params: Record<string, unknown>): Promise<Session> {
  const created = await harness.request('session.create', { workspace: WS, config: {}, ...params });
  assert.equal(created.kind, 'result', JSON.stringify(created.payload));
  return (created.payload as { result: { session: Session } }).result.session;
}

function domainCode(line: { payload: Record<string, unknown> }): string | undefined {
  return (line.payload as { error?: { data?: { domainCode?: string } } }).error?.data?.domainCode;
}

/** The MCP servers the fake built each runtime with, in order. */
function builds(harness: Harness, sessionId?: string): Array<{ sessionId: string; mcpServers: unknown }> {
  return harness.fakeLog()
    .filter((line) => line.kind === 'runtime-built')
    .map((line) => ({ sessionId: line.sessionId as string, mcpServers: line.mcpServers }))
    .filter((line) => sessionId === undefined || line.sessionId === sessionId);
}

function requests(harness: Harness, method: string): Array<Record<string, unknown>> {
  return harness.fakeLog()
    .filter((line) => line.kind === 'request' && line.method === method)
    .map((line) => line.params as Record<string, unknown>);
}

function v4(harness: Harness, type: string): Array<Record<string, unknown>> {
  return requests(harness, 'v4/command').filter((params) => params.type === type);
}

test('initialize declares integration.mcp.streamableHttp, so the Host sends the Gian tools', async () => {
  const harness = startHarness({ scenario: {} });
  try {
    const result = await initialize(harness);
    const capabilities = result.capabilities as Record<string, unknown>;
    assert.equal(capabilities['integration.mcp.streamableHttp'], 1);
  } finally {
    await harness.close();
  }
});

test('session.create turns hostServices into a session-scoped HTTP MCP server with its headers', async () => {
  const harness = startHarness({ scenario: {} });
  try {
    await initialize(harness);
    const session = await create(harness, { sessionId: 's_bot', hostServices: [gian('t1')] });
    const [command] = v4(harness, 'createSession');
    assert.deepEqual((command!.payload as Record<string, unknown>).mcpServers, [entry('t1')]);
    assert.deepEqual(builds(harness, session.nativeSession.id).map((b) => b.mcpServers), [[entry('t1')]],
      'the runtime is built once, with the Host credential');

    // ZCode requires `headers` on an HTTP entry, even when the Host sends none.
    await create(harness, { sessionId: 's_bare', hostServices: [gian(null)] });
    const bare = v4(harness, 'createSession')[1]!;
    assert.deepEqual((bare.payload as Record<string, unknown>).mcpServers, [entry(null)]);

    // A session without hostServices keeps ZCode's own MCP config.
    await create(harness, { sessionId: 's_plain' });
    const plain = v4(harness, 'createSession')[2]!;
    assert.equal((plain.payload as Record<string, unknown>).mcpServers, undefined);
  } finally {
    await harness.close();
  }
});

test('hostServices other than Streamable HTTP MCP are refused before ZCode is asked', async () => {
  const harness = startHarness({ scenario: {} });
  try {
    await initialize(harness);
    const invalid: Array<Record<string, unknown>> = [
      { id: 'gian', protocol: 'mcp', transport: { type: 'stdio', url: URL } },
      { id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: 'file:///tmp/mcp' } },
      { id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url: URL, headers: { Authorization: 7 } } },
      { id: '../gian', protocol: 'mcp', transport: { type: 'streamable-http', url: URL } },
    ];
    for (const [index, service] of invalid.entries()) {
      const refused = await harness.request('session.create', {
        sessionId: `s_bad_${index}`, workspace: WS, config: {}, hostServices: [service],
      });
      assert.equal(refused.kind, 'error', JSON.stringify(service));
    }
    const duplicate = await harness.request('session.create', {
      sessionId: 's_dup', workspace: WS, config: {}, hostServices: [gian('a'), gian('b')],
    });
    assert.equal(duplicate.kind, 'error');
    assert.equal(v4(harness, 'createSession').length, 0, 'nothing reached ZCode');
  } finally {
    await harness.close();
  }
});

test('re-attaching after close rebuilds the loaded runtime with the new credential', async () => {
  const harness = startHarness({ scenario: {} });
  try {
    await initialize(harness);
    // Another chat in the same workspace keeps its ZCode app-server running,
    // so the closed session's runtime stays loaded.
    await create(harness, { sessionId: 's_keeper' });
    const first = await create(harness, { sessionId: 's_bot', hostServices: [gian('t1')] });
    const nativeId = first.nativeSession.id;
    const closed = await harness.request('session.close', { sessionId: 's_bot', streamId: first.streamId });
    assert.equal(closed.kind, 'result');
    // The Host issues a new credential for the next attach.
    await create(harness, { sessionId: 's_bot', nativeSession: { id: nativeId }, hostServices: [gian('t2')] });
    assert.deepEqual(builds(harness, nativeId).map((b) => b.mcpServers), [[entry('t1')], [entry('t2')]],
      'the runtime that kept the old credential was rebuilt with the new one');
    assert.equal(requests(harness, 'session/lifecycle/stop').length, 1);

    // The same credential again: nothing to rebuild.
    const second = (await harness.request('session.get', { sessionId: 's_bot' })).payload as
      { result: { session: Session } };
    await harness.request('session.close', { sessionId: 's_bot', streamId: second.result.session.streamId });
    await create(harness, { sessionId: 's_bot', nativeSession: { id: nativeId }, hostServices: [gian('t2')] });
    assert.equal(requests(harness, 'session/lifecycle/stop').length, 1);
    assert.equal(builds(harness, nativeId).length, 2);

    // Attached again without Gian tools: the bot credential does not stay behind.
    const third = (await harness.request('session.get', { sessionId: 's_bot' })).payload as
      { result: { session: Session } };
    await harness.request('session.close', { sessionId: 's_bot', streamId: third.result.session.streamId });
    await create(harness, { sessionId: 's_bot', nativeSession: { id: nativeId } });
    assert.deepEqual(builds(harness, nativeId).at(-1)!.mcpServers, null);
  } finally {
    await harness.close();
  }
});

test('a replayed session.create with another credential is a conflict, not a silent no-op', async () => {
  const harness = startHarness({ scenario: {} });
  try {
    await initialize(harness);
    await create(harness, { sessionId: 's_bot', hostServices: [gian('t1')] });
    const same = await harness.request('session.create', {
      sessionId: 's_bot', workspace: WS, config: {}, hostServices: [gian('t1')],
    });
    assert.equal(same.kind, 'result');
    const other = await harness.request('session.create', {
      sessionId: 's_bot', workspace: WS, config: {}, hostServices: [gian('t9')],
    });
    assert.equal(other.kind, 'error');
    assert.equal(domainCode(other), 'CONFLICT');
  } finally {
    await harness.close();
  }
});

test('a restored session (Proxy restart) gets the Gian tools the Host sends now', async () => {
  const harness = startHarness({
    scenario: {
      knownSessions: ['sess_restored_1'],
      seedOwnership: { sessionId: 's_restored', nativeSessionId: 'sess_restored_1', state: 'idle-owned' },
    },
  });
  try {
    await initialize(harness);
    await create(harness, {
      sessionId: 's_restored', nativeSession: { id: 'sess_restored_1' }, hostServices: [gian('t3')],
    });
    const [resume] = requests(harness, 'session/resume');
    assert.deepEqual(resume!.mcpServers, [entry('t3')]);
    assert.deepEqual(builds(harness, 'sess_restored_1').map((b) => b.mcpServers), [[entry('t3')]]);
  } finally {
    await harness.close();
  }
});

const FORK_ROWS = [
  { rowId: 1, turnId: 'pt_1', entityId: 'ent_1', kind: 'turnHeader', state: 'completedSuccess' },
  { rowId: 2, turnId: 'pt_1', entityId: 'ent_2', kind: 'assistantText', state: 'complete', text: 'answer', actions: { canFork: true } },
];

test('a fork carries only the Gian tools its own request names', async () => {
  const harness = startHarness({ scenario: { rows: FORK_ROWS } });
  try {
    await initialize(harness);
    const parent = await create(harness, { sessionId: 's_bot', hostServices: [gian('parent')] });

    const plain = await harness.request('session.fork', {
      sourceSessionId: 's_bot', sourceStreamId: parent.streamId, sessionId: 's_fork_plain', anchor: { type: 'head' },
    });
    assert.equal(plain.kind, 'result', JSON.stringify(plain.payload));
    const plainChild = (plain.payload as { result: { session: Session } }).result.session.nativeSession.id;
    assert.deepEqual(builds(harness, plainChild).map((b) => b.mcpServers), [null],
      'the parent credential is not inherited');

    const withTools = await harness.request('session.fork', {
      sourceSessionId: 's_bot', sourceStreamId: parent.streamId, sessionId: 's_fork_tools', anchor: { type: 'head' },
      hostServices: [gian('child')],
    });
    assert.equal(withTools.kind, 'result', JSON.stringify(withTools.payload));
    const toolsChild = (withTools.payload as { result: { session: Session } }).result.session.nativeSession.id;
    assert.notEqual(toolsChild, plainChild, 'a second fork of the same head is a new child');
    assert.deepEqual(builds(harness, toolsChild).map((b) => b.mcpServers), [null, [entry('child')]]);

    const ids = v4(harness, 'forkAssistant').map((params) => params.commandId);
    assert.equal(new Set(ids).size, 2, 'each fork request is its own ZCode command');
  } finally {
    await harness.close();
  }
});

test('a native session ZCode no longer has is NATIVE_SESSION_NOT_FOUND, and a new one can be created', async () => {
  const harness = startHarness({ scenario: { behavior: { dropOnStop: true } } });
  try {
    await initialize(harness);
    await create(harness, { sessionId: 's_keeper' });
    const first = await create(harness, { sessionId: 's_bot', hostServices: [gian('t1')] });
    await harness.request('session.close', { sessionId: 's_bot', streamId: first.streamId });
    // An unprompted draft is dropped when its runtime is unloaded.
    const missing = await harness.request('session.create', {
      sessionId: 's_bot', workspace: WS, config: {}, nativeSession: { id: first.nativeSession.id }, hostServices: [gian('t2')],
    });
    assert.equal(missing.kind, 'error');
    assert.equal(domainCode(missing), 'NATIVE_SESSION_NOT_FOUND');

    // What the Host does next: continue on a new native session.
    const fresh = await create(harness, { sessionId: 's_bot', hostServices: [gian('t2')] });
    assert.notEqual(fresh.nativeSession.id, first.nativeSession.id);
    const ids = v4(harness, 'createSession').map((params) => params.commandId);
    assert.equal(new Set(ids).size, 3, 'the second create is a new ZCode command, not a replay of the first');
  } finally {
    await harness.close();
  }
});
