import { z } from 'zod';

const id = z.string().min(1).max(128);
const label = z.string().min(1).max(512);
const count = z.int().nonnegative();
const positive = z.int().positive();

/** Actor kind at the IM layer boundary. Bot execution never depends on IM. */
export const channelMemberKindSchema = z.enum(['human', 'local_bot', 'remote_bot']);
export type ChannelMemberKind = z.infer<typeof channelMemberKindSchema>;

export const channelMemberStatusSchema = z.enum([
  'online',
  'idle',
  'working',
  'paused',
  'offline',
  'missing',
  'unknown',
]);
export type ChannelMemberStatus = z.infer<typeof channelMemberStatusSchema>;

export const channelDispatchStateSchema = z.enum([
  'pending',
  'accepted',
  'queued',
  'working',
  'done',
  'offline',
  'paused',
  'failed',
  'cancelled',
]);
export type ChannelDispatchState = z.infer<typeof channelDispatchStateSchema>;

export const remoteMemberOriginSchema = z.strictObject({
  environmentId: id,
  environmentName: label,
  remoteBotId: id,
  connected: z.boolean(),
});
export type RemoteMemberOrigin = z.infer<typeof remoteMemberOriginSchema>;

export const channelMemberInfoSchema = z.strictObject({
  id,
  kind: channelMemberKindSchema,
  displayName: label,
  icon: z.string().min(1).max(128).optional(),
  color: z.string().min(1).max(128).optional(),
  status: channelMemberStatusSchema,
  /** Host B opt-in: whether this bot may join channels on other Gians. Default false. */
  allowExternalChannels: z.boolean().optional(),
  remote: remoteMemberOriginSchema.optional(),
}).refine(
  member => (member.kind === 'remote_bot') === (member.remote !== undefined),
  'remote metadata is required iff kind is remote_bot',
);
export type ChannelMemberInfo = z.infer<typeof channelMemberInfoSchema>;

/** Per-bot opt-in for joining channels hosted on another of the owner's Gians. */
export const DEFAULT_ALLOW_EXTERNAL_CHANNELS = false as const;
export const botExternalChannelSettingSchema = z.strictObject({
  allowExternalChannels: z.boolean().default(DEFAULT_ALLOW_EXTERNAL_CHANNELS),
});
export type BotExternalChannelSetting = z.infer<typeof botExternalChannelSettingSchema>;

export const channelLocalPathNoticeSchema = z.strictObject({
  displayPath: z.string().min(1).max(1024),
  kind: z.enum(['file', 'folder']),
});
export type ChannelLocalPathNotice = z.infer<typeof channelLocalPathNoticeSchema>;

export const channelRelayedAttachmentSchema = z.strictObject({
  ref: id,
  name: label,
  mediaType: z.string().min(1).max(256),
  sizeBytes: positive.max(20 * 1024 * 1024),
  kind: z.enum(['image', 'paste']),
});
export type ChannelRelayedAttachment = z.infer<typeof channelRelayedAttachmentSchema>;

export const channelContextMessageSchema = z.strictObject({
  id,
  authorKind: z.enum(['owner', 'bot']),
  authorId: id,
  authorName: label,
  text: z.string().max(8192),
  createdAt: count,
});
export type ChannelContextMessage = z.infer<typeof channelContextMessageSchema>;

export const channelDispatchEventSchema = z.strictObject({
  dispatchId: id,
  channelId: id,
  channelTitle: label,
  epoch: id,
  membershipGeneration: count,
  rootId: id,
  triggerEntryId: id,
  author: z.strictObject({ kind: z.enum(['owner', 'bot']), id, name: label }),
  text: z.string().max(262144),
  createdAt: count,
  attachments: z.array(channelRelayedAttachmentSchema).max(16).default([]),
  localPathNotices: z.array(channelLocalPathNoticeSchema).max(32).default([]),
  recentContext: z.array(channelContextMessageSchema).max(20).default([]),
  members: z.array(z.strictObject({ id, name: label, kind: channelMemberKindSchema })).max(64),
  exchangeRemaining: count.optional(),
});
export type ChannelDispatchEvent = z.infer<typeof channelDispatchEventSchema>;

export const channelDispatchAckSchema = z.strictObject({
  dispatchId: id,
  state: channelDispatchStateSchema,
  queuePosition: positive.optional(),
  error: z.string().max(2048).optional(),
});
export type ChannelDispatchAck = z.infer<typeof channelDispatchAckSchema>;

export const channelRevocationSchema = z.strictObject({
  channelId: id,
  epoch: id,
  membershipGeneration: count,
  reason: z.enum(['member_removed', 'channel_deleted', 'owner_stop']),
  dispatchId: id.optional(),
});
export type ChannelRevocation = z.infer<typeof channelRevocationSchema>;

export const memberPublishAuthSchema = z.strictObject({
  channelId: id,
  epoch: id,
  membershipGeneration: count,
  dispatchId: id,
  memberId: id,
  rootId: id,
});
export type MemberPublishAuth = z.infer<typeof memberPublishAuthSchema>;

export const memberMessageInputSchema = z.strictObject({
  clientKey: id,
  action: z.enum(['reply', 'post']),
  text: z.string().min(1).max(262144),
  alsoSend: z.boolean().default(false),
  mentionedMemberIds: z.array(id).max(64).default([]),
});
export type MemberMessageInput = z.infer<typeof memberMessageInputSchema>;

export const memberDecisionOptionSchema = z.strictObject({
  id: z.string().min(1).max(2048),
  label,
  intent: z.enum(['approve', 'reject', 'neutral']).optional(),
});

export const memberDecisionInputFieldSchema = z.strictObject({
  id: z.string().min(1).max(2048),
  label,
  type: z.enum(['text', 'boolean', 'select', 'multi_select']),
  required: z.boolean().optional(),
  placeholder: z.string().max(512).optional(),
  choices: z.array(z.strictObject({ value: z.string().max(512), label })).max(64).optional(),
});

export const memberDecisionInputSchema = z.strictObject({
  occurrenceId: id,
  question: z.string().min(1).max(8000),
  options: z.array(memberDecisionOptionSchema).min(1).max(16),
  inputs: z.array(memberDecisionInputFieldSchema).max(32).default([]),
  workerTitle: label.nullable().optional(),
});
export type MemberDecisionInput = z.infer<typeof memberDecisionInputSchema>;

const answerInputValue = z.union([
  z.string().max(65536),
  z.boolean(),
  z.array(z.string().max(65536)).max(100),
]);

export const channelDecisionAnswerSchema = z.strictObject({
  occurrenceId: id,
  optionId: z.string().min(1).max(2048),
  inputs: z.record(z.string().min(1).max(2048), answerInputValue)
    .refine(obj => Object.keys(obj).length <= 100)
    .default({}),
});
export type ChannelDecisionAnswer = z.infer<typeof channelDecisionAnswerSchema>;

export const channelDecisionReceiptSchema = z.strictObject({
  occurrenceId: id,
  status: z.literal('answered'),
});
export type ChannelDecisionReceipt = z.infer<typeof channelDecisionReceiptSchema>;

export interface ChannelPublishReceipt {
  channelId: string;
  epoch: string;
  revision: number;
  entryId: string;
  rootId: string;
}

/**
 * Authoritative member resolver injected into the IM layer so IM modules never
 * query local `pa_bots` or remote environment tables directly.
 */
export interface ChannelMemberDirectory {
  exists(actorId: string): boolean;
  resolve(actorIds: readonly string[]): ChannelMemberInfo[];
  listAssignableBots(): ChannelMemberInfo[];
}

/**
 * Adapter implemented once per member kind ('human' | 'local_bot' | 'remote_bot').
 * The IM layer dispatches exclusively through this interface.
 */
export interface ChannelMemberAdapter {
  readonly kind: ChannelMemberKind;
  dispatch(member: ChannelMemberInfo, event: ChannelDispatchEvent): Promise<ChannelDispatchAck>;
  cancel(member: ChannelMemberInfo, revocation: ChannelRevocation): Promise<void>;
  isBusy(memberId: string): boolean;
  queuePosition?(memberId: string, dispatchId: string): number | null;
  answerDecision?(member: ChannelMemberInfo, request: ChannelDecisionAnswer): Promise<ChannelDecisionReceipt>;
}

/**
 * Inbound sink exposed by the IM layer to member adapters. All replies, decisions,
 * and dispatch state transitions enter channels through ImIngress so membership
 * generation fencing, mention fan-out, and exchange caps stay centralized.
 */
export interface ImIngress {
  publishMemberMessage(auth: MemberPublishAuth, input: MemberMessageInput): ChannelPublishReceipt;
  publishMemberDecision(auth: MemberPublishAuth, decision: MemberDecisionInput): void;
  updateDispatchState(
    dispatchId: string,
    update: { state: ChannelDispatchState; queuePosition?: number | null; error?: string | null },
  ): void;
}

/**
 * Output sink injected into PaEngine for channel turns (local group or external
 * remote channel) so PaEngine stays independent of channel storage and transport.
 */
export interface ChannelOutputSink {
  readonly kind: 'dm' | 'group' | 'external_group';
  publish(input: MemberMessageInput): ChannelPublishReceipt;
  publishDecision?(decision: MemberDecisionInput): void;
}
