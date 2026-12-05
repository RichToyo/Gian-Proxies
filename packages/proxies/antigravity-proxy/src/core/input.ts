import { readFile, stat } from 'node:fs/promises';
import { extname, isAbsolute, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';

import type { ContentBlock } from '@agentclientprotocol/sdk';

import { AntigravityProxyError, type AntigravityErrorDetails } from './errors.js';

/** What the connected agy accepts in a prompt, from its ACP initialize. */
export interface PromptSupport {
  /** `promptCapabilities.image`: inline image blocks. */
  image: boolean;
}

/** A Gian input item after validation, before any file is read. */
export type PromptItem =
  | { type: 'text'; text: string }
  | { type: 'localFile'; path: string; name: string; mimeType?: string; size?: number }
  | { type: 'localImage'; path: string; name: string; mimeType: string };

/** agy receives images inline in the request; one prompt stays bounded. */
export const MAX_IMAGE_BYTES = 20 * 1024 * 1024;

const IMAGE_MIME_BY_EXTENSION: Readonly<Record<string, string>> = {
  '.gif': 'image/gif',
  '.jpeg': 'image/jpeg',
  '.jpg': 'image/jpeg',
  '.png': 'image/png',
  '.webp': 'image/webp',
};

const ATTACHMENT_KEYS = [
  'data',
  'mime',
  'mimeType',
  'path',
  'resource',
  'size',
  'source',
  'uri',
] as const;

/**
 * Check Gian input items and resolve their paths without reading anything.
 * Text stays text. A local file becomes a resource link, which every ACP
 * agent accepts and agy reads itself. A local image is sent inline, only
 * when agy advertises image prompts. A skill, an image agy cannot take, or
 * any other item is refused, never dropped.
 */
export function parseInputItems(raw: unknown, support: PromptSupport, cwd?: string | null): PromptItem[] {
  if (!Array.isArray(raw) || raw.length === 0) {
    throw inputError('CONFIG_VALUE_INVALID', 'Prompt input must be a non-empty array.');
  }
  return raw.map((entry, index) => parseEntry(entry, index, support, cwd ?? null));
}

function parseEntry(entry: unknown, index: number, support: PromptSupport, cwd: string | null): PromptItem {
  const record = requireObject(entry, index);
  const type = typeof record.type === 'string' ? record.type : '';
  if (type === 'text') return parseText(record, index);
  if (type === 'localFile' || type === 'localImage') {
    const path = typeof record.path === 'string' ? record.path.trim() : '';
    if (!path) {
      throw inputError('CONFIG_VALUE_INVALID', `${type} input at index ${index} needs a path.`, { index: String(index) });
    }
    if (!isAbsolute(path) && !cwd) {
      throw inputError('CONFIG_VALUE_INVALID', `${type} input at index ${index} needs an absolute path.`, { index: String(index) });
    }
    const resolved = isAbsolute(path) ? path : resolve(cwd!, path);
    const name = typeof record.name === 'string' && record.name.trim()
      ? record.name.trim()
      : resolved.split(/[\\/]/).pop() || 'attachment';
    const mime = typeof record.mime === 'string' && record.mime.trim() ? record.mime.trim() : undefined;
    if (type === 'localImage') {
      if (!support.image) {
        throw inputError(
          'CAPABILITY_NOT_SUPPORTED',
          'This Antigravity runtime does not accept images in a prompt. The image was not dropped.',
          { index: String(index), type },
        );
      }
      const mimeType = mime?.startsWith('image/') ? mime : IMAGE_MIME_BY_EXTENSION[extname(resolved).toLowerCase()];
      if (!mimeType) {
        throw inputError(
          'CONFIG_VALUE_INVALID',
          `Cannot tell the image type of ${name}. Use a PNG, JPEG, GIF or WebP image.`,
          { index: String(index), type },
        );
      }
      return { type, path: resolved, name, mimeType };
    }
    const size = typeof record.size === 'number' && Number.isSafeInteger(record.size) && record.size >= 0
      ? record.size
      : undefined;
    return { type, path: resolved, name, ...(mime ? { mimeType: mime } : {}), ...(size !== undefined ? { size } : {}) };
  }
  throw inputError(
    'CAPABILITY_NOT_SUPPORTED',
    `Prompt input "${type || 'unknown'}" is not supported by Antigravity. It was not dropped.`,
    { index: String(index), type: type || 'unknown' },
  );
}

/** Turn checked items into ACP content blocks, reading images and making
 *  sure every attached file is there before agy is asked to read it. */
export async function toPromptBlocks(items: readonly PromptItem[]): Promise<ContentBlock[]> {
  const blocks: ContentBlock[] = [];
  for (const item of items) {
    if (item.type === 'text') {
      blocks.push({ type: 'text', text: item.text });
      continue;
    }
    const info = await stat(item.path).catch(() => null);
    if (!info?.isFile()) {
      throw inputError('CONFIG_VALUE_INVALID', `The attached file ${item.name} cannot be read.`, { type: item.type });
    }
    if (item.type === 'localImage') {
      if (info.size > MAX_IMAGE_BYTES) {
        throw inputError(
          'CONFIG_VALUE_INVALID',
          `The image ${item.name} is larger than ${MAX_IMAGE_BYTES / (1024 * 1024)} MB.`,
          { type: item.type },
        );
      }
      const bytes = await readFile(item.path).catch(() => null);
      if (!bytes) throw inputError('CONFIG_VALUE_INVALID', `The attached image ${item.name} cannot be read.`, { type: item.type });
      blocks.push({ type: 'image', data: bytes.toString('base64'), mimeType: item.mimeType });
      continue;
    }
    blocks.push({
      type: 'resource_link',
      uri: pathToFileURL(item.path).href,
      name: item.name,
      ...(item.mimeType ? { mimeType: item.mimeType } : {}),
      size: item.size ?? info.size,
    });
  }
  return normalizeInputItems(blocks);
}

/**
 * Validate ACP prompt blocks: text, inline images and local file links.
 * Every other block or a text block carrying attachment fields is refused
 * so nothing is dropped silently. A second pass over the result is stable.
 */
export function normalizeInputItems(raw: unknown): ContentBlock[] {
  if (!Array.isArray(raw) || raw.length === 0) {
    throw inputError('CONFIG_VALUE_INVALID', 'Prompt input must be a non-empty array of content blocks.');
  }
  return raw.map((entry, index) => normalizeBlock(entry, index));
}

function normalizeBlock(entry: unknown, index: number): ContentBlock {
  const record = requireObject(entry, index);
  const type = typeof record.type === 'string' ? record.type : '';
  if (type === 'text') return parseText(record, index);
  if (type === 'image') {
    if (typeof record.data !== 'string' || record.data.length === 0
      || typeof record.mimeType !== 'string' || !record.mimeType.startsWith('image/')) {
      throw inputError('CONFIG_VALUE_INVALID', `Image input at index ${index} needs base64 data and an image type.`, { index: String(index) });
    }
    return { type: 'image', data: record.data, mimeType: record.mimeType };
  }
  if (type === 'resource_link') {
    if (typeof record.uri !== 'string' || !record.uri.startsWith('file:')
      || typeof record.name !== 'string' || record.name.length === 0) {
      throw inputError('CONFIG_VALUE_INVALID', `File input at index ${index} needs a local file link and a name.`, { index: String(index) });
    }
    return {
      type: 'resource_link',
      uri: record.uri,
      name: record.name,
      ...(typeof record.mimeType === 'string' ? { mimeType: record.mimeType } : {}),
      ...(typeof record.size === 'number' ? { size: record.size } : {}),
    };
  }
  throw inputError(
    'CAPABILITY_NOT_SUPPORTED',
    `Prompt input "${type || 'unknown'}" is not supported. It was not dropped.`,
    { index: String(index), type: type || 'unknown' },
  );
}

function parseText(record: Record<string, unknown>, index: number): { type: 'text'; text: string } {
  const attachment = ATTACHMENT_KEYS.find((key) => record[key] !== undefined);
  if (attachment) {
    throw inputError(
      'CAPABILITY_NOT_SUPPORTED',
      `Text prompt input at index ${index} also carries "${attachment}". Mixed attachments are rejected.`,
      { index: String(index), type: attachment },
    );
  }
  if (typeof record.text !== 'string' || record.text.trim().length === 0) {
    throw inputError(
      'CONFIG_VALUE_INVALID',
      `Text prompt input at index ${index} must be a non-empty string.`,
      { index: String(index) },
    );
  }
  return { type: 'text', text: record.text };
}

function requireObject(entry: unknown, index: number): Record<string, unknown> {
  if (!entry || typeof entry !== 'object' || Array.isArray(entry)) {
    throw inputError(
      'CONFIG_VALUE_INVALID',
      `Prompt input at index ${index} must be an object.`,
      { index: String(index) },
    );
  }
  return entry as Record<string, unknown>;
}

function inputError(
  domainCode: 'CONFIG_VALUE_INVALID' | 'CAPABILITY_NOT_SUPPORTED',
  message: string,
  details?: AntigravityErrorDetails,
): AntigravityProxyError {
  return new AntigravityProxyError(domainCode, message, false, details);
}
