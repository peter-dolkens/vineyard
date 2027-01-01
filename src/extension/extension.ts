import * as vscode from 'vscode';
import { promptPreview } from '../core/vineyardMessage.ts';
import { DaemonClient, type DaemonConnState } from './daemonClient.ts';
import { FleetService, type MachineView } from './fleet.ts';
import type { Agent } from '../core/model.ts';
import { resumeCommand } from '../core/resume.ts';
import { FleetTree, type AgentNode, type Node } from './tree.ts';
import { FleetStatusBar } from './statusbar.ts';
import { Notifier } from './notify.ts';
import { TRANSCRIPT_SCHEME, TranscriptProvider, transcriptUri } from './transcript.ts';
import { Setup } from './setup.ts';
import { ChatPanels } from './chatPanel.ts';
import { ReopenPrompt } from './reopen.ts';
import { ExchangeNotices } from './exchanges.ts';
import { SessionPrefStore, spawnChoices, type SettingsDefaults } from './sessionPrefs.ts';
import { Updater } from './updater.ts';
import { WebAppSync } from './webApp.ts';
import { AgentToolsSync } from './agentTools.ts';
import { switchAccount } from './accounts.ts';
import { agentLabel, basename, relativeTime, shortModel, tildify } from '../core/format.ts';
import { subagentAsAgent } from '../core/subagents.ts';

/** How a session's state reads in a sentence ("… is running a tool"). */
const STATE_WORDS: Record<string, string> = {
  working: 'working', thinking: 'thinking', tool: 'running a tool', shell: 'in a shell', permission: 'waiting for permission', question: 'asking a question', idle: 'idle',
};

export function activate(context: vscode.ExtensionContext): void {
  const log = vscode.window.createOutputChannel('Vineyard');
  const client = new DaemonClient(log);
  const fleet = new FleetService(client);
  const tree = new FleetTree(fleet);
  const view = vscode.window.createTreeView<Node>('vineyard.fleet', { treeDataProvider: tree, showCollapseAll: true });
  const statusBar = new FleetStatusBar(fleet);
  const transcripts = new TranscriptProvider(fleet);
  const setup = new Setup(context, client, fleet, log);
  const sessionPrefs = new SessionPrefStore(context.globalState);
  const chats = new ChatPanels(context, fleet, log, sessionPrefs);
  const notifier = new Notifier(fleet, (id) => chats.isActive(id));
  const reopen = new ReopenPrompt(context, fleet);
  const exchanges = new ExchangeNotices(context, fleet);
  const updater = new Updater(context, client, fleet, setup, log);
  const webApp = new WebAppSync(context, fleet, log);
  const agentTools = new AgentToolsSync(context, fleet, log);

  context.subscriptions.push(log, client, fleet, view, statusBar, notifier, reopen, exchanges, chats, updater, webApp, agentTools, vscode.workspace.registerTextDocumentContentProvider(TRANSCRIPT_SCHEME, transcripts));

  const describe = (state: DaemonConnState) => {
    const s = fleet.summary();
    switch (state) {
      case 'connected':
        view.description = `${s.machinesOnline}/${s.machinesTotal} online`;
        break;
      case 'connecting':
        view.description = 'connecting to daemon…';
        break;
      case 'disconnected':
        view.description = 'daemon unreachable';
        break;
      case 'no-config':
        view.description = 'not set up';
        break;
    }
  };
  context.subscriptions.push(client.onStateChange(describe), fleet.onDidChange(() => describe(client.state)));

  const cmd = (name: string, fn: (...args: any[]) => unknown | Promise<unknown>) =>
    context.subscriptions.push(
      vscode.commands.registerCommand(name, async (...args: unknown[]) => {
        try {
          await fn(...args);
        } catch (err) {
          const message = err instanceof Error ? err.message : String(err);
          log.appendLine(`[${name}] ${message}`);
          void vscode.window.showErrorMessage(`Vineyard: ${message}`, 'Show Log').then((c) => c && log.show());
        }
      }),
    );

  const machineOf = async (node: Node | undefined): Promise<MachineView | undefined> => {
    if (node) return node.machine;
    const picks = fleet.machines().map((m) => ({ label: m.name, description: m.online ? 'online' : 'offline', m }));
    const pick = await vscode.window.showQuickPick(picks, { placeHolder: 'Machine' });
    return pick?.m;
  };

  // A subagent node stands in as an Agent-shaped view of its transcript; commands that would act on
  // the process (stop, rename, resume) refuse it below.
  const agentOf = async (node: Node | undefined): Promise<AgentNode | undefined> => {
    if (node?.kind === 'agent') return node;
    if (node?.kind === 'subagent') return { kind: 'agent', machine: node.machine, workspace: node.workspace, agent: subagentAsAgent(node.agent, node.sub) };
    if (node?.kind === 'task') return { kind: 'agent', machine: node.machine, workspace: node.workspace, agent: node.agent }; // a task belongs to its session
    const items: (vscode.QuickPickItem & { node: AgentNode })[] = [];
    for (const machine of fleet.machines()) {
      for (const workspace of machine.entry.snapshot.workspaces) {
        for (const agent of workspace.agents) {
          if (!agent.alive && !tree.showExited) continue;
          items.push({ label: agentLabel(agent), description: `${agent.state} · ${machine.name} · ${basename(workspace.path)}`, node: { kind: 'agent', machine, workspace, agent } });
        }
      }
    }
    const pick = await vscode.window.showQuickPick(items, { placeHolder: 'Agent', matchOnDescription: true });
    return pick?.node;
  };

  cmd('vineyard.refresh', () => {
    fleet.refreshAll();
    tree.refresh();
  });
  cmd('vineyard.focus', () => vscode.commands.executeCommand('vineyard.fleet.focus'));
  cmd('vineyard.setupLocal', () => setup.setupLocal());
  cmd('vineyard.addMachine', () => setup.addMachine());
  cmd('vineyard.updateMachine', async (node?: Node) => {
    const m = await machineOf(node);
    if (m) await updater.updateMachine(m, { auto: false, force: true });
  });
  cmd('vineyard.updateAllDaemons', () => updater.updateAll());
  cmd('vineyard.checkForUpdates', () => updater.checkExtensionUpdate(true));
  cmd('vineyard.removeMachine', async (node?: Node) => {
    const m = await machineOf(node);
    if (m) await setup.removeMachine(m);
  });
  cmd('vineyard.restartDaemon', async (node?: Node) => {
    // From the "cannot reach the local daemon" view (or the palette while disconnected): there is no
    // fleet to pick from, and the local daemon is the one that needs restarting.
    if (!node && client.state !== 'connected') return setup.restartLocalDaemon();
    const m = await machineOf(node);
    if (m) await setup.restartDaemon(m);
  });
  cmd('vineyard.showDaemonLog', async (node?: Node) => {
    const m = await machineOf(node);
    if (m) setup.showDaemonLog(m);
  });
  cmd('vineyard.showOutput', () => log.show());
  cmd('vineyard.createInvite', () => setup.createInvite());
  cmd('vineyard.rotateFleetKey', () => setup.rotateFleetKey());
  cmd('vineyard.joinWithCode', (code?: unknown) => setup.joinWithCode(typeof code === 'string' ? code : undefined));
  context.subscriptions.push(
    vscode.window.registerUriHandler({
      handleUri(uri) {
        if (uri.path === '/join') {
          const code = new URLSearchParams(uri.query).get('code');
          if (code) void vscode.commands.executeCommand('vineyard.joinWithCode', code);
        }
      },
    }),
  );
  cmd('vineyard.reconnect', () => client.reconnectNow());

  cmd('vineyard.openSettings', () => vscode.commands.executeCommand('workbench.action.openSettings', '@ext:peter-dolkens.vineyard'));
  context.subscriptions.push(
    vscode.workspace.onDidChangeConfiguration((e) => {
      if (e.affectsConfiguration('vineyard.showFinishedSubagents')) tree.showFinishedSubagents = vscode.workspace.getConfiguration('vineyard').get('showFinishedSubagents', true);
      if (e.affectsConfiguration('vineyard.sort') || e.affectsConfiguration('vineyard.showHistoricalWorkspaces') || e.affectsConfiguration('vineyard.showExitedAgents') || e.affectsConfiguration('vineyard.showFinishedSubagents') || e.affectsConfiguration('vineyard.hideMachinesUnseenForDays')) tree.refresh();
    }),
  );

  cmd('vineyard.toggleHistorical', () => {
    tree.showHistorical = !tree.showHistorical;
    tree.refresh();
  });
  cmd('vineyard.toggleExited', () => {
    tree.showExited = !tree.showExited;
    tree.refresh();
  });

  const pathOf = (node: Node): string | undefined => (node.kind === 'workspace' ? node.workspace.path : node.kind === 'agent' || node.kind === 'subagent' || node.kind === 'task' ? node.agent.workspacePath : undefined);

  const sessionOnly = (a: AgentNode, verb: string): void => {
    if (a.agent.kind === 'subagent') throw new Error(`Cannot ${verb} a subagent on its own; it belongs to ${a.agent.sessionId.slice(0, 8)}. Use the session instead.`);
  };

  cmd('vineyard.openWorkspace', async (node?: Node) => {
    if (!node) return;
    const p = pathOf(node);
    if (!p) return;
    if (node.machine.local) {
      await vscode.commands.executeCommand('vscode.openFolder', vscode.Uri.file(p), { forceNewWindow: true });
      return;
    }
    const remotePath = /^[A-Za-z]:[\\/]/.test(p) ? '/' + p.replace(/\\/g, '/') : p;
    const uri = vscode.Uri.parse(`vscode-remote://ssh-remote+${node.machine.host}${remotePath}`);
    await vscode.commands.executeCommand('vscode.openFolder', uri, { forceNewWindow: true });
  });

  const terminalFor = (node: Node, command?: string): vscode.Terminal => {
    const p = pathOf(node);
    const name = `${node.machine.name}${p ? `: ${basename(p)}` : ''}`;
    if (node.machine.local) {
      const t = vscode.window.createTerminal({ name, cwd: p });
      if (command) t.sendText(command);
      return t;
    }
    const t = vscode.window.createTerminal({ name });
    const parts: string[] = [];
    if (p) parts.push(`cd ${shellQuote(p)}`);
    parts.push(command ?? 'exec "${SHELL:-/bin/sh}" -l');
    t.sendText(`ssh -t ${node.machine.host} ${shellQuote(parts.join(' && '))}`);
    return t;
  };

  cmd('vineyard.openTerminal', (node?: Node) => {
    if (node) terminalFor(node).show();
  });

  cmd('vineyard.resumeSession', async (node?: Node) => {
    const a = await agentOf(node);
    if (!a) return;
    sessionOnly(a, 'resume');
    if (a.agent.alive) {
      const ok = await vscode.window.showWarningMessage(`${agentLabel(a.agent)} is still running on ${a.machine.name}. Resuming it in a second place can confuse the session. Continue?`, { modal: true }, 'Resume anyway');
      if (!ok) return;
    }
    terminalFor(a, resumeCommand(a.agent.sessionId, a.machine.entry.snapshot.host)).show();
  });

  cmd('vineyard.showTranscript', async (node?: Node) => {
    const a = await agentOf(node);
    if (!a) return;
    if (canTakeOver(a) && vscode.workspace.getConfiguration('vineyard').get<string>('chat.observed', 'observe') === 'takeOver') {
      await takeOverFlow(a, true);
      return;
    }
    chats.open(a.machine, a.agent);
  });

  cmd('vineyard.showRawTranscript', async (node?: Node) => {
    const a = await agentOf(node);
    if (!a) return;
    const uri = transcriptUri(a.machine, a.agent);
    transcripts.refresh(uri);
    const doc = await vscode.workspace.openTextDocument(uri);
    try {
      await vscode.commands.executeCommand('markdown.showPreview', uri);
    } catch {
      await vscode.window.showTextDocument(doc, { preview: true });
    }
  });

  // ---- managed sessions ---------------------------------------------------------------------

  /**
   * Start (or resume) a managed session with no questions asked: the model, effort and permission mode
   * last chosen in that workspace, or else on that machine; for the mode,
   * vineyard.spawn.defaultPermissionMode when nothing was chosen; otherwise no flag, so Claude Code's own settings decide. No first prompt. Everything is
   * adjustable afterwards from the chat. A resumed session keeps its own settings.
   */
  const spawnFlow = async (machine: MachineView, cwd: string, resume?: string) => {
    if (!machine.online) throw new Error(`${machine.name} is offline`);
    const cfg = vscode.workspace.getConfiguration('vineyard');
    // A resumed session keeps its own model, effort and mode (the daemon sees to the mode); only new
    // ones get the remembered choices. The basis lets the daemon drop a choice whose settings default
    // has changed since it was made.
    let remembered = {};
    if (!resume) {
      const prefs = sessionPrefs.get(machine.id, cwd);
      remembered = spawnChoices(prefs, cfg.get<string>('spawn.defaultPermissionMode', ''), machine.entry.snapshot.daemonVersion);
    }
    // No --name: a named session is treated by Claude Code as titled by the user, so it never
    // generates the AI title the pane shows after the first prompt. Left unnamed, Claude Code writes
    // an ai-title line a few seconds in (and again every turn), which the daemon already reads.
    const res = await fleet.client.request<{ sessionId: string; defaults?: SettingsDefaults; stale?: string[] | null }>('spawn', machine.id, { cwd, ...remembered, resume, ...allowBypass() }, 30_000);
    if (!resume && res.defaults) await sessionPrefs.reconcile(machine.id, cwd, res.stale ?? [], res.defaults);
    openWhenManaged(machine, res.sessionId);
  };

  /** vineyard.spawn.allowBypassPermissions, as the spawn and takeover args that carry it. */
  const allowBypass = () => (vscode.workspace.getConfiguration('vineyard').get<boolean>('spawn.allowBypassPermissions', false) ? { allowBypassPermissions: true } : {});

  /** Wait briefly for a just-spawned session to report as managed, then open its chat. */
  const openWhenManaged = (machine: MachineView, sessionId: string) => {
    const id = `${machine.id}::${sessionId}`;
    const deadline = Date.now() + 15_000;
    const tryOpen = () => {
      const found = fleet.findAgent(id);
      if (found && found.agent.managed && !found.agent.managed.exited) {
        chats.open(found.machine, found.agent);
        return;
      }
      if (Date.now() < deadline) setTimeout(tryOpen, 400);
      else void vscode.window.showWarningMessage('Agent started but has not reported yet; it will appear in the tree shortly.');
    };
    tryOpen();
  };

  /** A live session on an online machine that Vineyard does not drive: the Claude pane, a terminal. */
  const canTakeOver = (a: AgentNode): boolean =>
    a.machine.online && a.agent.alive && a.agent.kind !== 'subagent' && !(a.agent.managed && !a.agent.managed.exited);

  /**
   * Bring an observed session under Vineyard's control: the daemon on that machine ends its process,
   * waits for it to exit and resumes the session as its own child, carrying over a question the
   * session was blocked on so it can be answered from the chat. Idle sessions and ones waiting on a
   * question lose nothing; a session mid-turn loses the running tool's output (Claude continues
   * without it), so those ask first. `auto` is the chat-open path: it offers to just watch instead.
   */
  const takeOverFlow = async (a: AgentNode, auto: boolean) => {
    if (!canTakeOver(a)) {
      chats.open(a.machine, a.agent);
      return;
    }
    const quiet = a.agent.state === 'idle' || a.agent.state === 'question';
    if (!quiet) {
      const what = a.agent.state === 'permission' ? 'The tool waiting for permission is dropped; Claude continues without it.' : "The turn in progress is cut short: the running tool's output is lost and Claude continues without it.";
      const pick = await vscode.window.showWarningMessage(
        `${agentLabel(a.agent)} on ${a.machine.name} is ${STATE_WORDS[a.agent.state] ?? a.agent.state}. Take it over now?`,
        { modal: true, detail: `${what} The pane or terminal it runs in loses the session; the transcript is kept and continues here.` },
        'Take over',
        ...(auto ? ['Just watch'] : []),
      );
      if (pick !== 'Take over') {
        if (pick === 'Just watch') chats.open(a.machine, a.agent);
        return;
      }
    }
    const res = await fleet.client.request<{ sessionId: string; recovered?: boolean }>('takeover', a.machine.id, { sessionId: a.agent.sessionId, ...allowBypass() }, 30_000);
    openWhenManaged(a.machine, res.sessionId);
  };

  cmd('vineyard.takeOver', async (node?: Node) => {
    const a = await agentOf(node);
    if (!a) return;
    sessionOnly(a, 'take over');
    if (a.agent.managed && !a.agent.managed.exited) throw new Error("That session is already under Vineyard's control.");
    if (!a.agent.alive) throw new Error('That session has exited; use Resume Under Vineyard Control instead.');
    await takeOverFlow(a, false);
  });

  /** Pick a workspace on a machine: a known one, or any path. Returns undefined when cancelled. */
  const workspaceOf = async (machine: MachineView, allowAll: boolean): Promise<string | undefined> => {
    const known = machine.entry.snapshot.workspaces.map((w) => w.path);
    const items: (vscode.QuickPickItem & { value: string })[] = known.map((p) => ({ label: basename(p), description: p, value: p }));
    if (allowAll) items.unshift({ label: '$(list-flat) All workspaces', description: 'every session on this machine', value: '*' });
    items.push({ label: '$(folder) Other path…', description: '', value: '' });
    const pick = await vscode.window.showQuickPick(items, { title: `Workspace on ${machine.name}`, ignoreFocusOut: true });
    if (!pick) return undefined;
    if (pick.value) return pick.value;
    return vscode.window.showInputBox({ title: 'Workspace path', prompt: `Absolute path on ${machine.name}`, ignoreFocusOut: true });
  };

  cmd('vineyard.newAgent', async (node?: Node) => {
    let machine: MachineView | undefined;
    let cwd: string | undefined;
    if (node?.kind === 'workspace' || node?.kind === 'agent') {
      machine = node.machine;
      cwd = pathOf(node);
    } else {
      machine = await machineOf(node);
      if (!machine) return;
      cwd = await workspaceOf(machine, false);
    }
    if (!machine || !cwd) return;
    await spawnFlow(machine, cwd);
  });

  interface SessionSummary {
    sessionId: string;
    cwd: string;
    mtime: number;
    title?: string;
    firstPrompt?: string;
    lastPrompt?: string;
    model?: string;
    gitBranch?: string;
    turns?: number;
  }

  // Resume any past session on a machine from its transcripts on disk, not just live agents.
  cmd('vineyard.reopenSessions', async (node?: Node) => {
    const machine = node?.machine ?? fleet.machines().find((m) => m.online && m.entry.snapshot.reopen);
    if (!machine?.entry.snapshot.reopen) {
      void vscode.window.showInformationMessage('No sessions are waiting to be reopened.');
      return;
    }
    await reopen.choose(machine);
  });

  cmd('vineyard.agentExchanges', () => exchanges.list());

  cmd('vineyard.resumeFromHistory', async (node?: Node) => {
    const machine = node?.machine ?? (await machineOf(undefined));
    if (!machine) return;
    if (!machine.online) throw new Error(`${machine.name} is offline`);
    const cwd = node?.kind === 'workspace' || node?.kind === 'agent' ? pathOf(node) : await workspaceOf(machine, true);
    if (cwd === undefined) return;
    const scope = cwd === '*' ? undefined : cwd;
    const { sessions } = await fleet.client.request<{ sessions: SessionSummary[] }>('sessions', machine.id, { cwd: scope, limit: 80 }, 30_000);
    if (!sessions.length) {
      void vscode.window.showInformationMessage(`No past sessions found${scope ? ` in ${basename(scope)}` : ''} on ${machine.name}.`);
      return;
    }
    const live = new Set(machine.entry.snapshot.agents.filter((a) => a.alive).map((a) => a.sessionId));
    const items = sessions.map((s) => ({
      label: `${live.has(s.sessionId) ? '$(circle-large-filled) ' : ''}${s.title || (s.firstPrompt && promptPreview(s.firstPrompt)) || s.sessionId.slice(0, 8)}`,
      description: [relativeTime(s.mtime), s.model ? shortModel(s.model) : '', s.gitBranch, s.turns ? `${s.turns} turn${s.turns === 1 ? '' : 's'}` : ''].filter(Boolean).join(' · '),
      detail: `${scope ? '' : tildify(s.cwd, machine.entry.snapshot.host.home) + '  ·  '}${s.lastPrompt && s.lastPrompt !== s.firstPrompt ? promptPreview(s.lastPrompt) : s.sessionId}`,
      s,
    }));
    const pick = await vscode.window.showQuickPick(items, { title: `Resume a session on ${machine.name}`, placeHolder: 'Newest first. Type to filter by title, prompt, branch or model.', matchOnDescription: true, matchOnDetail: true, ignoreFocusOut: true });
    if (!pick) return;
    if (live.has(pick.s.sessionId)) {
      const found = fleet.findAgent(`${machine.id}::${pick.s.sessionId}`);
      const ok = await vscode.window.showWarningMessage('That session is still running. Resuming it in a second process would have two writers on one transcript. Open its chat instead?', { modal: true }, 'Open chat', 'Resume anyway');
      if (!ok) return;
      if (ok === 'Open chat' && found) {
        chats.open(found.machine, found.agent);
        return;
      }
    }
    await spawnFlow(machine, pick.s.cwd, pick.s.sessionId);
  });

  cmd('vineyard.resumeManaged', async (node?: Node) => {
    const a = await agentOf(node);
    if (!a) return;
    sessionOnly(a, 'resume');
    if (a.agent.alive) {
      const ok = await vscode.window.showWarningMessage(`${agentLabel(a.agent)} is still running on ${a.machine.name}. Resuming it in a second process would have two writers on one transcript. Stop it there first, or continue anyway?`, { modal: true }, 'Continue anyway');
      if (!ok) return;
    }
    await spawnFlow(a.machine, a.agent.workspacePath, a.agent.sessionId);
  });

  // Ends any live session: managed ones through their control channel, others by terminating the
  // Claude Code process on that machine.
  cmd('vineyard.stopAgent', async (node?: Node) => {
    const a = await agentOf(node);
    if (!a || !a.agent.alive) return;
    sessionOnly(a, 'stop');
    const managed = !!a.agent.managed && !a.agent.managed.exited;
    const ok = await vscode.window.showWarningMessage(
      `${managed ? 'Stop' : 'Terminate'} ${agentLabel(a.agent)} on ${a.machine.name}?`,
      { modal: true, detail: managed ? 'The session ends cleanly; you can resume it later.' : 'The Claude Code process is sent SIGTERM (killed after 5 s if it ignores it). Its transcript stays on disk and can be resumed.' },
      managed ? 'Stop' : 'Terminate',
    );
    if (ok) await fleet.client.request(managed ? 'stop' : 'kill', a.machine.id, { sessionId: a.agent.sessionId }, 15_000);
  });

  // Sign a machine in to Claude from here: the daemon there runs `claude auth login`, we open its URL
  // in this browser and relay the code it shows back.
  cmd('vineyard.login', async (node?: Node) => {
    const machine = node?.machine ?? (await machineOf(undefined));
    if (!machine) return;
    if (!machine.online) throw new Error(`${machine.name} is offline`);
    const kind = await vscode.window.showQuickPick(
      [
        { label: 'Claude subscription', description: 'claude.ai account (Pro / Max / Team)', console: false },
        { label: 'Anthropic Console', description: 'API usage billing', console: true },
      ],
      { title: `Sign in to Claude on ${machine.name}`, ignoreFocusOut: true },
    );
    if (!kind) return;
    const start = await fleet.client.request<{ id: string; url: string }>('login', machine.id, { action: 'start', console: kind.console }, 60_000);
    await vscode.env.openExternal(vscode.Uri.parse(start.url));
    const code = await vscode.window.showInputBox({
      title: `Sign in on ${machine.name}`,
      prompt: 'Finish signing in in the browser that just opened, then paste the code it shows you here.',
      placeHolder: 'authorization code',
      ignoreFocusOut: true,
    });
    if (!code?.trim()) {
      await fleet.client.request('login', machine.id, { action: 'cancel', id: start.id }, 10_000).catch(() => undefined);
      return;
    }
    const res = await fleet.client.request<{ ok: boolean; message: string }>('login', machine.id, { action: 'code', id: start.id, code: code.trim() }, 150_000);
    void vscode.window.showInformationMessage(`Claude on ${machine.name}: ${res.message}`);
    fleet.refreshAll();
  });

  // Update Claude Code on a machine: its daemon runs `claude update`. That can outlast a relayed
  // request, so the daemon answers {done:false} every 40 s and we ask again until it has finished.
  cmd('vineyard.updateClaude', async (node?: Node) => {
    const machine = node?.machine ?? (await machineOf(undefined));
    if (!machine) return;
    if (!machine.online) throw new Error(`${machine.name} is offline`);
    type Reply = { done: boolean; message?: string; output?: string };
    const res = await vscode.window.withProgress(
      { location: vscode.ProgressLocation.Notification, title: `Updating Claude Code on ${machine.name}…` },
      async () => {
        const ask = (action: string) => fleet.client.request<Reply>('claudeupdate', machine.id, { action }, 55_000);
        let r = await ask('start').catch((err: unknown) => {
          const message = err instanceof Error ? err.message : String(err);
          throw new Error(/unknown op/.test(message) ? `${machine.name}'s daemon is too old to update Claude Code; update the daemon first.` : message);
        });
        while (!r.done) r = await ask('wait');
        return r;
      },
    );
    log.appendLine(`[claude update on ${machine.name}]\n${res.output ?? ''}`);
    void vscode.window.showInformationMessage(`Claude Code on ${machine.name}: ${res.message || 'update finished'}`);
  });

  cmd('vineyard.switchAccount', async (node?: Node) => {
    const machine = node?.machine ?? (await machineOf(undefined));
    if (machine) await switchAccount(fleet.client, machine);
    fleet.refreshAll();
  });

  // The web app's machines: those whose snapshot says it is running.
  const webMachineOf = async (node: Node | undefined): Promise<MachineView | undefined> => {
    if (node) return node.machine;
    const running = fleet.machines().filter((m) => m.online && m.entry.snapshot.webApp?.urls?.length);
    if (running.length === 1) return running[0];
    const pick = await vscode.window.showQuickPick(
      (running.length ? running : fleet.machines().filter((m) => m.online)).map((m) => ({ label: m.name, description: m.entry.snapshot.webApp?.urls?.[0] ?? 'web app not running', m })),
      { placeHolder: 'Machine whose web app the phone will open' },
    );
    return pick?.m;
  };
  cmd('vineyard.pairWebApp', async (node?: Node) => {
    const m = await webMachineOf(node);
    if (m) await webApp.pair(m);
  });
  cmd('vineyard.webAppDevices', async (node?: Node) => {
    const m = await webMachineOf(node);
    if (m) await webApp.devices(m);
  });

  cmd('vineyard.wakeMachine', async (node?: Node) => {
    const m = await machineOf(node);
    if (!m) return;
    if (m.online) {
      void vscode.window.showInformationMessage(`${m.name} is already awake.`);
      return;
    }
    const res = await fleet.client.request<{ awake: boolean; hardwareAddresses?: number }>('wake', undefined, { machineId: m.id, addr: '' }, 10_000);
    if (res.awake) return;
    void vscode.window.setStatusBarMessage(`Vineyard: waking ${m.name}${res.hardwareAddresses ? ' (Wake-on-LAN)' : ' (sleep-proxy nudge)'}…`, 8000);
    const online = await new Promise<boolean>((resolve) => {
      const done = (v: boolean) => {
        clearTimeout(t);
        sub.dispose();
        resolve(v);
      };
      const sub = fleet.onDidChange(() => fleet.machine(m.id)?.online && done(true));
      const t = setTimeout(() => done(false), 45_000);
    });
    if (online) void vscode.window.showInformationMessage(`${m.name} is awake.`);
    else void vscode.window.showWarningMessage(`${m.name} did not wake within 45 s. It may be powered off, on a different network, or not set to wake for network access.`);
  });

  cmd('vineyard.renameSession', async (node?: Node) => {
    const a = await agentOf(node);
    if (!a) return;
    sessionOnly(a, 'rename');
    const title = await vscode.window.showInputBox({ title: `Rename session on ${a.machine.name}`, value: a.agent.title || a.agent.name || '', prompt: 'New session title', ignoreFocusOut: true });
    if (!title?.trim()) return;
    await fleet.client.request('rename', a.machine.id, { sessionId: a.agent.sessionId, title: title.trim(), path: a.agent.transcriptPath || undefined, cwd: a.agent.workspacePath }, 20_000);
  });

  // Clearing out what Claude Code left behind. A session's removal takes its transcript, the
  // subagent transcripts beside it and the registry entry that keeps an exited session in the tree;
  // a project's takes that for every session in one workspace. Neither touches the workspace itself.
  interface Removed {
    transcripts: number;
    subagents: number;
    bytes: number;
  }
  const plural = (n: number, noun: string): string => `${n} ${noun}${n === 1 ? '' : 's'}`;
  const removedText = (r: Removed): string => {
    const size = r.bytes >= 1_000_000 ? `${(r.bytes / 1_000_000).toFixed(1)} MB` : `${Math.round(r.bytes / 1000)} kB`;
    const parts = [plural(r.transcripts, 'transcript')];
    if (r.subagents) parts.push(plural(r.subagents, 'subagent transcript'));
    return `${parts.join(' and ')}, ${size}`;
  };

  cmd('vineyard.removeTranscripts', async (node?: Node) => {
    const a = await agentOf(node);
    if (!a) return;
    sessionOnly(a, 'remove the transcripts of');
    if (a.agent.alive) throw new Error(`${agentLabel(a.agent)} is still running; stop it before removing its transcripts.`);
    const ok = await vscode.window.showWarningMessage(
      `Remove the transcripts of ${agentLabel(a.agent)}?`,
      {
        modal: true,
        detail: `Deletes the session's transcript and any subagent transcripts on ${a.machine.name}, and drops it from the fleet. It cannot be resumed or read afterwards, and this cannot be undone. Its workspace is untouched.`,
      },
      'Remove Transcripts',
    );
    if (!ok) return;
    const r = await fleet.client.request<Removed>('remove', a.machine.id, { sessionId: a.agent.sessionId, path: a.agent.transcriptPath || undefined, cwd: a.agent.workspacePath }, 20_000);
    void vscode.window.showInformationMessage(`Removed ${removedText(r)}.`);
  });

  cmd('vineyard.removeProject', async (node?: Node) => {
    if (node?.kind !== 'workspace') return;
    const { machine, workspace } = node;
    const name = basename(workspace.path);
    const live = workspace.agents.filter((x) => x.alive).length;
    if (live) throw new Error(`${plural(live, 'session')} still running in ${name}; stop ${live === 1 ? 'it' : 'them'} first.`);
    const ok = await vscode.window.showWarningMessage(
      `Remove Claude Code's history for ${name}?`,
      {
        modal: true,
        detail: `Deletes every transcript Claude Code kept for ${workspace.path} on ${machine.name}, so the workspace stops showing up in Vineyard. None of its past sessions can be resumed afterwards, and this cannot be undone. The folder and its files are untouched.`,
      },
      'Remove Project',
    );
    if (!ok) return;
    const r = await fleet.client.request<Removed>('remove', machine.id, { cwd: workspace.path }, 60_000);
    void vscode.window.showInformationMessage(`Removed ${removedText(r)} for ${name}.`);
  });

  cmd('vineyard.copySessionId', async (node?: Node) => {
    const a = await agentOf(node);
    if (a) await vscode.env.clipboard.writeText(a.agent.sessionId);
  });
  cmd('vineyard.copyPath', async (node?: Node) => {
    const p = node ? pathOf(node) : undefined;
    if (p) await vscode.env.clipboard.writeText(p);
  });

  void vscode.commands.executeCommand('setContext', 'vineyard.daemonState', client.state);
  client.start();
  updater.start();
}

export function deactivate(): void {}

function shellQuote(s: string): string {
  if (/^[A-Za-z0-9_\-./~]+$/.test(s)) return s;
  return `'${s.replace(/'/g, `'\\''`)}'`;
}
