/**
 * Gian host services (the Host's Streamable HTTP MCP endpoint) for one DSH
 * Agent.
 *
 * DSH has a native MCP client, `@deepseek-ai/dsh-mcp-client`. One instance
 * mounted on an unpublished Agent's scoped context registers its tools for
 * that Agent alone (`mcp__<serverName>__<tool>`), keeps its transport and
 * headers private to that Agent, and closes when the Agent is disposed. The
 * official DSH ACP server attaches per-session `mcpServers` the same way
 * (`@deepseek-ai/dsh-acp` `mountAcpMcpServers`: `agentCtx.plugin(McpClient,
 * config)` from the Agent `setup` callback, for both new and resumed
 * sessions). The bridge reuses that seam, so every Gian session gets exactly
 * its own descriptor even though one DSH Host serves several sessions.
 *
 * The client module is resolved from the running DSH install (the CLI entry
 * the process was started with), never from the bridge's own package
 * directory, so it shares the runtime's scope and tool registries. The
 * capability is offered only on a DSH version where this was verified live.
 */

import { readFileSync, realpathSync } from 'node:fs';
import { validateHeaderName, validateHeaderValue } from 'node:http';
import { createRequire } from 'node:module';
import { createHash } from 'node:crypto';
import { pathToFileURL } from 'node:url';

import { BridgeProtocolError } from './jsonrpc.js';

/** DSH releases on which per-Agent host services were verified end to end. */
export const HOST_SERVICE_QUALIFIED_DSH_VERSIONS: readonly string[] = ['0.2.2-rc.5'];

const MCP_CLIENT_PACKAGE = '@deepseek-ai/dsh-mcp-client';
/** `dsh-mcp-client` serverName contract. */
const SERVER_NAME = /^[A-Za-z0-9_-]{1,32}$/;
const MAX_HOST_SERVICES = 8;
/**
 * Bound on connecting and listing tools, kept well inside the Proxy's 30 s
 * request window so a stuck endpoint fails the create instead of outliving it.
 */
const HOST_SERVICE_STARTUP_TIMEOUT_MS = 15_000;

/** One validated Streamable HTTP MCP descriptor from `session.create` / `session.fork`. */
export interface BridgeHostService {
  id: string;
  url: string;
  headers: Record<string, string>;
}

/** The parts of `@deepseek-ai/dsh-mcp-client` the bridge mounts. */
export interface DshMcpClientModule {
  name?: unknown;
  inject?: unknown;
  Config: (input: Record<string, unknown>) => Record<string, unknown>;
  apply: (ctx: never, config: never) => unknown;
}

/** Scoped Agent context: Cordis `plugin()` resolves once the instance is active. */
interface PluginContext {
  plugin?: (plugin: DshMcpClientModule, config: Record<string, unknown>) => unknown;
}

function invalid(message: string): BridgeProtocolError {
  return new BridgeProtocolError(-32602, message);
}

function record(value: unknown): Record<string, unknown> | null {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
    ? value as Record<string, unknown>
    : null;
}

/** A DSH serverName for a descriptor id: kept when valid, else slug + digest. */
export function hostServiceServerName(id: string): string {
  if (SERVER_NAME.test(id)) return id;
  const slug = id.normalize('NFKD')
    .replace(/[^A-Za-z0-9_-]+/g, '_')
    .replace(/^_+|_+$/g, '')
    .slice(0, 20) || 'service';
  const digest = createHash('sha256').update(id).digest('hex').slice(0, 8);
  return `${slug}_${digest}`.slice(0, 32);
}

/**
 * Validate the wire `hostServices` array. Absent means none. Every failure is
 * a caller error that names no header value.
 */
export function parseHostServices(value: unknown): BridgeHostService[] {
  if (value === undefined || value === null) return [];
  if (!Array.isArray(value)) throw invalid('params.hostServices must be an array.');
  if (value.length > MAX_HOST_SERVICES) throw invalid(`params.hostServices allows at most ${MAX_HOST_SERVICES} entries.`);
  const names = new Set<string>();
  return value.map((raw, index) => {
    const service = record(raw);
    const transport = record(service?.transport);
    const id = service?.id;
    const url = transport?.url;
    if (service === null || typeof id !== 'string' || id.trim().length === 0
      || /[\u0000-\u001f\u007f]/.test(id)
      || service.protocol !== 'mcp' || transport === null
      || transport.type !== 'streamable-http' || typeof url !== 'string') {
      throw invalid(`params.hostServices[${index}] is not a Streamable HTTP MCP descriptor.`);
    }
    try {
      const parsed = new URL(url);
      if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') throw new Error('scheme');
    } catch {
      throw invalid(`params.hostServices[${index}].transport.url must be an absolute HTTP(S) URL.`);
    }
    const rawHeaders = transport.headers === undefined ? {} : record(transport.headers);
    if (rawHeaders === null) throw invalid(`params.hostServices[${index}].transport.headers must be an object.`);
    // A null prototype keeps a "__proto__" header as data.
    const headers = Object.create(null) as Record<string, string>;
    const seen = new Set<string>();
    for (const [name, headerValue] of Object.entries(rawHeaders)) {
      try {
        if (typeof headerValue !== 'string') throw new Error('type');
        validateHeaderName(name);
        validateHeaderValue(name, headerValue);
      } catch {
        throw invalid(`params.hostServices[${index}].transport.headers contains an invalid header.`);
      }
      if (seen.has(name.toLowerCase())) {
        throw invalid(`params.hostServices[${index}].transport.headers repeats a header name.`);
      }
      seen.add(name.toLowerCase());
      headers[name] = headerValue;
    }
    const serverName = hostServiceServerName(id);
    if (names.has(serverName)) throw invalid('params.hostServices contains a duplicate id.');
    names.add(serverName);
    return { id, url, headers };
  });
}

/**
 * Load `@deepseek-ai/dsh-mcp-client` from the DSH install this process runs.
 * `runtimeVersion` is the version of that same install (read from its CLI
 * entry, not from whatever `@deepseek-ai/dsh` the bridge could resolve).
 * Returns null (capability off) when the entry, the package, or its version
 * does not line up with a qualified runtime.
 */
export async function loadRuntimeMcpClient(
  entrypoint: string | undefined,
  runtimeVersion: string | null,
): Promise<DshMcpClientModule | null> {
  if (!entrypoint || runtimeVersion === null
    || !HOST_SERVICE_QUALIFIED_DSH_VERSIONS.includes(runtimeVersion)) return null;
  try {
    const runtimeRequire = createRequire(realpathSync(entrypoint));
    const manifest = JSON.parse(readFileSync(
      runtimeRequire.resolve(`${MCP_CLIENT_PACKAGE}/package.json`),
      'utf8',
    )) as { name?: unknown; version?: unknown };
    if (manifest.name !== MCP_CLIENT_PACKAGE || manifest.version !== runtimeVersion) return null;
    const loaded = await import(pathToFileURL(runtimeRequire.resolve(MCP_CLIENT_PACKAGE)).href) as Partial<DshMcpClientModule>;
    return typeof loaded.apply === 'function' && typeof loaded.Config === 'function'
      ? loaded as DshMcpClientModule
      : null;
  } catch {
    return null;
  }
}

/**
 * Mount one DSH MCP client per descriptor on an unpublished Agent's scoped
 * context. Startup failures reject (the Agent is rolled back), so a session
 * that asked for host services never starts without them.
 */
export async function mountHostServices(
  scopedContext: object,
  client: DshMcpClientModule,
  services: readonly BridgeHostService[],
): Promise<void> {
  if (services.length === 0) return;
  const agentCtx = scopedContext as PluginContext;
  if (typeof agentCtx.plugin !== 'function') {
    throw new BridgeProtocolError(
      -32000,
      'DSH Agent context cannot mount host services.',
      'RUNTIME_UNAVAILABLE',
    );
  }
  for (const service of services) {
    const config = client.Config({
      transport: 'streamable-http',
      serverName: hostServiceServerName(service.id),
      url: service.url,
      headers: { ...service.headers },
      startupTimeoutMs: HOST_SERVICE_STARTUP_TIMEOUT_MS,
      failOnStartupError: true,
    });
    try {
      await agentCtx.plugin(client, config);
    } catch (error) {
      // Only the top-level message: causes may carry transport detail.
      const detail = error instanceof Error ? error.message : 'activation failed';
      throw new BridgeProtocolError(
        -32000,
        `Host service ${JSON.stringify(service.id)} could not be attached to the DSH Agent: ${detail}`,
        'RUNTIME_UNAVAILABLE',
        true,
      );
    }
  }
}
