/**
 * A bot's Activity, organised by task (docs/bots-design.md, "Activity").
 *
 * A *task* here is one of the bot's work items (`/api/pa/jobs`), not a Gian
 * Task (the container that holds the bot's conversations). Everything below
 * is built from facts Gian records itself. Fields that depend on the bot's
 * Agent (a plan, a step a Worker belongs to, a summary) are optional and
 * simply absent when the Agent did not provide them; Gian never invents them.
 *
 * Times are epoch milliseconds.
 */

export type PaTaskState = 'working' | 'needs_you' | 'waiting' | 'done' | 'failed' | 'cancelled';
/** What started a task: the owner's request, an Automation run, a connector
 *  fact, or the bot on its own (none of those in the turn that opened it). */
export type PaTaskStarter = 'owner' | 'automation' | 'connector' | 'bot';

export interface PaPlanStep {
  title: string;
  status: 'done' | 'current' | 'todo';
}

/** The bot Agent's own plan for a task: the latest native plan (Codex plan
 *  updates, a todo list) seen during a bot turn about that task. */
export interface PaTaskPlan {
  steps: PaPlanStep[];
  updatedAt: number;
}

export interface PaTaskSummary {
  focus?: Extract<import('./bot-channel.js').ChannelFocus, { kind: 'job' }>;
  /** The work item id. */
  id: string;
  botId: string;
  title: string;
  goal: string;
  state: PaTaskState;
  startedAt: number;
  updatedAt: number;
  finishedAt: number | null;
  startedBy: PaTaskStarter;
  /** From the plan: the step in progress (or the first one not done), 1-based.
   *  Null without a plan. */
  currentStep: { index: number; total: number; title: string } | null;
  /** Workers that ran or run for the task. */
  workers: { active: number; total: number };
  /** Open questions to the owner about this task. */
  openAsks: number;
  /** The bot's closing summary, once finished. */
  outcome: { summary: string; artifacts: PaArtifacts } | null;
  /** Pre-0.7 job chat of this task (read-only history), if any. */
  historySessionId: string | null;
}

/** A command a Worker ran, from its own tool events. */
export interface PaCommandFact {
  command: string;
  /** Null while running or when the Agent reported none. */
  exitCode: number | null;
  status: 'running' | 'success' | 'error';
}

/** A test, lint, typecheck or build run recognised by its command. Passed or
 *  failed comes from the exit code; counts only when the output states them. */
export interface PaCheckFact {
  kind: 'test' | 'lint' | 'typecheck' | 'build';
  command: string;
  status: 'passed' | 'failed' | 'running';
  passed?: number;
  failed?: number;
}

export interface PaLinkFact {
  kind: 'pull_request' | 'merge_request';
  url: string;
  number: number | null;
}

/** What a Worker's delivery produced, as Gian observed it. */
export interface PaWorkerFacts {
  /** `git diff --numstat` of the Worker's working tree between the start and
   *  the end of the delivery. Null when it could not be measured (not a Git
   *  checkout, no commit yet, an error). `shared`: another Worker of the bot
   *  ran in the same checkout meanwhile, so changes may be theirs too. */
  files: {
    changed: Array<{ path: string; added: number | null; removed: number | null }>;
    total: number;
    shared: boolean;
  } | null;
  /** Commands the Worker ran (at most 50, newest kept). */
  commands: PaCommandFact[];
  checks: PaCheckFact[];
  links: PaLinkFact[];
}

/** A task's results, gathered from its Workers. */
export interface PaArtifacts {
  /** Distinct changed paths across the task's Workers; null if none could be
   *  measured. */
  filesChanged: number | null;
  /** The latest result per check (kind and command). */
  checks: PaCheckFact[];
  links: PaLinkFact[];
}

interface PaTimelineBase {
  id: string;
  at: number;
  /** Plan step (0-based) the entry belongs to, when the bot said so
   *  (`pa.delegate` with `step`). Absent otherwise; list by time. */
  stepIndex?: number;
}

/** One thing that happened in a task, in time order. */
export type PaTimelineEntry = PaTimelineBase & (
  | {
      /** What started the task. */
      kind: 'asked';
      by: PaTaskStarter;
      /** The owner's words, the Automation's or connector's name and fact. */
      text: string;
      automationId?: string;
      connectorId?: string;
    }
  | { kind: 'message'; text: string }
  | {
      /** An Automation run or a connector fact that arrived for the task. */
      kind: 'trigger';
      by: 'automation' | 'connector';
      name: string;
      detail?: string;
    }
  | {
      kind: 'worker.started';
      assignmentId: string;
      sessionId: string;
      title: string;
      agentId: string | null;
      model: string | null;
      effort: string | null;
      /** A follow-up to a Worker that ran before. */
      followUp: boolean;
    }
  | {
      kind: 'worker.result';
      assignmentId: string;
      sessionId: string;
      title: string;
      status: 'completed' | 'failed' | 'stopped' | 'unknown';
      durationMs: number | null;
      /** Its last turn ended by asking something. */
      awaitingReply?: boolean;
      facts: PaWorkerFacts | null;
      /** The Worker's own final words (excerpt), when it gave any. */
      summary?: string;
    }
  | { kind: 'worker.stalled'; assignmentId: string; sessionId: string; title: string; minutes: number }
  | {
      /** A Worker request the bot decided. */
      kind: 'approval';
      decision: 'allowed' | 'denied' | 'answered';
      sessionId: string;
      assignmentId?: string;
      workerTitle?: string;
      /** The request: command or description. */
      command: string;
    }
  | {
      kind: 'followup';
      timerId: string;
      note: string;
      dueAt: number;
      status: 'scheduled' | 'fired' | 'cancelled';
      automationId: string | null;
    }
  | {
      kind: 'ask';
      askId: string;
      question: string;
      options: string[];
      status: 'open' | 'answered' | 'closed';
      answer?: string;
      answeredAt?: number;
    }
  | {
      /** The bot changed its memory files during a turn for this task. */
      kind: 'memory';
      files: Array<{ path: string; change: 'created' | 'modified' | 'deleted'; firstLine?: string }>;
    }
  | {
      kind: 'outcome';
      outcome: 'succeeded' | 'failed';
      /** The bot's closing summary (`pa.finish`). */
      summary: string;
      artifacts: PaArtifacts;
    }
);

/** `GET /api/pa/bots/:id/tasks/:taskId` */
export interface PaTaskDetail {
  task: PaTaskSummary;
  plan: PaTaskPlan | null;
  entries: PaTimelineEntry[];
}

/** Something the bot passed to the owner. */
export interface PaNeedsYouItem {
  response?: import('./bot-channel.js').QuestionResponse;
  /** Present on channel-capable bot views. */
  focus?: import('./bot-channel.js').ChannelFocus;
  /** `ask`: a Needs-you question (answer with
   *  `POST /api/pa/bots/:id/asks/:askId/answer`). `approval`: the bot's own
   *  Agent asks for a permission (answer in its conversation). */
  kind: 'ask' | 'approval';
  id: string;
  title: string;
  detail: string;
  options: string[];
  at: number;
  taskId: string | null;
  /** For an ask about a Worker request, or an approval: the session. */
  sessionId: string | null;
  interactionId: string | null;
}

export interface PaWatchItem {
  kind: 'automation' | 'connector';
  id: string;
  title: string;
  /** Automation: its schedule in words ("Weekdays at 09:00"); connector:
   *  "Wakes the bot" or "Records facts". */
  detail: string;
  /** Automation status (`active` / `paused`); connectors are `active`. */
  status: 'active' | 'paused';
  lastFiredAt: number | null;
  nextRunAt: number | null;
  /** The nightly memory review. */
  builtIn?: boolean;
}

/** `GET /api/pa/bots/:id/activity` */
export interface PaBotActivityView {
  botId: string;
  activity: 'idle' | 'working' | 'needs_you' | 'paused';
  /** Pill counts, from tasks and items (never Workers). */
  counts: { working: number; needsYou: number; watching: number };
  needsYou: PaNeedsYouItem[];
  /** Unfinished tasks, newest activity first. */
  working: PaTaskSummary[];
  /** Recurring Automations of the bot (one-off follow-ups excluded) and its
   *  connectors. */
  watching: PaWatchItem[];
  /** Tasks finished in the last 7 days (at most 10), newest first. */
  done: PaTaskSummary[];
  memoryUpdatedAt: number | null;
  /** Context of the bot's current native session, as the Agent reports it. */
  context: { used: number; window: number | null; updatedAt: number | null } | null;
}

/** Whether an Agent can run bots. A bot's conversation needs the Gian tools
 *  (pa.routes, pa.delegate and the others), and the Host gives them only to
 *  an Agent whose Proxy says it can reach them. `unknown`: Gian could not
 *  check yet (for example the Agent is not ready); it never means `no`. */
export type BotAgentSupport = 'yes' | 'no' | 'unknown';

/** An Agent a bot can be created on (`GET /api/pa/bots`, `agents`). */
export interface BotAgentOption {
  id: string;
  name: string;
  canRunBots: BotAgentSupport;
  /** Why the Agent can't run bots, in plain words. Only with `no`. */
  reason?: string;
}
