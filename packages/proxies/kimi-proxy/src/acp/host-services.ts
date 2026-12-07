/**
 * Host service descriptors (gian.proxy `hostServices`) → Kimi ACP
 * `mcpServers` entries.
 *
 * Only Streamable HTTP MCP is admitted: the Host must not be able to run a
 * local process through MCP injection. Each descriptor becomes one HTTP
 * server of one Kimi session only; its headers (the Host's per-session
 * bearer credential) are kept in memory and never logged or written to disk.
 */

import { createHash } from 'node:crypto';

import { KimiProtocolError } from '../transport/protocol.js';

/** ACP `McpServerHttp` (ACP 1, `mcpCapabilities.http`). */
export interface AcpHttpMcpServer {
  type: 'http';
  name: string;
  url: string;
  headers: Array<{ name: string; value: string }>;
}

export const MAX_HOST_SERVICES = 8;
const MAX_HEADERS = 16;
const MAX_URL_LENGTH = 2_048;
/** Kimi names MCP tools `mcp__<server>__<tool>`: keep server names to the
 *  characters every model tool-name grammar accepts and free of `__`. */
const SERVER_NAME = /^[A-Za-z0-9](?:[A-Za-z0-9-]|_(?!_)){0,62}[A-Za-z0-9]?$/;
const HEADER_NAME = /^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/;

function invalid(message: string): KimiProtocolError {
  return new KimiProtocolError('INVALID_PARAMS', message);
}

function record(value: unknown): Record<string, unknown> | null {
  return value !== null && typeof value === 'object' && !Array.isArray(value) ? value as Record<string, unknown> : null;
}

/** Parse `hostServices`. Absent or empty means none (`null`). Anything the
 *  Proxy cannot attach exactly as described is refused. */
export function acpHostServices(value: unknown): AcpHttpMcpServer[] | null {
  if (value === undefined || value === null) return null;
  if (!Array.isArray(value)) throw invalid('hostServices must be an array.');
  if (value.length === 0) return null;
  if (value.length > MAX_HOST_SERVICES) throw invalid(`At most ${MAX_HOST_SERVICES} host services can be attached to one Kimi session.`);
  const servers: AcpHttpMcpServer[] = [];
  const names = new Set<string>();
  for (const raw of value) {
    const service = record(raw);
    const transport = record(service?.transport);
    const id = service?.id;
    if (service === null || typeof id !== 'string' || service.protocol !== 'mcp') {
      throw invalid('Each host service needs an id and protocol "mcp".');
    }
    if (transport === null || transport.type !== 'streamable-http') {
      throw new KimiProtocolError('CAPABILITY_NOT_SUPPORTED', `Host service ${JSON.stringify(id)}: only Streamable HTTP MCP can be attached to Kimi.`);
    }
    if (!SERVER_NAME.test(id) || names.has(id)) throw invalid(`Host service id ${JSON.stringify(id)} is not a usable, unique Kimi MCP server name.`);
    const url = transport.url;
    let parsed: URL;
    try { parsed = new URL(String(url)); } catch { throw invalid(`Host service ${id}: transport.url must be an absolute HTTP(S) URL.`); }
    if (typeof url !== 'string' || url.length > MAX_URL_LENGTH || (parsed.protocol !== 'http:' && parsed.protocol !== 'https:')
      || parsed.username !== '' || parsed.password !== '') {
      throw invalid(`Host service ${id}: transport.url must be an absolute HTTP(S) URL without credentials.`);
    }
    const rawHeaders = transport.headers === undefined ? {} : record(transport.headers);
    if (rawHeaders === null) throw invalid(`Host service ${id}: transport.headers must be an object.`);
    const entries = Object.entries(rawHeaders);
    if (entries.length > MAX_HEADERS) throw invalid(`Host service ${id}: too many headers.`);
    const headers = entries.map(([name, headerValue]) => {
      if (!HEADER_NAME.test(name) || typeof headerValue !== 'string' || /[\r\n\0]/.test(headerValue)) {
        throw invalid(`Host service ${id}: header ${JSON.stringify(name)} is not a valid HTTP header.`);
      }
      return { name, value: headerValue };
    });
    names.add(id);
    servers.push({ type: 'http', name: id, url, headers });
  }
  return servers;
}

/** Identity of a descriptor set without keeping its secrets in clear. */
export function hostServicesFingerprint(servers: readonly AcpHttpMcpServer[] | null): string {
  if (servers === null) return 'none';
  return createHash('sha256').update(JSON.stringify(servers.map(server => ({
    name: server.name, url: server.url, headers: server.headers.map(header => [header.name.toLowerCase(), header.value]),
  })))).digest('hex');
}
