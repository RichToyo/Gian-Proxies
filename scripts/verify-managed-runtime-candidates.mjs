#!/usr/bin/env node
import { execFile } from 'node:child_process';
import { createHash } from 'node:crypto';
import { chmod, lstat, mkdir, mkdtemp, readFile, realpath, rm, stat } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { promisify } from 'node:util';

import { assertZcodeSourceBinding } from './zcode-runtime-source.mjs';
import { verifyZcodeRuntimeProtocol } from './verify-zcode-runtime-protocol.mjs';
import { proxyDefinitions } from './build-proxy-artifacts.mjs';
import { upstreamRuntimeCandidates } from './build-managed-runtime-candidates.mjs';
import { proxyReleaseMetadata } from './proxy-release-metadata.mjs';

const execFileAsync = promisify(execFile);
const rootDir = resolve(dirname(fileURLToPath(import.meta.url)), '..');

function digest(bytes) {
  return createHash('sha256').update(bytes).digest('hex');
}

export function proxyProbeCoordinate(candidate, coordinates, definitions = proxyDefinitions) {
  const definition = definitions.find(item => item.id === candidate.provider);
  const coordinate = coordinates.find(item => item.pluginId === definition?.pluginId
    && item.runtimeId === definition?.runtime.id && item.version === candidate.version);
  if (coordinate?.probe?.kind !== 'proxy') {
    if (candidate.probe) throw new Error('Runtime candidate has no pinned Proxy probe coordinate.');
    return null;
  }
  if (candidate.format !== coordinate.format || candidate.entryRelativePath !== coordinate.entryRelativePath
    || candidate.asset.sha256 !== coordinate.asset.sha256 || candidate.asset.size !== coordinate.asset.size) {
    throw new Error('Runtime candidate differs from the pinned Proxy probe coordinate.');
  }
  return { coordinate, definition };
}

export async function verifyProxyRuntimeCandidate({ candidate, definition, entryPath, home, repositoryRoot = rootDir }) {
  const binding = definition.runtimeQualification;
  if (!binding) throw new Error('Runtime candidate requires a package-owned qualification probe.');
  const packageRoot = await realpath(join(repositoryRoot, 'packages/proxies', definition.directory));
  const modulePath = join(packageRoot, binding.module);
  const info = await lstat(modulePath);
  const canonical = await realpath(modulePath);
  if (!info.isFile() || info.isSymbolicLink() || !canonical.startsWith(`${packageRoot}/`)) {
    throw new Error('Runtime qualification probe escapes its declared Proxy package.');
  }
  const probe = (await import(pathToFileURL(canonical).href))[binding.export];
  if (typeof probe !== 'function') throw new Error('Package Runtime qualification probe is unavailable.');
  const result = await probe(entryPath, { ...process.env, HOME: home, GEMINI_HOME: home, GIAN_AGENT_HOME: home });
  // The Antigravity CLI (`agy acp`) has no home override: it always uses the
  // account's ~/.gemini, so its probe reports $HOME/.gemini for this HOME.
  const configHomes = candidate.provider === 'antigravity' ? [home, join(home, '.gemini')] : [home];
  if (result?.runtimeId !== definition.runtime.id || result.displayName !== definition.runtime.displayName
    || result.path !== entryPath || result.version !== candidate.version || !configHomes.includes(result.configHome)
    || !Array.isArray(result.contentRoots) || !result.contentRoots.some(root => root.path === entryPath)) {
    throw new Error('Package Runtime qualification probe identity/version/layout differs.');
  }
  for (const content of result.contentRoots) {
    if (content.mode !== 'file' || !content.path.startsWith(`${dirname(entryPath)}/`)) {
      throw new Error('Package Runtime qualification probe content root escapes the extracted Runtime.');
    }
  }
  return result.version;
}

export async function verifyManagedRuntimeCandidates(directory = join(rootDir, 'artifacts/runtimes')) {
  const { extractManagedRuntimeArchive } = await import('../support/runtime-extractor/dist/safe-extract.js');
  const devRuntimeCoordinates = JSON.parse(await readFile(new URL('../support/runtime-extractor/dev-runtime-coordinates.json', import.meta.url), 'utf8'));
  const candidateDir = resolve(directory);
  const manifest = JSON.parse(await readFile(join(candidateDir, 'runtime-candidates.json'), 'utf8'));
  if (manifest.schemaVersion !== 1 || manifest.platform !== 'darwin-arm64' || !Array.isArray(manifest.candidates)) {
    throw new Error('Managed Runtime candidate manifest is invalid.');
  }
  // ZCode creates a Unix socket below HOME. macOS's per-user TMPDIR can be
  // long enough that the socket name exceeds sun_path and listen fails EINVAL.
  const tempRoot = await mkdtemp(join(process.platform === 'darwin' ? '/tmp' : tmpdir(), 'grv-'));
  try {
    for (const candidate of manifest.candidates) {
      const assetPath = join(candidateDir, candidate.asset.name);
      if (candidate.provider === 'minimax' && (candidate.version !== '0.9.4' || candidate.format !== 'tar.gz'
        || candidate.entryRelativePath !== 'bin/mcode' || candidate.asset.name !== 'minimax.tar.gz')) {
        throw new Error('Unexpected MiniMax Runtime coordinate.');
      }
      const asset = await readFile(assetPath);
      const info = await stat(assetPath);
      if (digest(asset) !== candidate.asset.sha256 || info.size !== candidate.asset.size) {
        throw new Error(`${candidate.provider} Runtime asset differs from its manifest.`);
      }
      if (candidate.provider === 'pi') {
        const pin = upstreamRuntimeCandidates.pi;
        const name = `pi-${pin.version}-darwin-arm64.tar.gz`;
        const url = `https://github.com/RichToyo/Gian-Proxies/releases/download/${proxyReleaseMetadata('pi').tag}/${name}`;
        if (candidate.format !== pin.format || candidate.asset.publish !== true
          || candidate.asset.name !== name || candidate.asset.url !== url
          || candidate.asset.sha256 !== pin.repacked.sha256 || candidate.asset.size !== pin.repacked.size
          || candidate.version !== pin.version || candidate.entryRelativePath !== pin.entryRelativePath) {
          throw new Error('Pi Runtime does not match its standalone distribution.');
        }
      }
      if (candidate.provider === 'codex' || candidate.provider === 'kimi') {
        const pin = devRuntimeCoordinates.find(item => item.pluginId === candidate.provider);
        if (candidate.format !== 'tar.gz' || candidate.asset.publish !== true || candidate.version !== pin?.version
          || candidate.entryRelativePath !== pin.entryRelativePath || candidate.asset.url !== pin.asset.url
          || candidate.asset.sha256 !== pin.asset.sha256 || candidate.asset.size !== pin.asset.size) {
          throw new Error(`${candidate.provider} Runtime differs from the pinned repacked release asset.`);
        }
      }
      let entryPath = assetPath;
      if (candidate.format === 'tar.gz') {
        const destination = join(tempRoot, candidate.provider);
        await mkdir(destination, { recursive: true, mode: 0o700 });
        try {
          await extractManagedRuntimeArchive(asset, destination);
        } catch (error) {
          throw new Error(`${candidate.provider} Runtime extraction failed: ${error instanceof Error ? error.message : String(error)}`);
        }
        entryPath = join(destination, candidate.entryRelativePath);
      }
      await chmod(entryPath, 0o700);
      if (candidate.provider === 'zcode') {
        assertZcodeSourceBinding(candidate);
        const provenance = JSON.parse(await readFile(join(dirname(entryPath), '../gian-source.json'), 'utf8'));
        assertZcodeSourceBinding({ ...candidate, source: provenance });
        const integration = JSON.parse(await readFile(join(dirname(entryPath), '../gian-integration.json'), 'utf8'));
        if (integration.schemaVersion !== provenance.integrationVersion
          || integration.upstreamEntrypointSha256 !== provenance.protocolEntrypointSha256
          || !/^[a-f0-9]{64}$/.test(integration.integratedEntrypointSha256 ?? '')
          || !/^[a-f0-9]{64}$/.test(integration.catalogProjectionSha256 ?? '')) {
          throw new Error('ZCode Runtime integration provenance is invalid.');
        }
        await readFile(join(dirname(entryPath), 'provider/zcode-builtin.json'));
      }
      const entry = await readFile(entryPath);
      if (digest(entry) !== candidate.entry.sha256 || entry.length !== candidate.entry.size) {
        throw new Error(`${candidate.provider} Runtime entry differs from its manifest.`);
      }
      const home = join(tempRoot, `${candidate.provider}-home`);
      await mkdir(home, { recursive: true, mode: 0o700 });
      const proxyProbe = proxyProbeCoordinate(candidate, devRuntimeCoordinates);
      if (candidate.provider === 'minimax') {
        const cwd = resolve(dirname(entryPath), '..');
        const env = { HOME: home, MINIMAX_DATA_DIR: join(home, '.minimax'), PATH: '/usr/bin:/bin' };
        const options = { cwd, env, timeout: 20_000 };
        const binding = await readFile(join(cwd, 'node_modules/better-sqlite3/build/Release/better_sqlite3.node'));
        // This digest is also in the pinned CLI's trusted native prebuild list.
        if (digest(binding) !== 'c6fac315df023cf5efec45a3511e6515c6b0f7461a4a284b1b7a79c7ef8febe7') {
          throw new Error('MiniMax Runtime SQLite binding differs.');
        }
        await execFileAsync(join(cwd, 'bin/node'), ['-e', `
          if (process.versions.modules !== '137' || process.arch !== 'arm64') process.exit(1);
          const db = new (require('better-sqlite3'))(':memory:');
          if (db.prepare('SELECT 1 AS n').get().n !== 1) process.exit(1);
          db.close();
        `], options);
        const { stdout } = await execFileAsync(entryPath, ['--version'], options);
        if (stdout.trim() !== candidate.version) throw new Error('MiniMax Runtime version differs.');
        continue;
      }
      if (proxyProbe) {
        const { definition } = proxyProbe;
        await verifyProxyRuntimeCandidate({ candidate, definition, entryPath, home });
        continue;
      }
      const script = /\.(?:c?js|mjs)$/.test(entryPath);
      const result = await execFileAsync(script ? process.execPath : entryPath, script ? [entryPath, '--version'] : ['--version'], {
        cwd: tempRoot,
        encoding: 'utf8',
        timeout: 20_000,
        maxBuffer: 64 * 1024,
        env: {
          ...process.env,
          HOME: home,
          ...(candidate.provider === 'pi' ? { PI_CODING_AGENT_DIR: join(home, '.pi', 'agent') } : {}),
          CLAUDE_CONFIG_DIR: home,
          CODEX_HOME: home,
          KIMI_HOME: home,
          GROK_HOME: home,
          GROK_DISABLE_AUTOUPDATER: '1',
          GROK_SANDBOX: 'workspace',
          DSH_HOME: home,
          DISABLE_AUTOUPDATER: '1',
          DSH_TELEMETRY_DISABLED: '1',
        },
      });
      if (!`${result.stdout}\n${result.stderr}`.includes(candidate.version)) {
        throw new Error(`${candidate.provider} extracted Runtime reports a different version.`);
      }
      if (candidate.provider === 'zcode') await verifyZcodeRuntimeProtocol(entryPath, home, tempRoot);
    }
    return manifest.candidates.length;
  } finally {
    await rm(tempRoot, { recursive: true, force: true });
  }
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const index = process.argv.indexOf('--directory');
  const directory = index >= 0 ? process.argv[index + 1] : undefined;
  verifyManagedRuntimeCandidates(directory).then(count => {
    console.log(`verified ${count} managed Runtime candidate artifacts`);
  }).catch(error => {
    console.error(error instanceof Error ? error.message : String(error));
    process.exitCode = 1;
  });
}
