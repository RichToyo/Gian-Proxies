/** Runtime discovery regression: the builtin provider config gate.
 *
 * ZCode.app 3.12.3 (2026-09-16) moved zcode-builtin.json to
 * Contents/Resources/config/provider/ while the embedded CLI still resolves
 * it only next to the entry or five levels up. A standalone-spawned
 * app-server then exits at startup (Gian-Dev #163). These tests pin both the
 * mirrored lookup paths and the probe readiness issue that must fail fast
 * instead of the opaque exit-1 loop. */

import { test, type TestContext } from 'node:test';
import { strict as assert } from 'node:assert';
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';

import {
  builtinProviderConfigCandidates,
  locateBuiltinProviderConfig,
  probeZcodeRuntime,
  ZCODE_BUILTIN_PROVIDER_CONFIG_READINESS_ISSUE,
  ZCODE_CLI_CONFIG_READINESS_ISSUE,
  ZCODE_SOURCE_READINESS_ISSUE,
  discoverZcodeRuntimes,
} from '../src/runtime/discover.js';
import {
  createGianStandaloneRuntimeOptions,
  prepareGianProviderRuntimeEnv,
  serializeModelCatalog,
  shouldSkipOfficialLogin,
} from '../src/runtime/model-catalog.js';
import { planRuntimeInstallation } from '../src/runtime/install.js';
import source from '../src/runtime/source.json' with { type: 'json' };

/** Minimal executable entry so probeZcodeRuntime's `--version` call succeeds. */
function fakeEntry(dir: string): string {
  const entry = join(dir, 'zcode.cjs');
  writeFileSync(entry, `process.stdout.write('${source.cliVersion}\\n');\n`);
  chmodSync(entry, 0o755);
  return entry;
}

function withFakeHome<T>(fn: () => Promise<T>): Promise<T> {
  const previousHome = process.env.HOME;
  const home = mkdtempSync(join(tmpdir(), 'zc-discover-home-'));
  process.env.HOME = home;
  return fn().finally(() => {
    process.env.HOME = previousHome;
  });
}

test('candidates mirror the CLI entry-relative lookup paths', () => {
  const entry = '/Applications/ZCode.app/Contents/Resources/glm/zcode.cjs';
  assert.deepEqual(builtinProviderConfigCandidates(entry), [
    '/Applications/ZCode.app/Contents/Resources/glm/provider/zcode-builtin.json',
    '/config/provider/zcode-builtin.json',
  ]);
});

test('locator finds the old glm/provider layout next to the entry', async () => {
  const root = mkdtempSync(join(tmpdir(), 'zc-discover-old-'));
  const glm = join(root, 'ZCode.app', 'Contents', 'Resources', 'glm');
  mkdirSync(glm, { recursive: true });
  const entry = fakeEntry(glm);
  mkdirSync(join(glm, 'provider'));
  writeFileSync(join(glm, 'provider', 'zcode-builtin.json'), '{}');
  assert.equal(await locateBuiltinProviderConfig(entry), join(glm, 'provider', 'zcode-builtin.json'));
});

test('locator cannot see the 3.12.3 Resources/config/provider layout', async () => {
  // The app ships the file one level above glm/, which neither CLI lookup
  // path reaches — the regression this gate reports.
  const root = mkdtempSync(join(tmpdir(), 'zc-discover-new-'));
  const resources = join(root, 'ZCode.app', 'Contents', 'Resources');
  const glm = join(resources, 'glm');
  mkdirSync(glm, { recursive: true });
  const entry = fakeEntry(glm);
  mkdirSync(join(resources, 'config', 'provider'), { recursive: true });
  writeFileSync(join(resources, 'config', 'provider', 'zcode-builtin.json'), '{}');
  assert.equal(await locateBuiltinProviderConfig(entry), null);
});

test('probe reports the builtin-config readiness issue when unlocatable', async () => {
  await withFakeHome(async () => {
    const root = mkdtempSync(join(tmpdir(), 'zc-discover-probe-'));
    const entry = fakeEntry(root);
    const probe = await probeZcodeRuntime(entry);
    assert.equal(probe.version, source.cliVersion);
    assert.deepEqual(probe.readinessIssue, { ...ZCODE_BUILTIN_PROVIDER_CONFIG_READINESS_ISSUE });
  });
});

test('probe stays quiet when the builtin config is reachable next to the entry', async () => {
  await withFakeHome(async () => {
    // The cli config check still applies; give the fake HOME a config so the
    // assertion isolates the builtin gate.
    const home = process.env.HOME as string;
    mkdirSync(join(home, '.zcode', 'cli'), { recursive: true });
    writeFileSync(join(home, '.zcode', 'cli', 'config.json'), '{}');
    const root = mkdtempSync(join(tmpdir(), 'zc-discover-ok-'));
    const agent = join(root, 'agent');
    mkdirSync(agent);
    const entry = fakeEntry(agent);
    mkdirSync(join(agent, 'provider'));
    writeFileSync(join(agent, 'provider', 'zcode-builtin.json'), '{}');
    writeFileSync(join(root, 'gian-source.json'), JSON.stringify(source));
    writeFileSync(join(root, 'gian-integration.json'), JSON.stringify({
      schemaVersion: source.integrationVersion, upstreamEntrypointSha256: source.protocolEntrypointSha256,
      integratedEntrypointSha256: 'a'.repeat(64), catalogProjectionSha256: 'b'.repeat(64),
    }));
    const probe = await probeZcodeRuntime(entry);
    assert.equal(probe.readinessIssue, undefined);
    assert.deepEqual(probe.contentRoots, [{ path: root, mode: 'directory' }]);
    writeFileSync(join(root, 'gian-source.json'), JSON.stringify({ ...source, commit: 'f'.repeat(40) }));
    assert.deepEqual((await probeZcodeRuntime(entry)).readinessIssue, ZCODE_SOURCE_READINESS_ISSUE);
  });
});

test('ZCode installs the pinned archive in a content-addressed managed directory', () => {
  const input = {
    installerVersion: 1 as const, runtimeId: 'zcode', version: source.cliVersion,
    artifactSha256: 'a'.repeat(64), platform: 'darwin-arm64' as const,
    distribution: { kind: 'managed' as const, format: 'tar.gz' as const, entryRelativePath: source.entryRelativePath },
  };
  const plan = planRuntimeInstallation(input);
  assert.deepEqual(plan.operation, {
    ...input.distribution, directory: `zcode/${source.cliVersion}/${input.artifactSha256}`, candidates: [],
  });
  assert.throws(() => planRuntimeInstallation({ ...input, version: '0.16.5' }), /pinned/);
  assert.throws(() => planRuntimeInstallation({ ...input, platform: 'linux-x64' }), /platform/);
  assert.throws(() => planRuntimeInstallation({ ...input,
    distribution: { kind: 'external-app', entryPath: '/Applications/ZCode.app/Contents/Resources/glm/zcode.cjs' },
  }), /does not match/);
  assert.throws(() => planRuntimeInstallation({ ...input,
    distribution: { ...input.distribution, entryRelativePath: 'bin/zcode' },
  }), /layout/);
});

test('managed CLI discovery does not offer an unrelated installed Desktop runtime', async () => {
  assert.deepEqual((await discoverZcodeRuntimes()).candidates, []);
});

test('probe accepts OPENAI_API_KEY, ZCODE_PERSONAL_PROVIDER_CONFIG_FILE, and ZCODE_SKIP_OFFICIAL_LOGIN without official login', async () => {
  await withFakeHome(async () => {
    const root = mkdtempSync(join(tmpdir(), 'zc-discover-openai-'));
    const agent = join(root, 'agent');
    mkdirSync(agent);
    const entry = fakeEntry(agent);
    mkdirSync(join(agent, 'provider'));
    writeFileSync(join(agent, 'provider', 'zcode-builtin.json'), '{}');
    writeFileSync(join(root, 'gian-source.json'), JSON.stringify(source));
    writeFileSync(join(root, 'gian-integration.json'), JSON.stringify({
      schemaVersion: source.integrationVersion,
      upstreamEntrypointSha256: source.protocolEntrypointSha256,
      integratedEntrypointSha256: 'a'.repeat(64),
      catalogProjectionSha256: 'b'.repeat(64),
    }));

    const saved = {
      OPENAI_API_KEY: process.env.OPENAI_API_KEY,
      ZCODE_PERSONAL_PROVIDER_CONFIG_FILE: process.env.ZCODE_PERSONAL_PROVIDER_CONFIG_FILE,
      ZCODE_SKIP_OFFICIAL_LOGIN: process.env.ZCODE_SKIP_OFFICIAL_LOGIN,
    };
    const restore = () => {
      for (const [k, v] of Object.entries(saved)) {
        if (v === undefined) delete process.env[k];
        else process.env[k] = v;
      }
    };
    try {
      delete process.env.OPENAI_API_KEY;
      delete process.env.ZCODE_PERSONAL_PROVIDER_CONFIG_FILE;
      delete process.env.ZCODE_SKIP_OFFICIAL_LOGIN;
      assert.deepEqual((await probeZcodeRuntime(entry)).readinessIssue, { ...ZCODE_CLI_CONFIG_READINESS_ISSUE });

      process.env.OPENAI_API_KEY = 'sk-test-openai-dummy';
      assert.equal((await probeZcodeRuntime(entry)).readinessIssue, undefined);

      delete process.env.OPENAI_API_KEY;
      const customConfig = join(root, 'custom-provider.json');
      writeFileSync(customConfig, '{}');
      process.env.ZCODE_PERSONAL_PROVIDER_CONFIG_FILE = customConfig;
      assert.equal((await probeZcodeRuntime(entry)).readinessIssue, undefined);

      delete process.env.ZCODE_PERSONAL_PROVIDER_CONFIG_FILE;
      process.env.ZCODE_SKIP_OFFICIAL_LOGIN = '1';
      assert.equal((await probeZcodeRuntime(entry)).readinessIssue, undefined);
    } finally {
      restore();
    }
  });
});

function providerHome(t: TestContext) {
  const HOME = mkdtempSync(join(tmpdir(), 'zc-provider-'));
  t.after(() => rmSync(HOME, { recursive: true, force: true }));
  const dir = join(HOME, '.zcode', 'v2');
  mkdirSync(dir, { recursive: true });
  return { env: { HOME }, path: join(dir, 'provider_config.json'), credentials: join(dir, 'credentials.json') };
}

test('empty provider rules preserve official login and the signed-in model catalog', async t => {
  const { env, path, credentials } = providerHome(t);
  const selection = { providerId: 'bigmodel', modelId: 'GLM-5.3' };
  writeFileSync(path, JSON.stringify({ config: {
    providerConfigRules: { providerRules: [] }, defaultModelSelection: selection,
  } }));
  writeFileSync(credentials, JSON.stringify({ zcodejwttoken: 'fixture-token' }));
  assert.equal(shouldSkipOfficialLogin(env), false);
  const { standalone } = createGianStandaloneRuntimeOptions(env);
  assert.equal(standalone.credentialStore, undefined);

  // Simulate the CLI's default file store and a registry gated on its token.
  const store = standalone.credentialStore ?? {
    load: async (key: string) => JSON.parse(readFileSync(credentials, 'utf8'))[key],
  };
  const token = await store.load('zcodejwttoken');
  const catalog = serializeModelCatalog({ providers: [{
    providerId: selection.providerId,
    models: [{ modelId: selection.modelId, config: {
      enabled: token === 'fixture-token',
      properties: { contextWindow: 200000, inputFormat: { supportsImage: true, supportsPdf: false, supportsVideo: false } },
      optionSpecs: { reasoningLevel: { values: [] }, maxOutputTokens: { max: 4096 } },
    } }],
  }] });
  assert.deepEqual(catalog.models.map(model => model.ref), [selection]);
  const prepared = prepareGianProviderRuntimeEnv({ ...env, OPENAI_API_KEY: 'sk-test' });
  assert.ok(prepared.ZCODE_PERSONAL_PROVIDER_CONFIG_FILE);
});

test('one custom provider rule bypasses official login and preserves the config', t => {
  const { env, path } = providerHome(t);
  writeFileSync(path, JSON.stringify({ config: {
    providerConfigRules: { providerRules: [{ providerId: 'custom' }] },
  } }));
  assert.equal(shouldSkipOfficialLogin(env), true);
  const keyed = { ...env, OPENAI_API_KEY: 'sk-test' };
  assert.equal(prepareGianProviderRuntimeEnv(keyed), keyed);
});

test('missing provider config allows official login', t => {
  const { env } = providerHome(t);
  assert.equal(shouldSkipOfficialLogin(env), false);
});

test('corrupt provider config retains the official login bypass', t => {
  const { env, path } = providerHome(t);
  writeFileSync(path, '{');
  assert.equal(shouldSkipOfficialLogin(env), true);
  const keyed = { ...env, OPENAI_API_KEY: 'sk-test' };
  assert.equal(prepareGianProviderRuntimeEnv(keyed), keyed);
});

test('standalone provider helpers skip official login and synthesize ephemeral OpenAI config', async () => {
  const home = mkdtempSync(join(tmpdir(), 'zc-openai-synth-'));
  try {
    assert.equal(shouldSkipOfficialLogin({ HOME: home }), false);
    assert.equal(shouldSkipOfficialLogin({ HOME: home, ZCODE_SKIP_OFFICIAL_LOGIN: '1' }), true);
    assert.equal(shouldSkipOfficialLogin({ HOME: home, OPENAI_API_KEY: 'sk-test' }), true);
    assert.equal(shouldSkipOfficialLogin({ HOME: home, OPENAI_API_KEY: 'sk-test', ZCODE_SKIP_OFFICIAL_LOGIN: '0' }), false);

    const standaloneOpts = createGianStandaloneRuntimeOptions({ HOME: home, OPENAI_API_KEY: 'sk-test' });
    assert.ok(standaloneOpts.standalone.credentialStore);
    assert.equal(await standaloneOpts.standalone.credentialStore!.load('zcodejwttoken'), null);

    const prepared = prepareGianProviderRuntimeEnv({
      HOME: home,
      OPENAI_API_KEY: 'sk-test-dummy-key',
      OPENAI_BASE_URL: 'https://api.openai.com/v1',
      ZCODE_OPENAI_MODEL: 'gpt-5.4-nano',
    });
    const generatedPath = prepared.ZCODE_PERSONAL_PROVIDER_CONFIG_FILE;
    assert.ok(generatedPath && existsSync(generatedPath));
    const parsed = JSON.parse(readFileSync(generatedPath!, 'utf8')) as {
      schemaVersion: number;
      config: {
        providerConfigRules: { providerRules: Array<{ providerId: string; config: { api: { type: string; baseUrl: string }; personalModelIds: string[] } }> };
        defaultModelSelection: { providerId: string; modelId: string };
      };
    };
    assert.equal(parsed.schemaVersion, 1);
    assert.equal(parsed.config.providerConfigRules.providerRules[0]?.providerId, 'openai');
    assert.equal(parsed.config.providerConfigRules.providerRules[0]?.config.api.type, 'openai-responses');
    assert.equal(parsed.config.providerConfigRules.providerRules[0]?.config.api.baseUrl, 'https://api.openai.com/v1');
    assert.equal(parsed.config.defaultModelSelection.modelId, 'gpt-5.4-nano');
    // User's ~/.zcode is never created or modified.
    assert.equal(existsSync(join(home, '.zcode')), false);
    rmSync(dirname(generatedPath!), { recursive: true, force: true });
  } finally {
    rmSync(home, { recursive: true, force: true });
  }
});
