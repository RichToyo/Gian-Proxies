#!/usr/bin/env node

import { mkdirSync, readFileSync } from 'node:fs';
import { dirname, isAbsolute, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { parseArgs } from 'node:util';

import { runProxyServer, type JsonRpcErrorObject } from '@gian/proxy-kit';
import { MAX_NDJSON_LINE_BYTES } from '@gian/proxy-protocol';
import { isRuntimeBootstrapOffer, serveRuntimeBootstrap } from '@gian/proxy-protocol/node';

import type { AgyLaunchProfile } from '../core/agy-options.js';
import { AntigravityLaneRouter } from '../core/lanes.js';
import { AntigravityProxyService } from '../core/service.js';
import { AntigravityProtocolV2Adapter } from '../protocol/v2-adapter.js';
import { AntigravityAcpClient } from '../runtime/acp-client.js';
import { runGianStdioHelper } from '../core/stdio-relay.js';
import { discoverAntigravityRuntimes, probeAntigravityRuntime } from '../runtime/discover.js';
import { planRuntimeInstallation } from '../runtime/install.js';
import { SUBSCRIPTION_ONLY_AGY_BUILD } from '../runtime/qualified-agy.js';
import { isAntigravityCliBinary } from '../runtime/layout.js';
import { ProtocolError, standardError, validateRequest } from '../transport/protocol.js';

const PLUGIN_ID = 'io.gian.antigravity';

/** Production `agy models` query budget: stays below Host's 30s
 *  `PROXY_SESSION_RPC_TIMEOUT_MS` while still allowing one 10s TLS timeout
 *  plus retry round-trip. */
const PRODUCTION_CLI_MODELS_TIMEOUT_MS = 22_000;

/** Requests that answer a runtime blocked inside a session request, so they
 *  never queue behind that session. */
const OVERTAKE_METHODS = new Set(['interaction.respond', 'turn.interrupt', 'shutdown']);
/** `initialize` runs alone: no session request starts before it settles. */
const BARRIER_METHODS = new Set(['initialize']);

function packageVersion(): string {
  let directory = dirname(fileURLToPath(import.meta.url));
  for (let depth = 0; depth < 6; depth += 1) {
    try {
      const value = JSON.parse(readFileSync(join(directory, 'package.json'), 'utf8')) as { name?: string; version?: string };
      if (value.name === '@gian/antigravity-proxy' && value.version) return value.version;
    } catch { /* The bundled and source entrypoints have different depths. */ }
    const parent = dirname(directory);
    if (parent === directory) break;
    directory = parent;
  }
  throw new Error('Antigravity Proxy package identity is unavailable.');
}

async function main(): Promise<void> {
  const { values } = parseArgs({
    options: {
      'antigravity-bin': { type: 'string' },
      'self-test': { type: 'boolean' },
      authenticate: { type: 'boolean' },
      'gian-mcp-stdio': { type: 'boolean' },
    },
  });
  if (values['gian-mcp-stdio']) { await runGianStdioHelper(); return; }
  const version = packageVersion();
  if (values['self-test']) {
    process.stdout.write(`${JSON.stringify({ schemaVersion: 4, id: PLUGIN_ID, pluginVersion: version, ok: true })}\n`);
    return;
  }
  if (isRuntimeBootstrapOffer()) {
    if (values.authenticate) throw new Error('Authentication is not a bootstrap operation.');
    await serveRuntimeBootstrap({
      pluginId: PLUGIN_ID, pluginName: 'Antigravity', pluginVersion: version, processScope: 'shared',
      installPlan: planRuntimeInstallation, discover: discoverAntigravityRuntimes, probe: probeAntigravityRuntime,
    });
    return;
  }
  // Either the `agy` CLI (launched as `agy acp`) or a legacy extracted server.
  const binaryPath = values['antigravity-bin'] ?? process.env.GIAN_RUNTIME_BIN ?? process.env.ANTIGRAVITY_BIN;
  if (!binaryPath || !isAbsolute(binaryPath)) throw new Error('An absolute Antigravity runtime path is required.');
  const runtime = new AntigravityAcpClient({ binaryPath });
  if (values.authenticate) {
    try {
      await runtime.ensureStarted();
      await runtime.authenticate({ methodId: 'oauth-personal' });
      process.stdout.write(`${JSON.stringify({ ok: true, authentication: 'oauth-personal' })}\n`);
    } finally { await runtime.stop(); }
    return;
  }

  // The `agy` CLI takes permission options per process: a process per
  // launch profile (bots and their Workers never ask). The legacy server and
  // the subscription-only evaluation build keep one plain process.
  const lanes = isAntigravityCliBinary(binaryPath) && process.env.GIAN_AGY_SUBSCRIPTION_ONLY !== '1';
  const dataDir = process.env.GIAN_PLUGIN_DATA_DIR;
  const laneRoot = dataDir && isAbsolute(dataDir) ? join(dataDir, 'agy-lanes') : undefined;
  if (lanes && dataDir && isAbsolute(dataDir)) {
    // agy 1.5.24 counts its own working directory as part of every session's
    // workspace. Started in the Host's (`/` for the app) it never asked
    // before reading a file outside the chat's folder. The Proxy and the agy
    // processes it starts run in an empty folder of the Proxy's own (agy's
    // tool titles are relative to it; see `core/paths.ts`).
    const agyCwd = join(dataDir, 'agy-cwd');
    mkdirSync(agyCwd, { recursive: true, mode: 0o700 });
    process.chdir(agyCwd);
  }

  await runProxyServer({
    tag: 'antigravity-proxy',
    toJsonRpcError: (error) => standardError(error) as unknown as JsonRpcErrorObject,
    overtakeMethods: OVERTAKE_METHODS,
    barrierMethods: BARRIER_METHODS,
    // Requests are serialized per session; different sessions run side by side.
    // Quota and sessionless catalog probes run in their own lanes so a slow
    // 24s quota read never blocks `catalog.resolve` past Host's 30s timeout.
    laneKey: (request) => {
      if (request.method === 'account.quota.read') return '__quota__';
      if (typeof request.params.sessionId === 'string') return request.params.sessionId;
      if (request.method === 'catalog.list' || request.method === 'catalog.resolve') return '__catalog__';
      return '';
    },
    // An adapter whose request task rejects instead of answering is broken:
    // retire the owned runtime rather than keep serving.
    failClosedOnDispatchRejection: true,
    writer: {
      maxLineBytes: MAX_NDJSON_LINE_BYTES,
      oversized: () => new ProtocolError('RUNTIME_ERROR', 'Proxy output exceeds the negotiated frame limit.'),
    },
    // Native diagnostics can contain OAuth material, so a crash reports
    // nothing but the fact.
    onCrash: () => {
      process.stderr.write('Antigravity Proxy failed; retiring its owned runtime.\n');
    },
    async createHandler(_emit, emitImmediate) {
      const service = lanes
        ? new AntigravityLaneRouter((launch: AgyLaunchProfile) => new AntigravityProxyService({
          allowClaude: true, runtime: new AntigravityAcpClient({ binaryPath, launch, ...(laneRoot ? { laneRoot } : {}) }),
        }))
        : new AntigravityProxyService({ runtime, allowClaude: isAntigravityCliBinary(binaryPath) });
      // The adapter orders its own notifications behind the Responses it
      // writes, so it emits directly.
      const adapter = new AntigravityProtocolV2Adapter(service, version, emitImmediate, {
        // Models and quota come from the same `agy` binary as the sessions.
        cliModels: { runtimeBinaryPath: binaryPath, timeoutMs: PRODUCTION_CLI_MODELS_TIMEOUT_MS },
        ...(binaryPath ? { stdioRelay: { binaryPath, entry: fileURLToPath(import.meta.url),
          // The 1.5.27 relay was qualified with isolated workers, not with
          // the separate subscription-only launch used for model evaluation.
          ...(process.env.GIAN_AGY_SUBSCRIPTION_ONLY === '1' ? { qualifiedBuilds: [SUBSCRIPTION_ONLY_AGY_BUILD] } : {}),
        } } : {}),
        permissionOptions: lanes,
      });
      return {
        async dispatch(request, respond) {
          let validated;
          try {
            validated = validateRequest({ jsonrpc: '2.0', ...request });
          } catch (error) {
            respond(undefined, error);
            return;
          }
          await adapter.dispatch(validated, respond);
        },
        close: () => adapter.close(),
      };
    },
  });
}

main().catch(() => {
  // Native diagnostics can contain OAuth material. The structured normal
  // request path reports redacted errors; startup failures stay generic.
  process.stderr.write('Antigravity Proxy startup or transport failed.\n');
  process.exitCode = 1;
});
