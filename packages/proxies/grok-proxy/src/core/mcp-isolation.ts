import { promises as fsp } from 'node:fs';
import { homedir } from 'node:os';
import { isAbsolute, join } from 'node:path';

import { agentHome } from './home.js';
import { unwrapExtMethodResult } from '../runtime/acp-wire.js';

/**
 * Isolation boundary for session-level Host Streamable HTTP MCP injection.
 *
 * The stdio grok agent merges MCP servers from several sources
 * (config.toml `[mcp_servers]`, project config, `.mcp.json`, imported vendor
 * configs, plugins, and the client-provided `mcpServers` list). A
 * client-provided server replaces a configured server with the same name for
 * that session. Grok 1.0.109 `agent stdio` does not apply the top-level
 * `--deny` and `--disallowed-tools` flags (checked against the real CLI: a
 * configured server's tool still ran through `search_tool`/`use_tool`), so
 * those flags are kept only as defense in depth. The boundary is:
 *
 *  1. Admission — only Host-approved Streamable HTTP descriptors are injected
 *     (`{ type: 'http', name, url, headers }`). Stdio/SSE descriptors are
 *     rejected: the Host must not be able to execute local processes through
 *     MCP injection.
 *  2. Turn-off — every other server name Grok lists before the session (plus
 *     the disk scan below) is sent as a same-name client server at an address
 *     that cannot be connected (`MCP_TURNED_OFF_URL`). Grok then never
 *     contacts the configured server for that session.
 *  3. Runtime verification — when Host MCP is admitted, `x.ai/mcp/list` must
 *     prove the executable set before any prompt: admitted servers are live,
 *     turned-off servers offer no tools, and nothing else is executable. A
 *     miss, an unresolved catalog, or anything else fails the session.
 *     Logging the mismatch is not the boundary. Grok lists a client-provided
 *     server as `type: "stdio"` with an empty command and keeps the
 *     configured type/url for a replaced name, so type and url are not
 *     compared.
 *
 * Scanning here only reads configuration files; it never connects to an MCP
 * server and never executes a hook.
 */

/** A client-provided MCP address nothing can listen on (port 0). A server
 *  sent with this URL replaces the configured server of the same name and
 *  never connects. */
export const MCP_TURNED_OFF_URL = 'http://127.0.0.1:0/gian-mcp-turned-off';

export const MAX_HOST_MCP_SERVERS = 8;
export const MAX_HOST_MCP_NAME_LENGTH = 64;
export const MAX_HOST_MCP_URL_LENGTH = 2048;
export const MAX_HOST_MCP_HEADERS = 16;
const HOST_MCP_NAME_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;

export interface HostMcpServiceDescriptor {
  name: string;
  url: string;
  headers: Array<{ name: string; value: string }>;
}

export interface AdmittedHostMcp {
  /** ACP `McpServer` payloads for `session/new`/`session/load`/`session/resume`. */
  readonly servers: Array<Record<string, unknown>>;
  /** Approved server names for runtime verification. */
  readonly names: readonly string[];
}

export class McpAdmissionError extends Error {
  constructor(readonly reason: string) {
    super(reason);
    this.name = 'McpAdmissionError';
  }
}

function record(value: unknown): Record<string, unknown> {
  return value && typeof value === 'object' && !Array.isArray(value)
    ? value as Record<string, unknown>
    : {};
}

function nonEmptyString(value: unknown): string | null {
  return typeof value === 'string' && value.length > 0 ? value : null;
}

function isHttpUrl(value: string): boolean {
  try {
    const url = new URL(value);
    return (url.protocol === 'https:' || url.protocol === 'http:')
      && url.hostname.length > 0;
  } catch {
    return false;
  }
}

/**
 * Parse and admit Host `hostServices.integration.mcp.streamableHttp`
 * descriptors. Mirrors the descriptor shape used by the Kimi Proxy so Hosts
 * send one format: `{ id, protocol: 'mcp', transport: { type:
 * 'streamable-http', url, headers } }`.
 */
export function admitHostStreamableHttpServices(hostServices: unknown): AdmittedHostMcp {
  // Hosts send an array of service descriptors (same shape as the Kimi Proxy
  // contract): [{ id, protocol: 'mcp', transport: { type: 'streamable-http', url, headers } }].
  const rawList = hostServices;
  if (!Array.isArray(rawList) || rawList.length === 0) {
    throw new McpAdmissionError('hostServices must be a non-empty array of MCP service descriptors.');
  }
  if (rawList.length > MAX_HOST_MCP_SERVERS) {
    throw new McpAdmissionError(
      `Host MCP injection is limited to ${MAX_HOST_MCP_SERVERS} servers per session.`,
    );
  }
  const seen = new Set<string>();
  const servers: Array<Record<string, unknown>> = [];
  const names: string[] = [];
  for (const raw of rawList) {
    const service = record(raw);
    const id = nonEmptyString(service.id);
    const transport = record(service.transport);
    const url = nonEmptyString(transport.url);
    if (!id || service.protocol !== 'mcp') {
      throw new McpAdmissionError('Each Host MCP service requires id and protocol "mcp".');
    }
    if (transport.type !== 'streamable-http') {
      throw new McpAdmissionError(
        `Host MCP service ${id}: only transport type "streamable-http" is supported; stdio and SSE injection is rejected.`,
      );
    }
    if (!url || !isHttpUrl(url) || url.length > MAX_HOST_MCP_URL_LENGTH) {
      throw new McpAdmissionError(
        `Host MCP service ${id}: transport.url must be an absolute http(s) URL.`,
      );
    }
    if (!HOST_MCP_NAME_PATTERN.test(id) || id.length > MAX_HOST_MCP_NAME_LENGTH) {
      throw new McpAdmissionError(
        `Host MCP service id "${id}" must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}.`,
      );
    }
    if (seen.has(id)) {
      throw new McpAdmissionError(`Host MCP service id "${id}" was sent twice.`);
    }
    seen.add(id);
    const headers: Array<{ name: string; value: string }> = [];
    const rawHeaders = record(transport.headers);
    const headerNames = Object.keys(rawHeaders);
    if (headerNames.length > MAX_HOST_MCP_HEADERS) {
      throw new McpAdmissionError(`Host MCP service ${id}: at most ${MAX_HOST_MCP_HEADERS} headers are allowed.`);
    }
    for (const name of headerNames) {
      const value = rawHeaders[name];
      if (typeof value !== 'string') {
        throw new McpAdmissionError(`Host MCP service ${id}: transport headers must be strings.`);
      }
      headers.push({ name, value });
    }
    servers.push({ type: 'http', name: id, url, headers });
    names.push(id);
  }
  return { servers, names };
}

/** Names Grok listed (or the disk scan found) that are not admitted, in
 *  first-seen order, without duplicates. */
export function mcpNamesToTurnOff(
  sources: ReadonlyArray<readonly string[]>,
  admitted: AdmittedHostMcp | null,
): string[] {
  const approved = new Set(admitted?.names ?? []);
  const names: string[] = [];
  for (const source of sources) {
    for (const name of source) {
      if (typeof name !== 'string' || name.length === 0 || approved.has(name) || names.includes(name)) continue;
      names.push(name);
    }
  }
  return names;
}

/** Same-name client servers that keep the configured servers off. */
export function turnedOffMcpServers(names: readonly string[]): Array<Record<string, unknown>> {
  return names.map((name) => ({ type: 'http', name, url: MCP_TURNED_OFF_URL, headers: [] }));
}

export function isTurnedOffMcpServer(server: unknown): boolean {
  return record(server).url === MCP_TURNED_OFF_URL;
}

export function grokHome(): string {
  // The same Provider Home rule as the child spawn env: GIAN_AGENT_HOME
  // first, legacy GROK_HOME next, the machine default last. Scanning anywhere
  // else would build a spawn boundary from a directory the CLI never reads.
  const home = agentHome(process.env);
  return home && isAbsolute(home)
    ? home
    : join(homedir(), '.grok');
}

async function readTextBounded(path: string, maxBytes: number): Promise<string | null> {
  try {
    const stat = await fsp.lstat(path);
    if (stat.isSymbolicLink() || !stat.isFile() || stat.size > maxBytes) return null;
    return await fsp.readFile(path, 'utf8');
  } catch {
    return null;
  }
}

/** Extract `[mcp_servers.<name>]` table names from a grok config.toml. */
export function mcpServerNamesFromToml(content: string): string[] {
  const names: string[] = [];
  const tablePattern = /^\s*\[\s*mcp_servers\s*\.\s*(?:"([^"\]]+)"|([^\]\s"#]+))\s*\]\s*$/gm;
  for (const match of content.matchAll(tablePattern)) {
    const raw = match[1] ?? match[2] ?? '';
    const name = raw.trim();
    if (name && !names.includes(name)) names.push(name);
  }
  return names;
}

function mcpServerNamesFromJson(content: string): string[] {
  try {
    const parsed = JSON.parse(content) as unknown;
    const root = record(parsed);
    // grok `.mcp.json` uses { mcpServers: { ... } }; Claude imports use the
    // same key; cursor's file nests under { mcpServers } as well.
    const servers = record(root.mcpServers ?? root.servers);
    return Object.keys(servers).filter((name) => name.length > 0);
  } catch {
    return [];
  }
}

export interface DiskMcpScan {
  readonly names: readonly string[];
  /** Non-fatal notes when a source exists but could not be parsed. */
  readonly diagnostics: readonly string[];
  /** True when a source existed but could not be read. A disk scan is not
   *  the effective MCP set. */
  readonly unreadable: boolean;
}

/**
 * Enumerate disk-configured MCP server names from every source the stdio
 * agent merges (global config.toml, project `.mcp.json`, and the imported
 * vendor configs). Read-only; no server is contacted. `userHome` overrides
 * the OS home for the user-level vendor imports (tests isolate this).
 */
export async function scanDiskConfiguredMcpServers(
  cwd: string | null,
  overrides: { userHome?: string } = {},
): Promise<DiskMcpScan> {
  const diagnostics: string[] = [];
  let unreadable = false;
  const names = new Set<string>();
  const userHome = overrides.userHome ?? homedir();
  const sources: Array<{ path: string | null; parse: (content: string) => string[]; label: string }> = [
    { path: join(grokHome(), 'config.toml'), parse: mcpServerNamesFromToml, label: 'grok config.toml' },
    { path: cwd ? join(cwd, '.mcp.json') : null, parse: mcpServerNamesFromJson, label: 'project .mcp.json' },
    { path: cwd ? join(cwd, '.claude.json') : null, parse: mcpServerNamesFromJson, label: 'project .claude.json' },
    { path: join(userHome, '.claude.json'), parse: mcpServerNamesFromJson, label: 'user .claude.json' },
    { path: join(grokHome(), 'mcp.json'), parse: mcpServerNamesFromJson, label: 'grok mcp.json' },
  ];
  for (const source of sources) {
    if (!source.path) continue;
    let content: string | null = null;
    let exists = false;
    try {
      const stat = await fsp.stat(source.path).catch(() => null);
      if (!stat) continue;
      exists = true;
      content = stat.isFile()
        ? await readTextBounded(source.path, 4 * 1024 * 1024)
        : null;
    } catch {
      content = null;
    }
    if (content === null) {
      // A present-but-unreadable source is an honest partial fact: the
      // boundary cannot enumerate it, so say so instead of staying silent.
      if (exists || await fsp.lstat(source.path).then(() => true, () => false)) {
        unreadable = true;
        diagnostics.push(`${source.label} exists but could not be read for MCP name enumeration.`);
      }
      continue;
    }
    if (content.includes('mcp_servers') || content.includes('mcpServers') || content.includes('"servers"')) {
      for (const name of source.parse(content)) names.add(name);
    }
  }
  return { names: [...names], diagnostics, unreadable };
}

/**
 * Spawn-time `--deny` rules for MCP tools (defense in depth only: Grok 1.0.109
 * `agent stdio` does not apply them; see the module comment).
 *
 * Without admitted Host servers the blanket `MCPTool(*)` deny is kept. With
 * Host servers, every disk-configured name that the Host list does not
 * override is denied individually.
 */
export function mcpSpawnDenyRules(admitted: AdmittedHostMcp | null, diskNames: readonly string[]): string[] {
  if (!admitted || admitted.servers.length === 0) return ['MCPTool(*)'];
  const approved = new Set(admitted.names);
  const rules: string[] = [];
  for (const name of diskNames) {
    if (approved.has(name)) continue;
    rules.push(`MCPTool(${name}__*)`);
  }
  return rules;
}

export function buildSpawnArgs(
  denyRules: readonly string[],
  options: { disallowMetaTools?: boolean } = {},
): string[] {
  const args: string[] = [];
  for (const rule of denyRules) {
    args.push('--deny', rule);
  }
  if (options.disallowMetaTools !== false) {
    args.push('--disallowed-tools', 'search_tool,use_tool');
  }
  return args;
}

export interface ListedMcpServer {
  name: string;
  type: string | null;
  url: string | null;
  sourceLabel: string | null;
  executable: boolean;
  initializing: boolean;
  /** `session.status` as Grok reports it, or null. */
  status: string | null;
  /** Tools Grok lists for the session, or null when it lists none. */
  toolCount: number | null;
}

export interface McpListReading {
  resolved: boolean | null;
  initializing: boolean;
  servers: ListedMcpServer[];
}

function objectRecord(value: unknown): Record<string, unknown> | null {
  return value && typeof value === 'object' && !Array.isArray(value)
    ? value as Record<string, unknown>
    : null;
}

/** Parse `x.ai/mcp/list`. Accepts the business object or an ExtMethodResult envelope. */
export function readMcpListPayload(raw: unknown): McpListReading {
  const body = objectRecord(unwrapExtMethodResult('x.ai/mcp/list', raw));
  if (!body || !Array.isArray(body.servers)) {
    throw new Error('x.ai/mcp/list did not return a server catalog.');
  }
  const resolvedValue = body.sessionMcpResolved ?? body.session_mcp_resolved;
  const resolved = typeof resolvedValue === 'boolean' ? resolvedValue : null;
  const servers = body.servers.map((entry): ListedMcpServer => {
    const server = objectRecord(entry) ?? {};
    const session = objectRecord(server.session);
    const enabled = session && Object.prototype.hasOwnProperty.call(session, 'enabled')
      ? session.enabled !== false
      : true;
    const status = session && typeof session.status === 'string' ? session.status : null;
    const tools = session && Array.isArray(session.tools) ? session.tools : null;
    const sourceLabel = typeof server.sourceLabel === 'string'
      ? server.sourceLabel
      : typeof server.source_label === 'string'
        ? server.source_label
        : null;
    return {
      name: typeof server.name === 'string' ? server.name : '',
      type: typeof server.type === 'string' ? server.type : null,
      url: typeof server.url === 'string' ? server.url : null,
      sourceLabel,
      executable: enabled && typeof server.name === 'string' && server.name.length > 0,
      initializing: status === 'initializing',
      status,
      toolCount: tools ? tools.length : null,
    };
  });
  return {
    resolved,
    initializing: servers.some((server) => server.initializing),
    servers,
  };
}

/**
 * Fail-closed comparison of the executable catalog to the admitted Host HTTP
 * set and the turned-off names. Disabled entries are ignored. Messages do not
 * include header values.
 */
export function mcpBoundaryProblem(
  servers: readonly ListedMcpServer[],
  admitted: AdmittedHostMcp,
  turnedOff: readonly string[] = [],
): string | null {
  const approved = new Set(admitted.names);
  const off = new Set(turnedOff);
  for (const server of servers) {
    if (!server.executable || server.initializing) continue;
    if (approved.has(server.name)) {
      if (server.sourceLabel?.startsWith('plugin:')) {
        return `MCP server "${server.name}" is provided by a plugin, not the admitted Host server.`;
      }
      continue;
    }
    if (off.has(server.name)) {
      if ((server.toolCount ?? 0) > 0) {
        return `MCP server "${server.name}" still offers tools after Gian turned it off for this session.`;
      }
      continue;
    }
    return `MCP server "${server.name}" is executable and was not admitted by the Host.`;
  }
  for (const name of admitted.names) {
    const live = servers.find((server) => server.name === name && server.executable && !server.initializing);
    if (!live) return `Admitted Host MCP server "${name}" is not executable in the Grok catalog.`;
  }
  return null;
}

/** Names present in the effective set but not approved by the Host. */
export function unexpectedMcpServerNames(effective: readonly string[], approved: readonly string[]): string[] {
  const allow = new Set(approved);
  return effective.filter((name) => !allow.has(name));
}
