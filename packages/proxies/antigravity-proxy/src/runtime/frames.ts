import { MAX_NDJSON_LINE_BYTES } from '@gian/proxy-protocol';

import { AcpFrameLimitError } from './errors.js';

/** Same ceiling as Gian Host/Proxy NDJSON. One ACP record may not grow past it. */
export const ACP_MAX_FRAME_BYTES = MAX_NDJSON_LINE_BYTES;

export interface FrameCursor {
  current: number;
}

/** Counts bytes of the current line. A newline resets the count. `\n` itself is free. */
export function consumeFrameBytes(state: FrameCursor, chunk: Uint8Array, maxBytes: number): void {
  if (!Number.isSafeInteger(maxBytes) || maxBytes <= 0) {
    throw new Error('Frame limit must be a positive integer.');
  }
  for (let index = 0; index < chunk.length; index += 1) {
    const byte = chunk[index];
    if (byte === undefined) continue;
    if (byte === 0x0a) {
      state.current = 0;
      continue;
    }
    state.current += 1;
    if (state.current > maxBytes) {
      throw new AcpFrameLimitError(state.current, maxBytes);
    }
  }
}

/** Payload length of one SDK write. A single trailing LF is the record separator. */
export function outboundFrameLength(chunk: Uint8Array): number {
  const length = chunk.byteLength;
  const last = length > 0 ? chunk[length - 1] : undefined;
  if (last === 0x0a) return length - 1;
  return length;
}

export function assertOutboundFrame(chunk: Uint8Array, maxBytes: number): void {
  const length = outboundFrameLength(chunk);
  if (length > maxBytes) throw new AcpFrameLimitError(length, maxBytes);
}

/** Where the Proxy keeps agy's own name for the tool a permission request is
 *  about. Only `keepAgyToolName` writes this key. */
export const AGY_TOOL_NAME_META = 'gian.dev/agyToolName';

/**
 * agy sends the tool's own name as a non-standard `toolCall.name` (for an MCP
 * tool, `mcp_<server>_<tool>`), which the ACP SDK drops while parsing. Before
 * the SDK sees a permission request, this moves that name under the Proxy's
 * key in `toolCall._meta`; a value agy itself put under that key is removed.
 */
export function keepAgyToolName(message: unknown): void {
  const record = message as { method?: unknown; params?: { toolCall?: unknown } } | null;
  if (!record || typeof record !== 'object' || record.method !== 'session/request_permission') return;
  const call = record.params?.toolCall as { name?: unknown; _meta?: unknown } | undefined;
  if (!call || typeof call !== 'object') return;
  const meta = call._meta;
  const own = meta !== null && typeof meta === 'object' && !Array.isArray(meta) ? meta as Record<string, unknown> : null;
  if (own && Object.hasOwn(own, AGY_TOOL_NAME_META)) delete own[AGY_TOOL_NAME_META];
  if (typeof call.name !== 'string') return;
  call._meta = { ...own, [AGY_TOOL_NAME_META]: call.name };
}
