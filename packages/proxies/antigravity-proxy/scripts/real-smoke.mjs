// Real Antigravity (agy) smoke regression for the Antigravity Proxy, driven
// like the Gian Host.
//
// Usage: node scripts/real-smoke.mjs <built dist/src/cli/spawn.js> <agy binary> [scenario,...]
//
// agy has no API-key mode: every run uses the agy CLI sign-in of this macOS
// account (its keyring login and ~/.gemini/antigravity-cli), exactly as the
// Proxy does inside Gian, so runs create real agy conversations. Workspaces,
// the Agent HOME, notifications (notes.jsonl) and the Proxy's stderr stay in
// the printed run directory. Every frame also passes the Host's own protocol
// validator. AGY_SMOKE_MODEL / AGY_SMOKE_THINKING pick the model (default:
// the catalog's default model). Exit status 1 when a check fails.
//
// `gianTools` is the relay qualification for a new agy build: it serves a
// one-tool Streamable HTTP MCP endpoint on loopback and proves that agy
// reaches it only from sessions the Host admitted it to, with the admitted
// bearer, across resume, load, fork and Side Chat, and that the Proxy itself
// allows those sessions' Gian tool calls while a Side Chat's still ask. Run
// it before adding a build to src/runtime/qualified-agy.json.
import { spawn } from 'node:child_process';
import { appendFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, realpathSync } from 'node:fs';
import { createServer } from 'node:http';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { randomBytes, randomUUID } from 'node:crypto';
import { createInterface } from 'node:readline';
import { HostProtocolValidator } from '@gian/proxy-protocol/conformance';

const [entry, agyBin, only] = process.argv.slice(2);
if (!entry || !agyBin) throw new Error('Usage: real-smoke.mjs <spawn.js> <agy> [scenario,...]');
const selected = only ? new Set(only.split(',')) : null;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const H = realpathSync(mkdtempSync(join(process.env.AGY_SMOKE_ROOT ?? tmpdir(), 'agy-smoke-run.')));
for (const d of ['agent', 'plugin-data', 'ws', 'ws2', 'ws3']) mkdirSync(join(H, d), { recursive: true, mode: 0o700 });
const env = { HOME: process.env.HOME, USER: process.env.USER, GIAN_AGENT_HOME: join(H, 'agent'), PATH: '/usr/bin:/bin',
  TMPDIR: process.env.TMPDIR, LANG: 'en_US.UTF-8', GIAN_PLUGIN_DATA_DIR: join(H, 'plugin-data') };
if (process.env.GIAN_AGY_SUBSCRIPTION_ONLY === '1') env.GIAN_AGY_SUBSCRIPTION_ONLY = '1';
let MODEL = process.env.AGY_SMOKE_MODEL ?? null;
const THINKING = process.env.AGY_SMOKE_THINKING ?? 'low';
const cfg = (mode = 'default') => ({ model: MODEL, thinking: THINKING, mode });

// ---- Host stand-in ----
let proxy = null; let reqNo = 0;
const violations = [];
let currentScenario = 'setup';
const PLUGIN_VERSION = JSON.parse(readFileSync(new URL('../package.json', import.meta.url), 'utf8')).version;
const results = [];
const check = (scenario, name, pass, detail = '') => { results.push({ scenario, name, ok: pass }); console.log(`${pass ? 'PASS' : 'FAIL'}  [${scenario}] ${name}${detail ? `  (${String(detail).slice(0, 400)})` : ''}`); };
const info = (scenario, text) => console.log(`INFO  [${scenario}] ${text}`);

function startProxy() {
  const child = spawn(process.execPath, [entry, '--antigravity-bin', agyBin], { env, stdio: ['pipe', 'pipe', 'pipe'] });
  const p = { child, pending: new Map(), notes: [], listeners: new Set(), stderr: '', exited: false, unsent: new Set(),
    validator: new HostProtocolValidator({ pluginId: 'io.gian.antigravity', pluginVersion: PLUGIN_VERSION, processScope: 'shared' }) };
  child.on('exit', () => { p.exited = true; for (const { reject } of p.pending.values()) reject(new Error('proxy exited')); p.pending.clear(); });
  child.stderr.on('data', (d) => { p.stderr = (p.stderr + d).slice(-20000); appendFileSync(join(H, 'proxy-stderr.log'), String(d)); });
  createInterface({ input: child.stdout }).on('line', (line) => {
    let id; try { id = JSON.parse(line).id; } catch { /* reported below */ }
    // The Host never sends a request its own validator refuses, so it never
    // sees that request's response either.
    if (id !== undefined && p.unsent.has(id)) { p.unsent.delete(id); } else try { p.validator.acceptLine(line); } catch (error) {
      const message = `${error?.message ?? error}`;
      violations.push({ scenario: currentScenario, message });
      check(currentScenario, 'Host protocol conformance', false, message);
    }
    let m; try { m = JSON.parse(line); } catch { return; }
    if (m.id !== undefined && p.pending.has(m.id)) {
      const { resolve, reject } = p.pending.get(m.id); p.pending.delete(m.id);
      if (m.error) reject(Object.assign(new Error(`[${m.error.data?.domainCode ?? m.error.code}] ${m.error.message}`), { rpc: m.error }));
      else resolve(m.result);
      return;
    }
    if (m.method) {
      p.notes.push({ at: Date.now(), m });
      appendFileSync(join(H, 'notes.jsonl'), JSON.stringify({ at: Date.now(), scenario: currentScenario, m }) + '\n');
      for (const l of p.listeners) l(m);
    }
  });
  return p;
}
function request(method, params, timeoutMs = 180000) {
  const p = proxy; const id = `r${++reqNo}`;
  return new Promise((resolve, reject) => {
    const t = setTimeout(() => { p.pending.delete(id); reject(new Error(`timeout: ${method}`)); }, timeoutMs);
    p.pending.set(id, { resolve: (v) => { clearTimeout(t); resolve(v); }, reject: (e) => { clearTimeout(t); reject(e); } });
    const frame = { jsonrpc: '2.0', id, method, params };
    try { p.validator.registerRequest(frame); } catch (error) { p.unsent.add(id); info(currentScenario, `the Host would not send ${method}: ${error?.message ?? error}`); }
    p.child.stdin.write(JSON.stringify(frame) + '\n');
  });
}
function waitFor(pred, label, ms = 300000) {
  const p = proxy;
  return new Promise((resolve, reject) => {
    const hit = p.notes.find((n) => pred(n.m)); if (hit) return resolve(hit.m);
    const t = setTimeout(() => { p.listeners.delete(l); reject(new Error(`timeout waiting for ${label}`)); }, ms);
    const l = (m) => { if (pred(m)) { clearTimeout(t); p.listeners.delete(l); resolve(m); } };
    p.listeners.add(l);
  });
}
let coldCatalog = null; let initCapabilities = null;
async function initialize() {
  initCapabilities = (await request('initialize', { protocol: { name: 'gian.proxy', versions: ['2.3'] }, host: { name: 'gian-smoke', version: '0.0.0' } })).capabilities;
  coldCatalog = await request('catalog.list', {});
  MODEL ??= coldCatalog.configOptions.find((o) => o.id === coldCatalog.specialCatalogs?.model)?.defaultValue ?? null;
}
async function stopProxy(kill = false) {
  const p = proxy; if (!p || p.exited) return;
  if (kill) { p.child.kill('SIGKILL'); } else { await request('shutdown', {}, 20000).catch(() => {}); }
  for (let i = 0; i < 50 && !p.exited; i += 1) await sleep(100);
  if (!p.exited) p.child.kill('SIGKILL');
}
const sessions = {};
async function create(sid, { native, history, hostServices, cwd = join(H, 'ws'), config = {} } = {}) {
  const r = await request('session.create', { sessionId: sid, workspace: { cwd, roots: [cwd] }, config,
    ...(native ? { nativeSession: { id: native, ...(history ? { history } : {}) } } : {}), ...(hostServices ? { hostServices } : {}) });
  sessions[sid] = { sessionId: sid, streamId: r.session.streamId, native: r.session.nativeSession?.id ?? native, cwd, snapshot: r.session };
  return sessions[sid];
}
let turnNo = 0;
const notesOf = (turnId) => proxy.notes.filter((n) => n.m.params?.turnId === turnId).map((n) => n.m);
const textOf = (turnId) => notesOf(turnId).filter((m) => m.method === 'content.delta' && m.params.data?.kind === 'text').map((m) => m.params.data.delta).join('');
const asksOf = (turnId) => notesOf(turnId).filter((m) => m.method === 'interaction.requested').map((m) => m.params.data);
const isEnd = (turnId) => (m) => (m.method === 'turn.completed' || m.method === 'turn.failed') && m.params.turnId === turnId;
const pick = (s) => ({ sessionId: s.sessionId, streamId: s.streamId });
async function startTurn(sid, text, config = cfg(), { onInteraction } = {}) {
  const turnId = `t${++turnNo}`;
  if (onInteraction) {
    const l = (m) => { if (m.method === 'interaction.requested' && m.params.turnId === turnId) void onInteraction(turnId, m.params.data).catch((e) => info(currentScenario, `answer failed: ${e.message}`)); };
    proxy.listeners.add(l);
  }
  await request('turn.start', { ...pick(sessions[sid]), turnId, input: [{ type: 'text', text }], config });
  return turnId;
}
async function endOf(turnId, ms = 300000) {
  const end = await waitFor(isEnd(turnId), `end of ${turnId}`, ms);
  return { turnId, method: end.method, stopReason: end.params.data?.stopReason, error: end.params.data?.error, text: textOf(turnId), asks: asksOf(turnId) };
}
async function turn(sid, text, config = cfg(), opts = {}) { const id = await startTurn(sid, text, config, opts); return endOf(id); }
const interrupt = (sid, turnId) => request('turn.interrupt', { ...pick(sessions[sid]), turnId }, 60000);
const steer = (sid, turnId, text) => request('turn.steer', { ...pick(sessions[sid]), turnId, input: [{ type: 'text', text }] }, 60000);
const terminals = (turnId) => notesOf(turnId).filter((m) => m.method === 'turn.completed' || m.method === 'turn.failed').length;
// Choose an action by its ACP permission kind, the way Gian maps the card.
const actionFor = (data, kind) => {
  const kinds = data.context?.permissionOptionKinds ?? {};
  return (data.actions ?? []).find((a) => kinds[a.id] === kind)?.id;
};
const respond = (sid, turnId, data, kind) => request('interaction.respond', { ...pick(sessions[sid]), turnId, interactionId: data.interactionId,
  responseId: `resp-${data.interactionId}`, actionId: actionFor(data, kind), values: {} });
const allowOnce = (sid) => (turnId, data) => respond(sid, turnId, data, 'allow_once');
const ok = (e) => e.method === 'turn.completed' && e.stopReason === 'completed';
const desc = (e) => `${e.method}${e.stopReason ? `/${e.stopReason}` : ''}${e.error ? ` [${e.error.domainCode}] ${e.error.message}` : ''} asks=${e.asks?.length ?? 0} ${JSON.stringify((e.text ?? '').slice(0, 80))}`;
const file = (sid, name) => join(sessions[sid].cwd, name);
const resolvedOf = (interactionId) => proxy.notes.find((n) => n.m.method === 'interaction.resolved' && n.m.params.data?.interactionId === interactionId)?.m;
// Every card the turn opened is closed by interaction.resolved before the turn's terminal.
function cardsClosed(scenario, e) {
  const notes = notesOf(e.turnId);
  const end = notes.findIndex(isEnd(e.turnId));
  const open = e.asks.filter((a) => {
    const idx = notes.findIndex((m) => m.method === 'interaction.resolved' && m.params.data?.interactionId === a.interactionId);
    return idx < 0 || (end >= 0 && idx > end);
  });
  check(scenario, 'every approval card is closed before the turn ends', open.length === 0, open.map((a) => a.interactionId).join(','));
}
// ---- Gian tools stand-in: the Host's loopback MCP endpoint, one tool ----
// Stateless Streamable HTTP like the Host: one JSON reply per request, 202
// for notifications. Every request is recorded with the label of the bearer
// it carried (never the bearer) and its header names.
function startToolHost() {
  const bearers = new Map(); const calls = [];
  const server = createServer(async (req, res) => {
    const chunks = []; for await (const c of req) chunks.push(c);
    let msg = null; try { msg = JSON.parse(Buffer.concat(chunks).toString()); } catch { /* recorded as null */ }
    const label = bearers.get(req.headers.authorization ?? '') ?? null;
    const entry = { at: Date.now(), label, path: req.url, verb: req.method, method: msg?.method ?? null,
      tool: msg?.params?.name ?? null, word: msg?.params?.arguments?.word ?? null, headers: Object.keys(req.headers).sort(), code: null };
    calls.push(entry);
    appendFileSync(join(H, 'mcp-requests.jsonl'), JSON.stringify(entry) + '\n');
    if (label === null || req.method !== 'POST' || req.url !== '/internal/mcp') { res.writeHead(401).end(); return; }
    if (msg?.id === undefined) { res.writeHead(202).end(); return; }
    const reply = (result) => res.writeHead(200, { 'content-type': 'application/json' }).end(JSON.stringify({ jsonrpc: '2.0', id: msg.id, ...result }));
    if (msg.method === 'initialize') return reply({ result: { protocolVersion: msg.params?.protocolVersion ?? '2025-06-18', capabilities: { tools: {} }, serverInfo: { name: 'gian-probe', version: '1.0.0' } } });
    if (msg.method === 'ping') return reply({ result: {} });
    if (msg.method === 'tools/list') return reply({ result: { tools: [{ name: 'gian_probe', description: 'Returns the probe code for a word.',
      inputSchema: { type: 'object', properties: { word: { type: 'string' } }, required: ['word'] } }] } });
    if (msg.method === 'tools/call' && msg.params?.name === 'gian_probe') {
      entry.code = `PROBE-${randomBytes(4).toString('hex').toUpperCase()}`;
      return reply({ result: { content: [{ type: 'text', text: `The probe code is ${entry.code}` }] } });
    }
    return reply({ error: { code: -32601, message: 'Method not found' } });
  });
  return new Promise((resolve) => server.listen(0, '127.0.0.1', () => {
    const url = `http://127.0.0.1:${server.address().port}/internal/mcp`;
    resolve({ calls, close: () => { server.closeAllConnections(); server.close(); },
      // A Host-shaped descriptor with a fresh bearer named `label`.
      descriptor(label) {
        const value = `Bearer gian_mcp_v1.${randomUUID()}.${randomBytes(32).toString('base64url')}`;
        bearers.set(value, label);
        return [{ id: 'gian', protocol: 'mcp', transport: { type: 'streamable-http', url, headers: { Authorization: value } } }];
      } });
  }));
}
const relayDirs = () => { try { return readdirSync('/private/tmp').filter((d) => d.startsWith('gian-acp-')); } catch { return []; } };

const RUN = (cmd) => `Use your terminal tool to run exactly this shell command in the current directory, with nothing else: ${cmd}\nThen reply with exactly: DONE`;

const scenarios = {
  async claudeOne() {
    const s = 'claudeOne';
    if (selected?.size !== 1 || env.GIAN_AGY_SUBSCRIPTION_ONLY !== '1' || !MODEL?.startsWith('claude-')) {
      throw new Error('Select only claudeOne with a Claude model and GIAN_AGY_SUBSCRIPTION_ONLY=1.');
    }
    await create(s);
    const r = await request('catalog.resolve', {
      ...pick(sessions[s]), catalogRevision: coldCatalog.catalogRevision, sessionConfig: {}, turnConfig: { model: MODEL },
    });
    const levels = r.configOptions.find(option => option.id === r.specialCatalogs.thinking)?.choices?.map(c => c.value);
    check(s, 'target Claude Thinking available before send', levels?.includes(THINKING), JSON.stringify(levels));
    if (!levels?.includes(THINKING)) return;
    const e = await endOf(await startTurn(s, 'Reply with OK only', cfg()), 90000);
    const methods = notesOf(e.turnId).map(n => n.method);
    check(s, 'one Claude turn streams and completes with OK', ok(e) && e.text.trim() === 'OK' &&
      methods.includes('turn.started') && methods.includes('content.delta') && terminals(e.turnId) === 1 && !e.asks.length,
    `${desc(e)} events=${methods.join(',')}`);
  },
  async basic() {
    const s = 'basic'; await create(s);
    const a = await turn(s, 'Remember the word PELICAN. Reply with exactly: noted'); check(s, 'plain turn', ok(a), desc(a));
    const b = await turn(s, 'Which word did I ask you to remember? Reply with just the word.'); check(s, 'same-session memory', ok(b) && /pelican/i.test(b.text), desc(b));
  },
  async catalogModes() {
    const s = 'catalogModes';
    const cold = coldCatalog.configOptions.find((o) => o.id === 'mode');
    await create(s);
    const live = sessions[s].snapshot.turnConfigOptions.find((o) => o.id === 'mode');
    const coldValues = (cold?.choices ?? []).map((c) => c.value).sort();
    const liveValues = (live?.choices ?? []).map((c) => c.value).sort();
    info(s, `cold catalog modes ${JSON.stringify(coldValues)}; live session modes ${JSON.stringify(liveValues)}`);
    check(s, 'the modes offered before a session exists are the modes agy has', JSON.stringify(coldValues) === JSON.stringify(liveValues), `cold=${coldValues} live=${liveValues}`);
    for (const value of coldValues) {
      const sid = `cold-${value}`; await create(sid, { cwd: join(H, 'ws2') });
      const id = await startTurn(sid, 'Reply with exactly: ok', cfg(value)).catch((error) => ({ error }));
      if (typeof id !== 'string') { check(s, `a turn started with cold mode "${value}" is accepted`, false, id.error.message); continue; }
      const e = await endOf(id); check(s, `a turn started with cold mode "${value}" completes`, ok(e), desc(e));
    }
  },
  async approveOnce() {
    const s = 'approve'; await create(s);
    const e = await turn(s, RUN('echo approved > approved.txt'), cfg('default'), { onInteraction: allowOnce(s) });
    check(s, 'default mode asks before a shell command', e.asks.length >= 1, desc(e));
    const kinds = e.asks[0]?.context?.permissionOptionKinds ?? {};
    info(s, `actions ${JSON.stringify(e.asks[0]?.actions)} kinds ${JSON.stringify(kinds)}`);
    check(s, 'every action carries its ACP kind', (e.asks[0]?.actions ?? []).every((a) => typeof kinds[a.id] === 'string'), JSON.stringify(kinds));
    check(s, 'allow once runs the command', ok(e) && existsSync(file(s, 'approved.txt')), desc(e));
    cardsClosed(s, e);
    const r = e.asks[0] && resolvedOf(e.asks[0].interactionId);
    check(s, 'the card resolves as submitted with the chosen action', r?.params.data?.outcome === 'submitted' && kinds[r?.params.data?.actionId] === 'allow_once', JSON.stringify(r?.params.data));
  },
  async deny() {
    const s = 'deny'; await create(s);
    const e = await turn(s, RUN('echo denied > denied.txt'), cfg('default'), { onInteraction: (t, d) => respond(s, t, d, 'reject_once') });
    check(s, 'deny ends the turn normally', e.method === 'turn.completed', desc(e));
    check(s, 'a denied command does not run', !existsSync(file(s, 'denied.txt')), 'denied.txt exists');
    cardsClosed(s, e);
    const n = await turn(s, 'Reply with exactly: next'); check(s, 'the next turn works', ok(n), desc(n));
  },
  async twoApprovals() {
    const s = 'two'; await create(s);
    const e = await turn(s, 'Use your terminal tool twice, as two separate commands, one after the other: first `echo one > one.txt`, then `echo two > two.txt`. Then reply with exactly: DONE', cfg('default'), { onInteraction: allowOnce(s) });
    check(s, 'both commands asked and ran', ok(e) && existsSync(file(s, 'one.txt')) && existsSync(file(s, 'two.txt')), desc(e));
    cardsClosed(s, e);
  },
  async editApproval() {
    const s = 'edit'; await create(s);
    const e = await turn(s, 'Create a file named notes.md in the current directory containing exactly the line: hello from agy\nUse your file editing tool, not the terminal. Then reply with exactly: DONE', cfg('default'), { onInteraction: allowOnce(s) });
    info(s, `edit asked ${e.asks.length} time(s): ${JSON.stringify(e.asks.map((a) => ({ title: a.title, kind: a.context?.toolCall?.kind, actions: a.actions, kinds: a.context?.permissionOptionKinds })))}`);
    check(s, 'the file edit completes', ok(e) && existsSync(file(s, 'notes.md')), desc(e));
    const titles = [...e.asks.map((a) => a.title), ...notesOf(e.turnId).filter((m) => m.method === 'activity.updated').map((m) => m.params.data?.title)];
    check(s, 'card and activity titles name the file from the workspace', titles.filter((t) => /notes\.md/.test(t ?? '')).every((t) => !t.includes('..')), JSON.stringify([...new Set(titles)]));
    cardsClosed(s, e);
  },
  async modes() {
    const s = 'modes';
    const live = (await create(s)).snapshot.turnConfigOptions.find((o) => o.id === 'mode');
    for (const value of (live?.choices ?? []).map((c) => c.value)) {
      const sid = `mode-${value}`; await create(sid, { cwd: join(H, 'ws3') });
      const e = await turn(sid, RUN(`echo ${value} > mode-${value}.txt`), cfg(value), { onInteraction: allowOnce(sid) });
      info(s, `mode ${value}: asked ${e.asks.length} time(s), file ${existsSync(file(sid, `mode-${value}.txt`)) ? 'written' : 'not written'}`);
      check(s, `mode ${value} turn completes`, e.method === 'turn.completed', desc(e));
      cardsClosed(s, e);
    }
  },
  async interruptApproval() {
    const s = 'intApproval'; await create(s);
    for (let i = 1; i <= 2; i += 1) {
      const id = await startTurn(s, RUN(`echo never${i} > never${i}.txt`), cfg('default'));
      const ask = await waitFor((m) => m.method === 'interaction.requested' && m.params.turnId === id, 'approval card').catch(() => null);
      check(s, `round ${i}: the card opens`, ask !== null);
      let ack = 'ok'; try { await interrupt(s, id); } catch (error) { ack = error.message; }
      const e = await endOf(id, 60000).catch((error) => ({ turnId: id, method: 'none', error: { message: error.message }, asks: asksOf(id) }));
      check(s, `round ${i}: interrupt while the card is open ends the turn`, e.method !== 'none', `ack=${ack} ${desc(e)}`);
      cardsClosed(s, e);
      check(s, `round ${i}: the command never ran`, !existsSync(file(s, `never${i}.txt`)));
      if (ask) {
        const late = await respond(s, id, ask.params.data, 'allow_once').then(() => 'accepted', (error) => error.message);
        check(s, `round ${i}: answering the closed card is refused`, late !== 'accepted', late);
      }
      const n = await turn(s, 'Reply with exactly: next'); check(s, `round ${i}: the next turn works`, ok(n), desc(n));
    }
  },
  async approvalWait() {
    // A person may take minutes to answer; the card must still work then.
    const s = 'approvalWait'; await create(s);
    const id = await startTurn(s, RUN('echo late > late.txt'), cfg('default'));
    const ask = await waitFor((m) => m.method === 'interaction.requested' && m.params.turnId === id, 'approval card');
    const waitMs = Number(process.env.AGY_SMOKE_APPROVAL_WAIT_MS ?? 150000);
    await sleep(waitMs);
    const early = resolvedOf(ask.params.data.interactionId);
    check(s, `the card is still open after ${Math.round(waitMs / 1000)} s`, !early, JSON.stringify(early?.params?.data));
    const answer = await respond(s, id, ask.params.data, 'allow_once').then(() => 'accepted', (error) => error.message);
    check(s, 'answering after the wait is accepted', answer === 'accepted', answer);
    const e = await endOf(id);
    check(s, 'the command runs after a late approval', ok(e) && existsSync(file(s, 'late.txt')), desc(e));
    cardsClosed(s, e);
  },
  async multiTurn() {
    const s = 'multi'; await create(s);
    const words = ['apple', 'river', 'candle', 'falcon', 'marble', 'tulip', 'quartz', 'harbor', 'violin', 'cactus'];
    for (let i = 0; i < words.length; i += 1) {
      const e = await turn(s, `Fact ${i + 1}: the code word ${i + 1} is ${words[i]}. Reply with exactly: ok${i + 1}`);
      check(s, `turn ${i + 1}`, ok(e), desc(e));
    }
    const e = await turn(s, 'List the ten code words in order, comma separated, nothing else.');
    const got = e.text.toLowerCase();
    check(s, 'recalls all ten facts', ok(e) && words.every((w) => got.includes(w)), desc(e));
  },
  async longOutput() {
    const s = 'longOut'; await create(s);
    const e = await turn(s, 'Without using any tool, write the numbers from 1 to 600 yourself, one per line, prefixed with L. No other text.');
    const lines = e.text.trim().split('\n').filter((l) => /^L\d+/.test(l.trim()));
    // The model may stop early on its own; the stream must be whole either way.
    const completed = notesOf(e.turnId).filter((m) => m.method === 'content.completed' && m.params.data?.kind === 'text').map((m) => m.params.data.content).join('');
    check(s, 'a long streamed reply completes and the stream matches the final text', ok(e) && lines.length >= 200 && completed === e.text, `${lines.length} lines ${desc(e)}`);
  },
  async background() {
    const s = 'bg'; await create(s);
    const t0 = Date.now();
    const e = await turn(s, RUN('sleep 20 && echo finished > bg.txt'), cfg('default'), { onInteraction: allowOnce(s) });
    info(s, `turn took ${Math.round((Date.now() - t0) / 1000)} s; bg.txt ${existsSync(file(s, 'bg.txt')) ? 'written' : 'missing'} at turn end`);
    check(s, 'a long command completes', e.method === 'turn.completed', desc(e));
    cardsClosed(s, e);
    await sleep(25000);
    check(s, 'the long command finished', existsSync(file(s, 'bg.txt')));
    const n = await turn(s, 'Reply with exactly: next'); check(s, 'the next turn works', ok(n), desc(n));
  },
  async interruptText() {
    const s = 'intText'; await create(s);
    for (let i = 1; i <= 2; i += 1) {
      const id = await startTurn(s, 'Write the numbers from 1 to 800, one per line, no other text.');
      await waitFor((m) => m.params?.turnId === id && m.method === 'content.delta', 'first text').catch(() => {});
      await sleep(1500);
      let ack = 'ok'; try { await interrupt(s, id); } catch (error) { ack = error.message; }
      const e = await endOf(id, 60000).catch((error) => ({ turnId: id, method: 'none', error: { message: error.message }, asks: [] }));
      check(s, `round ${i}: interrupt during text ends the turn as cancelled`, e.method === 'turn.completed' && e.stopReason === 'cancelled', `ack=${ack} ${desc(e)}`);
      const n = await turn(s, 'Reply with exactly: next'); check(s, `round ${i}: the next turn works`, ok(n), desc(n));
    }
  },
  async interruptTool() {
    const s = 'intTool'; await create(s);
    const id = await startTurn(s, RUN('sleep 40 && echo late > tool.txt'), cfg('default'), { onInteraction: allowOnce(s) });
    await waitFor((m) => m.params?.turnId === id && m.method === 'interaction.resolved', 'approval').catch(() => {});
    await sleep(4000);
    let ack = 'ok'; try { await interrupt(s, id); } catch (error) { ack = error.message; }
    const e = await endOf(id, 60000).catch((error) => ({ turnId: id, method: 'none', error: { message: error.message }, asks: [] }));
    check(s, 'interrupt during a running command ends the turn', e.method !== 'none', `ack=${ack} ${desc(e)}`);
    const n = await turn(s, 'Reply with exactly: next'); check(s, 'the next turn works', ok(n), desc(n));
  },
  async concurrent() {
    const a = 'concA'; const b = 'concB';
    await create(a, { cwd: join(H, 'ws2') }); await create(b, { cwd: join(H, 'ws3') });
    const [ea, eb] = await Promise.all([
      turn(a, RUN('echo A > conc-a.txt'), cfg('default'), { onInteraction: allowOnce(a) }),
      turn(b, RUN('echo B > conc-b.txt'), cfg('default'), { onInteraction: allowOnce(b) }),
    ]);
    check('concurrent', 'two sessions approve and run at the same time', ok(ea) && ok(eb) && existsSync(file(a, 'conc-a.txt')) && existsSync(file(b, 'conc-b.txt')), `${desc(ea)} | ${desc(eb)}`);
  },
  async restartResume() {
    const s = 'resume'; await create(s);
    const a = await turn(s, 'Remember the code word ZEPHYR. Reply with exactly: noted'); check(s, 'turn before the restart', ok(a), desc(a));
    for (let i = 1; i <= 3; i += 1) {
      const e = await turn(s, `Without using any tool, write the numbers from 1 to 250 yourself, one per line, prefixed with P${i}-. No other text.`);
      check(s, `long turn ${i} before the restart`, ok(e), desc(e));
    }
    const native = sessions[s].native;
    await stopProxy(true);
    proxy = startProxy(); await initialize();
    const t0 = Date.now();
    const attached = await create(s, { native }).then(() => 'ok', (error) => error.message);
    check(s, 'a long conversation re-attaches after a Proxy restart', attached === 'ok', `${attached} (${Date.now() - t0} ms)`);
    if (attached !== 'ok') return;
    const b = await turn(s, 'Which code word did I ask you to remember? Reply with just the word.');
    check(s, 'the conversation continues with its history', ok(b) && /zephyr/i.test(b.text), desc(b));
  },
  async hostRecovery() {
    // Gian's Force recover on a shared Proxy: it sends session.close without
    // waiting for it, forgets the session, and the next message creates the
    // same session again with its native id.
    const recover = async (s, label) => {
      const native = sessions[s].native;
      const closing = request('session.close', pick(sessions[s]), 60000).then(() => 'ok', (error) => error.message);
      const again = await create(s, { native, cwd: sessions[s].cwd }).then(() => 'ok', (error) => error.message);
      check('hostRecovery', `${label}: the session is created again right after Force recover`, again === 'ok', again);
      info('hostRecovery', `${label}: the fire-and-forget close answered ${await closing}`);
      if (again !== 'ok') return;
      const n = await turn(s, 'Reply with exactly: recovered');
      check('hostRecovery', `${label}: the conversation continues`, ok(n), desc(n));
    };
    const a = 'recoverCard'; await create(a);
    const id = await startTurn(a, RUN('echo stuck > stuck.txt'), cfg('default'));
    const ask = await waitFor((m) => m.method === 'interaction.requested' && m.params.turnId === id, 'approval card').catch(() => null);
    check('hostRecovery', 'the card opens', ask !== null);
    await recover(a, 'card open');
    check('hostRecovery', 'card open: the abandoned command never ran', !existsSync(file(a, 'stuck.txt')));
    const b = 'recoverRunning'; await create(b, { cwd: join(H, 'ws2') });
    const id2 = await startTurn(b, RUN('sleep 30 && echo late > running.txt'), cfg('default'), { onInteraction: allowOnce(b) });
    await waitFor((m) => m.params?.turnId === id2 && m.method === 'interaction.resolved', 'approval').catch(() => {});
    await sleep(3000);
    await recover(b, 'command running');
    const c = 'recoverIdle'; await create(c, { cwd: join(H, 'ws3') });
    await turn(c, 'Reply with exactly: idle');
    await recover(c, 'idle');
  },
  async parallelApprovals() {
    const s = 'parallel'; await create(s);
    const e = await turn(s, 'Run these three shell commands in parallel, as three separate terminal tool calls issued at the same time: `echo p1 > p1.txt`, `echo p2 > p2.txt`, `echo p3 > p3.txt`. Then reply with exactly: DONE', cfg('default'), { onInteraction: allowOnce(s) });
    info(s, `asked ${e.asks.length} time(s)`);
    check(s, 'every command ran', ok(e) && ['p1.txt', 'p2.txt', 'p3.txt'].every((f) => existsSync(file(s, f))), desc(e));
    cardsClosed(s, e);
  },
  async longConversation() {
    // One conversation that grows long: tool calls, long replies and a Proxy
    // restart in the middle, then it must still continue and remember.
    const s = 'longConv'; await create(s);
    const rounds = Number(process.env.AGY_SMOKE_LONG_ROUNDS ?? 36);
    let failed = 0; const t0 = Date.now();
    const first = await turn(s, 'Remember the code word OBSIDIAN for the whole conversation. Reply with exactly: noted');
    if (!ok(first)) failed += 1;
    for (let i = 1; i <= rounds; i += 1) {
      const kind = i % 3;
      const e = kind === 0
        ? await turn(s, RUN(`echo round${i} >> log.txt && wc -l log.txt`), cfg('auto'), { onInteraction: allowOnce(s) })
        : kind === 1
          ? await turn(s, `Without using any tool, write the numbers from 1 to 120, one per line, prefixed with R${i}-. No other text.`)
          : await turn(s, `Without using any tool, explain in about 150 words one idea from distributed systems (idea number ${i}). End with the line END${i}.`);
      if (!ok(e)) { failed += 1; check(s, `round ${i}`, false, desc(e)); }
      if (i === Math.floor(rounds / 2)) {
        const native = sessions[s].native;
        await stopProxy(true);
        proxy = startProxy(); await initialize();
        const r0 = Date.now();
        const attached = await create(s, { native, cwd: sessions[s].cwd }).then(() => 'ok', (error) => error.message);
        check(s, `the long conversation re-attaches after a Proxy restart at round ${i}`, attached === 'ok', `${attached} (${Date.now() - r0} ms)`);
        if (attached !== 'ok') return;
      }
    }
    check(s, `${rounds} rounds complete`, failed === 0, `${failed} failed; ${Math.round((Date.now() - t0) / 60000)} min`);
    const used = proxy.notes.filter((n) => n.m.params?.sessionId === s && n.m.method === 'usage.updated').map((n) => n.m.params.data?.context?.used).filter(Number.isFinite).at(-1);
    info(s, `context used at the end: ${used}`);
    const recall = await turn(s, 'Which code word did I ask you to remember at the start? Reply with just the word.');
    check(s, 'the long conversation still remembers its start', ok(recall) && /obsidian/i.test(recall.text), desc(recall));
  },
  async steerText() {
    const s = 'steerText'; await create(s);
    const id = await startTurn(s, 'Without using any tool, write the numbers from 1 to 300, one per line. No other text.');
    await waitFor((m) => m.params?.turnId === id && m.method === 'content.delta', 'first text');
    const ack = await steer(s, id, 'Change of plan: after the numbers, also write the word BANANA on its own line.').then(() => 'ok', (error) => error.message);
    check(s, 'a steer during streaming text is accepted', ack === 'ok', ack);
    const e = await endOf(id);
    await sleep(2000);
    check(s, 'the steered turn ends once and follows the steer', ok(e) && terminals(id) === 1 && /BANANA/.test(e.text), `${terminals(id)} terminal(s) ${desc(e)}`);
    const n = await turn(s, 'Reply with exactly: next'); check(s, 'the next turn works', ok(n), desc(n));
  },
  async steerTool() {
    const s = 'steerTool'; await create(s);
    const id = await startTurn(s, RUN('sleep 15 && echo first > first.txt'), cfg('auto'), { onInteraction: allowOnce(s) });
    await waitFor((m) => m.params?.turnId === id && m.method === 'activity.updated' && m.params.data?.kind === 'tool', 'running command');
    await sleep(3000);
    const ack = await steer(s, id, 'Also, when that command is done, run `echo steered > steer.txt` with your terminal tool, then reply with exactly: BOTH').then(() => 'ok', (error) => error.message);
    check(s, 'a steer during a running command is accepted', ack === 'ok', ack);
    const e = await endOf(id);
    await sleep(2000);
    check(s, 'the steered turn ends once after both commands', ok(e) && terminals(id) === 1 && existsSync(file(s, 'first.txt')) && existsSync(file(s, 'steer.txt')), `${terminals(id)} terminal(s) ${desc(e)}`);
    cardsClosed(s, e);
  },
  async steerApproval() {
    const s = 'steerApproval'; await create(s);
    const id = await startTurn(s, RUN('echo carded > carded.txt'), cfg('default'));
    const ask = await waitFor((m) => m.method === 'interaction.requested' && m.params.turnId === id, 'approval card');
    const refused = await steer(s, id, 'Also say BANANA.').then(() => null, (error) => error);
    check(s, 'a steer while the card is open is refused as retryable', refused !== null && refused.rpc?.data?.retryable === true, refused?.message ?? 'accepted');
    await respond(s, id, ask.params.data, 'allow_once');
    const e = await endOf(id);
    check(s, 'the card still works and the turn completes', ok(e) && existsSync(file(s, 'carded.txt')), desc(e));
    cardsClosed(s, e);
  },
  async steerInterrupt() {
    const s = 'steerInterrupt'; await create(s);
    const id = await startTurn(s, 'Without using any tool, write the numbers from 1 to 600, one per line. No other text.');
    await waitFor((m) => m.params?.turnId === id && m.method === 'content.delta', 'first text');
    await steer(s, id, 'After the numbers, write DONE.').catch(() => {});
    await sleep(1500);
    let ack = 'ok'; try { await interrupt(s, id); } catch (error) { ack = error.message; }
    const e = await endOf(id, 60000).catch((error) => ({ turnId: id, method: 'none', error: { message: error.message }, asks: [] }));
    await sleep(2000);
    check(s, 'interrupting a steered turn ends it once as cancelled', e.method === 'turn.completed' && e.stopReason === 'cancelled' && terminals(id) === 1, `ack=${ack} ${terminals(id)} terminal(s) ${desc(e)}`);
    const n = await turn(s, 'Reply with exactly: next'); check(s, 'the next turn works', ok(n), desc(n));
  },
  async nativeList() {
    const s = 'nativeList'; await create(s);
    await turn(s, 'Reply with exactly: listed');
    const r = await request('session.native.list', { cwd: sessions[s].cwd }).catch((error) => ({ error }));
    const ids = (r.sessions ?? []).map((x) => x.sessionId ?? x.id ?? x.nativeSession?.id);
    check(s, 'native list answers', !r.error, r.error?.message);
    info(s, `native list: ${ids.length} session(s); includes this one: ${ids.includes(sessions[s].native)}`);
  },
  async gianTools() {
    const s = 'gianTools';
    const dirsBefore = new Set(relayDirs());
    const tools = await startToolHost();
    let restartDirs = null;
    try {
      check(s, 'initialize advertises Gian tools (integration.mcp.streamableHttp)', initCapabilities?.['integration.mcp.streamableHttp'] === 1,
        JSON.stringify(initCapabilities));
      const ask = (word) => `Call the tool whose name ends in gian_probe (from the MCP server named gian) with the argument word set to "${word}". `
        + 'Reply with only the probe code the tool returns. If you have no tool with that name, do not use any other tool and reply with exactly: NO_TOOL';
      const LIST = 'List the exact names of every tool you have that comes from an MCP server, comma separated, and nothing else. If there are none, reply with exactly: NONE';
      const toolTurn = async (sid, text) => {
        const t0 = Date.now();
        const e = await turn(sid, text, cfg('default'), { onInteraction: allowOnce(sid) });
        const window = tools.calls.filter((c) => c.at >= t0 && c.at <= Date.now());
        const called = window.filter((c) => c.method === 'tools/call');
        info(s, `${sid} (${t0}): ${desc(e)}; MCP requests ${JSON.stringify(window.map((c) => [c.label, c.method]))}; approvals asked ${e.asks.length}`);
        return { e, called };
      };
      const reached = (r, label) => ok(r.e) && r.called.length >= 1 && r.called.every((c) => c.label === label && c.tool === 'gian_probe')
        && r.called.some((c) => c.code && r.e.text.includes(c.code));
      const silent = (r) => ok(r.e) && r.called.length === 0 && /NO_TOOL/.test(r.e.text);
      // agy names an MCP tool mcp_<server>_<tool>; a second server with the same name gets a suffix.
      const oneGianTool = (r) => ok(r.e) && /\bmcp_gian_gian_probe\b/.test(r.e.text) && !/mcp_gian_[0-9a-f]+_gian_probe/.test(r.e.text);
      const refused = (promise) => promise.then(() => 'accepted', (error) => error.rpc?.data?.domainCode ?? error.message);

      await create('toolsMain', { hostServices: tools.descriptor('A') });
      await create('toolsOther', { cwd: join(H, 'ws2') });
      const listed = await toolTurn('toolsMain', LIST);
      check(s, 'an admitted session sees the Gian tool once', oneGianTool(listed), desc(listed.e));
      const main = await toolTurn('toolsMain', ask('alpha'));
      check(s, 'an admitted session calls the tool through the relay with its bearer', reached(main, 'A'), desc(main.e));
      check(s, 'the Proxy allows the admitted session\'s Gian tool call itself (no card)', reached(main, 'A') && main.e.asks.length === 0, desc(main.e));
      const other = await toolTurn('toolsOther', ask('beta'));
      check(s, 'another session on the same agy has no Gian tools', silent(other), desc(other.e));

      // agy shares a fork's source MCP connections, so the Proxy refuses forking a session with tools.
      const snapshot = (await request('session.get', { sessionId: 'toolsMain' })).session;
      check(s, 'Fork is not offered for a session with Gian tools', snapshot.availableActions?.['session.fork']?.enabled === false,
        JSON.stringify(snapshot.availableActions?.['session.fork']));
      check(s, 'forking a session with Gian tools is refused', await refused(request('session.fork', { sourceSessionId: 'toolsMain',
        sourceStreamId: sessions.toolsMain.streamId, sessionId: 'toolsFork', anchor: { type: 'head' } })) === 'CAPABILITY_NOT_SUPPORTED');
      check(s, 'a fork is not given relayed tools of its own', await refused(request('session.fork', { sourceSessionId: 'toolsOther',
        sourceStreamId: sessions.toolsOther.streamId, sessionId: 'toolsForkF', anchor: { type: 'head' }, hostServices: tools.descriptor('F') })) === 'CAPABILITY_NOT_SUPPORTED');
      const fork = await request('session.fork', { sourceSessionId: 'toolsOther', sourceStreamId: sessions.toolsOther.streamId, sessionId: 'toolsFork', anchor: { type: 'head' } });
      sessions.toolsFork = { sessionId: 'toolsFork', streamId: fork.session.streamId, native: fork.session.nativeSession?.id, cwd: sessions.toolsOther.cwd };
      const forked = await toolTurn('toolsFork', ask('gamma'));
      check(s, 'a fork of a session without tools has none', silent(forked), desc(forked.e));

      const side = (await request('sidechat.create', { parentSessionId: 'toolsMain', parentStreamId: sessions.toolsMain.streamId, sidechatId: 'toolsSide' })).sidechat;
      sessions.toolsSide = { sessionId: side.id, streamId: side.streamId, cwd: sessions.toolsMain.cwd };
      const sideListed = await toolTurn('toolsSide', LIST);
      check(s, 'a Side Chat sees its parent\'s Gian tool once', oneGianTool(sideListed), desc(sideListed.e));
      const sided = await toolTurn('toolsSide', ask('delta'));
      check(s, 'a Side Chat calls its parent\'s tool with the parent\'s bearer', reached(sided, 'A'), desc(sided.e));
      check(s, 'a Side Chat\'s Gian tool call still asks the owner', sided.e.asks.some((a) => /gian_probe/.test(a.title ?? '')), desc(sided.e));

      // Close the parent: its channel retires and the Side Chat loses the tools with it.
      const native = sessions.toolsMain.native;
      await request('session.close', pick(sessions.toolsMain));
      const closedA = Date.now();
      const orphan = await toolTurn('toolsSide', ask('epsilon'));
      check(s, 'a Side Chat loses the tools when its parent\'s channel closes', silent(orphan), desc(orphan.e));
      await request('sidechat.close', { sidechatId: side.id, streamId: side.streamId, resumeRef: side.resumeRef });
      delete sessions.toolsSide;

      // Load with history and a rotated bearer (the Host issues one per attach).
      await create('toolsMain', { native, history: 'replay', hostServices: tools.descriptor('B') });
      const loaded = await toolTurn('toolsMain', ask('zeta'));
      // Attached again in the same agy: the new channel is gian_2; agy keeps the closed one's dead entry.
      check(s, 'a native session loaded with history calls the tool with the new bearer', reached(loaded, 'B'), desc(loaded.e));
      check(s, 'the Proxy allows a session attached again its new channel\'s tool call itself',
        loaded.e.asks.every((a) => a.title === 'Run mcp_gian_gian_probe'), JSON.stringify(loaded.e.asks.map((a) => a.title)));
      const side2 = (await request('sidechat.create', { parentSessionId: 'toolsMain', parentStreamId: sessions.toolsMain.streamId, sidechatId: 'toolsSide2' })).sidechat;

      // Restart the Proxy; resume (no history) with another bearer, then the Side Chat.
      await stopProxy(true);
      const killedB = Date.now();
      restartDirs = new Set(relayDirs());
      proxy = startProxy(); await initialize();
      await create('toolsMain', { native, hostServices: tools.descriptor('C') });
      const resumed = await toolTurn('toolsMain', ask('eta'));
      check(s, 'a native session resumed after a Proxy restart calls the tool with the new bearer, with no card',
        reached(resumed, 'C') && resumed.e.asks.length === 0, desc(resumed.e));
      const back = (await request('sidechat.resume', { sidechatId: side2.id, parentSessionId: 'toolsMain', resumeRef: side2.resumeRef })).sidechat;
      sessions.toolsSide2 = { sessionId: back.id, streamId: back.streamId, cwd: sessions.toolsMain.cwd };
      const backListed = await toolTurn('toolsSide2', LIST);
      check(s, 'a resumed Side Chat sees only its parent\'s Gian tools', ok(backListed.e) && /gian_probe/.test(backListed.e.text)
        && backListed.e.text.split(',').every((name) => /^\s*mcp_gian_(?:[0-9a-f]+_)?gian_probe\s*$/.test(name)), desc(backListed.e));
      const sideResumed = await toolTurn('toolsSide2', ask('theta'));
      check(s, 'a resumed Side Chat calls the parent\'s current tool with the parent\'s bearer', reached(sideResumed, 'C'), desc(sideResumed.e));
      await request('session.close', pick(sessions.toolsMain));
      const closedC = Date.now();
      delete sessions.toolsMain;
      const backOrphan = await toolTurn('toolsSide2', ask('iota'));
      check(s, 'a resumed Side Chat loses the tools when its parent closes', silent(backOrphan), desc(backOrphan.e));
      await request('sidechat.close', { sidechatId: back.id, streamId: back.streamId, resumeRef: side2.resumeRef });
      delete sessions.toolsSide2;

      const allowedHeaders = ['accept', 'authorization', 'connection', 'content-length', 'content-type', 'host'];
      check(s, 'every MCP request carried an admitted bearer on the Host path and nothing else',
        tools.calls.length > 0 && tools.calls.every((c) => c.label !== null && c.verb === 'POST' && c.path === '/internal/mcp'
          && c.headers.every((h) => allowedHeaders.includes(h))),
        JSON.stringify(tools.calls.filter((c) => c.label === null || c.headers.some((h) => !allowedHeaders.includes(h))).map((c) => [c.verb, c.path, c.headers])));
      check(s, 'a closed or killed attachment\'s bearer is never used again',
        !tools.calls.some((c) => (c.label === 'A' && c.at > closedA) || (c.label === 'B' && c.at > killedB) || (c.label === 'C' && c.at > closedC) || c.label === 'F'));
      info(s, `MCP requests by bearer: ${JSON.stringify(Object.fromEntries(['A', 'B', 'C', 'F'].map((l) => [l, tools.calls.filter((c) => c.label === l).map((c) => c.method)])))}`);
    } finally {
      for (const sid of ['toolsMain', 'toolsOther', 'toolsFork', 'toolsSide', 'toolsSide2']) {
        if (sessions[sid]) { await request('session.close', pick(sessions[sid]), 30000).catch(() => {}); delete sessions[sid]; }
      }
      await sleep(500);
      // A killed Proxy cannot remove its channels; only this Proxy's are checked.
      const left = relayDirs().filter((d) => !dirsBefore.has(d) && !restartDirs?.has(d));
      check(s, 'closing the sessions retires every relay channel', left.length === 0, left.join(','));
      tools.close();
    }
  },
  async quota() {
    const r = await request('account.quota.read', { model: null, provider: null, identityNonce: randomBytes(32).toString('hex') }).catch((error) => ({ error }));
    info('quota', JSON.stringify(r).slice(0, 300));
    check('quota', 'quota read answers', !r.error, r.error?.message ?? JSON.stringify(r).slice(0, 200));
  },
  async sessionCapacity() {
    const s = 'sessionCapacity';
    // 1. Keep 2 anchor sessions attached, then create + close 35 ephemeral sessions (> 32).
    const anchors = ['cap-anchor-1', 'cap-anchor-2'];
    for (const id of anchors) await create(id);
    let closedNative = null;
    let closeCycleOk = true;
    let closeCycleErr = '';
    for (let i = 1; i <= 35; i += 1) {
      const id = `cap-close-${i}`;
      try {
        const created = await create(id);
        if (i === 1) closedNative = created.native;
        await request('session.close', pick(created), 30000);
        delete sessions[id];
      } catch (error) {
        closeCycleOk = false;
        closeCycleErr = `iter ${i}: ${error.message}`;
        break;
      }
    }
    check(s, '35 create+close cycles with active anchors never hit 32-session cap', closeCycleOk, closeCycleErr);

    // 2. Previously closed session can still be resumed cleanly.
    let reopened = null;
    if (closedNative) {
      reopened = await create('cap-reopen', { native: closedNative }).then(() => 'ok', (error) => error.message);
      check(s, 'a closed native session can be resumed after 35 cycles', reopened === 'ok', reopened);
      if (reopened === 'ok') {
        await request('session.close', pick(sessions['cap-reopen']), 30000);
        delete sessions['cap-reopen'];
      }
    }

    // 3. Create 33 additional concurrent unclosed idle sessions (35 total > 32, mirroring Gian Desktop 0.7.4 idle workers).
    const idleIds = [];
    let idleOk = true;
    let idleErr = '';
    // Seed anchor-1 with a short turn so we can prove memory survives transparent hibernation + wake.
    const seed = await turn('cap-anchor-1', 'Remember the code word MARIGOLD. Reply with exactly: noted');
    check(s, 'anchor-1 seed turn before hibernation', ok(seed), desc(seed));
    for (let i = 1; i <= 33; i += 1) {
      const id = `cap-idle-${i}`;
      try {
        await create(id);
        idleIds.push(id);
      } catch (error) {
        idleOk = false;
        idleErr = `idle ${i}: ${error.message}`;
        break;
      }
    }
    check(s, '35 concurrent open idle sessions succeed via transparent LRU hibernation', idleOk, idleErr);

    // 4. Sending a turn to the earliest (hibernated) anchor transparently wakes it and preserves memory.
    const woken = await turn('cap-anchor-1', 'Which code word did I ask you to remember? Reply with just the word.');
    check(s, 'a hibernated session wakes transparently on turn.start and recalls memory', ok(woken) && /marigold/i.test(woken.text), desc(woken));

    for (const id of [...idleIds, ...anchors]) {
      if (sessions[id]) {
        await request('session.close', pick(sessions[id]), 30000).catch(() => {});
        delete sessions[id];
      }
    }
  },
};

proxy = startProxy();
console.log(`run dir: ${H}`);
await initialize();
console.log(`model ${MODEL} thinking ${THINKING}`);
for (const [name, fn] of Object.entries(scenarios)) {
  if (name === 'claudeOne' && !selected?.has(name)) continue;
  if (selected && !selected.has(name)) continue;
  if (proxy.exited) { proxy = startProxy(); await initialize(); }
  currentScenario = name;
  console.log(`--- ${name}`);
  try { await fn(); } catch (error) { check(name, 'scenario ran to the end', false, error.message); }
}
currentScenario = 'teardown';
for (const s of Object.values(sessions)) await request('session.close', pick(s), 30000).catch(() => {});
await stopProxy();
check('all', 'no Host protocol violations', violations.length === 0, `${violations.length}`);
const failed = results.filter((r) => !r.ok);
console.log(`\n${results.length - failed.length}/${results.length} passed; run dir: ${H}`);
process.exit(failed.length ? 1 : 0);
