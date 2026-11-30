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
// validator. AGY_SMOKE_MODEL / AGY_SMOKE_THINKING pick the model. Exit status
// 1 when a check fails.
import { spawn } from 'node:child_process';
import { appendFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync } from 'node:fs';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { randomBytes } from 'node:crypto';
import { createInterface } from 'node:readline';
import { HostProtocolValidator } from '@gian/proxy-protocol/conformance';

const [entry, agyBin, only] = process.argv.slice(2);
if (!entry || !agyBin) throw new Error('Usage: real-smoke.mjs <spawn.js> <agy> [scenario,...]');
const selected = only ? new Set(only.split(',')) : null;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const H = realpathSync(mkdtempSync(join(process.env.AGY_SMOKE_ROOT ?? tmpdir(), 'agy-smoke-run.')));
for (const d of ['agent', 'ws', 'ws2', 'ws3']) mkdirSync(join(H, d), { recursive: true, mode: 0o700 });
const env = { HOME: process.env.HOME, USER: process.env.USER, GIAN_AGENT_HOME: join(H, 'agent'), PATH: '/usr/bin:/bin',
  TMPDIR: process.env.TMPDIR, LANG: 'en_US.UTF-8' };
const MODEL = process.env.AGY_SMOKE_MODEL ?? 'gemini-3.8-flash';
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
let coldCatalog = null;
async function initialize() {
  await request('initialize', { protocol: { name: 'gian.proxy', versions: ['2.3'] }, host: { name: 'gian-smoke', version: '0.0.0' } });
  coldCatalog = await request('catalog.list', {});
}
async function stopProxy(kill = false) {
  const p = proxy; if (!p || p.exited) return;
  if (kill) { p.child.kill('SIGKILL'); } else { await request('shutdown', {}, 20000).catch(() => {}); }
  for (let i = 0; i < 50 && !p.exited; i += 1) await sleep(100);
  if (!p.exited) p.child.kill('SIGKILL');
}
const sessions = {};
async function create(sid, { native, cwd = join(H, 'ws'), config = {} } = {}) {
  const r = await request('session.create', { sessionId: sid, workspace: { cwd, roots: [cwd] }, config, ...(native ? { nativeSession: { id: native } } : {}) });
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
const RUN = (cmd) => `Use your terminal tool to run exactly this shell command in the current directory, with nothing else: ${cmd}\nThen reply with exactly: DONE`;

const scenarios = {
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
  async quota() {
    const r = await request('account.quota.read', { model: null, provider: null, identityNonce: randomBytes(32).toString('hex') }).catch((error) => ({ error }));
    info('quota', JSON.stringify(r).slice(0, 300));
    check('quota', 'quota read answers', !r.error, r.error?.message ?? JSON.stringify(r).slice(0, 200));
  },
};

proxy = startProxy();
console.log(`run dir: ${H}`);
console.log(`model ${MODEL} thinking ${THINKING}`);
await initialize();
for (const [name, fn] of Object.entries(scenarios)) {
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
