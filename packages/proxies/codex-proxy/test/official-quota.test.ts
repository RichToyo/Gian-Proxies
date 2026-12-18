import assert from 'node:assert/strict';
import { test } from 'node:test';
import { normalizeCodexOfficialQuota, queryCodexOfficialQuota, readCodexOfficialQuota } from '../src/core/official-quota.js';

const binding = { configHome: '/isolated/codex', runtimeVersion: 'fixture', authRevision: 'identity-1', firstParty: true, verified: true };
const quotaEnv = { CODEX_HOME: '/isolated/codex', GIAN_AGENT_HOME: '/isolated/codex', GIAN_RUNTIME_BIN: '/isolated/codex-bin' };
const selection = { model: null, provider: null, identityNonce: 'c'.repeat(64) };

test('live Codex control route qualifies once and never creates a thread or model turn', async () => {
  const calls: string[] = [];
  const result = await queryCodexOfficialQuota(async method => {
    calls.push(method);
    if (method === 'config/read') return { config: { model_provider: 'openai' } };
    if (method === 'account/read') return { requiresOpenaiAuth: true, account: { type: 'chatgpt', email: 'fixture@example.invalid' } };
    return { rateLimits: { primary: { usedPercent: 100, windowDurationMins: 300, resetsAt: 500 } } };
  }, selection, quotaEnv);
  assert.equal(result.status, 'ready');
  assert.equal(result.windows[0]?.usedRatio, 1);
  assert.match(result.authRevision!, /^[a-f0-9]{64}$/u);
  assert.deepEqual(calls, ['config/read', 'account/read', 'account/rateLimits/read']);
  assert.equal(JSON.stringify(result).includes('fixture@example.invalid'), false);
});

test('live Codex control excludes third-party routing before any quota request', async () => {
  for (const config of [{ model_provider: 'third-party' }, { model_provider: 'openai', model_providers: { openai: { base_url: 'https://proxy.invalid' } } }]) {
    const calls: string[] = [];
    const result = await queryCodexOfficialQuota(async method => { calls.push(method); return { config }; }, selection, quotaEnv);
    assert.equal(result.status, 'excluded');
    assert.deepEqual(calls, ['config/read']);
  }
  assert.equal((await queryCodexOfficialQuota(async () => { throw Error('must not call'); }, selection, {})).status, 'unsupported');
});

test('malformed native account data stays an error, not proof to hide the Agent', async () => {
  const result = await queryCodexOfficialQuota(async method => {
    if (method === 'config/read') return { config: {} };
    if (method === 'account/read') return { unexpected: 'not an account snapshot' };
    throw Error('must not query');
  }, selection, quotaEnv);
  assert.equal(result.status, 'error');
  assert.equal(result.error, 'invalid_response');
});

test('Codex avoids redundant identify on rate-limit error and preserves verified authRevision', async () => {
  const calls: string[] = [];
  const request: Parameters<typeof queryCodexOfficialQuota>[0] = async method => {
    calls.push(method);
    if (method === 'config/read') return { config: {} };
    if (method === 'account/read') return { requiresOpenaiAuth: true, account: { type: 'chatgpt', email: 'first@fixture.invalid' } };
    throw Object.assign(new Error('private response must not leak'), { status: 429 });
  };
  const failed = await queryCodexOfficialQuota(request, selection, quotaEnv, { log: () => undefined });
  assert.equal(failed.status, 'error');
  assert.equal(failed.error, 'rate_limited');
  assert.match(failed.authRevision!, /^[a-f0-9]{64}$/u);
  assert.deepEqual(calls, ['config/read', 'account/read', 'account/rateLimits/read']);
  assert.equal(JSON.stringify(failed).includes('private response'), false);
});

test('Codex bounds account/read with a short timeout and reuses cached app-server identity on timeout', async () => {
  const now = 1_000_000;
  const cached = {
    auth: { requiresOpenaiAuth: true, account: { type: 'chatgpt', email: 'cached@fixture.invalid', planType: 'plus' } },
    observedAt: now - 30_000,
  };
  const freshCalls: string[] = [];
  const reused = await queryCodexOfficialQuota(async method => {
    freshCalls.push(method);
    if (method === 'config/read') return { config: {} };
    if (method === 'account/read') throw Error('should reuse fresh cached account');
    return { rateLimits: { primary: { usedPercent: 20, windowDurationMins: 300 } } };
  }, selection, quotaEnv, { cachedAccount: cached, now: () => now, log: () => undefined });
  assert.equal(reused.status, 'ready');
  assert.deepEqual(freshCalls, ['config/read', 'account/rateLimits/read']);

  // When cache is past fresh TTL but within fallback window, timeout on account/read falls back cleanly.
  const fallbackCalls: string[] = [];
  const fallback = await queryCodexOfficialQuota(async method => {
    fallbackCalls.push(method);
    if (method === 'config/read') return { config: {} };
    if (method === 'account/read') throw new Error('workspace routing discovery timed out');
    return { rateLimits: { primary: { usedPercent: 40, windowDurationMins: 300 } } };
  }, selection, quotaEnv, {
    cachedAccount: { ...cached, observedAt: now - 5 * 60_000 },
    now: () => now,
    log: () => undefined,
  });
  assert.equal(fallback.status, 'ready');
  assert.equal(fallback.windows[0]?.usedRatio, 0.4);
  assert.deepEqual(fallbackCalls, ['config/read', 'account/read', 'account/rateLimits/read']);

  // Without cached identity, hanging account/read fails fast at accountReadTimeoutMs instead of waiting deadlineMs.
  const timedOut = await queryCodexOfficialQuota(async method => {
    if (method === 'config/read') return { config: {} };
    return new Promise(() => undefined);
  }, selection, quotaEnv, { accountReadTimeoutMs: 25, deadlineMs: 5_000, log: () => undefined });
  assert.equal(timedOut.status, 'error');
  assert.equal(timedOut.error, 'timeout');
});
test('Codex native quota is account-scoped, window-aware, and never calls account token usage', async () => {
  const calls: string[] = [];
  const result = await readCodexOfficialQuota(binding, async method => {
    calls.push(method);
    return method === 'account/read' ? { account: { type: 'chatgpt', email: 'must-not-leak@example.com' }, requiresOpenaiAuth: true }
      : { rateLimits: { primary: { usedPercent: 25, windowDurationMins: 300, resetsAt: 2_000 } } };
  });
  assert.deepEqual(calls, ['account/read', 'account/rateLimits/read']);
  assert.equal(result.windows[0]?.usedRatio, 0.25);
  assert.equal(result.windows[0]?.resetAt, 2_000_000);
  assert.equal(result.windows.length, 1);
  assert.equal(JSON.stringify(result).includes('must-not-leak'), false);
});
test('Codex rejects unqualified/default HOME, API-key identity and malformed percentages', async () => {
  let calls = 0;
  await assert.rejects(readCodexOfficialQuota({ ...binding, configHome: '' }, async () => { calls++; }), /unsupported/);
  assert.equal(calls, 0);
  await assert.rejects(readCodexOfficialQuota(binding, async () => ({ account: { type: 'apiKey' }, requiresOpenaiAuth: true })), /unsupported/);
  assert.throws(() => normalizeCodexOfficialQuota({ rateLimits: { primary: { usedPercent: NaN } } }), /invalid_response/);
  const multiple = normalizeCodexOfficialQuota({ rateLimits: { primary: { usedPercent: 99 } }, rateLimitsByLimitId: {
    codex: { primary: { usedPercent: 100, windowDurationMins: 15, resetsAt: null }, secondary: null },
  } });
  assert.equal(multiple.windows.length, 1);
  assert.equal(multiple.windows[0]?.label, '15 min');
});

test('a quota failure logs the stage and Codex text, and a 401 from the backend is auth_required', async () => {
  const lines: string[] = [];
  const failWith = (message: string, code = -32603) => async (method: string) => {
    if (method === 'config/read') return { config: {} };
    if (method === 'account/read') return { requiresOpenaiAuth: true, account: { type: 'chatgpt', email: 'private@example.invalid', planType: 'plus' } };
    throw Object.assign(new Error(message), { code });
  };
  const auth = await queryCodexOfficialQuota(
    failWith('failed to fetch codex rate limits: GET https://chatgpt.com/backend-api/wham/usage failed: 401 Unauthorized'),
    selection, quotaEnv, { log: line => lines.push(line) },
  );
  assert.equal(auth.status, 'auth_required');
  assert.match(auth.authRevision!, /^[a-f0-9]{64}$/u);
  const generic = await queryCodexOfficialQuota(
    failWith('failed to fetch codex rate limits: error decoding response body; Authorization: Bearer abc.def'),
    selection, quotaEnv, { log: line => lines.push(line) },
  );
  assert.equal(generic.status, 'error');
  assert.equal(generic.error, 'unavailable');
  assert.equal(JSON.stringify(generic).includes('decoding'), false, 'native text stays out of the result');
  assert.deepEqual(lines, [
    '[codex-proxy:quota] auth_required: account/rateLimits/read: failed to fetch codex rate limits: GET https://chatgpt.com/backend-api/wham/usage failed: 401 Unauthorized (code -32603)',
    '[codex-proxy:quota] unavailable: account/rateLimits/read: failed to fetch codex rate limits: error decoding response body; Authorization: Bearer [redacted] (code -32603)',
  ]);
  assert.equal(lines.join('\n').includes('private@example.invalid'), false);
});

test('a quota read that outlives its budget reports timeout instead of hanging past the Host', async () => {
  const lines: string[] = [];
  const result = await queryCodexOfficialQuota(
    () => new Promise(() => undefined),
    selection, quotaEnv, { log: line => lines.push(line), deadlineMs: 20 },
  );
  assert.equal(result.status, 'error');
  assert.equal(result.error, 'timeout');
  assert.deepEqual(lines, ['[codex-proxy:quota] timeout: quota read exceeded 20ms']);
});

test('Codex 0.171 accounts: cloud-provider accounts are excluded and userId identifies an email-less account', async () => {
  for (const type of ['amazonBedrock', 'gcp']) {
    const result = await queryCodexOfficialQuota(async method => (
      method === 'config/read' ? { config: {} } : { requiresOpenaiAuth: true, account: { type } }
    ), selection, quotaEnv, { log: () => undefined });
    assert.equal(result.status, 'excluded', type);
  }
  const ready = await queryCodexOfficialQuota(async method => {
    if (method === 'config/read') return { config: {} };
    if (method === 'account/read') return { requiresOpenaiAuth: true, userId: 'user-1', account: { type: 'chatgpt', email: null, planType: 'pro' } };
    return { rateLimits: { primary: { usedPercent: 5 } } };
  }, selection, quotaEnv, { log: () => undefined });
  assert.equal(ready.status, 'ready');
});

test('Codex 0.177 enterprise consumption planType variants stay quota-ready with distinct authRevisions', async () => {
  const revisions = new Set<string>();
  for (const planType of ['hc_consumption', 'law', 'finserv']) {
    const result = await queryCodexOfficialQuota(async method => {
      if (method === 'config/read') return { config: {} };
      if (method === 'account/read') {
        return { requiresOpenaiAuth: true, userId: 'user-ent', account: { type: 'chatgpt', email: 'ent@example.invalid', planType } };
      }
      return { rateLimits: { primary: { usedPercent: 12, windowDurationMins: 300, resetsAt: 3_000 } } };
    }, selection, quotaEnv, { log: () => undefined });
    assert.equal(result.status, 'ready', planType);
    assert.equal(result.windows[0]?.usedRatio, 0.12);
    assert.match(result.authRevision!, /^[a-f0-9]{64}$/u);
    assert.equal(JSON.stringify(result).includes(planType), false);
    revisions.add(result.authRevision!);
  }
  assert.equal(revisions.size, 3);
});
