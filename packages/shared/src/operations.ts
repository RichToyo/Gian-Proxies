import type { ConfigValue } from './model.js';
import type { SessionOrigin } from './sidechat.js';

export interface SidechatCreateInput {
  parentSessionId: string;
  sidechatId?: string;
}

export interface SidechatResumeInput {
  sidechatId: string;
  parentSessionId: string;
}

export interface SidechatCloseInput {
  sidechatId: string;
}

export interface SidechatSetTurnConfigInput {
  sidechatId: string;
  optionId: string;
  value: ConfigValue;
  turnConfig: Record<string, ConfigValue>;
}

export interface SidechatCloseResult {
  ok: true;
  sidechatId: string;
  providerDataDeleted: boolean;
}

export type SessionForkFromAnchor =
  | { type: 'head' }
  | { type: 'turn'; turnId: string; sourceTurnId: string };

export interface SessionForkFromInput {
  sourceSessionId: string;
  sessionId?: string;
  anchor: SessionForkFromAnchor;
  turnConfig?: Record<string, ConfigValue>;
  /** Host-only: schedule Fork Sessions are durable but excluded from the
   *  Session rail, management lists, and Task/Subtask listings. Never sent
   *  by the Web WS contract. */
  hidden?: boolean;
  /** Explicit name override (used by hidden schedule Forks). */
  name?: string;
}

export interface SessionForkFromResult {
  sessionId: string;
  origin: SessionOrigin;
}
