import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { homedir, tmpdir } from 'node:os';
import { join } from 'node:path';

/** This pure projection is also compiled into the pinned upstream CLI. Never
 * serialize a Provider config: it can contain API keys and request headers. */
interface Selection {
  providerId: string;
  modelId: string;
  options?: { reasoningLevel?: string | undefined } | undefined;
}

interface RegistryView {
  readonly providers: readonly {
    readonly providerId: string;
    readonly providerName?: string | null | undefined;
    readonly models: readonly {
      readonly modelId: string;
      readonly config: {
        readonly enabled: boolean;
        readonly properties: {
          readonly contextWindow: number;
          readonly inputFormat: { readonly supportsImage: boolean; readonly supportsPdf: boolean; readonly supportsVideo: boolean };
        };
        readonly optionSpecs: {
          readonly reasoningLevel: { readonly values: readonly string[] };
          readonly maxOutputTokens: { readonly max: number };
        };
      };
    }[];
  }[];
  readonly preferredSelection?: Selection | undefined;
}

const DEFAULT_OPENAI_BASE_URL = 'https://api.openai.com/v1';
const DEFAULT_OPENAI_API_TYPE = 'openai-responses';
const DEFAULT_OPENAI_MODEL = 'gpt-5.4-nano';
const DEFAULT_OPENAI_MODELS = ['gpt-5.4-nano', 'gpt-5.4-mini', 'gpt-5.4', 'gpt-4o-mini'] as const;
const VALID_OPENAI_API_TYPES = new Set(['openai-responses', 'openai-chat-completions']);

function resolvePersonalConfigPath(env: Readonly<Record<string, string | undefined>>): string {
  const explicit = env.ZCODE_PERSONAL_PROVIDER_CONFIG_FILE?.trim();
  if (explicit) return explicit;
  const baseDir = env.ZCODE_DATA_BASE_DIR?.trim() || env.HOME?.trim() || homedir();
  return join(baseDir, '.zcode', 'v2', 'provider_config.json');
}

function hasCustomProvider(env: Readonly<Record<string, string | undefined>>): boolean {
  // Official login also writes this file to remember the default model.
  try {
    const data = JSON.parse(readFileSync(resolvePersonalConfigPath(env), 'utf8'));
    const rules = data?.config?.providerConfigRules?.providerRules;
    return Array.isArray(rules) && rules.length > 0;
  } catch (error) {
    // Preserve the bypass if an existing config cannot be read or parsed.
    return (error as NodeJS.ErrnoException).code !== 'ENOENT';
  }
}

/** Decide whether official BigModel/Z.AI login verification should be bypassed
 *  in standalone mode. Explicitly setting ZCODE_SKIP_OFFICIAL_LOGIN=0 keeps
 *  official login; setting ZCODE_SKIP_OFFICIAL_LOGIN=1 or configuring
 *  OPENAI_API_KEY / a custom provider skips official login and
 *  avoids touching credentials.json or the macOS Keychain. */
export function shouldSkipOfficialLogin(env: Readonly<Record<string, string | undefined>>): boolean {
  const flag = env.ZCODE_SKIP_OFFICIAL_LOGIN?.trim();
  if (flag === '0') return false;
  if (flag === '1') return true;
  if (env.OPENAI_API_KEY?.trim()) return true;
  return hasCustomProvider(env);
}

/** Minimal in-memory no-op credential store used when official Z.AI/BigModel
 *  login verification is skipped, so startup never touches credentials.json or
 *  prompts the OS Keychain. */
export function createGianNoopCredentialStore() {
  return {
    filePath: '',
    assertWritable: async () => undefined,
    captureRecoveryGuard: async () => ({
      run: async <T>(fn: () => Promise<T>): Promise<T> => fn(),
      commit: async <T>(fn: () => Promise<T>): Promise<T> => fn(),
    }),
    clearZaiLoginCredentials: async () => undefined,
    delete: async (_key: string) => undefined,
    deleteIfValue: async (_key: string, _expectedValue: string) => false,
    deleteIfValues: async (expectedValues: Readonly<Record<string, string>>) =>
      Object.fromEntries(Object.keys(expectedValues).map(key => [key, false])),
    deleteManyIfValue: async (_guardKey: string, _expectedGuardValue: string, _keysToDelete: readonly string[]) => false,
    updateMany: async (
      _changes: Readonly<Record<string, string | null>>,
      _options?: { expected?: Readonly<Record<string, string | null>>; assertCurrent?: () => void },
    ) => false,
    load: async (_key: string): Promise<string | null> => null,
    loadMany: async (keys: readonly string[]): Promise<Record<string, string | null>> =>
      Object.fromEntries(keys.map(key => [key, null])),
    loadOAuthSessionSnapshot: async (): Promise<Record<string, string | null>> => ({}),
    onDidChange: (_listener: () => void | Promise<void>) => () => undefined,
    save: async (_key: string, _value: string) => undefined,
    saveMany: async (_entries: Readonly<Record<string, string>>) => undefined,
    saveReplacing: async (_key: string, _value: string, _replacedKeys: readonly string[]) => undefined,
    saveZaiLoginCredentials: async (
      _payload: unknown,
      _expected?: Readonly<Record<string, string | null>>,
      _assertCurrent?: () => void,
    ) => undefined,
  };
}

/** Build standalone Provider Registry options for Gian. Suppresses official
 *  account initialization failures and bypasses official login checks when
 *  using an OpenAI API key or a custom provider. */
export function createGianStandaloneRuntimeOptions(env: Readonly<Record<string, string | undefined>>) {
  return {
    standalone: {
      onAccountInitializationError: () => undefined,
      ...(shouldSkipOfficialLogin(env) ? { credentialStore: createGianNoopCredentialStore() } : {}),
    },
  };
}

/** When OPENAI_API_KEY is supplied and no custom provider is configured
 *  yet, materialize a process-private 0600 personal provider config in a 0700
 *  temp directory (cleaned up on process exit) without touching ~/.zcode. */
export function prepareGianProviderRuntimeEnv(
  env: Readonly<Record<string, string | undefined>>,
): Readonly<Record<string, string | undefined>> {
  const apiKey = env.OPENAI_API_KEY?.trim();
  if (!apiKey) return env;
  if (hasCustomProvider(env)) return env;
  const rawBaseUrl = env.OPENAI_BASE_URL?.trim() || DEFAULT_OPENAI_BASE_URL;
  const rawApiType = env.ZCODE_OPENAI_API_TYPE?.trim() || DEFAULT_OPENAI_API_TYPE;
  const apiType = VALID_OPENAI_API_TYPES.has(rawApiType) ? rawApiType : DEFAULT_OPENAI_API_TYPE;
  const modelId = env.ZCODE_OPENAI_MODEL?.trim() || DEFAULT_OPENAI_MODEL;
  const personalModelIds = [...new Set([modelId, ...DEFAULT_OPENAI_MODELS])];
  const tempRoot = mkdtempSync(join(tmpdir(), 'gian-zcode-openai-'));
  const configFile = join(tempRoot, 'provider_config.json');
  const payload = {
    schemaVersion: 1,
    config: {
      providerConfigRules: {
        providerRules: [
          {
            providerId: 'openai',
            providerName: 'OpenAI',
            config: {
              group: 'standard-personal',
              access: {
                type: 'api-key',
                apiKey,
              },
              api: {
                type: apiType,
                baseUrl: rawBaseUrl,
              },
              personalModelIds,
            },
          },
        ],
      },
      modelConfigRules: {
        providerModelRules: [],
        manualProviderModelRules: [],
      },
      defaultModelSelection: {
        providerId: 'openai',
        modelId,
      },
    },
  };
  writeFileSync(configFile, `${JSON.stringify(payload, null, 2)}\n`, { mode: 0o600 });
  const cleanup = () => {
    try {
      rmSync(tempRoot, { recursive: true, force: true });
    } catch {
      // Best-effort cleanup of ephemeral OpenAI config.
    }
  };
  process.once('exit', cleanup);
  return {
    ...env,
    ZCODE_PERSONAL_PROVIDER_CONFIG_FILE: configFile,
  };
}

export function serializeModelCatalog(view: RegistryView) {
  const models = view.providers.flatMap(provider => provider.models.filter(model => model.config.enabled).map(model => {
    const values = model.config.optionSpecs.reasoningLevel.values;
    return {
      ref: { providerId: provider.providerId, modelId: model.modelId },
      label: model.modelId,
      providerLabel: provider.providerName ?? provider.providerId,
      contextWindow: model.config.properties.contextWindow,
      maxOutputTokens: model.config.optionSpecs.maxOutputTokens.max,
      supportsImages: model.config.properties.inputFormat.supportsImage,
      supportsPdf: model.config.properties.inputFormat.supportsPdf,
      supportsVideo: model.config.properties.inputFormat.supportsVideo,
      reasoning: { enabled: values.length > 0, levels: values.map(value => ({ value })), defaultLevel: values.at(-1) },
    };
  }));
  const selected = view.preferredSelection;
  return {
    schemaVersion: 1,
    models,
    ...(selected ? { selection: {
      providerId: selected.providerId, modelId: selected.modelId,
      ...(selected.options?.reasoningLevel ? { options: { reasoningLevel: selected.options.reasoningLevel } } : {}),
    } } : {}),
  };
}
