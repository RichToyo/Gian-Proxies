import { spawn, type ChildProcess } from 'node:child_process';
import { mkdtemp, rm } from 'node:fs/promises';
import { join, relative, resolve } from 'node:path';
import { homedir, tmpdir } from 'node:os';
import { Readable, Writable, Transform } from 'node:stream';

import {
  ClientSideConnection,
  ndJsonStream,
  type Client,
} from '@agentclientprotocol/sdk';

import type { AgyLaunchProfile } from '../core/agy-options.js';
import { prepareAgyLaunch, type PreparedAgyLaunch } from './agy-launch.js';
import {
  AcpFrameLimitError,
  AntigravityCleanupError,
  AntigravityRuntimeError,
  asError,
} from './errors.js';
import {
  ACP_MAX_FRAME_BYTES,
  assertOutboundFrame,
  consumeFrameBytes,
  keepAgyToolName,
  type FrameCursor,
} from './frames.js';
import { antigravityChildEnv, antigravityCliChildEnv } from './home.js';
import { AGY_SUBSCRIPTION_ONLY_ARGS, isIsolatedWorkerAgyBinary, isSubscriptionOnlyAgyBinary } from './qualified-agy.js';
import {
  ANTIGRAVITY_CLI_ACP_ARGS,
  assertServerExecutable,
  isAntigravityCliBinary,
  resolvePairedHarness,
} from './layout.js';

export interface AntigravityProcessExit {
  code: number | null;
  signal: NodeJS.Signals | null;
  error?: Error;
}

export interface AntigravityProcessCleanupDiagnostic {
  phase: 'stop-signal' | 'reap-signal' | 'reap-probe' | 'reap-deadline';
  code: string | null;
}

type CleanupDiagnosticSink = (diagnostic: AntigravityProcessCleanupDiagnostic) => void;

function cleanupDiagnostic(sink: CleanupDiagnosticSink | undefined, phase: AntigravityProcessCleanupDiagnostic['phase'], error?: unknown): void {
  if (!sink) return;
  const code = error !== null && typeof error === 'object' && 'code' in error ? error.code : null;
  try {
    sink({ phase, code: typeof code === 'string' && /^E[A-Z0-9_]{1,31}$/.test(code) ? code : null });
  } catch {
    // Diagnostics never alter cleanup semantics.
  }
}

export interface AntigravityProcessTransport {
  connection: ClientSideConnection;
  exit: Promise<AntigravityProcessExit>;
  stop(options?: { force?: boolean }): Promise<void>;
  /** Checks, once ACP `initialize` has answered, that agy took the launch
   *  profile's settings. Rejects when it did not. */
  confirmLaunch?(): Promise<void>;
}

/**
 * One ACP server and the process group it leads.
 * The `agy` CLI starts as `agy acp` with no harness variable. Any other binary
 * is the legacy standalone server, started without arguments and with its
 * paired `ANTIGRAVITY_HARNESS_PATH`.
 * The official server owns harness descendants in that group. Leader exit does
 * not release ownership: the group is signaled by its id and must be empty
 * before stop resolves. The wait after SIGKILL is bounded by `gracefulStopMs`.
 * If that deadline passes, stop rejects. A failed signal is included when the
 * leader still has not exited. The parent hook keeps ownership until the
 * group reap finishes. This never uses a provider-wide pkill. Windows cannot
 * address the group and can only signal the leader handle.
 */
/**
 * Build `--process-per-session` directory flags for qualified `agy` builds.
 * `agy`'s CLI launcher requires `--gemini-dir` to be an absolute path
 * (otherwise it logs a warning and falls back to `~/.gemini`), whereas its
 * language server requires `--app-data-dir` to remain relative to
 * `--gemini-dir`.
 */
export function isolatedWorkerDirArgs(configRoot: string, home: string): string[] {
  const resolvedConfigRoot = resolve(configRoot);
  const resolvedAppDataDir = resolve(home, '.gemini', 'antigravity-cli');
  return [
    '--process-per-session',
    '--gemini-dir', resolvedConfigRoot,
    '--app-data-dir', relative(resolvedConfigRoot, resolvedAppDataDir),
  ];
}

export async function spawnAntigravityProcess(
  client: Client,
  options: {
    binaryPath: string;
    cwd: string;
    env: NodeJS.ProcessEnv | undefined;
    gracefulStopMs: number;
    onCleanupDiagnostic?: CleanupDiagnosticSink;
    /** How this `agy acp` process is started (permission options). */
    launch?: AgyLaunchProfile;
    /** Where the Proxy keeps the settings files of launch profiles. */
    laneRoot?: string;
  },
): Promise<AntigravityProcessTransport> {
  await assertServerExecutable(options.binaryPath);
  const cli = isAntigravityCliBinary(options.binaryPath);
  const harnessPath = cli ? null : await resolvePairedHarness(options.binaryPath);
  const parentEnv = options.env ? { ...process.env, ...options.env } : { ...process.env };
  // `agy acp` uses the user's own CLI sign-in and `~/.gemini`; the legacy
  // server keeps the Agent HOME mapping.
  const childEnv = cli ? antigravityCliChildEnv(parentEnv) : antigravityChildEnv(parentEnv);
  // An inherited pairing from a legacy server is not passed to `agy acp`.
  if (harnessPath === null) delete childEnv.ANTIGRAVITY_HARNESS_PATH;
  else childEnv.ANTIGRAVITY_HARNESS_PATH = harnessPath;

  let args: string[] = cli ? [...ANTIGRAVITY_CLI_ACP_ARGS] : [];
  if (childEnv.GIAN_AGY_SUBSCRIPTION_ONLY === '1') {
    if (!(await isSubscriptionOnlyAgyBinary(options.binaryPath))) throw new AntigravityRuntimeError('Unqualified subscription-only runtime.');
    for (const key of ['AGY_ADC_AUTH', 'GEMINI_API_KEY', 'GOOGLE_API_KEY', 'GOOGLE_APPLICATION_CREDENTIALS',
      'GOOGLE_CLOUD_PROJECT', 'GOOGLE_GENAI_USE_VERTEXAI']) {
      if (childEnv[key]) throw new AntigravityRuntimeError('Alternate billing credentials are not supported in subscription-only mode.');
    }
    args = [...AGY_SUBSCRIPTION_ONLY_ARGS];
  }
  let prepared: PreparedAgyLaunch | null = null;
  const launching = options.launch !== undefined
    && (options.launch.neverAsk === true || Object.keys(options.launch.settings ?? {}).length > 0);
  if (launching) {
    // Only a plain `agy acp` takes the permission options.
    if (!cli || childEnv.GIAN_AGY_SUBSCRIPTION_ONLY === '1') {
      throw new AntigravityRuntimeError('This Antigravity runtime does not take permission options.');
    }
    prepared = await prepareAgyLaunch(options.launch, { home: childEnv.HOME || homedir(), laneRoot: options.laneRoot });
    args = [...args, ...prepared.args];
  }
  let configRoot: string | undefined;
  if (cli && childEnv.GIAN_AGY_SUBSCRIPTION_ONLY !== '1' && await isIsolatedWorkerAgyBinary(options.binaryPath)) {
    // Separate MCP discovery from account sign-in and native history. Each
    // session's worker is given just its own ACP server descriptors.
    const home = childEnv.HOME || homedir();
    configRoot = resolve(await mkdtemp(join(tmpdir(), 'gian-agy-config-')));
    if (!args.includes('--include-default-customizations=false')) args.push('--include-default-customizations=false');
    args.push(...isolatedWorkerDirArgs(configRoot, home));
  }
  const child = spawn(options.binaryPath, args, {
    cwd: options.cwd,
    env: childEnv,
    stdio: ['pipe', 'pipe', 'pipe'],
    detached: process.platform !== 'win32',
    windowsHide: true,
  });
  const stdin = child.stdin;
  const stdout = child.stdout;
  const stderr = child.stderr;
  if (!stdin || !stdout || !stderr) {
    const pid = child.pid;
    if (pid !== undefined && pid > 0) {
      try {
        signalOwnedGroup(pid, 'SIGKILL');
      } catch {
        // The spawn error is reported below.
      }
    }
    throw new AntigravityRuntimeError('Antigravity ACP stdio pipes were not created.');
  }

  let released = false;
  const onParentExit = (): void => {
    if (released) return;
    const pid = child.pid;
    if (pid === undefined || pid <= 0) return;
    try {
      signalOwnedGroup(pid, 'SIGKILL');
    } catch {
      // A parent exit cannot report failure asynchronously.
    }
  };
  process.on('exit', onParentExit);
  const releaseOwnership = (): void => {
    if (released) return;
    released = true;
    process.removeListener('exit', onParentExit);
  };

  const leaderExit = waitForLeader(child);
  let frameError: Error | undefined;
  const exit = leaderExit.then(async (event) => {
    const pid = child.pid;
    if (pid !== undefined && pid > 0) await reapOwnedGroup(pid, options.gracefulStopMs, options.onCleanupDiagnostic);
    releaseOwnership();
    if (configRoot) await rm(configRoot, { force: true, recursive: true });
    await prepared?.cleanup().catch(() => undefined);
    if (frameError && !event.error) return { ...event, error: frameError };
    return event;
  });

  stdin.on('error', () => undefined);
  stderr.on('data', () => undefined);
  stderr.on('error', () => undefined);

  const failFrame = (error: AcpFrameLimitError): void => {
    frameError ??= error;
    const pid = child.pid;
    if (pid === undefined || pid <= 0) return;
    try {
      signalOwnedGroup(pid, 'SIGKILL');
    } catch {
      // Group reap reports the failure.
    }
  };
  const limitedStdout = limitStdout(stdout, ACP_MAX_FRAME_BYTES, failFrame);
  const stream = ndJsonStream(
    boundWritable(Writable.toWeb(stdin) as WritableStream<Uint8Array>, ACP_MAX_FRAME_BYTES, failFrame),
    Readable.toWeb(limitedStdout) as ReadableStream<Uint8Array>,
  );
  const connection = new ClientSideConnection(() => client, {
    writable: stream.writable,
    readable: stream.readable.pipeThrough(new TransformStream({
      transform(message, controller) {
        keepAgyToolName(message);
        controller.enqueue(message);
      },
    })),
  });
  let stopping: Promise<void> | null = null;

  const launched = prepared;
  return {
    connection,
    exit,
    ...(launched?.laneDir ? {
      confirmLaunch: async () => {
        const pid = child.pid;
        if (pid === undefined || pid <= 0) throw new AntigravityRuntimeError('Antigravity ACP process has no pid.');
        await launched.verify(pid);
      },
    } : {}),
    stop(stopOptions) {
      const force = stopOptions?.force === true;
      if (force) {
        const pid = child.pid;
        if (pid !== undefined && pid > 0) {
          try {
            signalOwnedGroup(pid, 'SIGKILL');
          } catch {
            // stopOwnedProcess awaits group reap and surfaces a remaining group.
          }
        }
      }
      stopping ??= stopOwnedProcess(child, leaderExit, exit, options.gracefulStopMs, force, options.onCleanupDiagnostic);
      return stopping;
    },
  };
}

function limitStdout(
  source: Readable,
  maxBytes: number,
  onLimit: (error: AcpFrameLimitError) => void,
): Readable {
  const state: FrameCursor = { current: 0 };
  const limiter = new Transform({
    transform(chunk: Buffer, _encoding, callback) {
      try {
        consumeFrameBytes(state, chunk, maxBytes);
        callback(null, chunk);
      } catch (error) {
        callback(error instanceof Error ? error : new Error(String(error)));
      }
    },
  });
  limiter.on('error', (error: Error) => {
    source.unpipe(limiter);
    if (error instanceof AcpFrameLimitError) onLimit(error);
  });
  source.on('error', () => undefined);
  source.pipe(limiter);
  return limiter;
}

function boundWritable(
  inner: WritableStream<Uint8Array>,
  maxBytes: number,
  onLimit: (error: AcpFrameLimitError) => void,
): WritableStream<Uint8Array> {
  return new WritableStream<Uint8Array>({
    async write(chunk) {
      try {
        assertOutboundFrame(chunk, maxBytes);
      } catch (error) {
        if (error instanceof AcpFrameLimitError) onLimit(error);
        throw error;
      }
      const writer = inner.getWriter();
      try {
        await writer.write(chunk);
      } finally {
        writer.releaseLock();
      }
    },
    async close() {
      await inner.close();
    },
    async abort(reason) {
      await inner.abort(reason);
    },
  });
}

function waitForLeader(child: ChildProcess): Promise<AntigravityProcessExit> {
  return new Promise((resolve) => {
    let settled = false;
    const finish = (exitEvent: AntigravityProcessExit): void => {
      if (settled) return;
      settled = true;
      resolve(exitEvent);
    };
    child.once('error', (error) => {
      finish({ code: null, signal: null, error });
    });
    child.once('exit', (code, signal) => {
      finish({ code, signal });
    });
  });
}

/**
 * Stop one owned leader. After SIGKILL, `exit` must settle within
 * `gracefulStopMs`. A timed-out or failed kill throws `AntigravityCleanupError`
 * and does not release the parent exit hook; that hook is removed only after
 * the group reap inside `exit` finishes.
 */
export async function stopOwnedProcess(
  child: ChildProcess,
  leaderExit: Promise<AntigravityProcessExit>,
  exit: Promise<AntigravityProcessExit>,
  gracefulStopMs: number,
  force: boolean,
  onDiagnostic?: CleanupDiagnosticSink,
): Promise<void> {
  const pid = child.pid ?? -1;
  let signalError: Error | undefined;
  const signal = (name: NodeJS.Signals): void => {
    if (pid <= 0) return;
    try {
      signalOwnedGroup(pid, name);
    } catch (error) {
      cleanupDiagnostic(onDiagnostic, 'stop-signal', error);
      signalError = asError(error);
    }
  };
  if (force || leaderExited(child)) {
    signal('SIGKILL');
  } else {
    try {
      child.stdin?.end();
    } catch {
      // The pipe is already closed.
    }
    if (!(await settlesWithin(leaderExit, gracefulStopMs))) {
      signal('SIGTERM');
      if (!(await settlesWithin(leaderExit, gracefulStopMs))) signal('SIGKILL');
    }
  }
  try {
    await waitForOwnedExit(exit, gracefulStopMs, pid);
  } catch (error) {
    if (signalError) throw new AntigravityCleanupError(signalError);
    throw error;
  }
}

/**
 * Bound the final leader-exit and group-reap wait. Timing out leaves process
 * group ownership with the parent hook.
 */
async function waitForOwnedExit(
  exit: Promise<AntigravityProcessExit>,
  timeoutMs: number,
  pid: number,
): Promise<void> {
  let timer: NodeJS.Timeout | undefined;
  const deadline = new Promise<never>((_resolve, reject) => {
    timer = setTimeout(() => {
      reject(new AntigravityCleanupError(new AntigravityRuntimeError(
        `Antigravity ACP process ${pid} did not exit within ${timeoutMs}ms after SIGKILL.`,
      )));
    }, timeoutMs);
  });
  void deadline.catch(() => undefined);
  try {
    await Promise.race([exit, deadline]);
  } finally {
    if (timer) clearTimeout(timer);
  }
}

function leaderExited(child: ChildProcess): boolean {
  return child.exitCode !== null || child.signalCode !== null;
}

/**
 * SIGKILL the owned process group and wait until no member remains.
 * A dead leader does not skip this. Windows has no group signal.
 */
async function reapOwnedGroup(pid: number, budgetMs: number, onDiagnostic?: CleanupDiagnosticSink): Promise<void> {
  if (process.platform === 'win32') return;
  try {
    signalOwnedGroup(pid, 'SIGKILL');
  } catch (error) {
    cleanupDiagnostic(onDiagnostic, 'reap-signal', error);
    throw error;
  }
  const started = Date.now();
  for (;;) {
    if (!groupHasMembers(pid, onDiagnostic)) return;
    if (Date.now() - started >= budgetMs) {
      cleanupDiagnostic(onDiagnostic, 'reap-deadline');
      throw new AntigravityRuntimeError(
        `Antigravity ACP process group ${pid} still has descendants after SIGKILL.`,
      );
    }
    await delay(20);
  }
}

function signalOwnedGroup(pid: number, signal: NodeJS.Signals): void {
  if (process.platform === 'win32') {
    try {
      process.kill(pid, signal);
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code === 'ESRCH') return;
      throw error;
    }
    return;
  }
  try {
    process.kill(-pid, signal);
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === 'ESRCH') return;
    throw error;
  }
}

function groupHasMembers(pid: number, onDiagnostic?: CleanupDiagnosticSink): boolean {
  try {
    process.kill(-pid, 0);
    return true;
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code !== 'ESRCH') cleanupDiagnostic(onDiagnostic, 'reap-probe', error);
    return (error as NodeJS.ErrnoException).code !== 'ESRCH';
  }
}

function delay(ms: number): Promise<void> {
  return new Promise((resolve) => {
    setTimeout(resolve, ms);
  });
}

function settlesWithin(promise: Promise<unknown>, timeoutMs: number): Promise<boolean> {
  return new Promise((resolve) => {
    let settled = false;
    const finish = (value: boolean): void => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      resolve(value);
    };
    const timer = setTimeout(() => finish(false), timeoutMs);
    promise.then(() => finish(true), () => finish(true));
  });
}
