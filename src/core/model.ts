/**
 * Wire types shared with the Go daemon (daemon/internal/model). Field names must match exactly.
 */

export type AgentState =
  | 'question'
  | 'permission'
  | 'working'
  | 'thinking'
  | 'tool'
  | 'shell'
  /** Shown only, never reported by a daemon: the turn has ended but a background command it started still runs (core/subagents.ts). */
  | 'background'
  | 'idle'
  | 'done'
  | 'exited'
  | 'unknown';

/** Lower number = needs attention sooner. */
export const STATE_PRIORITY: Record<AgentState, number> = {
  question: 0,
  permission: 1,
  working: 2,
  thinking: 3,
  tool: 4,
  shell: 5,
  background: 6,
  idle: 7,
  done: 8,
  unknown: 9,
  exited: 10,
};

export function needsAttention(state: AgentState): boolean {
  return state === 'question' || state === 'permission';
}

export function isBusy(state: AgentState): boolean {
  return state === 'working' || state === 'thinking' || state === 'tool';
}

/**
 * Whether Vineyard should pop notifications for this agent. A session on this machine that Vineyard
 * did not start (the Claude Code pane, a terminal) already prompts the user through its own UI, so a
 * Vineyard notification would be a duplicate. Remote sessions and locally managed ones have no other
 * surface here and do notify.
 */
/**
 * Whether a machine has been gone long enough to leave the tree (vineyard.hideMachinesUnseenForDays).
 * Only offline machines with a known last sighting are hidden; this machine and ones never seen stay.
 */
export function isLongUnseen(m: { local: boolean; online: boolean; lastSeen?: number }, days: number, now = Date.now()): boolean {
  if (m.local || m.online || !m.lastSeen || days <= 0) return false;
  return now - m.lastSeen > days * 86_400_000;
}

export function notifiesHere(agent: Pick<Agent, 'managed'>, machineLocal: boolean): boolean {
  return !machineLocal || agent.managed !== undefined;
}

export interface PendingTool {
  id: string;
  name: string;
  summary?: string;
  /** Full tool input for an AskUserQuestion (questions, options), so the question can be shown and re-asked after a takeover. */
  input?: unknown;
}

export interface Agent {
  id: string;
  provider: 'claude' | string;
  machineId: string;
  workspacePath: string;
  /** The directory the process runs in; differs from workspacePath only for scratchpad sessions, which are listed under their parent project. */
  cwd?: string;
  sessionId: string;
  pid?: number;
  alive: boolean;
  name?: string;
  title?: string;
  kind?: string;
  entrypoint?: string;
  version?: string;
  state: AgentState;
  stateDetail?: string;
  /** The kind of API error the last turn ended on ('authentication_failed', 'rate_limit', ...). */
  apiError?: string;
  registryStatus?: string;
  model?: string;
  effort?: string;
  permissionMode?: string;
  gitBranch?: string;
  lastPrompt?: string;
  startedAt?: number;
  lastActivityAt?: number;
  contextTokens?: number;
  /** The window's size as Claude Code reported it (managed sessions); absent means infer it from the model id. */
  contextWindow?: number;
  /** When contextTokens was measured, epoch ms. */
  contextAt?: number;
  pendingTools: PendingTool[];
  transcriptPath?: string;
  /** Set when the daemon on that machine spawned the session and controls it. */
  managed?: ManagedInfo;
  /** Agent-tool invocations under this session, every depth, in spawn order. */
  subagents?: Subagent[];
  /** Shell commands left running in the background, plus ones finished in the last half hour, in start order. */
  tasks?: BackgroundTask[];
}

/**
 * A Bash call made with run_in_background, or a foreground one that outlived its timeout and was
 * moved to the background, tracked until its task notification arrives.
 */
export interface BackgroundTask {
  toolUseId: string;
  taskId?: string;
  description?: string;
  kind?: string;
  /** running | completed | failed | … */
  state: string;
  startedAt?: number;
  endedAt?: number;
}

/**
 * One Agent-tool invocation: its own transcript beside the session's. `parentAgentId` is empty when
 * the session itself spawned it, otherwise it names another subagent of the same session.
 */
export interface Subagent {
  agentId: string;
  parentAgentId?: string;
  depth?: number;
  type?: string;
  description?: string;
  model?: string;
  background?: boolean;
  state: AgentState;
  stateDetail?: string;
  pendingTools?: PendingTool[];
  startedAt?: number;
  lastActivityAt?: number;
  contextTokens?: number;
  transcriptPath?: string;
  toolUseId?: string;
}

export interface PendingRequest {
  requestId: string;
  toolName: string;
  displayName?: string;
  input?: Record<string, unknown>;
  toolUseId?: string;
  requiresUserInteraction?: boolean;
  suggestions?: unknown[];
  description?: string;
  at: number;
  /** What is asked: a can_use_tool permission prompt (missing or 'permission') or an MCP server's elicitation. */
  /** 'recovered': an AskUserQuestion carried over a takeover; no control_request behind it, the answer is sent as a prompt. */
  kind?: 'permission' | 'elicitation' | 'recovered';
  elicitation?: ElicitationRequest;
}

/**
 * An MCP server's question to the user, relayed by Claude Code as an elicitation control request.
 * `mode` is 'form' (answer the fields `requestedSchema` describes: a JSON Schema object with
 * `properties` and `required`) or 'url' (open `url`, then confirm). The answer posted back is
 * `{action:'accept', content:{…}}`, `{action:'decline'}` or `{action:'cancel'}`.
 */
export interface ElicitationRequest {
  serverName: string;
  displayName?: string;
  message?: string;
  mode?: 'form' | 'url';
  url?: string;
  elicitationId?: string;
  requestedSchema?: Record<string, unknown>;
  title?: string;
  description?: string;
}

/**
 * One row of the model picker Claude Code offers this account, as the harness reported it when the
 * managed session started. `value` is what set_model / --model accept ('default' = Claude Code's own
 * default); `resolvedModel` is the wire id it maps to.
 */
export interface ModelInfo {
  value: string;
  resolvedModel?: string;
  displayName: string;
  description?: string;
  /** Empty or missing when the model takes no effort setting. */
  supportedEffortLevels?: string[];
}

/** A foreground tool call (Bash command or subagent) a managed session could move to the background. */
export interface ForegroundTask {
  toolUseId: string;
  taskId: string;
  type?: string;
  description?: string;
}

export interface ManagedInfo {
  sessionId: string;
  pid: number;
  cwd: string;
  name?: string;
  model?: string;
  effort?: string;
  permissionMode?: string;
  /** The session can be switched to bypassPermissions: it was launched allowing it, or in that mode. */
  bypassAvailable?: boolean;
  startedAt: number;
  ready: boolean;
  resumed?: boolean;
  pending?: PendingRequest;
  /** How many more requests are queued behind `pending`; each takes its place as the one before it is answered. */
  pendingMore?: number;
  /** Tool_use id of a recovered question already answered; the daemon hides its dangling tool_use until the transcript catches up. */
  recoveredDone?: string;
  /** Tool calls blocking the turn that Claude Code has registered as tasks: "Run in background" can move them. */
  foreground?: ForegroundTask[];
  turns: number;
  costUsd?: number;
  exited: boolean;
  exitedAt?: number;
  lastError?: string;
  /** What this session's Claude Code offers in its model picker; absent until it has answered initialize. */
  models?: ModelInfo[];
  /** Slash commands it offers (no leading slash) and the account it is signed in as, from the same handshake. */
  commands?: CommandInfo[];
  account?: string;
  accountOrg?: string;
  accountPlan?: string;
  /** The account's limit report as this session last saw it. */
  usage?: Usage;
  /** Claude Code's own measurement of the window (get_context_usage), taken after the handshake, a model switch and a compaction. */
  context?: ContextUsage;
  /** True from Claude Code's "compacting" status until the compact_boundary that ends it. */
  compacting?: boolean;
  compactingSince?: number;
}

/** Sessions that ended when the machine's daemon stopped unplanned, offered for resuming until answered. */
export interface ReopenOffer {
  /** Epoch ms the daemon came back and found them ended. */
  at: number;
  sessions: ReopenSession[];
}

/**
 * Two sessions messaging each other, `a` before `b` alphabetically (`a` is '' for b starting sessions).
 * `messages` counts those without a person, rounded down to 30, 60, 120, …; `until` is when a pause ends.
 */
export interface AgentExchange {
  a: string;
  b: string;
  messages?: number;
  since?: number;
  state?: 'paused' | 'stopped' | 'muted';
  until?: number;
}

export interface ReopenSession {
  sessionId: string;
  cwd: string;
  title?: string;
  /** It was mid-turn; resuming tells it to carry on. */
  interrupted?: boolean;
}

export interface ContextUsage {
  totalTokens: number;
  maxTokens: number;
  percentage: number;
  model?: string;
  at: number;
}

export interface UsageWindow {
  /** Share used, 0..1. */
  utilization: number;
  /** Epoch ms. */
  resetsAt?: number;
}

/**
 * The account's usage limits as Claude Code reports them from the API's rate-limit headers. Window
 * keys: five_hour, seven_day, seven_day_opus, seven_day_sonnet, seven_day_overage_included.
 */
export interface Usage {
  status: 'allowed' | 'allowed_warning' | 'rejected' | string;
  rateLimitType?: string;
  utilization?: number;
  resetsAt?: number;
  windows?: Record<string, UsageWindow>;
  isUsingOverage?: boolean;
  overageStatus?: string;
  at: number;
}

export interface CommandInfo {
  name: string;
  description?: string;
  argumentHint?: string;
}

/** A file sent with a prompt: an image block for a managed session, inlined text otherwise. Base64 data. */
export interface Attachment {
  name: string;
  mediaType: string;
  data: string;
}

export interface Workspace {
  id: string;
  machineId: string;
  path: string;
  agents: Agent[];
  historyCount: number;
  lastActivityAt?: number;
  openInIde: boolean;
}

export interface HostInfo {
  hostname?: string;
  os?: string;
  arch?: string;
  home?: string;
  claudeDir?: string;
  /**
   * The Claude Code settings file Vineyard gives the sessions it starts on that machine. Daemons
   * from before it existed leave it out; start a session without it rather than naming a file that
   * is not there, which Claude Code refuses to start on.
   */
  vineyardSettings?: string;
  now?: number;
  macs?: string[];
  /** Programs from the daemon's fixed list (git, gh, docker, …, iis) found on the login shell's PATH. */
  tools?: string[];
}

export interface Snapshot {
  machineId: string;
  name: string;
  host: HostInfo;
  agents: Agent[];
  workspaces: Workspace[];
  at: number;
  seq: number;
  daemonVersion?: string;
  /** The member this machine keeps an uplink to because nobody can connect to it. */
  uplink?: string;
  listen?: string;
  reopen?: ReopenOffer;
  /** Long, paused, stopped and muted exchanges between its sessions and other agents. */
  exchanges?: AgentExchange[];
  hasClaude: boolean;
  /** Newest account-limit report from any managed session on the machine; limits are per account. */
  usage?: Usage;
  /** The machine's web app; sent even while off by daemons that have one (older ones leave it out). */
  webApp?: WebAppStatus;
  /** Which agent tools the machine gives the sessions it starts; older daemons leave it out. */
  agentTools?: AgentToolsStatus;
  /** Conditions on the machine its owner should fix, as plain sentences; older daemons leave it out. */
  warnings?: string[];
}

/** `tools` are the agent tools in force on a machine (see src/core/agentTools.ts), `at` when chosen. */
export interface AgentToolsStatus {
  tools: string[];
  at?: number;
  /** Most hops a chain of agents may make, 0 for no limit; missing when never chosen (or an older daemon). */
  hopLimit?: number;
}

/**
 * `listen` is where the web app is meant to serve ("" or missing = off), `urls` where it answers while
 * running, `error` why it could not start, `at` when the setting behind it was chosen (the latest
 * choice wins), `devices` how many browsers are paired.
 */
export interface WebAppStatus {
  listen?: string;
  /** The public address as set (vineyard.webApp.publicAddresses). */
  public?: string;
  /** The mesh URL members are told while the app runs at that public address. */
  mesh?: string;
  urls?: string[];
  error?: string;
  at?: number;
  devices?: number;
}

export interface FleetEntry {
  snapshot: Snapshot;
  online: boolean;
  via: 'self' | 'direct' | 'cache' | string;
  lastSeen: number;
  receivedAt: number;
}

export interface PeerStatus {
  machineId: string;
  addr: string;
  connected: boolean;
  /** "direct", "relay:<machine id>" when another member relays the link, "ssh:<route>" or "public:<host>". */
  via?: string;
  /** Why the last dial failed; while relayed, why the direct path did not work. */
  lastError?: string;
  lastSeen?: number;
}

export interface FleetSummary {
  machinesOnline: number;
  machinesTotal: number;
  agentsLive: number;
  attention: number;
  busy: number;
  /** Idle but for a background command still running. */
  background: number;
  idle: number;
}
