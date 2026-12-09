import type { NativeContextSample } from '@gian/proxy-protocol';

/** Default stays provider-managed until a matched tariff/retention pilot. */
export function claudeLaunchEnv(env: NodeJS.ProcessEnv): NodeJS.ProcessEnv {
  const direct = !env.ANTHROPIC_BASE_URL || env.ANTHROPIC_BASE_URL.replace(/\/$/, '') === 'https://api.anthropic.com';
  const routed = env.CLAUDE_CODE_USE_BEDROCK || env.CLAUDE_CODE_USE_VERTEX || env.CLAUDE_CODE_USE_FOUNDRY
    || env.CLAUDE_CODE_USE_ANTHROPIC_AWS || env.CLAUDE_CODE_OAUTH_TOKEN || env.ANTHROPIC_AUTH_TOKEN;
  if (env.GIAN_CC_CACHE_TTL === '1h' && env.ANTHROPIC_API_KEY && direct && !routed
      && env.ENABLE_PROMPT_CACHING_1H === undefined && !env.FORCE_PROMPT_CACHING_5M)
    return { ...env, ENABLE_PROMPT_CACHING_1H: '1' };
  return { ...env };
}

export function nativeContextSample(nativeId: string, requestId: string, used: number,
  creation: Record<string, unknown>, observedAt: number): NativeContextSample {
  const hour = creation.ephemeral_1h_input_tokens;
  const short = creation.ephemeral_5m_input_tokens;
  const wrote = (value: unknown) => typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
  const effectiveCacheTtlSeconds = wrote(hour) && short === 0 ? 3600 : wrote(short) && hour === 0 ? 300 : null;
  return { nativeId, requestId, observedAt, inputTokensIncludingCachedPrefix: used, effectiveCacheTtlSeconds };
}
