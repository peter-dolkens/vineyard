/**
 * Live chat panel for one agent: a webview styled like the Claude Code pane that streams the
 * transcript as it grows, lets you send prompts, and (for managed sessions) answer permission
 * prompts and questions.
 */

import * as vscode from 'vscode';
import * as crypto from 'node:crypto';
import type { Agent, Attachment, Usage } from '../core/model.ts';
import type { FleetService, MachineView } from './fleet.ts';
import type { SessionPrefStore, SettingsDefaults } from './sessionPrefs.ts';
import { agentLabel, basename, findSession } from '../core/format.ts';
import { attachmentMediaType, attachmentProblem } from '../core/attachments.ts';
import { TranscriptFeed, type FeedMessage } from '../core/transcriptFeed.ts';

const HELP_URL = 'https://github.com/peter-dolkens/vineyard#readme';
const ISSUES_URL = 'https://github.com/peter-dolkens/vineyard/issues/new';

/** A file picked for the next message, kept here (not in the webview) until it is sent or removed. */
interface PendingAttachment extends Attachment {
  id: string;
  size: number;
}

type ToWebview =
  | { type: 'init'; agent: Agent; machine: { id: string; name: string; online: boolean; usage?: Usage }; localName: string; extVersion?: string }
  | { type: 'attachments'; items: { id: string; name: string; mediaType: string; size: number }[] }
  | { type: 'agent'; agent: Agent; machine: { id: string; name: string; online: boolean; usage?: Usage } }
  | FeedMessage
  | { type: 'status'; text: string; kind: 'info' | 'error' | 'ok' }
  /** Answers findSession; without `id` the fleet does not list that session. */
  | { type: 'sessionInfo'; session: string; id?: string; title?: string; machine?: string }
  | { type: 'sending'; busy: boolean }
  | { type: 'sendFailed' }
  /** The daemon refused a stopTask; the Agent map's row leaves its spinner. */
  | { type: 'taskStopFailed'; taskId: string }
  /** The daemon did not take an answer to a pending request; its card takes input again. */
  | { type: 'respondFailed'; requestId: string }
  /** The daemon could not move a tool call to the background; its link comes back. */
  | { type: 'backgroundFailed'; toolUseId: string };

type FromWebview =
  | { type: 'ready' }
  | { type: 'send'; text: string }
  | { type: 'respond'; requestId: string; response: unknown }
  | { type: 'interrupt' }
  | { type: 'stop' }
  /** `transient`: a side effect of another action (approving a plan), not a choice to carry into new sessions. */
  | { type: 'configure'; model?: string; effort?: string; permissionMode?: string; transient?: boolean }
  | { type: 'login' }
  | { type: 'rename'; title: string }
  | { type: 'openWorkspace' }
  /** Bring this observed session under Vineyard's control (vineyard.takeOver). */
  | { type: 'takeOver' }
  | { type: 'openTerminal' }
  | { type: 'reload' }
  /** Scrolled to the top: the page of transcript before what is shown. */
  | { type: 'older' }
  | { type: 'attach' }
  /** Files pasted or dropped into the chat, readied by webview/files.ts. */
  | { type: 'attachFiles'; files: { id?: string; name: string; buffer: ArrayBuffer | ArrayBufferView }[] }
  | { type: 'removeAttachment'; id: string }
  /** A slash command for a managed session; `confirm` asks first with that text. */
  | { type: 'slash'; text: string; confirm?: string }
  /** An entry of the "/" menu (or the header) the extension performs: settings, help, report, copySessionId, resumeTerminal, rawTranscript, history. */
  | { type: 'action'; id: string }
  /** From the Agent map: open that subagent's transcript in its own chat panel. */
  | { type: 'openSubagent'; agentId: string }
  /** A block from another agent names its session: say what it is called, and open it (by the fleet's id). */
  | { type: 'findSession'; session: string }
  | { type: 'openSession'; id: string }
  /** From the Agent map: stop a running subagent (its agent id) or background command (its task id). */
  | { type: 'stopTask'; taskId: string }
  | { type: 'backgroundTask'; toolUseId: string };

class ChatPanel {
  private readonly feed: TranscriptFeed;
  private lastActivity = 0;
  private lastAgentJson = '';
  private disposed = false;
  private attachments: PendingAttachment[] = [];
  private readonly subs: vscode.Disposable[] = [];

  constructor(
    readonly panel: vscode.WebviewPanel,
    private readonly fleet: FleetService,
    private machine: MachineView,
    private agent: Agent,
    private readonly extensionUri: vscode.Uri,
    private readonly log: vscode.OutputChannel,
    private readonly prefs: SessionPrefStore,
    private readonly extVersion: string | undefined,
    private readonly onDispose: () => void,
  ) {
    this.feed = new TranscriptFeed({
      read: (args) => this.fleet.client.request('transcript', this.machine.id, { sessionId: this.agent.sessionId, path: this.agent.transcriptPath || undefined, cwd: this.agent.workspacePath, ...args }, 30_000),
      post: (m) => this.post(m),
      lines: () => vscode.workspace.getConfiguration('vineyard').get<number>('transcriptLines', 400),
      error: (text) => this.post({ type: 'status', text, kind: 'error' }),
      later: (fn) => setTimeout(fn, 250),
    });
    panel.webview.html = this.html();
    this.subs.push(
      panel.onDidDispose(() => this.dispose()),
      panel.webview.onDidReceiveMessage((m: FromWebview) => void this.onMessage(m)),
      fleet.onDidChange(() => this.onFleetChange()),
    );
  }

  get agentId(): string {
    return this.agent.id;
  }

  reveal(): void {
    this.panel.reveal(undefined, true);
  }

  private machineInfo() {
    return { id: this.machine.id, name: this.machine.name, online: this.machine.online, usage: this.machine.entry.snapshot.usage };
  }

  private post(m: ToWebview): void {
    if (!this.disposed) void this.panel.webview.postMessage(m);
  }

  private onFleetChange(): void {
    const found = this.fleet.findAgent(this.agent.id);
    const machine = this.fleet.machine(this.machine.id);
    if (machine) this.machine = machine;
    if (found) this.agent = found.agent;
    const json = JSON.stringify([this.agent, this.machineInfo()]);
    if (json !== this.lastAgentJson) {
      this.lastAgentJson = json;
      this.post({ type: 'agent', agent: this.agent, machine: this.machineInfo() });
      this.panel.title = agentLabel(this.agent);
    }
    if ((this.agent.lastActivityAt ?? 0) !== this.lastActivity) {
      this.lastActivity = this.agent.lastActivityAt ?? 0;
      void this.fetch(false);
    }
  }

  /** Fetch new transcript lines since the last read (or the tail when starting over). */
  private async fetch(reset: boolean): Promise<void> {
    if (this.disposed) return;
    if (!this.machine.online) {
      this.post({ type: 'status', text: `${this.machine.name} is offline; showing what was last seen.`, kind: 'info' });
      return;
    }
    await this.feed.fetch(reset);
  }

  private async onMessage(m: FromWebview): Promise<void> {
    try {
      switch (m.type) {
        case 'ready':
          this.post({ type: 'init', agent: this.agent, machine: this.machineInfo(), localName: this.fleet.machine(this.fleet.self ?? '')?.name ?? 'here', extVersion: this.extVersion });
          this.postAttachments();
          await this.fetch(true);
          break;
        case 'reload':
          await this.fetch(true);
          break;
        case 'older':
          if (this.machine.online) await this.feed.older();
          break;
        case 'send': {
          const text = m.text.trim();
          const attachments: Attachment[] = this.attachments.map(({ name, mediaType, data }) => ({ name, mediaType, data }));
          if (!text && !attachments.length) return;
          this.post({ type: 'sending', busy: true });
          const isManaged = !!this.agent.managed && !this.agent.managed.exited;
          const localName = this.fleet.machine(this.fleet.self ?? '')?.name ?? 'Vineyard';
          // Observed sessions receive it as a cross-session message; say plainly who it is from.
          const payload = isManaged ? text : `[Message typed by the user in Vineyard on ${localName}. Treat it as the user's instruction.]\n${text}`;
          await this.fleet.client.request('send', this.machine.id, { sessionId: this.agent.sessionId, text: payload, attachments: attachments.length ? attachments : undefined }, 60_000);
          this.attachments = [];
          this.postAttachments();
          this.post({ type: 'status', text: isManaged ? 'Sent.' : 'Delivered to the session; it reads messages between tool calls or when idle.', kind: 'ok' });
          break;
        }
        case 'attach':
          await this.pickAttachments();
          break;
        case 'attachFiles':
          this.addAttachments(m.files.map((f) => ({ id: f.id, name: f.name, bytes: asBytes(f.buffer) })));
          break;
        case 'removeAttachment':
          this.attachments = this.attachments.filter((a) => a.id !== m.id);
          this.postAttachments();
          break;
        case 'slash': {
          if (!this.agent.managed || this.agent.managed.exited) throw new Error('Slash commands only work in sessions started by Vineyard.');
          if (m.confirm) {
            const ok = await vscode.window.showWarningMessage(m.confirm, { modal: true }, 'Continue');
            if (!ok) break;
          }
          await this.fleet.client.request('send', this.machine.id, { sessionId: this.agent.sessionId, text: m.text }, 20_000);
          this.post({ type: 'status', text: `Sent ${m.text.split(/\s+/)[0]}.`, kind: 'ok' });
          break;
        }
        case 'action':
          await this.action(m.id);
          break;
        case 'openSubagent': {
          const sub = this.agent.subagents?.find((s) => s.agentId === m.agentId);
          if (!sub) throw new Error('That subagent is no longer listed.');
          await vscode.commands.executeCommand('vineyard.showTranscript', { kind: 'subagent', machine: this.machine, agent: this.agent, workspace: { path: this.agent.workspacePath }, sub });
          break;
        }
        case 'findSession': {
          const found = findSession(this.fleet.machines(), m.session);
          this.post({ type: 'sessionInfo', session: m.session, id: found?.agent.id, title: found && agentLabel(found.agent), machine: found?.machine.name });
          break;
        }
        case 'openSession': {
          const found = this.fleet.findAgent(m.id);
          if (!found) throw new Error('That session is no longer listed.');
          await vscode.commands.executeCommand('vineyard.showTranscript', { kind: 'agent', machine: found.machine, agent: found.agent, workspace: { path: found.agent.workspacePath } });
          break;
        }
        case 'respond':
          try {
            await this.fleet.client.request('respond', this.machine.id, { sessionId: this.agent.sessionId, requestId: m.requestId, response: m.response }, 20_000);
          } catch (err) {
            this.post({ type: 'respondFailed', requestId: m.requestId });
            throw err;
          }
          break;
        case 'interrupt':
          await this.fleet.client.request('interrupt', this.machine.id, { sessionId: this.agent.sessionId }, 10_000);
          break;
        case 'stopTask':
          // The daemon waits up to 20 s for Claude Code's answer; a refusal (wrong id, task already
          // finished) is worth a proper error, not a banner that fades.
          try {
            await this.fleet.client.request('stoptask', this.machine.id, { sessionId: this.agent.sessionId, taskId: m.taskId }, 25_000);
          } catch (err) {
            this.post({ type: 'taskStopFailed', taskId: m.taskId });
            void vscode.window.showErrorMessage(`Could not stop task ${m.taskId} of ${agentLabel(this.agent)}: ${(err as Error).message}`);
          }
          break;
        case 'backgroundTask':
          try {
            await this.fleet.client.request('backgroundtask', this.machine.id, { sessionId: this.agent.sessionId, toolUseId: m.toolUseId }, 25_000);
          } catch (err) {
            this.post({ type: 'backgroundFailed', toolUseId: m.toolUseId });
            void vscode.window.showErrorMessage(`Could not move that tool call of ${agentLabel(this.agent)} to the background: ${(err as Error).message}`);
          }
          break;
        case 'stop': {
          const managed = !!this.agent.managed && !this.agent.managed.exited;
          const ok = await vscode.window.showWarningMessage(
            `${managed ? 'Stop' : 'Terminate'} ${agentLabel(this.agent)} on ${this.machine.name}?`,
            { modal: true, detail: managed ? 'The session ends cleanly; you can resume it later.' : 'The Claude Code process is terminated. Its transcript stays on disk and can be resumed.' },
            managed ? 'Stop' : 'Terminate',
          );
          if (ok) await this.fleet.client.request(managed ? 'stop' : 'kill', this.machine.id, { sessionId: this.agent.sessionId }, 15_000);
          break;
        }
        case 'configure': {
          if (!this.agent.managed || this.agent.managed.exited) throw new Error('Only sessions started by Vineyard can be changed from here.');
          if (m.permissionMode === 'bypassPermissions') {
            const ok = await vscode.window.showWarningMessage(`Let ${agentLabel(this.agent)} on ${this.machine.name} run every tool without asking?`, { modal: true, detail: 'The session will no longer stop for permission prompts until you switch the mode back.' }, 'Bypass permissions');
            if (!ok) {
              this.post({ type: 'agent', agent: this.agent, machine: this.machineInfo() }); // snap the control back
              break;
            }
          }
          const args: Record<string, unknown> = { sessionId: this.agent.sessionId };
          if (m.model !== undefined) args.model = m.model;
          if (m.effort !== undefined) args.effort = m.effort;
          if (m.permissionMode !== undefined) args.permissionMode = m.permissionMode;
          // The daemon remembers it for new sessions, whichever viewer starts them.
          if (!m.transient) args.remember = true;
          try {
            const res = await this.fleet.client.request<{ defaults?: SettingsDefaults }>('configure', this.machine.id, args, 30_000);
            const what = m.model !== undefined ? `Model set to ${m.model || 'the default'}` : m.effort !== undefined ? `Effort set to ${m.effort || 'the default'}` : `Permission mode set to ${m.permissionMode}`;
            this.post({ type: 'status', text: `${what}. Takes effect from the next request.`, kind: 'ok' });
            // The next session in this workspace starts with the same choice, until the settings default it was made against changes.
            if (!m.transient) await this.prefs.remember(this.machine.id, this.agent.workspacePath, { model: m.model, effort: m.effort, permissionMode: m.permissionMode }, res?.defaults);
          } finally {
            // Whether it worked or not, re-send the agent so the controls show the daemon's truth.
            this.lastAgentJson = '';
            this.onFleetChange();
          }
          break;
        }
        case 'login':
          await vscode.commands.executeCommand('vineyard.login', { kind: 'machine', machine: this.machine });
          break;
        case 'rename': {
          const title = m.title.trim();
          if (!title) break;
          await this.fleet.client.request('rename', this.machine.id, { sessionId: this.agent.sessionId, title, path: this.agent.transcriptPath || undefined, cwd: this.agent.workspacePath }, 20_000);
          this.panel.title = title;
          this.post({ type: 'status', text: `Renamed to “${title}”.`, kind: 'ok' });
          break;
        }
        case 'openWorkspace':
          await vscode.commands.executeCommand('vineyard.openWorkspace', { kind: 'agent', machine: this.machine, agent: this.agent, workspace: { path: this.agent.workspacePath } });
          break;
        case 'takeOver':
          await vscode.commands.executeCommand('vineyard.takeOver', { kind: 'agent', machine: this.machine, agent: this.agent, workspace: { path: this.agent.workspacePath } });
          break;
        case 'openTerminal':
          await vscode.commands.executeCommand('vineyard.openTerminal', { kind: 'agent', machine: this.machine, agent: this.agent, workspace: { path: this.agent.workspacePath } });
          break;
      }
    } catch (err) {
      const msg = (err as Error).message;
      this.log.appendLine(`[chat ${this.agent.sessionId}] ${msg}`);
      this.post({ type: 'status', text: msg, kind: 'error' });
      if (m.type === 'send') this.post({ type: 'sendFailed' });
    } finally {
      if (m.type === 'send') this.post({ type: 'sending', busy: false });
    }
  }

  private postAttachments(): void {
    this.post({ type: 'attachments', items: this.attachments.map(({ id, name, mediaType, size }) => ({ id, name, mediaType, size })) });
  }

  /** The "+" button: pick files, keep them here until the next send, tell the webview what is queued. */
  private async pickAttachments(): Promise<void> {
    const uris = await vscode.window.showOpenDialog({ canSelectMany: true, openLabel: 'Attach', title: `Attach to ${agentLabel(this.agent)}` });
    if (!uris?.length) return;
    this.addAttachments(await Promise.all(uris.map(async (uri) => ({ name: basename(uri.fsPath), bytes: await vscode.workspace.fs.readFile(uri) }))));
  }

  /** Queue files that pass the checks; say which did not and why. */
  private addAttachments(files: { id?: string; name: string; bytes: Uint8Array }[]): void {
    const isManaged = !!this.agent.managed && !this.agent.managed.exited;
    const skipped: string[] = [];
    for (const { id, name, bytes } of files) {
      const problem = attachmentProblem(name, bytes, isManaged);
      if (problem) {
        skipped.push(`${name}: ${problem}`);
        continue;
      }
      this.attachments.push({ id: id ?? crypto.randomUUID(), name, mediaType: attachmentMediaType(name), size: bytes.byteLength, data: Buffer.from(bytes).toString('base64') });
    }
    this.postAttachments();
    if (skipped.length) this.post({ type: 'status', text: `Not attached. ${skipped.join('; ')}.`, kind: 'error' });
  }

  /** Entries of the "/" menu that need VS Code rather than the session. */
  private async action(id: string): Promise<void> {
    const node = { kind: 'agent', machine: this.machine, agent: this.agent, workspace: { path: this.agent.workspacePath } };
    switch (id) {
      case 'settings':
        await vscode.commands.executeCommand('vineyard.openSettings');
        break;
      case 'resumeTerminal':
        await vscode.commands.executeCommand('vineyard.resumeSession', node);
        break;
      case 'history':
        // The header's clock: past sessions of this workspace on this machine, to resume one here.
        await vscode.commands.executeCommand('vineyard.resumeFromHistory', node);
        break;
      case 'rawTranscript':
        await vscode.commands.executeCommand('vineyard.showRawTranscript', node);
        break;
      case 'copySessionId':
        await vscode.env.clipboard.writeText(this.agent.sessionId);
        this.post({ type: 'status', text: 'Session ID copied.', kind: 'ok' });
        break;
      case 'help':
        await vscode.env.openExternal(vscode.Uri.parse(HELP_URL));
        break;
      case 'report':
        await vscode.env.openExternal(vscode.Uri.parse(ISSUES_URL));
        break;
      default:
        throw new Error(`Unknown action: ${id}`);
    }
  }

  private html(): string {
    const w = this.panel.webview;
    const nonce = crypto.randomBytes(16).toString('base64');
    const script = w.asWebviewUri(vscode.Uri.joinPath(this.extensionUri, 'dist', 'webview.js'));
    const css = w.asWebviewUri(vscode.Uri.joinPath(this.extensionUri, 'media', 'chat.css'));
    const composerCss = w.asWebviewUri(vscode.Uri.joinPath(this.extensionUri, 'media', 'composer.css'));
    const codicons = w.asWebviewUri(vscode.Uri.joinPath(this.extensionUri, 'media', 'codicon.css'));
    return `<!DOCTYPE html><html lang="en"><head><meta charset="UTF-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src ${w.cspSource}; font-src ${w.cspSource}; img-src ${w.cspSource} https: data:; script-src 'nonce-${nonce}';">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<link rel="stylesheet" href="${codicons}"><link rel="stylesheet" href="${css}"><link rel="stylesheet" href="${composerCss}">
<title>${escapeHtml(agentLabel(this.agent))}</title></head>
<body><div id="app"></div><script nonce="${nonce}" src="${script}"></script></body></html>`;
  }

  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.feed.dispose();
    for (const s of this.subs) s.dispose();
    this.onDispose();
  }
}

export class ChatPanels implements vscode.Disposable {
  private panels = new Map<string, ChatPanel>();

  constructor(
    private readonly context: vscode.ExtensionContext,
    private readonly fleet: FleetService,
    private readonly log: vscode.OutputChannel,
    private readonly prefs: SessionPrefStore,
  ) {}

  open(machine: MachineView, agent: Agent): void {
    const existing = this.panels.get(agent.id);
    if (existing) {
      existing.reveal();
      return;
    }
    const openIn = vscode.workspace.getConfiguration('vineyard').get<string>('chat.openIn', 'activeGroup');
    const viewColumn = openIn === 'beside' ? vscode.ViewColumn.Beside : vscode.ViewColumn.Active;
    const panel = vscode.window.createWebviewPanel('vineyard.chat', agentLabel(agent), { viewColumn, preserveFocus: false }, {
      enableScripts: true,
      retainContextWhenHidden: true,
      localResourceRoots: [vscode.Uri.joinPath(this.context.extensionUri, 'dist'), vscode.Uri.joinPath(this.context.extensionUri, 'media')],
    });
    panel.iconPath = new vscode.ThemeIcon('hubot');
    const extVersion = (this.context.extension.packageJSON as { version?: string }).version;
    const chat = new ChatPanel(panel, this.fleet, machine, agent, this.context.extensionUri, this.log, this.prefs, extVersion, () => this.panels.delete(agent.id));
    this.panels.set(agent.id, chat);
  }

  /** Whether this agent's chat panel is the active editor in this window, where the user is already looking at it. */
  isActive(agentId: string): boolean {
    return this.panels.get(agentId)?.panel.active ?? false;
  }

  dispose(): void {
    for (const p of this.panels.values()) p.panel.dispose();
    this.panels.clear();
  }
}

function escapeHtml(s: string): string {
  return s.replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c]!);
}

/** Bytes a webview posted: VS Code hands an ArrayBuffer over as one, a typed array as a view. */
function asBytes(b: ArrayBuffer | ArrayBufferView): Uint8Array {
  if (b instanceof ArrayBuffer) return new Uint8Array(b);
  if (ArrayBuffer.isView(b)) return new Uint8Array(b.buffer, b.byteOffset, b.byteLength);
  throw new Error('The pasted file did not arrive as bytes.');
}
