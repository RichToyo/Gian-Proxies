/**
 * Fake `kimi acp` (Kimi Code's ACP server) for the Gian tools lane tests.
 *
 * Shapes follow kimi-code 2.8.1 acp-server (checked against the real
 * binary): initialize advertises `mcpCapabilities.http` and
 * `sessionCapabilities.resume/close`; `session/new|resume` take per-session
 * `mcpServers` ({type:'http', name, url, headers:[{name, value}]}), each
 * session connects only its own servers (real Streamable HTTP POSTs with the
 * given headers); the `/mcp` built-in prints
 * `- <name> (http): <status>, <n> tools[ — <error>]`; a busy session answers
 * -32600 with data.code `turn.agent_busy`; an unknown session -32602
 * `Unknown sessionId: <id>`.
 *
 * Session ids (never servers or headers) persist in
 * `$KIMI_CODE_HOME/fake-acp-sessions.json` so a restarted child can resume.
 * Requests are logged to FAKE_LOG without header values.
 */

import fs from 'node:fs';
import path from 'node:path';
import { createInterface } from 'node:readline';

const scenario = process.env.FAKE_SCENARIO ? JSON.parse(fs.readFileSync(process.env.FAKE_SCENARIO, 'utf8')) : {};
const acpScenario = scenario.acp ?? {};
const logPath = process.env.FAKE_LOG;
const log = (entry) => { if (logPath) fs.appendFileSync(logPath, `${JSON.stringify({ pid: process.pid, ...entry })}\n`); };
const home = process.env.KIMI_CODE_HOME ?? '/tmp';
const storePath = path.join(home, 'fake-acp-sessions.json');
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

function known() {
  try { return JSON.parse(fs.readFileSync(storePath, 'utf8')); } catch { return []; }
}
function remember(id, cwd) {
  fs.mkdirSync(home, { recursive: true });
  fs.writeFileSync(storePath, JSON.stringify([...known().filter((entry) => entry.id !== id), { id, cwd }]));
}
function forget(id) {
  fs.writeFileSync(storePath, JSON.stringify(known().filter((entry) => entry.id !== id)));
}

let nextOutgoing = 1;
const outgoing = new Map();
const write = (message) => process.stdout.write(`${JSON.stringify({ jsonrpc: '2.0', ...message })}\n`);
const notify = (sessionId, update) => write({ method: 'session/update', params: { sessionId, update } });
const askClient = (method, params) => new Promise((resolve) => {
  const id = nextOutgoing++;
  outgoing.set(id, resolve);
  write({ id, method, params });
});

/** Open sessions in this process: id -> { servers, mcp: Map(name -> state), prompt }. */
const open = new Map();
let counter = 0;

async function mcpPost(server, body, sessionHeader) {
  const headers = { 'content-type': 'application/json', accept: 'application/json, text/event-stream' };
  for (const header of server.headers ?? []) headers[header.name] = header.value;
  if (sessionHeader) headers['mcp-session-id'] = sessionHeader;
  const response = await fetch(server.url, { method: 'POST', headers, body: JSON.stringify(body) });
  const text = await response.text();
  if (!response.ok) throw new Error(`Streamable HTTP error: Error POSTing to endpoint: ${text}`);
  return { json: text ? JSON.parse(text) : null, sessionHeader: response.headers.get('mcp-session-id') ?? sessionHeader };
}

function connect(server) {
  const state = { status: 'pending', tools: [], error: null, sessionHeader: null };
  state.ready = (async () => {
    if (acpScenario.connectDelayMs) await sleep(acpScenario.connectDelayMs);
    try {
      const init = await mcpPost(server, { jsonrpc: '2.0', id: 1, method: 'initialize', params: { protocolVersion: '2025-06-18', capabilities: {}, clientInfo: { name: 'fake-kimi', version: '0' } } });
      state.sessionHeader = init.sessionHeader;
      await mcpPost(server, { jsonrpc: '2.0', method: 'notifications/initialized' }, state.sessionHeader);
      const list = await mcpPost(server, { jsonrpc: '2.0', id: 2, method: 'tools/list', params: {} }, state.sessionHeader);
      state.tools = list.json?.result?.tools ?? [];
      state.status = 'connected';
    } catch (error) {
      state.status = 'failed';
      state.error = error instanceof Error ? error.message : String(error);
    }
  })();
  return state;
}

function openSession(id, servers) {
  const previous = open.get(id);
  if (previous?.prompt) previous.prompt.finish({ stopReason: 'cancelled' });
  const session = { id, servers, mcp: new Map(servers.map((server) => [server.name, connect(server)])), prompt: null, mode: 'default', model: 'fake/model' };
  open.set(id, session);
  return session;
}

function configOptions(session) {
  return [
    { type: 'select', id: 'model', name: 'Model', category: 'model', currentValue: session.model, options: [{ value: session.model, name: session.model }] },
    ...(session.thinking ? [{ type: 'select', id: 'thinking', name: 'Thinking', category: 'thought_level', currentValue: session.thinking, options: [{ value: session.thinking, name: session.thinking }] }] : []),
    { type: 'select', id: 'mode', name: 'Mode', category: 'mode', currentValue: session.mode, options: ['default', 'plan', 'auto', 'yolo'].map((value) => ({ value, name: value })) },
  ];
}
const activated = (session) => ({ configOptions: configOptions(session), modes: { currentModeId: session.mode, availableModes: [] } });

class RpcError extends Error {
  constructor(code, message, data) { super(message); this.code = code; this.data = data; }
}
function requireOpen(id) {
  const session = open.get(id);
  if (!session) throw new RpcError(-32602, `Unknown sessionId: ${id}`);
  return session;
}

async function runPrompt(session, blocks) {
  const text = blocks.map((block) => (block.type === 'text' ? block.text : `[${block.type}:${block.uri ?? block.mimeType ?? ''}]`)).join('\n');
  log({ kind: 'acp.prompt', sessionId: session.id, text });
  if (text === '/mcp') {
    if (acpScenario.mcpReportWaits !== false) await Promise.all([...session.mcp.values()].map((state) => state.ready));
    const lines = [...session.mcp.entries()].map(([name, state]) => `- ${name} (http): ${state.status}, ${state.tools.length} tools${state.error ? ` — ${state.error}` : ''}`);
    notify(session.id, { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: lines.length ? `MCP servers (${lines.length}):\n${lines.join('\n')}` : 'No MCP servers configured.' } });
    return { stopReason: 'end_turn' };
  }
  if (text.startsWith('/')) {
    notify(session.id, { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: `Unknown ACP command: ${text.split(' ')[0]}.` } });
    return { stopReason: 'end_turn' };
  }
  if (text.includes('crash now')) process.exit(9);
  let cancelled = false;
  const cancel = new Promise((resolve) => { session.prompt.cancel = () => { cancelled = true; resolve(); }; });
  const wait = /wait (\d+)/.exec(text);
  if (text.includes('wait forever')) { await cancel; return { stopReason: 'cancelled' }; }
  if (wait) { await Promise.race([sleep(Number(wait[1])), cancel]); if (cancelled) return { stopReason: 'cancelled' }; }
  if (text.includes('call gian')) {
    const [name, state] = [...session.mcp.entries()][0] ?? [];
    const server = session.servers.find((candidate) => candidate.name === name);
    const tool = state?.tools[0]?.name ?? 'missing';
    const toolCallId = `call-${++counter}`;
    notify(session.id, { sessionUpdate: 'tool_call', toolCallId, title: `mcp__${name ?? 'none'}__${tool}`, kind: 'other', status: 'pending', rawInput: { text: 'hello' } });
    notify(session.id, { sessionUpdate: 'tool_call_update', toolCallId, status: 'in_progress' });
    try {
      if (!server || state.status !== 'connected') throw new Error('Tool not found');
      const result = await mcpPost(server, { jsonrpc: '2.0', id: 3, method: 'tools/call', params: { name: tool, arguments: { text: 'hello' } } }, state.sessionHeader);
      const output = result.json?.result?.content?.[0]?.text ?? '';
      notify(session.id, { sessionUpdate: 'tool_call_update', toolCallId, status: 'completed', content: [{ type: 'content', content: { type: 'text', text: output } }] });
      notify(session.id, { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: `tool said: ${output}` } });
    } catch (error) {
      notify(session.id, { sessionUpdate: 'tool_call_update', toolCallId, status: 'failed', content: [{ type: 'content', content: { type: 'text', text: String(error.message ?? error) } }] });
      notify(session.id, { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: 'tool failed' } });
    }
    return { stopReason: 'end_turn' };
  }
  if (text.includes('ask permission')) {
    const answer = askClient('session/request_permission', {
      sessionId: session.id,
      toolCall: { toolCallId: `perm-${++counter}`, title: 'Run fake command', content: [{ type: 'content', content: { type: 'text', text: 'Allow the fake command?' } }] },
      options: [{ optionId: 'approve_once', name: 'Approve once', kind: 'allow_once' }, { optionId: 'reject', name: 'Reject', kind: 'reject_once' }],
    });
    const response = await Promise.race([answer, cancel.then(() => null)]);
    if (response === null || cancelled) return { stopReason: 'cancelled' };
    const outcome = response.outcome ?? {};
    notify(session.id, { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: `permission: ${outcome.optionId ?? outcome.outcome}` } });
    return { stopReason: 'end_turn' };
  }
  notify(session.id, { sessionUpdate: 'agent_thought_chunk', content: { type: 'text', text: 'thinking' } });
  notify(session.id, { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text: `echo: ${text}` } });
  notify(session.id, { sessionUpdate: 'usage_update', used: 1000, size: 128000 });
  return { stopReason: 'end_turn' };
}

const handlers = {
  async initialize(params) {
    log({ kind: 'acp.initialize', protocolVersion: params.protocolVersion });
    return {
      protocolVersion: 1,
      agentCapabilities: {
        loadSession: true,
        promptCapabilities: { image: true, embeddedContext: true },
        mcpCapabilities: { http: acpScenario.noHttpMcp !== true, sse: true },
        sessionCapabilities: { ...(acpScenario.noResume ? {} : { resume: {} }), close: {}, list: {} },
      },
      agentInfo: { name: 'Kimi Code CLI', version: scenario.version ?? '2.7.2' },
      authMethods: [],
    };
  },
  async 'session/new'(params) {
    const id = `acp_fake_${process.pid}_${++counter}`;
    remember(id, params.cwd);
    return { sessionId: id, ...activated(openSession(id, params.mcpServers ?? [])) };
  },
  async 'session/resume'(params) {
    if (!known().some((entry) => entry.id === params.sessionId)) throw new RpcError(-32602, `Unknown sessionId: ${params.sessionId}`, { sessionId: params.sessionId });
    return activated(openSession(params.sessionId, params.mcpServers ?? []));
  },
  async 'session/prompt'(params) {
    const session = requireOpen(params.sessionId);
    if (session.prompt) throw new RpcError(-32600, 'Another turn is active', { code: 'turn.agent_busy' });
    let finish;
    const settled = new Promise((resolve) => { finish = resolve; });
    session.prompt = { finish, cancel: () => undefined };
    void runPrompt(session, params.prompt ?? []).then(finish, (error) => finish({ error }));
    const result = await settled;
    if (open.get(session.id) === session && session.prompt?.finish === finish) session.prompt = null;
    if (result.error) throw result.error;
    return result;
  },
  async 'session/set_mode'(params) {
    const session = requireOpen(params.sessionId);
    log({ kind: 'acp.config', sessionId: params.sessionId, configId: 'mode', value: params.modeId });
    session.mode = params.modeId;
    return {};
  },
  async 'session/set_config_option'(params) {
    const session = requireOpen(params.sessionId);
    log({ kind: 'acp.config', sessionId: params.sessionId, configId: params.configId, value: params.value });
    if (params.configId === 'model') {
      if (params.value === 'bad-model') throw new RpcError(-32602, `Unknown model: ${params.value}`);
      session.model = params.value;
    } else if (params.configId === 'thinking') session.thinking = params.value;
    else if (params.configId === 'mode') session.mode = params.value;
    else throw new RpcError(-32602, `Unknown configId: ${params.configId}`);
    return { configOptions: configOptions(session) };
  },
  async 'session/close'(params) {
    const session = open.get(params.sessionId);
    if (session?.prompt) { session.prompt.cancel(); session.prompt.finish({ stopReason: 'cancelled' }); }
    open.delete(params.sessionId);
    return {};
  },
  async 'session/delete'(params) {
    open.delete(params.sessionId);
    forget(params.sessionId);
    return {};
  },
};

log({ kind: 'acp.start', kimiCodeHome: process.env.KIMI_CODE_HOME ?? null });
const reader = createInterface({ input: process.stdin, crlfDelay: Infinity });
reader.on('line', (line) => {
  let message;
  try { message = JSON.parse(line); } catch { return; }
  if (message.method === undefined && outgoing.has(message.id)) {
    const resolve = outgoing.get(message.id);
    outgoing.delete(message.id);
    resolve(message.result ?? {});
    return;
  }
  if (message.method === 'session/cancel') {
    log({ kind: 'acp.cancel', sessionId: message.params?.sessionId });
    open.get(message.params?.sessionId)?.prompt?.cancel();
    return;
  }
  const params = message.params ?? {};
  log({ kind: 'acp.request', method: message.method, sessionId: params.sessionId ?? null,
    mcpServers: Array.isArray(params.mcpServers) ? params.mcpServers.map((server) => ({ type: server.type, name: server.name, url: server.url, headerNames: (server.headers ?? []).map((header) => header.name) })) : undefined });
  const handler = handlers[message.method];
  if (!handler) { write({ id: message.id, error: { code: -32601, message: `Method not found: ${message.method}` } }); return; }
  handler(params).then(
    (result) => write({ id: message.id, result }),
    (error) => write({ id: message.id, error: { code: error.code ?? -32603, message: error.message, ...(error.data !== undefined ? { data: error.data } : {}) } }),
  );
});
reader.on('close', () => process.exit(0));
