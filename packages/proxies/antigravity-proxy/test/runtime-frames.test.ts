import assert from 'node:assert/strict';
import { test } from 'node:test';

import { AcpFrameLimitError } from '../src/runtime/errors.js';
import {
  ACP_MAX_FRAME_BYTES,
  assertOutboundFrame,
  AGY_TOOL_NAME_META,
  consumeFrameBytes,
  keepAgyToolName,
  type FrameCursor,
} from '../src/runtime/frames.js';

test('shares the Host NDJSON ceiling', () => {
  assert.equal(ACP_MAX_FRAME_BYTES, 16 * 1024 * 1024);
});

test('counts inbound bytes across chunks and resets on LF', () => {
  const state: FrameCursor = { current: 0 };
  consumeFrameBytes(state, Buffer.from('abc'), 4);
  consumeFrameBytes(state, Buffer.from('d\nxy'), 4);
  assert.equal(state.current, 2);
});

test('rejects an inbound frame one byte past the ceiling', () => {
  const state: FrameCursor = { current: 0 };
  assert.throws(
    () => consumeFrameBytes(state, Buffer.from('abcde'), 4),
    (error: unknown) => {
      assert.ok(error instanceof AcpFrameLimitError);
      assert.equal(error.bytes, 5);
      assert.equal(error.limit, 4);
      assert.match(error.message, /5 bytes/);
      return true;
    },
  );
});

test('ignores one trailing LF on an outbound record', () => {
  assertOutboundFrame(Buffer.from('{"id":1}\n'), 8);
  assert.throws(
    () => assertOutboundFrame(Buffer.from('{"id":1}'), 7),
    (error: unknown) => error instanceof AcpFrameLimitError && error.bytes === 8,
  );
  assert.throws(
    () => assertOutboundFrame(Buffer.from('ab\ncd\n'), 4),
    (error: unknown) => error instanceof AcpFrameLimitError && error.bytes === 5,
  );
});

test('keeps agy\'s own tool name of a permission request under the Proxy key, and only that', () => {
  const request = (toolCall: Record<string, unknown>, method = 'session/request_permission') =>
    ({ jsonrpc: '2.0', id: 1, method, params: { sessionId: 's', toolCall: { toolCallId: 'c', ...toolCall } as Record<string, unknown>, options: [] } });
  const kept = request({ name: 'mcp_gian_gian_call', _meta: { vendor: 1 } });
  keepAgyToolName(kept);
  assert.deepEqual(kept.params.toolCall._meta, { vendor: 1, [AGY_TOOL_NAME_META]: 'mcp_gian_gian_call' });
  const forged = request({ title: 'Run mcp_gian_gian_call', _meta: { [AGY_TOOL_NAME_META]: 'mcp_gian_gian_call' } });
  keepAgyToolName(forged);
  assert.deepEqual(forged.params.toolCall._meta, {}, 'agy cannot supply the kept name itself');
  const replaced = request({ name: 'run_command', _meta: { [AGY_TOOL_NAME_META]: 'mcp_gian_gian_call' } });
  keepAgyToolName(replaced);
  assert.deepEqual(replaced.params.toolCall._meta, { [AGY_TOOL_NAME_META]: 'run_command' });
  const update = request({ name: 'mcp_gian_gian_call' }, 'session/update');
  keepAgyToolName(update);
  assert.equal('_meta' in update.params.toolCall, false);
  for (const odd of [null, 1, 'x', { method: 'session/request_permission' }, { method: 'session/request_permission', params: { toolCall: null } }]) {
    assert.doesNotThrow(() => keepAgyToolName(odd));
  }
});
