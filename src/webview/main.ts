/**
 * Chat webview: renders a Claude Code transcript as a conversation with a railway margin, streams new
 * entries, and hosts the composer plus permission / question cards. Talks to chatPanel.ts via postMessage.
 */

import { md } from './sanitize.ts';
import type { BackgroundTask, CommandInfo, ModelInfo, Subagent, Usage } from '../core/model.ts';
import { createComposerBar, type AttachmentChip, type BarDeps, type BarStats } from './composer.ts';
import { thumbnails, wireFileInputs } from './files.ts';
import { cacheTtlMs, contextFor, contextGauge, type CacheUsage } from '../core/composer.ts';
import { acceptEditsSuggestions, planText, PLAN_REJECTED } from '../core/plan.ts';
import { isDelegating, shownState, shownStateLabel } from '../core/subagents.ts';
import { isNarration } from '../core/thinking.ts';
import { peerPrompt, unwrapCrossSession } from '../core/crossSession.ts';
import { commandLine, parseCommandText, settingCommand, type CommandText } from '../core/localCommand.ts';
import { compactSummary, interruption, parseTaskNotifications, subagentReport, taskOutcome, tookText, type TaskNotification } from '../core/notices.ts';
import { parseVineyardMessage, replyStatus, vineyardTool, type VineyardMessage } from '../core/vineyardMessage.ts';

declare function acquireVsCodeApi(): { postMessage(m: unknown): void };
const vscode = acquireVsCodeApi();
/**
 * Set by a host other than VS Code (the mobile web app, src/web/frame.ts) before this script runs:
 * whether Return sends, and menu actions it cannot perform.
 */
const HOST: { enterSends?: boolean; hideActions?: string[]; touch?: boolean } = (globalThis as { vineyardHost?: typeof HOST }).vineyardHost ?? {};

type Entry = Record<string, any>;
interface Pending {
  requestId: string;
  toolName: string;
  displayName?: string;
  input?: any;
  suggestions?: any[];
  requiresUserInteraction?: boolean;
  description?: string;
  /** 'elicitation' for an MCP server's question (see elicitationCard); missing for a permission prompt. */
  kind?: string;
  elicitation?: { serverName?: string; displayName?: string; message?: string; mode?: string; url?: string; elicitationId?: string; requestedSchema?: any; title?: string; description?: string };
}
interface Agent {
  id: string;
  sessionId: string;
  alive: boolean;
  name?: string;
  title?: string;
  /** "subagent" for an Agent-tool thread viewed on its own: read-only, driven by its parent. */
  kind?: string;
  state: string;
  stateDetail?: string;
  apiError?: string;
  model?: string;
  effort?: string;
  permissionMode?: string;
  contextTokens?: number;
  contextWindow?: number;
  workspacePath: string;
  lastActivityAt?: number;
  startedAt?: number;
  gitBranch?: string;
  version?: string;
  pendingTools: { id: string; name: string; summary?: string }[];
  subagents?: Subagent[];
  tasks?: BackgroundTask[];
  managed?: { exited: boolean; compacting?: boolean; pending?: Pending; pendingMore?: number; turns: number; costUsd?: number; lastError?: string; permissionMode?: string; bypassAvailable?: boolean; model?: string; effort?: string; models?: ModelInfo[]; commands?: CommandInfo[]; account?: string; accountOrg?: string; accountPlan?: string; usage?: Usage; foreground?: { toolUseId: string }[] };
}
interface MachineInfo {
  id: string;
  name: string;
  online: boolean;
  usage?: Usage;
}

const STATE_LABEL: Record<string, string> = {
  question: 'Asking you a question',
  permission: 'Waiting for permission',
  working: 'Working',
  thinking: 'Thinking',
  tool: 'Running a tool',
  shell: 'In a shell',
  idle: 'Idle',
  done: 'Finished',
  exited: 'Exited',
  unknown: 'Unknown',
};
const STATE_ICON: Record<string, string> = {
  question: 'question',
  permission: 'shield',
  working: 'loading codicon-modifier-spin',
  thinking: 'lightbulb',
  tool: 'tools',
  shell: 'terminal',
  background: 'server-process',
  idle: 'circle-large-filled',
  done: 'pass',
  exited: 'circle-slash',
  unknown: 'circle-outline',
};
const BUSY = new Set(['working', 'thinking', 'tool']);

// ---- state ----------------------------------------------------------------------------------------

let agent: Agent | undefined;
let machine: MachineInfo | undefined;
const seen = new Set<string>();
const toolRows = new Map<string, HTMLElement>(); // tool_use_id → details row
const backgrounding = new Set<string>(); // tool_use ids asked to move to the background, not yet moved
const toolNames = new Map<string, string>();
let currentTurn: HTMLElement | undefined;
/** Every transcript entry shown, oldest first: drawn again whole when an older page arrives. */
let log: Entry[] = [];
/** The transcript goes back further than `log`; the next page is asked for near the top. */
let hasOlder = false;
let olderAskedAt: number | undefined;
/** The entry being drawn: its rows are stamped with it, so a redraw can find them again. */
let stampKey: string | undefined;
let stampSeq = 0;
/** Messages sent from here that the transcript has not shown the agent reading yet. */
const echoes: HTMLElement[] = [];
let pinned = true;
let sending = false;
/** Set when the composer button asked for an interrupt; while the turn is still running it offers Stop instead. */
let interruptAt: number | undefined;
/**
 * When the session first looked blocked on a prompt we have no card for. Claude Code is waiting on
 * an answer (its registry says "waiting"), Vineyard holds no request to show, so nothing here can
 * answer it and the turn never moves: an interrupt is the only way out. A few seconds' grace keeps
 * the ordinary moment between a question appearing in the transcript and its request reaching us
 * from looking like a hang.
 */
let blockedSince: number | undefined;
let blockedTimer: number | undefined;
const BLOCKED_GRACE_MS = 8000;
let tickerTimer: number | undefined;

// Stats derived from the transcript (for the info strip).
const stats = {
  input: 0,
  cacheRead: 0,
  cacheCreate: 0,
  output: 0,
  lastCacheRead: 0,
  lastCacheCreate: 0,
  lastInput: 0,
  calls: 0,
  toolCalls: 0,
  turns: 0,
  subagents: new Map<string, { name: string; desc: string; done: boolean; error: boolean; at: string }>(),
  // Prompt-cache clock (core/composer.ts cacheClock): the last main-thread call's usage, when its
  // request went out and its response landed, the lifetime it bought, and any compaction since.
  cacheUsage: undefined as CacheUsage | undefined,
  cacheRequestAt: undefined as number | undefined,
  cacheRespondedAt: undefined as number | undefined,
  cacheTtlMs: undefined as number | undefined,
  compactedAt: undefined as number | undefined,
};

// ---- skeleton -------------------------------------------------------------------------------------

const app = document.getElementById('app')!;
app.innerHTML = `
<header class="hdr">
  <div class="hdr-main">
    <span class="state-dot" id="stateIcon"></span>
    <div class="hdr-text">
      <div class="title" id="title" title="Click to rename this session" tabindex="0"></div>
      <input class="title-edit" id="titleEdit" hidden maxlength="120" />
      <div class="sub" id="sub"></div>
    </div>
  </div>
  <div class="hdr-actions">
    <button class="icon" id="btnHistory" title="Past sessions in this workspace: resume one under Vineyard's control"><i class="codicon codicon-history"></i></button>
    <button class="icon" id="btnInfo" title="Session info"><i class="codicon codicon-info"></i></button>
  </div>
</header>
<section class="info" id="info" hidden></section>
<div class="banner" id="banner" hidden></div>
<main id="log" class="log"><button id="older" class="older" hidden></button><div id="turns"></div><div id="ticker" class="ticker" hidden></div></main>
<button id="jump" class="jump" hidden><i class="codicon codicon-arrow-down"></i> New messages</button>
<section id="cards" class="cards"></section>
<footer class="composer">
  <div class="composer-box">
    <div class="subagent-note" id="subagentNote" hidden><i class="codicon codicon-hubot"></i><div><div class="subagent-note-title">Viewing a subagent</div><div class="subagent-note-sub">Read-only: it takes its instructions from its parent session, not from here.</div></div></div>
    <textarea id="input" rows="1" placeholder="Message this agent…"></textarea>
    <div class="composer-actions">
      <span class="hint" id="hint"></span>
      <button class="send" id="btnSend" title="Send (Enter)"><i class="codicon codicon-send"></i></button>
    </div>
  </div>
</footer>`;

const logEl = document.getElementById('log')!;
const turnsEl = document.getElementById('turns')!;
const olderEl = document.getElementById('older') as HTMLButtonElement;
const tickerEl = document.getElementById('ticker')!;
const infoEl = document.getElementById('info')!;
const cardsEl = document.getElementById('cards')!;
const input = document.getElementById('input') as HTMLTextAreaElement;
const btnSend = document.getElementById('btnSend') as HTMLButtonElement;
const jump = document.getElementById('jump') as HTMLButtonElement;
const banner = document.getElementById('banner')!;
// Toolbar under the message box, like the Claude Code pane: attach, "/" actions, context ring, cache
// clock, subagent count, model + effort, permission mode. composer.ts draws it; this file acts on it.
const barDeps: BarDeps = {
  hideActions: new Set(HOST.hideActions ?? []),
  touch: HOST.touch,
  configure,
  run: runAction,
  insert(text) {
    input.value = text;
    input.focus();
    input.setSelectionRange(text.length, text.length);
    autoGrow();
  },
};
const bar = createComposerBar(document.querySelector<HTMLElement>('.composer-actions')!, document.querySelector<HTMLElement>('.composer')!, barDeps);
let attachments: AttachmentChip[] = [];
function barStats(): BarStats {
  return {
    lastCacheRead: stats.lastCacheRead,
    lastCacheCreate: stats.lastCacheCreate,
    lastInput: stats.lastInput,
    calls: stats.calls,
    cache: { usage: stats.cacheUsage, requestAt: stats.cacheRequestAt, respondedAt: stats.cacheRespondedAt, compactedAt: stats.compactedAt, ttlMs: stats.cacheTtlMs },
    transcriptAgents: [...stats.subagents.values()],
  };
}
function configure(change: { model?: string; effort?: string; permissionMode?: string; transient?: boolean }) {
  bar.setBusy(true);
  vscode.postMessage({ type: 'configure', ...change });
}
/** Actions from the toolbar and the "/" menu (ids from core/composer.ts buildActions). */
function runAction(id: string, arg?: string) {
  switch (id) {
    case 'attach':
      vscode.postMessage({ type: 'attach' });
      break;
    case 'removeAttachment':
      vscode.postMessage({ type: 'removeAttachment', id: arg });
      break;
    case 'openSubagent':
      vscode.postMessage({ type: 'openSubagent', agentId: arg });
      break;
    case 'stopTask':
      if (arg) vscode.postMessage({ type: 'stopTask', taskId: arg });
      break;
    case 'compact':
      vscode.postMessage({ type: 'slash', text: '/compact' });
      break;
    case 'clear':
      vscode.postMessage({ type: 'slash', text: '/clear', confirm: `Clear the conversation of ${agent?.title || agent?.name || 'this session'}? Its history is dropped from the context; the transcript on disk stays.` });
      break;
    case 'slash':
      if (arg) vscode.postMessage({ type: 'slash', text: arg });
      break;
    case 'reload':
      resetLog();
      vscode.postMessage({ type: 'reload' });
      break;
    case 'info':
      infoEl.hidden = !infoEl.hidden;
      renderInfo();
      break;
    case 'rename':
      beginRename();
      break;
    case 'interrupt':
      interrupt();
      break;
    case 'stop':
    case 'login':
    case 'openWorkspace':
    case 'takeOver':
    case 'openTerminal':
      vscode.postMessage({ type: id });
      break;
    default:
      // settings, help, report, copySessionId, resumeTerminal, rawTranscript: the extension does these.
      vscode.postMessage({ type: 'action', id });
  }
}

// Click the title to rename the session, like the Claude Code pane.
const titleEl = document.getElementById('title')!;
const titleEdit = document.getElementById('titleEdit') as HTMLInputElement;
function beginRename() {
  if (!agent || !machine?.online || agent.kind === 'subagent') return;
  titleEdit.value = agent.title || agent.name || '';
  titleEl.hidden = true;
  titleEdit.hidden = false;
  titleEdit.focus();
  titleEdit.select();
}
function endRename(commit: boolean) {
  const value = titleEdit.value.trim();
  titleEdit.hidden = true;
  titleEl.hidden = false;
  if (commit && value && value !== (agent?.title || agent?.name || '')) {
    titleEl.textContent = value;
    vscode.postMessage({ type: 'rename', title: value });
  }
}
titleEl.onclick = beginRename;
titleEl.onkeydown = (e) => {
  if (e.key === 'Enter') beginRename();
};
titleEdit.onkeydown = (e) => {
  if (e.key === 'Enter') endRename(true);
  else if (e.key === 'Escape') endRename(false);
};
titleEdit.onblur = () => endRename(true);
// The clock, like the Claude Code pane's: the workspace's past sessions, newest first, to resume one.
// Only on a session with nothing said yet; once a message is sent it goes, as in Claude Code.
const btnHistory = document.getElementById('btnHistory')!;
btnHistory.onclick = () => vscode.postMessage({ type: 'action', id: 'history' });
function syncHistoryButton() {
  btnHistory.hidden = agent?.kind === 'subagent' || stats.turns > 0 || echoes.length > 0;
}
document.getElementById('btnInfo')!.onclick = () => {
  infoEl.hidden = !infoEl.hidden;
  renderInfo();
};
// One button, like the Claude Code pane's: Send when the session can take a message, Pause (interrupt
// the turn) while a managed session is mid-turn, and Stop (end the session, asks first) once an
// interrupt was asked for and the turn is still running. Anything typed or attached turns it back to
// Send, since a busy session reads the message between tool calls; on a phone, where Return makes a
// new line, the button is the only way to send one. Enter always sends.
type ButtonMode = 'send' | 'sending' | 'pause' | 'stop';
const BUTTON: Record<ButtonMode, { icon: string; title: string }> = {
  send: { icon: 'send', title: 'Send (Enter)' },
  sending: { icon: 'loading codicon-modifier-spin', title: 'Sending…' },
  pause: { icon: 'debug-pause', title: 'Interrupt the current turn (like pressing Escape in the session)\nEnter still sends your message; it is read between tool calls' },
  stop: { icon: 'debug-stop', title: 'Still running after the interrupt\nClick to stop the session (asks first)' },
};
/**
 * The session is waiting for an answer no card here can give: a managed session in a waiting state
 * with no pending request of ours. It happens when a request never reached us or was answered
 * against a turn that has moved on; the agent behind it stays blocked until the turn is interrupted.
 */
function blockedWithNoCard(): boolean {
  if (!agent || !machine?.online || !agent.alive) return false;
  if (!agent.managed || agent.managed.exited || agent.managed.pending) return false;
  return agent.state === 'permission' || agent.state === 'question';
}

/** As above, and long enough that it is not just the moment before the request reaches us. */
function blockedLongEnough(): boolean {
  return blockedSince !== undefined && Date.now() - blockedSince >= BLOCKED_GRACE_MS;
}

/** Starts, keeps or clears the blocked clock, and re-renders once the grace period is up. */
function trackBlocked(): void {
  if (blockedTimer) {
    clearTimeout(blockedTimer);
    blockedTimer = undefined;
  }
  if (!blockedWithNoCard()) {
    blockedSince = undefined;
    return;
  }
  blockedSince ??= Date.now();
  if (!blockedLongEnough()) {
    blockedTimer = setTimeout(() => {
      renderButton();
      renderCards();
    }, BLOCKED_GRACE_MS - (Date.now() - blockedSince)) as unknown as number;
  }
}

function buttonMode(): ButtonMode {
  if (sending) return 'sending';
  if (!agent || !machine) return 'send';
  const managedLive = !!agent.managed && !agent.managed.exited && machine.online && agent.alive;
  if (managedLive && (BUSY.has(agent.state) || blockedLongEnough()) && !hasDraft()) return interruptAt ? 'stop' : 'pause';
  return 'send';
}
function hasDraft(): boolean {
  return !!input.value.trim() || attachments.length > 0;
}
function renderButton() {
  const mode = buttonMode();
  const canSend = !!machine?.online && !!agent?.alive && agent.kind !== 'subagent';
  btnSend.className = `send ${mode}`;
  btnSend.dataset.mode = mode;
  btnSend.innerHTML = `<i class="codicon codicon-${BUTTON[mode].icon}"></i>`;
  const stuck = mode === 'pause' && !BUSY.has(agent?.state ?? '');
  btnSend.title = stuck
    ? 'Waiting on a prompt that never reached Vineyard\nClick to interrupt the turn; a message sent now is only read once it moves'
    : canSend || mode !== 'send'
      ? BUTTON[mode].title
      : 'This session cannot take messages';
  btnSend.setAttribute('aria-label', btnSend.title.split('\n')[0]!);
  btnSend.disabled = mode === 'sending' || (mode === 'send' && !canSend);
}
function interrupt() {
  interruptAt = Date.now();
  vscode.postMessage({ type: 'interrupt' });
  renderButton();
}
btnSend.onclick = () => {
  switch (btnSend.dataset.mode as ButtonMode) {
    case 'pause':
      interrupt();
      break;
    case 'stop':
      vscode.postMessage({ type: 'stop' });
      break;
    case 'send':
      send();
      break;
  }
};
jump.onclick = () => {
  pinned = true;
  scrollToBottom();
};
input.addEventListener('keydown', (e) => {
  if (bar.isOpen() && bar.onKey(e)) return; // the "/" menu or a picker took the key
  if (e.key === 'Enter' && !e.shiftKey && HOST.enterSends !== false) {
    e.preventDefault();
    send();
  }
});
input.addEventListener('input', () => {
  autoGrow();
  bar.onInput(input.value); // "/" at the start opens the actions menu and filters it as you type
  renderButton(); // a draft turns Pause back into Send
});
// Screenshots and files pasted into the box or dropped on the composer queue as attachments.
wireFileInputs(input, document.querySelector<HTMLElement>('.composer-box')!, () => !input.disabled, (m) => vscode.postMessage(m), (text) => showBanner(text, 'error'));
logEl.addEventListener('scroll', () => {
  pinned = logEl.scrollHeight - logEl.scrollTop - logEl.clientHeight < 40;
  if (pinned) jump.hidden = true;
  maybeLoadOlder();
});
olderEl.onclick = () => askOlder();

/** Near the top (or when the log does not fill the view): fetch the page before what is shown. */
function maybeLoadOlder() {
  if (hasOlder && logEl.scrollTop < 400) askOlder();
}

function askOlder() {
  // One page at a time; asked again only if the host never answered (it was reloading, say).
  if (!hasOlder || (olderAskedAt && Date.now() - olderAskedAt < 15_000)) return;
  olderAskedAt = Date.now();
  syncOlder();
  vscode.postMessage({ type: 'older' });
}

function syncOlder() {
  olderEl.hidden = !hasOlder;
  olderEl.textContent = olderAskedAt ? 'Loading earlier messages…' : 'Load earlier messages';
}

/** Draw an entry and keep it in `log`. */
function show(e: Entry) {
  log.push(e);
  stampKey = typeof e.uuid === 'string' ? e.uuid : undefined;
  stampSeq = 0;
  try {
    renderEntry(e);
  } finally {
    stampKey = undefined;
  }
}

/**
 * Put an older page before everything shown. The whole log is drawn again in order, so turns, tool
 * results and the stats join up across the seam; what was open stays open, and the row at the top of
 * the view stays where it was.
 */
function prependOlder(entries: Entry[], more: boolean) {
  olderAskedAt = undefined;
  if (entries.length) {
    const viewTop = logEl.getBoundingClientRect().top;
    const fromBottom = logEl.scrollHeight - logEl.scrollTop;
    // Rows in view, top first: a lone tool result there joins its call's row once that call arrives.
    const anchors: { key: string; offset: number }[] = [];
    const open = new Map<string, number[]>();
    for (const row of turnsEl.querySelectorAll<HTMLElement>('[data-k]')) {
      const r = row.getBoundingClientRect();
      if (anchors.length < 8 && row.classList.contains('ev') && r.bottom > viewTop) anchors.push({ key: row.dataset.k!, offset: r.top - viewTop });
      const idx = [...row.querySelectorAll('details')].flatMap((d, i) => (d.open ? [i] : []));
      if (row.classList.contains('expanded')) idx.push(-1);
      if (idx.length) open.set(row.dataset.k!, idx);
    }
    const all = [...entries, ...log];
    const held = echoes.splice(0); // unread echoes wait at the foot, whatever older prompts say
    resetLog();
    echoes.push(...held);
    for (const e of all) show(e);
    keepEchoesLast();
    const find = (k: string) => turnsEl.querySelector<HTMLElement>(`[data-k="${CSS.escape(k)}"]`);
    for (const [k, idx] of open) {
      const row = find(k);
      if (!row) continue;
      const ds = row.querySelectorAll('details');
      for (const i of idx) {
        if (i < 0) {
          row.classList.add('expanded');
          row.querySelector('.vy-head')?.setAttribute('aria-expanded', 'true');
        }
        else if (ds[i]) ds[i]!.open = true;
      }
    }
    hasOlder = more; // before measuring: the button above the log moves everything below it
    syncOlder();
    const anchor = anchors.find((a) => find(a.key));
    if (pinned) scrollToBottom();
    else if (anchor) logEl.scrollTop += find(anchor.key)!.getBoundingClientRect().top - logEl.getBoundingClientRect().top - anchor.offset;
    else logEl.scrollTop = logEl.scrollHeight - fromBottom;
    if (!infoEl.hidden) renderInfo();
    bar.render(agent, machine, barStats());
  }
  hasOlder = more;
  syncOlder();
  maybeLoadOlder();
}

function resetLog() {
  seen.clear();
  toolRows.clear();
  toolNames.clear();
  lastCommand = undefined;
  commandCaveat = false;
  reportNotes.clear();
  turnsEl.innerHTML = '';
  currentTurn = undefined;
  Object.assign(stats, { input: 0, cacheRead: 0, cacheCreate: 0, output: 0, lastCacheRead: 0, lastCacheCreate: 0, lastInput: 0, calls: 0, toolCalls: 0, turns: 0, cacheUsage: undefined, cacheRequestAt: undefined, cacheRespondedAt: undefined, cacheTtlMs: undefined, compactedAt: undefined });
  stats.subagents.clear();
  log = [];
  hasOlder = false;
  olderAskedAt = undefined;
  syncOlder();
  syncHistoryButton();
}

function autoGrow() {
  input.style.height = 'auto';
  input.style.height = Math.min(input.scrollHeight, 200) + 'px';
}

function send() {
  const text = input.value.trim();
  if ((!text && !attachments.length) || sending) return;
  bar.close();
  vscode.postMessage({ type: 'send', text });
  appendLocalEcho(text, attachments);
  input.value = '';
  autoGrow();
  bar.onInput(''); // a cleared box ends any "/" menu dismissal
  renderButton();
}

function scrollToBottom() {
  logEl.scrollTop = logEl.scrollHeight;
  jump.hidden = true;
}

function afterAppend() {
  if (pinned) scrollToBottom();
  else jump.hidden = false;
}

// ---- helpers --------------------------------------------------------------------------------------

function el<K extends keyof HTMLElementTagNameMap>(tag: K, cls?: string, text?: string): HTMLElementTagNameMap[K] {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  return e;
}

function fmtTime(ts: unknown): string {
  if (typeof ts !== 'string') return '';
  const d = new Date(ts);
  return isNaN(d.getTime()) ? '' : d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
}

/** A transcript timestamp as epoch ms, or nothing when it is missing or unreadable. */
function epoch(ts: unknown): number | undefined {
  if (typeof ts !== 'string') return undefined;
  const t = Date.parse(ts);
  return isNaN(t) ? undefined : t;
}

function fmtTokens(n: number): string {
  if (n >= 1_000_000) return (n / 1_000_000).toFixed(2) + 'M';
  if (n >= 1_000) return Math.round(n / 1_000) + 'k';
  return String(n);
}

function fmtDuration(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  return m < 60 ? `${m}m ${s % 60}s` : `${Math.floor(m / 60)}h ${m % 60}m`;
}

function shortModel(m?: string): string {
  if (!m) return '';
  const s = m.replace(/^claude-/, '').replace(/-\d{8}$/, '').replace(/\[.*\]$/, '');
  const parts = s.split('-');
  const fam = parts[0] ?? s;
  const ver = parts.slice(1).filter((p) => /^\d+$/.test(p)).join('.');
  return fam.charAt(0).toUpperCase() + fam.slice(1) + (ver ? ' ' + ver : '');
}

/** Vineyard's own tools (daemon/internal/agenttools/tools.go), as a person would name them. */
const VINEYARD_TOOL_NAME: Record<string, string> = {
  message_agent: 'Message agent',
  start_agent: 'Start agent',
  await_agent: 'Wait for agent',
  send_file: 'Send file',
  fetch_transcript: 'Fetch transcript',
  list_machines: 'List machines',
  list_workspaces: 'List workspaces',
  list_sessions: 'List sessions',
  find_machines: 'Find machines',
};
const VINEYARD_TOOL_ICON: Record<string, string> = { message_agent: 'mail', start_agent: 'rocket', await_agent: 'watch', send_file: 'file-symlink-file', fetch_transcript: 'cloud-download' };

function summarizeInput(name: string, input: any): string {
  if (!input || typeof input !== 'object') return '';
  const first = (...k: string[]) => {
    for (const x of k) if (typeof input[x] === 'string' && input[x].trim()) return String(input[x]).trim();
    return '';
  };
  let s = '';
  if (vineyardTool(name)) {
    const where = first('machine');
    const what = first('message', 'prompt', 'path', 'workspace', 'session_id') || (Array.isArray(input.capabilities) ? input.capabilities.join(', ') : '');
    s = [where && `→ ${where}`, what].filter(Boolean).join('  ');
    return s.replace(/[*`]+/g, '').replace(/\s+/g, ' ').slice(0, 160);
  }
  switch (name) {
    case 'Bash':
      s = first('description', 'command');
      break;
    case 'Read':
    case 'Write':
    case 'Edit':
    case 'NotebookEdit':
      s = first('file_path', 'notebook_path');
      break;
    case 'Grep':
    case 'Glob':
      s = first('pattern');
      break;
    case 'Agent':
    case 'Task':
      s = first('description', 'prompt');
      break;
    case 'AskUserQuestion':
      s = input.questions?.[0]?.question ?? '';
      break;
    default:
      s = first('description', 'command', 'file_path', 'path', 'pattern', 'query', 'url', 'prompt');
  }
  s = s.replace(/\s+/g, ' ');
  return s.length > 140 ? s.slice(0, 137) + '…' : s;
}

const TOOL_ICON: Record<string, string> = {
  Bash: 'terminal',
  Read: 'go-to-file',
  Write: 'new-file',
  Edit: 'edit',
  NotebookEdit: 'notebook',
  Grep: 'search',
  Glob: 'search',
  Agent: 'hubot',
  Task: 'hubot',
  WebFetch: 'globe',
  WebSearch: 'globe',
  AskUserQuestion: 'question',
  ExitPlanMode: 'checklist',
  SendMessage: 'mail',
  Skill: 'extensions',
};
function iconFor(tool: string): HTMLElement {
  const vy = vineyardTool(tool);
  return el('i', `codicon codicon-${vy ? (VINEYARD_TOOL_ICON[vy] ?? 'server-environment') : (TOOL_ICON[tool] ?? 'symbol-method')}`);
}

/** Every event sits on the railway: a row with a coloured marker in the left margin. */
function rail(kind: string, node: HTMLElement, time?: string): HTMLElement {
  const row = el('div', `ev ev-${kind}`);
  if (stampKey) row.dataset.k = `${stampKey}:${stampSeq++}`;
  const marker = el('span', 'marker');
  if (time) marker.title = time;
  row.appendChild(marker);
  row.appendChild(node);
  return row;
}

function turnFor(): HTMLElement {
  if (!currentTurn) {
    currentTurn = el('section', 'turn');
    turnsEl.appendChild(currentTurn);
  }
  return currentTurn;
}

// ---- transcript rendering -------------------------------------------------------------------------

/** A message the agent has not read yet: a turn prompt's bubble, on the rail at the foot of the log. */
function userRow(text: string, meta: string, cross = false, images: string[] = []): HTMLElement {
  const bubble = el('div', 'bubble' + (cross ? ' cross' : ''));
  if (text) bubble.appendChild(md(text, true));
  if (images.length) bubble.appendChild(promptImages(images));
  const row = rail('user', bubble);
  row.appendChild(el('div', 'meta', meta));
  return row;
}

/**
 * Show what was just sent straight away, dimmed until the transcript shows the agent reading it: a
 * busy agent only reads messages between tool calls or at the end of its turn, which can be minutes
 * later. It stays at the foot of the log until then.
 */
function appendLocalEcho(text: string, files: AttachmentChip[] = []) {
  const images = files.flatMap((f) => (f.thumb ? [f.thumb] : []));
  const others = files.length - images.length;
  // An idle managed session reads it at once; anything else (mid-turn, asking, observed) may take a while.
  const waiting = !agent?.managed || agent.managed.exited || !['idle', 'done'].includes(agent.state);
  const row = userRow(text || (others ? `(${others} file${others === 1 ? '' : 's'})` : ''), waiting ? 'waiting · the agent reads it between tool calls or when idle' : 'sent', false, images);
  row.classList.add('echo');
  row.dataset.echo = text.replace(/\s+/g, ' ').trim();
  echoes.push(row);
  turnFor().appendChild(row);
  syncHistoryButton();
  afterAppend();
}

/** Drop echoes the transcript has now caught up with (or all of them when asked). An echo of files
 * alone has no text to match: the next prompt in the transcript takes it. */
function clearEchoes(matching?: string) {
  const norm = matching?.replace(/\s+/g, ' ').trim();
  for (let i = echoes.length - 1; i >= 0; i--) {
    const e = echoes[i]!;
    if (norm === undefined || !e.dataset.echo || norm.includes(e.dataset.echo)) {
      e.remove();
      echoes.splice(i, 1);
    }
  }
}

/** Unread echoes follow whatever the agent does meanwhile, and outlive a reload of the log. */
function keepEchoesLast() {
  for (const e of echoes) turnFor().appendChild(e);
}

/** Images sent with a prompt, as thumbnails; a click opens one full size. */
function promptImages(srcs: string[]): HTMLElement {
  const row = el('div', 'prompt-images');
  for (const src of srcs) {
    const img = el('img', 'prompt-image');
    img.src = src;
    img.alt = 'Attached image';
    img.onclick = (ev) => {
      ev.stopPropagation(); // not the sticky prompt's expand toggle
      img.classList.toggle('full');
    };
    row.appendChild(img);
  }
  return row;
}

/** What the host knows of a session another agent's block names: asked for once, by session id. */
interface SessionInfo {
  /** The fleet's id for it, to open its chat; missing when the fleet no longer lists it. */
  id?: string;
  title?: string;
  machine?: string;
}
const sessionInfos = new Map<string, SessionInfo>();
const askedSessions = new Set<string>();

/** Fill every mention of a session with its title, and let it be opened, once the host has answered. */
function fillSession(mention: HTMLElement) {
  const info = sessionInfos.get(mention.dataset.session ?? '');
  if (!info?.id) return;
  if (info.title) mention.textContent = info.title;
  const id = info.id;
  mention.classList.add('link');
  mention.setAttribute('role', 'link');
  mention.tabIndex = 0;
  mention.title = `Open this session${info.machine ? ` on ${info.machine}` : ''}`;
  const open = (ev: Event) => {
    ev.stopPropagation(); // not the block's expand toggle
    ev.preventDefault();
    vscode.postMessage({ type: 'openSession', id });
  };
  mention.onclick = open;
  mention.onkeydown = (ev) => {
    if (ev.key === 'Enter') open(ev);
  };
}

function sessionMention(session: string): HTMLElement {
  const m = el('span', 'vy-session', `session ${session.slice(0, 8)}`);
  m.dataset.session = session;
  m.title = session;
  if (sessionInfos.has(session)) fillSession(m);
  else if (!askedSessions.has(session)) {
    askedSessions.add(session);
    vscode.postMessage({ type: 'findSession', session });
  }
  return m;
}

function vyFact(label: string, value: string | HTMLElement): HTMLElement {
  const row = el('div', 'vy-fact');
  row.appendChild(el('span', 'vy-label', label));
  if (typeof value === 'string') row.appendChild(el('span', 'vy-value', value));
  else row.appendChild(value);
  return row;
}

/**
 * A prompt Vineyard put into the session: another agent's message, a reply, or a restart notice. A
 * coloured block headed by where it came from, showing the first lines until it is opened.
 */
function vineyardBlock(m: VineyardMessage, sticky: HTMLElement, icon?: string): HTMLElement {
  const reply = m.kind === 'reply' ? replyStatus(m.status) : undefined;
  const block = el('div', `vy vy-${m.kind}${reply ? ` vy-${reply.tone}` : ''}`);
  const head = el('div', 'vy-head');
  head.setAttribute('role', 'button');
  head.tabIndex = 0;
  head.appendChild(el('i', `codicon codicon-${icon ? icon : m.kind === 'message' ? 'mail' : m.kind === 'reply' ? 'reply' : 'debug-restart'}`));
  const title = el('span', 'vy-title');
  if (m.kind === 'notice') title.textContent = m.title;
  else {
    title.append(m.kind === 'message' ? 'Message from ' : 'Reply from ', el('b', undefined, m.machine || 'another agent'));
  }
  head.appendChild(title);
  const session = m.kind === 'notice' ? undefined : m.session;
  if (session) head.appendChild(sessionMention(session));
  else if (m.kind === 'notice' && m.reason) head.appendChild(el('span', 'vy-session', m.reason));
  if (reply) head.appendChild(el('span', 'vy-status', reply.label));
  head.appendChild(el('i', 'codicon codicon-chevron-down vy-chevron'));
  block.appendChild(head);

  const text = m.body || (m.kind === 'reply' ? (m.detail ?? '') : '');
  if (text) {
    const body = el('div', 'vy-body');
    body.appendChild(md(text, true));
    block.appendChild(body);
  }
  const facts = el('div', 'vy-facts');
  if (m.kind === 'reply') {
    if (m.detail && m.body) facts.appendChild(vyFact('Stopped on', m.detail));
    for (const n of m.notes) facts.appendChild(vyFact('Note', n));
  }
  if (m.kind !== 'notice') {
    facts.appendChild(vyFact('Sent by', `an agent on ${m.machine || 'another machine'}, not you`));
    if (session) {
      facts.appendChild(vyFact('Session', sessionMention(session))); // its title in full, which the head may cut
      facts.appendChild(vyFact('Session id', session));
    }
    if (m.kind === 'message' && m.hops > 1) facts.appendChild(vyFact('Chain', `agent message ${m.hops} since a person last prompted`));
  }
  if (facts.childElementCount) block.appendChild(facts);

  const toggle = (open = !sticky.classList.contains('expanded')) => {
    sticky.classList.toggle('expanded', open);
    head.setAttribute('aria-expanded', String(open));
  };
  head.setAttribute('aria-expanded', 'false');
  head.onclick = () => toggle();
  head.onkeydown = (ev) => {
    if (ev.target !== head || (ev.key !== 'Enter' && ev.key !== ' ')) return;
    ev.preventDefault();
    toggle();
  };
  // Closed, the whole block opens it; open, its text can be selected and its links used.
  block.onclick = (ev) => {
    if (!head.contains(ev.target as Node) && !sticky.classList.contains('expanded')) toggle(true);
  };
  return block;
}

/** The last command drawn, whose output comes on the transcript's next line; the caveat before one Claude Code ran itself. */
let lastCommand: HTMLElement | undefined;
let commandCaveat = false;

/**
 * The lines of a slash command. One Claude Code ran itself (/model, /effort) is a note on the rail,
 * not a prompt: nobody has to answer it. A skill or custom command starts work, so it opens a turn.
 * Returns whatever the text held beside the command, for the caller to show as the prompt it is.
 */
function renderCommand(c: CommandText, time: string): string {
  if (c.caveat) commandCaveat = true;
  if (c.name) {
    const line = commandLine(c);
    const setting = settingCommand(c.name);
    if (setting || commandCaveat || c.output !== undefined) {
      clearEchoes(line);
      const note = el('div', `cmd${setting ? ' cmd-setting' : ''}`);
      note.appendChild(el('i', `codicon codicon-${setting?.icon ?? 'terminal'}`));
      const text = el('span', 'cmd-text');
      if (setting) {
        text.append(`${setting.label} changed`);
        if (c.args) text.append(' to ', el('b', undefined, c.args));
      } else text.appendChild(el('code', undefined, line));
      note.appendChild(text);
      note.appendChild(el('span', 'cmd-time', time));
      note.title = line;
      if (setting) {
        note.dataset.setting = setting.label;
        note.dataset.args = c.args ?? '';
      }
      turnFor().appendChild(rail('command', note, time));
      lastCommand = note;
    } else {
      startTurn(line, time, false);
      lastCommand = undefined;
    }
    commandCaveat = false;
  }
  if (c.output && lastCommand) {
    if (c.failed) {
      lastCommand.classList.add('failed');
      const label = lastCommand.dataset.setting;
      if (label) lastCommand.querySelector('.cmd-text')!.textContent = `${label} not changed`;
    }
    // "Set model to `opus (claude-opus-5-6)`" under "Model changed to opus": only what it adds.
    const set = /^Set (?:model|effort(?: level)?) to `?([^`\n]+?)`?\.?$/i.exec(c.output)?.[1];
    if (set && lastCommand.dataset.setting) {
      const text = lastCommand.querySelector('.cmd-text')!;
      text.replaceChildren(`${lastCommand.dataset.setting} changed to `, el('b', undefined, set));
    } else {
      const out = el('div', 'cmd-output');
      out.appendChild(md(c.output, true));
      lastCommand.appendChild(out);
    }
    lastCommand = undefined;
  } else if (c.output) {
    turnFor().appendChild(rail('command', outputBlock(c.output, !!c.failed), time)); // its command is on an older page
  } else if (c.output === '') lastCommand = undefined; // it printed nothing
  return c.rest;
}

/** Subagent reports drawn whose "finished" notification, which names the agent, has yet to come. By task id. */
const reportNotes = new Map<string, HTMLElement>();
const TASK_ICON: Record<string, string> = { Agent: 'robot', 'Background agent': 'robot', 'Background command': 'terminal', Monitor: 'pulse' };

/** One slim line on the rail that opens to the details: a background task's news, or a subagent's report. */
function taskNote(time: string): HTMLElement {
  const note = el('details', 'task');
  note.appendChild(el('summary'));
  note.appendChild(el('div', 'task-body'));
  turnFor().appendChild(rail('task', note, time));
  return note;
}

function taskHead(note: HTMLElement, icon: string, time: string, title: string, aside?: string, outcome?: string) {
  const sum = note.querySelector('summary')!;
  sum.replaceChildren(el('i', `codicon codicon-${icon}`), el('span', 'task-title', title));
  if (aside) sum.appendChild(el('span', 'task-event', aside));
  if (outcome) sum.appendChild(el('span', 'vy-status', outcome));
  sum.appendChild(el('span', 'cmd-time', time));
}

function renderReport(taskId: string, text: string, time: string) {
  const note = taskNote(time);
  taskHead(note, 'robot', time, 'Report from a subagent');
  note.querySelector('.task-body')!.appendChild(md(text, true));
  if (taskId) reportNotes.set(taskId, note);
}

function renderNotification(n: TaskNotification, time: string) {
  // A subagent hands its report back first: the notification then only says whose it was.
  const note = reportNotes.get(n.taskId) ?? taskNote(time);
  reportNotes.delete(n.taskId);
  note.classList.add(`task-${n.tone}`);
  taskHead(note, TASK_ICON[n.subject ?? ''] ?? 'bell', time, n.name ?? n.what, n.event?.split('\n')[0], taskOutcome(n));
  const body = note.querySelector('.task-body')!;
  if (n.event) body.appendChild(outputBlock(n.event, false));
  if (n.result) body.appendChild(md(n.result, true));
  const facts = el('div', 'vy-facts');
  if (n.subject) facts.appendChild(vyFact('What', [n.subject, n.what].filter(Boolean).join(' ')));
  if (n.durationMs) facts.appendChild(vyFact('Took', tookText(n.durationMs) + (n.toolUses ? `, ${n.toolUses} tool calls` : '')));
  if (n.note) facts.appendChild(vyFact('Note', n.note));
  if (n.outputFile) facts.appendChild(vyFact('Output', n.outputFile));
  if (n.taskId) facts.appendChild(vyFact('Task id', n.taskId));
  body.appendChild(facts);
}

/** Text Claude Code wrote in the user's place, drawn as what it is; false when it is a prompt. */
function renderNotice(t: string, time: string): boolean {
  const news = parseTaskNotifications(t);
  if (news) {
    for (const n of news) renderNotification(n, time);
    return true;
  }
  const stopped = interruption(t);
  if (stopped) {
    const note = el('div', 'cmd stopped');
    note.append(el('i', 'codicon codicon-circle-slash'), el('span', 'cmd-text', stopped), el('span', 'cmd-time', time));
    turnFor().appendChild(rail('system', note, time));
    return true;
  }
  const summary = compactSummary(t);
  if (summary !== undefined) {
    startVineyard({ kind: 'notice', title: 'Conversation summary', reason: 'what the agent carries on from', body: summary }, time, 'archive');
    return true;
  }
  return false;
}

/** A turn opened by something other than a typed prompt, headed by a coloured block saying what. */
function startVineyard(m: VineyardMessage, time: string, icon?: string, note?: string) {
  const sticky = el('div', 'turn-prompt');
  if (stampKey) sticky.dataset.k = `${stampKey}:${stampSeq++}`;
  sticky.classList.add('vineyard', `from-${m.kind === 'reply' ? replyStatus(m.status).tone : m.kind}`);
  sticky.appendChild(el('span', 'marker'));
  sticky.appendChild(vineyardBlock(m, sticky, icon));
  sticky.appendChild(el('div', 'meta', [time, note].filter(Boolean).join(' · ')));
  openTurn(el('section', 'turn'), sticky);
}

function startTurn(promptText: string, time: string, cross: boolean, images: string[] = [], note?: string) {
  clearEchoes(promptText);
  const vineyard = parseVineyardMessage(promptText);
  if (vineyard) {
    startVineyard(vineyard, time, undefined, note);
    return;
  }
  const turn = el('section', 'turn');
  const sticky = el('div', 'turn-prompt');
  if (stampKey) sticky.dataset.k = `${stampKey}:${stampSeq++}`;
  const bubble = el('div', 'bubble' + (cross ? ' cross' : ''));
  if (promptText) bubble.appendChild(md(promptText, true));
  if (images.length) bubble.appendChild(promptImages(images));
  const marker = el('span', 'marker');
  sticky.appendChild(marker);
  sticky.appendChild(bubble);
  sticky.appendChild(el('div', 'meta', [cross && 'via message', time, note].filter(Boolean).join(' · ')));
  sticky.onclick = () => sticky.classList.toggle('expanded');
  openTurn(turn, sticky);
}

function openTurn(turn: HTMLElement, sticky: HTMLElement) {
  turn.appendChild(sticky);
  turnsEl.appendChild(turn);
  currentTurn = turn;
  stats.turns++;
  syncHistoryButton();
}

/** A paragraph Claude wrote, on the green rail: the same row for a text block and for narration. */
function assistantRow(text: string, side: boolean, time: string): HTMLElement {
  const body = el('div', 'assistant');
  body.appendChild(md(text));
  const row = rail(side ? 'side' : 'assistant', body, time);
  if (side) row.appendChild(el('span', 'side-tag', 'subagent'));
  return row;
}

function renderEntry(e: Entry) {
  const uuid = typeof e.uuid === 'string' ? e.uuid : undefined;
  if (uuid) {
    if (seen.has(uuid)) return;
    seen.add(uuid);
  }
  const type = e.type;
  const time = fmtTime(e.timestamp);
  // A subagent's own transcript is all sidechain; only mark side threads inside a parent's transcript.
  const side = e.isSidechain === true && agent?.kind !== 'subagent';

  if (type === 'system') {
    const sub = e.subtype ?? 'system';
    if (sub === 'compact_boundary') {
      turnFor().appendChild(rail('system', el('div', 'divider', `Conversation compacted · ${time}`), time));
      if (!side) stats.compactedAt = epoch(e.timestamp) ?? Date.now(); // the cache no longer covers the conversation
    } else if (sub === 'api_error' || e.level === 'error') {
      const msg = typeof e.content === 'string' ? e.content : e.error?.formatted ?? e.error?.message ?? 'error';
      turnFor().appendChild(rail('error', el('div', 'sys error', msg), time));
    }
    return;
  }
  if (type === 'attachment') {
    if (e.attachment?.type === 'queued_command' && !side) renderQueuedPrompt(e.attachment, time);
    return;
  }
  if (type !== 'user' && type !== 'assistant') return;

  const msg = e.message ?? {};
  if (type === 'assistant' && msg.usage) {
    const u = msg.usage;
    stats.calls++;
    stats.lastInput = u.input_tokens ?? 0;
    stats.lastCacheRead = u.cache_read_input_tokens ?? 0;
    stats.lastCacheCreate = u.cache_creation_input_tokens ?? 0;
    stats.input += stats.lastInput;
    stats.cacheRead += stats.lastCacheRead;
    stats.cacheCreate += stats.lastCacheCreate;
    stats.output += u.output_tokens ?? 0;
    if (!side && msg.model !== '<synthetic>') {
      // Main-thread calls restart the cache clock; a subagent's calls cache its own prefix, and a
      // synthetic line (an error stand-in with zero usage) was never a call.
      stats.cacheUsage = u;
      stats.cacheRespondedAt = epoch(e.timestamp);
      stats.cacheTtlMs = cacheTtlMs(u) ?? stats.cacheTtlMs;
    }
  } else if (type === 'user' && !side) {
    // The request behind the next response: the pane anchors the countdown at this moment.
    stats.cacheRequestAt = epoch(e.timestamp);
    if (e.isCompactSummary === true) stats.compactedAt = epoch(e.timestamp) ?? Date.now();
  }
  // A message sent through the cross-session inbox (Vineyard's own, to an observed session): Claude
  // Code 2.1.301 writes it as a meta prompt, which every other check here would skip.
  if (type === 'user' && e.isMeta === true && !side) {
    const text = typeof e.message?.content === 'string' ? e.message.content : (e.message?.content ?? []).map((b: any) => (b.type === 'text' ? b.text : '')).join('\n');
    const report = subagentReport(text, e.origin);
    if (report) {
      renderReport(report.taskId, report.text, time);
      return;
    }
    // A prompt the session set for itself (a cron job, a wakeup): meta, but it is why the agent starts working.
    if (e.wakeupSource && text.trim()) {
      startVineyard({ kind: 'notice', title: 'Scheduled prompt', reason: text.trim().split('\n')[0], body: text.trim() }, time, 'clock');
      return;
    }
  }
  const peer = type === 'user' && e.isMeta === true && !side ? peerPrompt(e) : undefined;
  if (peer) {
    startTurn(peer.text, time, true);
    return;
  }
  const blocks: any[] = Array.isArray(msg.content) ? msg.content : typeof msg.content === 'string' ? [{ type: 'text', text: msg.content }] : [];
  // Images the user sent (vineyard puts them ahead of the prompt's text): shown with the prompt, or
  // as a prompt of their own when there is no text.
  let images: string[] = [];
  if (type === 'user' && e.isMeta !== true && !side) {
    images = blocks.flatMap((b) => (b.type === 'image' && b.source?.type === 'base64' && /^image\/(png|jpeg|gif|webp)$/.test(b.source.media_type) ? [`data:${b.source.media_type};base64,${b.source.data}`] : []));
    if (images.length && !blocks.some((b) => b.type === 'text' && String(b.text ?? '').trim())) {
      startTurn('', time, false, images);
      images = [];
    }
  }

  for (const b of blocks) {
    switch (b.type) {
      case 'text': {
        const text = String(b.text ?? '');
        if (!text.trim()) break;
        if (type === 'user') {
          if (side) break;
          if (e.isMeta === true) {
            if (parseCommandText(text)?.caveat) commandCaveat = true;
            break;
          }
          let t = text.trim();
          const command = parseCommandText(t);
          if (command) {
            t = renderCommand(command, time);
            if (!t) break;
          }
          commandCaveat = false;
          if (renderNotice(t, time)) break;
          const cross = unwrapCrossSession(t);
          startTurn(cross ? cross.text : t, time, !!cross, images);
          images = [];
        } else {
          turnFor().appendChild(assistantRow(text, side, time));
        }
        break;
      }
      case 'thinking': {
        const t = String(b.thinking ?? '').trim();
        if (!t) break;
        if (isNarration(e)) {
          turnFor().appendChild(assistantRow(t, side, time));
          break;
        }
        const det = el('details', 'thinking');
        det.appendChild(el('summary', undefined, 'Thinking'));
        det.appendChild(md(t));
        turnFor().appendChild(rail(side ? 'side' : 'thinking', det, time));
        break;
      }
      case 'tool_use': {
        const name = String(b.name ?? 'tool');
        if (b.id) toolNames.set(b.id, name);
        stats.toolCalls++;
        if ((name === 'Agent' || name === 'Task') && b.id) {
          stats.subagents.set(b.id, { name: String(b.input?.subagent_type ?? b.input?.name ?? 'agent'), desc: String(b.input?.description ?? '').slice(0, 80), done: false, error: false, at: time });
        }
        const vyTool = vineyardTool(name);
        const det = el('details', `tool tool-${name}${vyTool ? ' vy-tool' : ''}`);
        const sum = el('summary');
        sum.appendChild(iconFor(name));
        sum.appendChild(el('span', 'tool-name', vyTool ? (VINEYARD_TOOL_NAME[vyTool] ?? `Vineyard: ${vyTool.replace(/_/g, ' ')}`) : name));
        const s = summarizeInput(name, b.input);
        if (s) sum.appendChild(el('span', 'tool-summary', s));
        sum.appendChild(el('span', 'tool-status running', ''));
        det.appendChild(sum);
        const body = el('div', 'tool-body');
        if (name === 'Bash' && typeof b.input?.command === 'string') {
          body.appendChild(ioBlock('IN', b.input.command, 'in'));
        } else if (vyTool && typeof (b.input?.message ?? b.input?.prompt) === 'string') {
          // What this agent sent another: the message as text, then where it went.
          const { message, prompt, ...rest } = b.input as Record<string, unknown>;
          const sent = el('div', 'vy-sent');
          sent.appendChild(md(String(message ?? prompt), true));
          body.appendChild(sent);
          const facts = el('div', 'vy-facts');
          for (const [k, v] of Object.entries(rest)) {
            const session = k === 'session_id' && typeof v === 'string';
            facts.appendChild(vyFact(session ? 'Session' : k.replace(/_/g, ' ').replace(/^./, (c) => c.toUpperCase()), session ? sessionMention(v) : typeof v === 'string' ? v : JSON.stringify(v)));
          }
          body.appendChild(facts);
        } else {
          const pre = el('pre', 'input');
          pre.textContent = JSON.stringify(b.input ?? {}, null, 2);
          body.appendChild(pre);
        }
        det.appendChild(body);
        if (b.id) toolRows.set(b.id, det);
        turnFor().appendChild(rail(side ? 'side' : 'tool', det, time));
        break;
      }
      case 'tool_result': {
        const id = String(b.tool_use_id ?? '');
        const row = toolRows.get(id);
        const raw = typeof b.content === 'string' ? b.content : Array.isArray(b.content) ? b.content.map((c: any) => c.text ?? '').join('\n') : '';
        const text = raw.trim();
        const sub = stats.subagents.get(id);
        if (sub) {
          sub.done = true;
          sub.error = !!b.is_error;
        }
        if (row) {
          if (b.is_error) row.parentElement?.classList.add('has-error');
          const status = row.querySelector('.tool-status');
          if (status) {
            status.className = 'tool-status ' + (b.is_error ? 'error' : 'done');
            status.innerHTML = b.is_error ? '<i class="codicon codicon-error"></i>' : '<i class="codicon codicon-check"></i>';
          }
          if (text) {
            const clipped = text.length > 6000 ? text.slice(0, 6000) + `\n… (${text.length - 6000} more chars)` : text;
            const isBash = row.classList.contains('tool-Bash');
            row.querySelector('.tool-body')!.appendChild(isBash ? ioBlock('OUT', clipped, b.is_error ? 'out error' : 'out') : outputBlock(clipped, !!b.is_error));
          }
        } else if (text && !side) {
          const det = el('details', 'tool');
          det.appendChild(el('summary', undefined, `${toolNames.get(id) ?? 'tool'} result`));
          det.appendChild(outputBlock(text.slice(0, 6000), !!b.is_error));
          turnFor().appendChild(rail('tool', det, time));
        }
        break;
      }
      default:
        break;
    }
  }
}

/**
 * A message sent while the agent was mid-turn. Claude records it as a queued_command attachment
 * rather than a prompt, at the point the agent reads it (after the tool results it was waiting on)
 * but stamped with when it was sent. What the agent does next answers it, so it opens a turn of its
 * own and pins like any prompt. Background task notifications and subagent reports travel the same way
 * and are drawn as notes.
 */
function renderQueuedPrompt(att: any, time: string) {
  if (att.commandMode && att.commandMode !== 'prompt' && att.commandMode !== 'task-notification') return;
  const blocks: any[] = Array.isArray(att.prompt) ? att.prompt : typeof att.prompt === 'string' ? [{ type: 'text', text: att.prompt }] : [];
  const t = blocks.map((b) => (b.type === 'text' ? String(b.text ?? '') : '')).join('\n').trim();
  const report = subagentReport(t, att.origin);
  if (report) {
    renderReport(report.taskId, report.text, time);
    return;
  }
  if (renderNotice(t, time) || /^<agent-message\b/.test(t)) return; // the rest of what a subagent sends is its progress
  const images = blocks.flatMap((b) => (b.type === 'image' && b.source?.type === 'base64' && /^image\/(png|jpeg|gif|webp)$/.test(b.source.media_type) ? [`data:${b.source.media_type};base64,${b.source.data}`] : []));
  if (!t && !images.length) return;
  const cross = unwrapCrossSession(t);
  startTurn(cross ? cross.text : t, time, !!cross, images, 'read mid-turn');
}

/**
 * "Run in background" under each running tool call the session could move there: Claude Code lists
 * it once it has registered the call as a foreground task (ManagedInfo.foreground). The link goes
 * when the call is moved, finishes, or the session stops being one Vineyard runs. refresh redraws
 * links that were left waiting on an answer.
 */
function syncRunInBackground(refresh = false) {
  const live = !!agent?.managed && !agent.managed.exited && agent.alive;
  const fg = new Set(live ? (agent!.managed!.foreground ?? []).map((f) => f.toolUseId) : []);
  for (const [id, row] of toolRows) {
    let link = row.nextElementSibling?.classList.contains('run-bg') ? (row.nextElementSibling as HTMLButtonElement) : undefined;
    const want = fg.has(id) && !!row.querySelector('.tool-status.running');
    if (!want) {
      link?.remove();
      backgrounding.delete(id);
      continue;
    }
    if (link && refresh) {
      link.remove();
      link = undefined;
    }
    if (link) continue;
    const btn = el('button', 'run-bg') as HTMLButtonElement;
    btn.type = 'button';
    const waiting = backgrounding.has(id);
    btn.disabled = waiting;
    btn.innerHTML = `<i class="codicon codicon-${waiting ? 'loading codicon-modifier-spin' : 'debug-step-out'}"></i>`;
    btn.appendChild(document.createTextNode(waiting ? ' Moving to the background…' : ' Run in background'));
    btn.title = 'Let the turn carry on while this keeps running; the agent is told when it finishes (Ctrl+B in Claude Code)';
    btn.onclick = (ev) => {
      ev.stopPropagation();
      if (backgrounding.has(id)) return;
      backgrounding.add(id);
      vscode.postMessage({ type: 'backgroundTask', toolUseId: id });
      syncRunInBackground(true);
    };
    row.insertAdjacentElement('afterend', btn);
  }
}

function ioBlock(label: string, text: string, cls: string): HTMLElement {
  const wrap = el('div', `io ${cls}`);
  wrap.appendChild(el('span', 'io-label', label));
  const pre = el('pre');
  pre.textContent = text;
  wrap.appendChild(pre);
  return wrap;
}

function outputBlock(text: string, isError: boolean): HTMLElement {
  const pre = el('pre', 'output' + (isError ? ' error' : ''));
  pre.textContent = text;
  return pre;
}

// ---- header / ticker / info -----------------------------------------------------------------------

function renderHeader() {
  if (!agent || !machine) return;
  const title = agent.title || agent.name || agent.sessionId.slice(0, 8);
  if (titleEdit.hidden) titleEl.textContent = title;
  // A session whose turn has ended but whose subagents are still running shows as working on them.
  const delegating = agent.alive && isDelegating(agent);
  const st = agent.alive ? shownState(agent) : 'exited';
  const icon = document.getElementById('stateIcon')!;
  icon.className = `state-dot state-${st}`;
  icon.innerHTML = `<i class="codicon codicon-${delegating ? 'hubot' : STATE_ICON[st] ?? 'circle-outline'}"></i>`;
  const bits = [agent.alive ? shownStateLabel(agent) : STATE_LABEL.exited];
  if (agent.stateDetail && st !== 'idle' && st !== 'background' && !delegating) bits.push(agent.stateDetail);
  // Model, effort, mode and context size live in the toolbar under the message box.
  const meta: string[] = [`${machine.name} · ${agent.workspacePath.split(/[\\/]/).filter(Boolean).pop() ?? ''}`];
  if (agent.gitBranch) meta.push(agent.gitBranch);
  if (agent.managed) meta.push(agent.managed.exited ? 'managed · ended' : `managed${agent.managed.costUsd ? ` · $${agent.managed.costUsd.toFixed(2)}` : ''}`);
  document.getElementById('sub')!.textContent = `${bits.join(' — ')}   ·   ${meta.join(' · ')}`;

  const managedLive = !!agent.managed && !agent.managed.exited;
  const subagent = agent.kind === 'subagent';
  const canSend = machine.online && agent.alive && !subagent;
  trackBlocked();
  if (!BUSY.has(agent.state) && !blockedWithNoCard()) interruptAt = undefined; // the turn ended: back to Send next time
  renderButton();
  input.disabled = !canSend;
  // A subagent cannot take messages: the box gives way to a note, the toolbar stays for its model,
  // context and cache, and the window takes a purple tint in place of the blue.
  document.body.classList.toggle('subagent-view', subagent);
  document.getElementById('subagentNote')!.hidden = !subagent;
  syncHistoryButton();
  input.placeholder = !machine.online ? `${machine.name} is offline` : subagent ? 'A subagent only hears from its parent session; open the session to send a message' : !agent.alive ? 'This session has exited' : managedLive ? (HOST.enterSends === false ? 'Message this agent…' : 'Message this agent…  (Enter to send, Shift+Enter for newline)') : 'Message this agent…  (delivered as a cross-session message)';
  document.getElementById('hint')!.textContent = !subagent && !managedLive && agent.alive ? 'observed session' : '';

  bar.render(agent, machine, barStats());
  renderTicker();
  renderCards();
  if (!infoEl.hidden) renderInfo();
}

function renderTicker() {
  if (tickerTimer) {
    clearInterval(tickerTimer);
    tickerTimer = undefined;
  }
  if (!agent || !agent.alive || !BUSY.has(agent.state)) {
    tickerEl.hidden = true;
    return;
  }
  const since = agent.lastActivityAt ?? Date.now();
  const label = agent.state === 'thinking' ? 'Thinking' : agent.state === 'tool' ? (agent.stateDetail ?? 'Running a tool') : 'Working';
  const paint = () => {
    tickerEl.innerHTML = `<span class="pulse"></span><span class="ticker-text">${escapeHtml(label)}</span><span class="ticker-time">${fmtDuration(Date.now() - since)}</span>`;
  };
  paint();
  tickerEl.hidden = false;
  tickerTimer = window.setInterval(paint, 1000);
  if (pinned) scrollToBottom();
}

function renderInfo() {
  if (!agent || !machine) return;
  const rows: [string, string][] = [];
  const model = agent.model || agent.managed?.model;
  if (model) rows.push(['Model', `${shortModel(model)}  (${model})`]);
  if (agent.effort) rows.push(['Effort', agent.effort]);
  const mode = agent.permissionMode || agent.managed?.permissionMode;
  if (mode) rows.push(['Permission mode', mode]);
  const ctx = contextFor(agent, model);
  if (ctx.tokens || ctx.compacting) {
    const g = contextGauge(ctx.tokens, ctx.window);
    rows.push(['Context', `${fmtTokens(ctx.tokens)} of ${fmtTokens(ctx.window)} tokens · ${g.percent}%${ctx.measured ? '' : ' · window inferred from the model id'}${ctx.compacting ? ' · compacting…' : ''}`]);
  }
  if (stats.calls) {
    const lastTotal = stats.lastInput + stats.lastCacheRead + stats.lastCacheCreate;
    const hit = lastTotal ? Math.round((stats.lastCacheRead / lastTotal) * 100) : 0;
    rows.push(['Prompt cache (last call)', `${fmtTokens(stats.lastCacheRead)} read · ${fmtTokens(stats.lastCacheCreate)} written · ${fmtTokens(stats.lastInput)} uncached · ${hit}% hit`]);
    rows.push(['Tokens (loaded window)', `${fmtTokens(stats.cacheRead)} cache read · ${fmtTokens(stats.cacheCreate)} cache write · ${fmtTokens(stats.input)} input · ${fmtTokens(stats.output)} output over ${stats.calls} calls`]);
  }
  rows.push(['Activity (loaded window)', `${stats.turns} turn${stats.turns === 1 ? '' : 's'} · ${stats.toolCalls} tool call${stats.toolCalls === 1 ? '' : 's'}`]);
  if (agent.managed) {
    rows.push(['Managed by Vineyard', `${agent.managed.turns} completed turn${agent.managed.turns === 1 ? '' : 's'}${agent.managed.costUsd ? ` · $${agent.managed.costUsd.toFixed(3)}` : ''}${agent.managed.exited ? ' · ended' : ''}`]);
    if (agent.managed.lastError) rows.push(['Last error', agent.managed.lastError]);
  }
  if (agent.gitBranch) rows.push(['Branch', agent.gitBranch]);
  rows.push(['Session', `${agent.name ? agent.name + ' · ' : ''}${agent.sessionId}`]);
  if (agent.version) rows.push(['Claude Code', agent.version]);
  if (agent.startedAt) rows.push(['Uptime', fmtDuration(Date.now() - agent.startedAt)]);
  rows.push(['Machine', `${machine.name} · ${agent.workspacePath}`]);

  infoEl.innerHTML = '';
  const grid = el('div', 'info-grid');
  for (const [k, v] of rows) {
    grid.appendChild(el('div', 'k', k));
    grid.appendChild(el('div', 'v', v));
  }
  infoEl.appendChild(grid);

  const subs = [...stats.subagents.values()];
  const running = subs.filter((s) => !s.done).length;
  const head = el('div', 'info-sub-title', `Agents: ${subs.length} spawned${running ? ` · ${running} running` : ''}`);
  infoEl.appendChild(head);
  if (subs.length) {
    const map = el('div', 'agent-map');
    for (const s of subs.slice(-12)) {
      const chip = el('div', `agent-chip ${s.done ? (s.error ? 'error' : 'done') : 'running'}`);
      chip.appendChild(el('span', 'chip-dot'));
      chip.appendChild(el('span', 'chip-name', s.name));
      chip.appendChild(el('span', 'chip-desc', s.desc));
      chip.title = `${s.at} · ${s.done ? (s.error ? 'failed' : 'done') : 'running'}`;
      map.appendChild(chip);
    }
    infoEl.appendChild(map);
  }
}

function escapeHtml(s: string): string {
  return s.replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c]!);
}

// ---- cards ---------------------------------------------------------------------------------------

// Claude Code's own error kinds for a turn the API refused for want of a usable sign-in. Matching on
// these, not on words, keeps a session that merely talks about logins from asking to sign in.
const AUTH_ERRORS = new Set(['authentication_failed', 'oauth_org_not_allowed']);

/**
 * The card on screen for a pending request, kept while the same request is pending. Every agent
 * update re-renders the cards (a state or status change, a daemon heartbeat), and rebuilding this
 * one would wipe what the user has picked or typed so far: the options of a multi-question card,
 * plan feedback, an elicitation form. It is left in the DOM untouched, so focus and the on-screen
 * keyboard stay put too.
 */
let pendingCard: { requestId: string; el: HTMLElement; more: HTMLElement } | undefined;

function renderCards() {
  const pending = agent && machine && agent.managed && !agent.managed.exited ? agent.managed.pending : undefined;
  const keep = pending && pendingCard?.requestId === pending.requestId && pendingCard.el.parentElement === cardsEl ? pendingCard : undefined;
  for (const c of [...cardsEl.children]) if (c !== keep?.el) c.remove();
  if (!keep) pendingCard = undefined;
  if (!agent || !machine) return;
  if (agent.alive && agent.apiError && AUTH_ERRORS.has(agent.apiError)) {
    const c = el('div', 'card auth');
    c.appendChild(el('div', 'card-title', `Claude on ${machine.name} needs to sign in`));
    if (agent.stateDetail) c.appendChild(el('div', 'card-text', agent.stateDetail.slice(0, 300)));
    c.appendChild(el('div', 'card-hint', `Vineyard runs the sign-in on ${machine.name}, opens the page in this browser, and passes the code back. Then send your message again.`));
    const b = el('button', 'primary', `Sign in on ${machine.name} from here`);
    b.onclick = () => vscode.postMessage({ type: 'login' });
    c.appendChild(b);
    cardsEl.prepend(c);
  }
  if (pending) {
    // Several can be outstanding at once (two subagents asking to run a command). They are answered
    // one card at a time, oldest first; the next takes this one's place.
    const more = agent.managed?.pendingMore ?? 0;
    const moreText = more === 1 ? 'One more request is waiting behind this one.' : `${more} more requests are waiting behind this one.`;
    if (keep) {
      keep.more.textContent = moreText;
      keep.more.hidden = more <= 0;
      return;
    }
    const card =
      pending.kind === 'elicitation'
        ? elicitationCard(pending)
        : pending.toolName === 'AskUserQuestion'
          ? questionCard(pending)
          : pending.toolName === 'ExitPlanMode'
            ? planCard(pending)
            : permissionCard(pending);
    const moreEl = el('div', 'card-hint', moreText);
    moreEl.hidden = more <= 0;
    card.appendChild(moreEl);
    cardsEl.appendChild(card);
    pendingCard = { requestId: pending.requestId, el: card, more: moreEl };
    return;
  }
  if (blockedLongEnough()) {
    const c = el('div', 'card notice');
    c.appendChild(el('div', 'card-title', 'Claude is waiting on a prompt that never reached Vineyard'));
    c.appendChild(el('div', 'card-text', `${agent.stateDetail ?? 'It is waiting for an answer'} — there is nothing here to answer it with, so the turn cannot move on its own.`));
    c.appendChild(el('div', 'card-hint', 'Interrupting ends the turn: the tool call it is waiting on is refused, and the session takes messages again.'));
    const b = el('button', 'primary', 'Interrupt the turn');
    b.onclick = () => {
      b.setAttribute('disabled', '');
      interrupt();
    };
    c.appendChild(b);
    cardsEl.appendChild(c);
    return;
  }
  const q = agent.pendingTools.find((t) => t.name === 'AskUserQuestion');
  if (q && agent.alive && agent.state === 'question' && !(agent.managed && !agent.managed.exited)) {
    cardsEl.appendChild(observedQuestionCard(q.summary ?? 'The agent asked a question'));
  } else if (agent.alive && agent.state === 'permission' && !agent.managed) {
    const c = el('div', 'card notice');
    c.appendChild(el('div', 'card-title', 'Waiting for permission in its own UI'));
    c.appendChild(el('div', 'card-text', `${agent.stateDetail ?? ''} — approve it in the Claude Code pane or terminal on ${machine.name}. Messages you send here are read once it continues.`));
    c.appendChild(el('div', 'card-hint', 'Taking the session over drops this tool call; Claude continues without it and asks again here if it still needs it.'));
    c.appendChild(takeOverButton('Take over anyway', false));
    cardsEl.appendChild(c);
  }
}

/** The button that brings an observed session under Vineyard's control (see vineyard.takeOver). */
function takeOverButton(label: string, primary: boolean): HTMLElement {
  const b = el('button', primary ? 'primary' : undefined, label);
  b.title = `End the process on ${machine?.name} and resume the session as a child of its daemon`;
  b.onclick = () => {
    b.setAttribute('disabled', '');
    vscode.postMessage({ type: 'takeOver' });
  };
  return b;
}

function questionCard(p: Pending): HTMLElement {
  const card = el('div', 'card question');
  const qs: any[] = Array.isArray(p.input?.questions) ? p.input.questions : [];
  const answers: Record<string, string> = {};
  card.appendChild(el('div', 'card-title', qs.length > 1 ? `Claude has ${qs.length} questions` : 'Claude has a question'));
  if (p.kind === 'recovered') card.appendChild(el('div', 'card-hint', 'Asked before Vineyard took this session over. Your answer goes to Claude as a message; it still has the question in mind.'));
  for (const q of qs) {
    const wrap = el('div', 'q');
    if (q.header) wrap.appendChild(el('div', 'q-header', String(q.header)));
    wrap.appendChild(el('div', 'q-text', String(q.question ?? '')));
    const opts = el('div', 'options');
    // A multi-select answer is the ticked options plus anything typed under Other.
    const collectMulti = () => {
      const picked = [...opts.querySelectorAll('.option.selected .opt-label')].map((x) => x.textContent ?? '');
      if (other.value.trim()) picked.push(other.value.trim());
      if (picked.length) answers[q.question] = picked.join(', ');
      else delete answers[q.question];
    };
    for (const o of q.options ?? []) {
      const b = el('button', 'option');
      b.appendChild(el('span', 'opt-label', String(o.label ?? '')));
      if (o.description) b.appendChild(el('span', 'opt-desc', String(o.description)));
      b.onclick = () => {
        if (q.multiSelect) {
          b.classList.toggle('selected');
          collectMulti();
        } else {
          for (const x of opts.querySelectorAll('.option')) x.classList.remove('selected');
          b.classList.add('selected');
          answers[q.question] = String(o.label ?? '');
          if (qs.length === 1) submit();
        }
      };
      opts.appendChild(b);
    }
    const other = el('input', 'other') as HTMLInputElement;
    other.placeholder = 'Other…';
    other.onkeydown = (ev) => {
      if (ev.key === 'Enter' && other.value.trim()) {
        if (q.multiSelect) collectMulti();
        else answers[q.question] = other.value.trim();
        if (qs.length === 1) submit();
      }
    };
    other.oninput = () => {
      if (q.multiSelect) collectMulti();
      else if (other.value.trim()) answers[q.question] = other.value.trim();
    };
    opts.appendChild(other);
    wrap.appendChild(opts);
    card.appendChild(wrap);
  }
  // A lone single-choice question is answered by tapping an option. Several questions, or one that
  // takes several choices, need a button: tapping a multi-select option only ticks it.
  if (qs.length > 1 || qs.some((q) => q.multiSelect)) {
    const b = el('button', 'primary', 'Answer');
    b.onclick = submit;
    card.appendChild(b);
  }
  function submit() {
    if (!Object.keys(answers).length) return;
    card.classList.add('busy');
    vscode.postMessage({ type: 'respond', requestId: p.requestId, response: { behavior: 'allow', updatedInput: { ...(p.input ?? {}), answers } } });
  }
  return card;
}

function observedQuestionCard(summary: string): HTMLElement {
  const card = el('div', 'card question observed');
  card.appendChild(el('div', 'card-title', 'Claude asked a question in its own UI'));
  card.appendChild(el('div', 'card-text', summary));
  card.appendChild(el('div', 'card-hint', `Claude Code only accepts the answer in the pane or terminal where the session runs (${machine?.name}). Take the session over and the question is asked again here, or open the workspace there.`));
  const row = el('div', 'btn-row');
  row.appendChild(takeOverButton('Take over and answer here', true));
  const b = el('button', undefined, `Open on ${machine?.name}`);
  b.onclick = () => vscode.postMessage({ type: 'openWorkspace' });
  row.appendChild(b);
  card.appendChild(row);
  return card;
}

function permissionCard(p: Pending): HTMLElement {
  const card = el('div', 'card permission');
  const title = el('div', 'card-title');
  title.appendChild(iconFor(p.toolName));
  title.appendChild(el('span', undefined, ` ${p.displayName || p.toolName} wants to run`));
  card.appendChild(title);
  if (p.description) card.appendChild(el('div', 'card-text', p.description));
  if (p.toolName === 'Bash' && typeof p.input?.command === 'string') card.appendChild(ioBlock('IN', p.input.command, 'in'));
  else {
    const pre = el('pre', 'input');
    pre.textContent = JSON.stringify(p.input ?? {}, null, 2);
    card.appendChild(pre);
  }
  const row = el('div', 'btn-row');
  const allow = el('button', 'primary', 'Allow');
  allow.onclick = () => respond({ behavior: 'allow', updatedInput: p.input ?? {} });
  row.appendChild(allow);
  const sugg = Array.isArray(p.suggestions) ? p.suggestions : [];
  if (sugg.length) {
    const always = el('button', undefined, 'Allow and remember');
    always.title = 'Allow and add the suggested permission rule for this session';
    always.onclick = () => respond({ behavior: 'allow', updatedInput: p.input ?? {}, updatedPermissions: sugg });
    row.appendChild(always);
  }
  const deny = el('button', 'danger', 'Deny');
  deny.onclick = () => {
    const reason = (card.querySelector('.deny-reason') as HTMLInputElement | null)?.value.trim();
    respond({ behavior: 'deny', message: reason || 'The user denied this action in Vineyard.' });
  };
  row.appendChild(deny);
  card.appendChild(row);
  const reason = el('input', 'deny-reason') as HTMLInputElement;
  reason.placeholder = 'Optional: tell Claude what to do instead';
  card.appendChild(reason);
  function respond(response: unknown) {
    card.classList.add('busy');
    vscode.postMessage({ type: 'respond', requestId: p.requestId, response });
  }
  return card;
}

/**
 * ExitPlanMode as the Claude Code pane shows it: the plan as Markdown and three choices. "Yes" approves
 * and keeps the mode; "Yes, and don't ask again" approves and switches the session to acceptEdits so
 * the edits run without prompts; "No, keep planning" denies with the feedback as the deny message.
 */
function planCard(p: Pending): HTMLElement {
  const card = el('div', 'card plan');
  const title = el('div', 'card-title');
  title.appendChild(iconFor(p.toolName));
  title.appendChild(el('span', undefined, ' Plan ready for review'));
  card.appendChild(title);
  const body = el('div', 'plan-body');
  const text = planText(p.input);
  body.appendChild(text ? md(text) : el('div', 'card-hint', 'Claude sent an empty plan.'));
  card.appendChild(body);
  const row = el('div', 'btn-row');
  const yes = el('button', 'primary', 'Yes');
  yes.title = 'Approve the plan and keep the current permission mode';
  yes.onclick = () => respond({ behavior: 'allow', updatedInput: p.input ?? {} });
  row.appendChild(yes);
  const always = el('button', undefined, "Yes, and don't ask again");
  always.title = 'Approve the plan and switch this session to accept edits, so the changes run without prompts';
  always.onclick = () => {
    const sugg = acceptEditsSuggestions(p.suggestions);
    if (sugg) respond({ behavior: 'allow', updatedInput: p.input ?? {}, updatedPermissions: sugg });
    else {
      // Claude Code offered no mode switch to ride on: approve, then change the mode ourselves.
      respond({ behavior: 'allow', updatedInput: p.input ?? {} });
      configure({ permissionMode: 'acceptEdits', transient: true });
    }
  };
  row.appendChild(always);
  const no = el('button', 'danger', 'No, keep planning');
  no.onclick = () => respond({ behavior: 'deny', message: feedback.value.trim() || PLAN_REJECTED });
  row.appendChild(no);
  card.appendChild(row);
  const feedback = el('textarea', 'plan-feedback') as HTMLTextAreaElement;
  feedback.placeholder = 'Tell Claude what to change';
  feedback.rows = 2;
  card.appendChild(feedback);
  function respond(response: unknown) {
    card.classList.add('busy');
    vscode.postMessage({ type: 'respond', requestId: p.requestId, response });
  }
  return card;
}

// ---- elicitation: an MCP server's question, relayed by Claude Code ------------------------------

/** HTML input types for the JSON Schema string formats MCP elicitation allows. */
const FORMAT_INPUT: Record<string, string> = { email: 'email', uri: 'url', date: 'date', 'date-time': 'datetime-local' };

/** The JSON Schema type of a property: the first non-null entry when `type` is a list. */
function schemaType(prop: any): string {
  const t = prop?.type;
  if (Array.isArray(t)) return String(t.find((x) => x !== 'null') ?? 'string');
  return typeof t === 'string' ? t : prop?.enum || prop?.oneOf ? 'string' : 'string';
}

/** Choices of an enum property: `enum` (+ `enumNames`) or `oneOf: [{const, title}]`; null when free-form. */
function schemaChoices(prop: any): { value: string; label: string }[] | null {
  if (Array.isArray(prop?.enum)) {
    const names: unknown[] = Array.isArray(prop.enumNames) ? prop.enumNames : [];
    return prop.enum.map((v: unknown, i: number) => ({ value: String(v), label: String(names[i] ?? v) }));
  }
  if (Array.isArray(prop?.oneOf) && prop.oneOf.every((o: any) => o && 'const' in o)) {
    return prop.oneOf.map((o: any) => ({ value: String(o.const), label: String(o.title ?? o.const) }));
  }
  return null;
}

/**
 * The card for an MCP server's question. Mode 'form' builds inputs from `requestedSchema.properties`
 * (string → text/textarea/select, number/integer → number, boolean → checkbox); mode 'url' shows the
 * link to open. Submit / Done sends {action:'accept', content}, the other buttons decline or cancel.
 */
function elicitationCard(p: Pending): HTMLElement {
  const e = p.elicitation ?? {};
  const who = e.displayName || e.serverName || p.displayName || 'An MCP server';
  const card = el('div', 'card elicitation');
  card.appendChild(el('div', 'card-title', `${who} is asking`));
  if (e.title) card.appendChild(el('div', 'elicit-heading', e.title));
  const texts = [e.description, e.message].filter((t, i, arr): t is string => !!t && t !== e.title && arr.indexOf(t) === i);
  for (const t of texts) card.appendChild(el('div', 'card-text', t));
  const row = el('div', 'btn-row');
  const isURL = e.mode === 'url' || (!!e.url && !e.requestedSchema);
  if (isURL) {
    if (e.url) {
      const a = el('a', 'elicit-link', e.url);
      a.href = e.url;
      a.target = '_blank';
      a.rel = 'noopener';
      card.appendChild(a);
    }
    card.appendChild(el('div', 'card-hint', 'The link opens in your browser. Press Done once you have finished there.'));
    const done = el('button', 'primary', 'Done');
    done.onclick = () => respond({ action: 'accept', content: {} });
    row.appendChild(done);
  } else {
    const schema: any = e.requestedSchema && typeof e.requestedSchema === 'object' ? e.requestedSchema : {};
    const props: Record<string, any> = schema.properties && typeof schema.properties === 'object' ? schema.properties : {};
    const required = new Set<string>(Array.isArray(schema.required) ? schema.required.map(String) : []);
    const fields: { name: string; wrap: HTMLElement; read: () => unknown }[] = [];
    for (const [name, raw] of Object.entries(props)) {
      const prop: any = raw && typeof raw === 'object' ? raw : {};
      const type = schemaType(prop);
      const wrap = el('div', 'field');
      const labelText = String(prop.title ?? name);
      let read: () => unknown;
      if (type === 'boolean') {
        const check = el('input');
        check.type = 'checkbox';
        check.checked = prop.default === true;
        const line = el('label', 'field-check');
        line.appendChild(check);
        line.appendChild(el('span', undefined, labelText));
        if (required.has(name)) line.appendChild(el('span', 'field-req', ' *'));
        wrap.appendChild(line);
        read = () => check.checked;
      } else {
        const label = el('label', 'field-label', labelText);
        if (required.has(name)) label.appendChild(el('span', 'field-req', ' *'));
        wrap.appendChild(label);
        const choices = schemaChoices(prop);
        const numeric = type === 'number' || type === 'integer';
        let ctl: HTMLInputElement | HTMLSelectElement | HTMLTextAreaElement;
        if (choices) {
          const sel = el('select', 'field-input');
          const blank = el('option', undefined, required.has(name) ? 'Choose…' : '—');
          blank.value = '';
          sel.appendChild(blank);
          for (const c of choices) {
            const opt = el('option', undefined, c.label);
            opt.value = c.value;
            sel.appendChild(opt);
          }
          if (prop.default !== undefined) sel.value = String(prop.default);
          ctl = sel;
        } else if (numeric) {
          const inp = el('input', 'field-input');
          inp.type = 'number';
          if (type === 'integer') inp.step = '1';
          if (typeof prop.minimum === 'number') inp.min = String(prop.minimum);
          if (typeof prop.maximum === 'number') inp.max = String(prop.maximum);
          if (prop.default !== undefined) inp.value = String(prop.default);
          ctl = inp;
        } else if (prop.format === 'multiline' || (typeof prop.maxLength === 'number' && prop.maxLength > 200)) {
          const ta = el('textarea', 'field-input');
          ta.rows = 3;
          if (typeof prop.maxLength === 'number') ta.maxLength = prop.maxLength;
          if (prop.default !== undefined) ta.value = String(prop.default);
          ctl = ta;
        } else {
          const inp = el('input', 'field-input');
          inp.type = FORMAT_INPUT[String(prop.format)] ?? 'text';
          if (typeof prop.maxLength === 'number') inp.maxLength = prop.maxLength;
          if (prop.default !== undefined) inp.value = String(prop.default);
          ctl = inp;
        }
        wrap.appendChild(ctl);
        read = () => {
          const v = ctl.value.trim();
          if (v === '') return undefined;
          if (numeric) {
            const n = Number(v);
            return Number.isFinite(n) ? (type === 'integer' ? Math.trunc(n) : n) : undefined;
          }
          // datetime-local gives a local time without seconds or zone; the schema asks for RFC 3339.
          if (prop.format === 'date-time' && !Number.isNaN(Date.parse(v))) return new Date(v).toISOString();
          return v;
        };
      }
      if (prop.description) wrap.appendChild(el('div', 'field-desc', String(prop.description)));
      card.appendChild(wrap);
      fields.push({ name, wrap, read });
    }
    const submit = el('button', 'primary', 'Submit');
    submit.onclick = () => {
      const content: Record<string, unknown> = {};
      let ok = true;
      for (const f of fields) {
        const v = f.read();
        const missing = v === undefined && required.has(f.name);
        f.wrap.classList.toggle('invalid', missing);
        if (missing) ok = false;
        else if (v !== undefined) content[f.name] = v;
      }
      if (ok) respond({ action: 'accept', content });
    };
    row.appendChild(submit);
  }
  const decline = el('button', undefined, 'Decline');
  decline.title = 'Tell the server you will not answer this';
  decline.onclick = () => respond({ action: 'decline' });
  row.appendChild(decline);
  const cancel = el('button', 'danger', 'Cancel');
  cancel.title = 'Dismiss the question without answering';
  cancel.onclick = () => respond({ action: 'cancel' });
  row.appendChild(cancel);
  card.appendChild(row);
  function respond(response: unknown) {
    card.classList.add('busy');
    vscode.postMessage({ type: 'respond', requestId: p.requestId, response });
  }
  return card;
}

function showBanner(text: string, kind: string) {
  banner.textContent = text;
  banner.className = `banner ${kind}`;
  banner.hidden = false;
  bar.setBusy(false);
  if (kind !== 'error') setTimeout(() => (banner.hidden = true), 4000);
}

// ---- messages from the extension -----------------------------------------------------------------

window.addEventListener('message', (ev) => {
  const m = ev.data;
  switch (m.type) {
    case 'init':
    case 'agent':
      if (m.type === 'init') barDeps.extVersion = m.extVersion;
      agent = m.agent;
      machine = m.machine;
      renderHeader();
      syncRunInBackground();
      break;
    case 'backgroundFailed':
      backgrounding.delete(m.toolUseId);
      syncRunInBackground(true);
      break;
    case 'entries':
      if (m.reset) resetLog();
      for (const e of m.entries) show(e);
      keepEchoesLast();
      syncRunInBackground();
      if (!infoEl.hidden) renderInfo();
      bar.render(agent, machine, barStats()); // cache and subagent pills follow the transcript
      afterAppend();
      if (m.reset) {
        hasOlder = !!m.more;
        syncOlder();
        maybeLoadOlder();
      }
      break;
    case 'older':
      prependOlder(m.entries, !!m.more);
      break;
    case 'sessionInfo':
      if (!m.id) askedSessions.delete(m.session); // the fleet may list it later: the next mention asks again
      else {
        sessionInfos.set(m.session, { id: m.id, title: m.title, machine: m.machine });
        for (const e of document.querySelectorAll<HTMLElement>('.vy-session[data-session]')) if (e.dataset.session === m.session) fillSession(e);
      }
      break;
    case 'status':
      showBanner(m.text, m.kind);
      break;
    case 'attachments': {
      const items: AttachmentChip[] = m.items;
      const ids = new Set(items.map((it) => it.id));
      for (const id of thumbnails.keys()) if (!ids.has(id)) thumbnails.delete(id);
      attachments = items.map((it) => ({ ...it, thumb: thumbnails.get(it.id) }));
      bar.setAttachments(attachments);
      renderButton();
      break;
    }
    case 'sending':
      sending = m.busy;
      renderButton();
      break;
    case 'sendFailed':
      clearEchoes();
      break;
    case 'taskStopFailed':
      bar.taskStopFailed(m.taskId);
      break;
    case 'respondFailed':
      // The answer never reached the session: the card (kept, answers and all) takes input again.
    {
      const shown = pendingCard;
      if (shown && shown.requestId === m.requestId) shown.el.classList.remove('busy');
      break;
    }
  }
});

vscode.postMessage({ type: 'ready' });
