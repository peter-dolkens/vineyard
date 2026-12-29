import * as vscode from 'vscode';
import { promptPreview } from '../core/vineyardMessage.ts';
import type { Agent, AgentState, BackgroundTask, Subagent, Workspace } from '../core/model.ts';
import { STATE_PRIORITY, isBusy, isLongUnseen, needsAttention } from '../core/model.ts';
import { isDelegating, shownState, shownStateLabel, subagentActive, subagentChildren, subagentDescendants } from '../core/subagents.ts';
import { clock, taskActive, taskElapsed, taskLabel, taskStateLabel } from '../core/tasks.ts';
import { resetsIn, usageRows, usageWarning } from '../core/usage.ts';
import type { FleetService, MachineView } from './fleet.ts';
import { STATE_LABEL, agentLabel, basename, describeVia, duration, relativeTime, shortModel, subagentLabel, tildify, tokens } from '../core/format.ts';

export type Node = MachineNode | WorkspaceNode | AgentNode | SubagentNode | TaskNode;

export interface MachineNode {
  kind: 'machine';
  machine: MachineView;
}
export interface WorkspaceNode {
  kind: 'workspace';
  machine: MachineView;
  workspace: Workspace;
}
export interface AgentNode {
  kind: 'agent';
  machine: MachineView;
  workspace: Workspace;
  agent: Agent;
}
/** One Agent-tool invocation under `agent` (the session), possibly nested under another subagent. */
export interface SubagentNode {
  kind: 'subagent';
  machine: MachineView;
  workspace: Workspace;
  agent: Agent;
  sub: Subagent;
}
/** A shell command `agent` (the session) left running in the background. */
export interface TaskNode {
  kind: 'task';
  machine: MachineView;
  workspace: Workspace;
  agent: Agent;
  task: BackgroundTask;
}

function color(id: string): vscode.ThemeColor {
  return new vscode.ThemeColor(id);
}

export function stateIcon(state: AgentState): vscode.ThemeIcon {
  switch (state) {
    case 'question':
      return new vscode.ThemeIcon('question', color('notificationsWarningIcon.foreground'));
    case 'permission':
      return new vscode.ThemeIcon('shield', color('notificationsWarningIcon.foreground'));
    case 'working':
      return new vscode.ThemeIcon('loading~spin', color('charts.blue'));
    case 'thinking':
      return new vscode.ThemeIcon('lightbulb', color('charts.purple'));
    case 'tool':
      return new vscode.ThemeIcon('tools', color('charts.blue'));
    case 'shell':
      return new vscode.ThemeIcon('terminal', color('charts.orange'));
    case 'background':
      return new vscode.ThemeIcon('server-process', color('terminal.ansiCyan'));
    case 'idle':
      return new vscode.ThemeIcon('circle-large-filled', color('charts.green'));
    case 'done':
      return new vscode.ThemeIcon('pass', color('charts.green'));
    case 'exited':
      return new vscode.ThemeIcon('circle-slash', color('disabledForeground'));
    default:
      return new vscode.ThemeIcon('circle-outline', color('disabledForeground'));
  }
}

function dominantState(agents: Agent[]): AgentState | undefined {
  let best: AgentState | undefined;
  for (const a of agents) {
    if (!a.alive) continue;
    const st = shownState(a);
    if (!best || STATE_PRIORITY[st] < STATE_PRIORITY[best]) best = st;
  }
  return best;
}

/** A session's icon: its own state, or the agent glyph while it waits on its subagents. */
function agentIcon(a: Agent): vscode.ThemeIcon {
  if (!isDelegating(a)) return stateIcon(shownState(a) === 'background' ? 'background' : a.state);
  const st = shownState(a);
  return new vscode.ThemeIcon('hubot', color(st === 'working' ? 'charts.blue' : 'notificationsWarningIcon.foreground'));
}

function countByState(agents: Agent[]): string {
  const live = agents.filter((a) => a.alive);
  const attention = live.filter((a) => needsAttention(shownState(a))).length;
  const busy = live.filter((a) => isBusy(shownState(a))).length;
  const background = live.filter((a) => shownState(a) === 'background').length;
  const idle = live.length - attention - busy - background;
  const parts: string[] = [];
  if (attention) parts.push(`${attention} need${attention === 1 ? 's' : ''} you`);
  if (busy) parts.push(`${busy} working`);
  if (background) parts.push(`${background} running a task`);
  if (idle) parts.push(`${idle} idle`);
  return parts.join(' · ');
}

function machineIcon(m: MachineView): vscode.ThemeIcon {
  const base = m.local ? 'device-desktop' : 'server';
  if (!m.online) return new vscode.ThemeIcon(base, color('disabledForeground'));
  const agents = m.entry.snapshot.agents.filter((a) => a.alive);
  if (agents.some((a) => needsAttention(shownState(a)))) return new vscode.ThemeIcon(base, color('notificationsWarningIcon.foreground'));
  if (agents.some((a) => isBusy(shownState(a)))) return new vscode.ThemeIcon(base, color('charts.blue'));
  if (agents.some((a) => shownState(a) === 'background')) return new vscode.ThemeIcon(base, color('terminal.ansiCyan'));
  return new vscode.ThemeIcon(base, color('charts.green'));
}

export class FleetTree implements vscode.TreeDataProvider<Node> {
  private readonly _onDidChangeTreeData = new vscode.EventEmitter<Node | undefined>();
  readonly onDidChangeTreeData = this._onDidChangeTreeData.event;

  showHistorical: boolean;
  showExited: boolean;
  showFinishedSubagents: boolean;

  constructor(private readonly fleet: FleetService) {
    const c = vscode.workspace.getConfiguration('vineyard');
    this.showHistorical = c.get('showHistoricalWorkspaces', true);
    this.showExited = c.get('showExitedAgents', false);
    this.showFinishedSubagents = c.get('showFinishedSubagents', true);
    fleet.onDidChange(() => this.refresh());
  }

  refresh(): void {
    this._onDidChangeTreeData.fire(undefined);
  }

  private visibleAgents(w: Workspace): Agent[] {
    return this.showExited ? w.agents : w.agents.filter((a) => a.alive);
  }

  /**
   * Direct subagent children of a session (parentAgentId undefined) or of another subagent. With
   * finished ones hidden, a finished parent still shows while something under it is active.
   */
  private visibleSubagents(agent: Agent, parentAgentId?: string): Subagent[] {
    const kids = subagentChildren(agent.subagents, parentAgentId);
    if (this.showFinishedSubagents) return kids;
    return kids.filter((s) => subagentActive(s) || subagentDescendants(agent.subagents, s.agentId).some(subagentActive));
  }

  private subagentNodes(machine: MachineView, workspace: Workspace, agent: Agent, parentAgentId?: string): SubagentNode[] {
    return this.visibleSubagents(agent, parentAgentId).map((sub) => ({ kind: 'subagent', machine, workspace, agent, sub }));
  }

  /** Background tasks under a session; finished ones follow the same toggle as finished subagents. */
  private visibleTasks(agent: Agent): BackgroundTask[] {
    const tasks = agent.tasks ?? [];
    return this.showFinishedSubagents ? tasks : tasks.filter(taskActive);
  }

  private taskNodes(machine: MachineView, workspace: Workspace, agent: Agent): TaskNode[] {
    return this.visibleTasks(agent).map((task) => ({ kind: 'task', machine, workspace, agent, task }));
  }

  private sortMode(tier: 'machines' | 'workspaces' | 'agents', def: string): string {
    return vscode.workspace.getConfiguration('vineyard').get<string>(`sort.${tier}`, def);
  }

  /**
   * Every tier has a user-chosen order (vineyard.sort.*) with a stable name/id tie-break, so rows only
   * move when the chosen key changes, not on every snapshot.
   */
  getChildren(element?: Node): Node[] {
    if (!element) {
      const mode = this.sortMode('machines', 'status');
      const machines = [...this.fleet.machines()].sort((a, b) => {
        if (a.local !== b.local) return a.local ? -1 : 1; // this machine always first
        if (mode === 'status' && a.online !== b.online) return a.online ? -1 : 1;
        if (mode === 'recent') {
          const d = (b.entry.snapshot.at ?? 0) - (a.entry.snapshot.at ?? 0);
          if (d) return d;
        }
        return a.name.localeCompare(b.name) || a.id.localeCompare(b.id);
      });
      const hideAfter = vscode.workspace.getConfiguration('vineyard').get<number>('hideMachinesUnseenForDays', 30);
      return machines
        .filter((m) => !isLongUnseen({ local: m.local, online: m.online, lastSeen: m.entry.lastSeen || m.entry.snapshot.at }, hideAfter))
        .map((machine) => ({ kind: 'machine', machine }));
    }
    if (element.kind === 'machine') {
      const { machine } = element;
      const mode = this.sortMode('workspaces', 'name');
      return machine.entry.snapshot.workspaces
        .filter((w) => this.visibleAgents(w).length > 0 || (this.showHistorical && w.historyCount > 0))
        .sort((a, b) => {
          if (mode === 'attention') {
            const sa = dominantState(this.visibleAgents(a));
            const sb = dominantState(this.visibleAgents(b));
            if ((sa === undefined) !== (sb === undefined)) return sa === undefined ? 1 : -1;
            if (sa !== undefined && sb !== undefined && STATE_PRIORITY[sa] !== STATE_PRIORITY[sb]) return STATE_PRIORITY[sa] - STATE_PRIORITY[sb];
          }
          if (mode === 'recent' || mode === 'attention') {
            const d = (b.lastActivityAt ?? 0) - (a.lastActivityAt ?? 0);
            if (d) return d;
          }
          return basename(a.path).localeCompare(basename(b.path)) || a.path.localeCompare(b.path);
        })
        .map((workspace) => ({ kind: 'workspace', machine, workspace }));
    }
    if (element.kind === 'workspace') {
      const { machine, workspace } = element;
      const mode = this.sortMode('agents', 'recent');
      return this.visibleAgents(workspace)
        .sort((a, b) => {
          if (mode === 'attention') {
            const d = STATE_PRIORITY[a.state] - STATE_PRIORITY[b.state];
            if (d) return d;
          }
          if (mode === 'recent' || mode === 'attention') {
            const d = (b.startedAt ?? 0) - (a.startedAt ?? 0);
            if (d) return d;
          }
          return agentLabel(a).localeCompare(agentLabel(b)) || a.id.localeCompare(b.id);
        })
        .map((agent) => ({ kind: 'agent', machine, workspace, agent }));
    }
    if (element.kind === 'agent') {
      return [...this.subagentNodes(element.machine, element.workspace, element.agent), ...this.taskNodes(element.machine, element.workspace, element.agent)];
    }
    if (element.kind === 'subagent') {
      return this.subagentNodes(element.machine, element.workspace, element.agent, element.sub.agentId);
    }
    return [];
  }

  getParent(element: Node): Node | undefined {
    if (element.kind === 'subagent') {
      const { machine, workspace, agent, sub } = element;
      const parent = sub.parentAgentId ? agent.subagents?.find((s) => s.agentId === sub.parentAgentId) : undefined;
      return parent ? { kind: 'subagent', machine, workspace, agent, sub: parent } : { kind: 'agent', machine, workspace, agent };
    }
    if (element.kind === 'task') return { kind: 'agent', machine: element.machine, workspace: element.workspace, agent: element.agent };
    if (element.kind === 'agent') return { kind: 'workspace', machine: element.machine, workspace: element.workspace };
    if (element.kind === 'workspace') return { kind: 'machine', machine: element.machine };
    return undefined;
  }

  getTreeItem(node: Node): vscode.TreeItem {
    switch (node.kind) {
      case 'machine':
        return this.machineItem(node.machine);
      case 'workspace':
        return this.workspaceItem(node);
      case 'agent':
        return this.agentItem(node);
      case 'subagent':
        return this.subagentItem(node);
      case 'task':
        return this.taskItem(node);
    }
  }

  private machineItem(m: MachineView): vscode.TreeItem {
    const snap = m.entry.snapshot;
    const hasChildren = this.getChildren({ kind: 'machine', machine: m }).length > 0;
    const item = new vscode.TreeItem(m.name, hasChildren ? vscode.TreeItemCollapsibleState.Expanded : vscode.TreeItemCollapsibleState.None);
    item.id = `machine:${m.id}`;
    item.iconPath = machineIcon(m);
    // "-web" marks a machine serving the web app, for Pair a Phone and Web App Devices.
    item.contextValue = (m.local ? 'machine-local' : m.online ? 'machine' : 'machine-offline') + (m.online && m.entry.snapshot.webApp?.urls?.length ? '-web' : '');

    const live = snap.agents.filter((a) => a.alive);
    const limit = usageWarning(snap.usage);
    if (m.online) {
      item.description = !snap.hasClaude ? 'no Claude Code' : live.length ? countByState(live) : 'no agents';
      if (limit) item.description += ` · ${limit.rejected ? 'limit hit' : `${limit.row.percent}% of ${limit.row.label.toLowerCase()}`}`;
    } else {
      const seen = m.entry.lastSeen || snap.at;
      item.description = seen ? `offline · last seen ${relativeTime(seen)}` : m.peer?.lastError ? 'unreachable' : 'never seen';
    }

    const md = new vscode.MarkdownString('', true);
    md.appendMarkdown(`**${m.name}**${m.local ? ' (this machine)' : ''}  \n`);
    md.appendMarkdown(`\`${snap.listen || m.host}\`  \n`);
    if (snap.host.os) md.appendMarkdown(`${snap.host.os}/${snap.host.arch ?? ''}${snap.daemonVersion ? ` · vineyardd ${snap.daemonVersion}` : ''}  \n`);
    const nameOf = (id: string) => this.fleet.machine(id)?.name ?? id;
    md.appendMarkdown(m.online ? `$(pass) Online via ${describeVia(m.entry.via, nameOf)}` : `$(circle-slash) Offline`);
    if (m.entry.lastSeen) md.appendMarkdown(`  \nLast seen ${relativeTime(m.entry.lastSeen)}${!m.online && m.entry.via?.startsWith('reported:') ? `, ${describeVia(m.entry.via, nameOf)}` : ''}`);
    if (snap.at) md.appendMarkdown(`  \nSnapshot ${relativeTime(snap.at)}`);
    if (snap.uplink) md.appendMarkdown(`  \nNobody can connect to it; keeps an uplink to ${nameOf(snap.uplink)}`);
    if (snap.webApp?.error) md.appendMarkdown(`  \n$(warning) Web app could not start: ${escapeMd(snap.webApp.error)}`);
    else if (snap.webApp?.urls?.length) md.appendMarkdown(`  \n$(device-mobile) Web app at ${snap.webApp.urls[0]} · ${snap.webApp.devices ?? 0} paired device${snap.webApp.devices === 1 ? '' : 's'}${snap.webApp.mesh ? ` · public address ${escapeMd(snap.webApp.public ?? '')}` : ''}`);
    for (const w of snap.warnings ?? []) md.appendMarkdown(`  \n$(warning) ${escapeMd(w)}`);
    // Offline: why we cannot reach it. Relayed: why the direct path does not work.
    if (m.peer?.lastError && (!m.online || m.entry.via?.startsWith('relay:'))) md.appendMarkdown(`  \n$(warning) ${escapeMd(m.peer.lastError)}`);
    const rows = usageRows(snap.usage);
    if (rows.length) {
      md.appendMarkdown('\n\n**Usage**  \n');
      for (const r of rows) md.appendMarkdown(`${r.label}: ${r.percent}%${r.resetsAt ? ` · resets in ${resetsIn(r.resetsAt)}` : ''}  \n`);
      if (snap.usage?.at) md.appendMarkdown(`_as of ${relativeTime(snap.usage.at)}, from a session started by Vineyard_`);
    }
    item.tooltip = md;
    return item;
  }

  private workspaceItem(node: WorkspaceNode): vscode.TreeItem {
    const { workspace, machine } = node;
    const agents = this.visibleAgents(workspace);
    const item = new vscode.TreeItem(basename(workspace.path), agents.length ? vscode.TreeItemCollapsibleState.Expanded : vscode.TreeItemCollapsibleState.None);
    item.id = `workspace:${workspace.id}`;
    item.contextValue = agents.length ? 'workspace' : 'workspace-historical';
    const dom = dominantState(agents);
    if (dom) {
      item.iconPath = stateIcon(dom);
      item.description = countByState(agents);
    } else {
      item.iconPath = new vscode.ThemeIcon(workspace.openInIde ? 'folder-active' : 'folder', color('disabledForeground'));
      item.description = workspace.lastActivityAt ? `last ${relativeTime(workspace.lastActivityAt)}` : '';
    }
    const md = new vscode.MarkdownString('', true);
    md.appendMarkdown(`**${tildify(workspace.path, machine.entry.snapshot.host.home)}**  \n${machine.name}  \n`);
    if (workspace.openInIde) md.appendMarkdown(`$(vscode) Open in VS Code on ${machine.name}  \n`);
    md.appendMarkdown(`${agents.length} live agent${agents.length === 1 ? '' : 's'}, ${workspace.historyCount} transcript${workspace.historyCount === 1 ? '' : 's'} on disk`);
    item.tooltip = md;
    return item;
  }

  private agentItem(node: AgentNode): vscode.TreeItem {
    const { agent } = node;
    const subs = this.visibleSubagents(agent);
    const allSubs = agent.subagents ?? [];
    const activeSubs = allSubs.filter(subagentActive).length;
    const tasks = this.visibleTasks(agent);
    const activeTasks = (agent.tasks ?? []).filter(taskActive).length;
    const children = subs.length + tasks.length;
    const item = new vscode.TreeItem(agentLabel(agent), !children ? vscode.TreeItemCollapsibleState.None : activeSubs || activeTasks ? vscode.TreeItemCollapsibleState.Expanded : vscode.TreeItemCollapsibleState.Collapsed);
    item.id = `agent:${agent.id}`;
    const managedLive = !!agent.managed && !agent.managed.exited;
    item.contextValue = (agent.alive ? `agent-${agent.state}` : 'agent-exited') + (managedLive ? '-managed' : '');
    item.iconPath = agentIcon(agent);

    const bits: string[] = [shownStateLabel(agent)];
    if (managedLive) bits.push('managed');
    const model = shortModel(agent.model);
    if (model) bits.push(agent.effort ? `${model} · ${agent.effort}` : model);
    if (activeSubs && !isDelegating(agent)) bits.push(`${activeSubs} subagent${activeSubs === 1 ? '' : 's'} running`);
    if (activeTasks && shownState(agent) !== 'background') bits.push(`${activeTasks} background task${activeTasks === 1 ? '' : 's'}`);
    if (agent.lastActivityAt) bits.push(relativeTime(agent.lastActivityAt));
    item.description = bits.join(' · ');
    item.command = { command: 'vineyard.showTranscript', title: 'Show Transcript', arguments: [node] };

    const md = new vscode.MarkdownString('', true);
    md.appendMarkdown(`**${escapeMd(agentLabel(agent))}**  \n`);
    md.appendMarkdown(`$(${agentIcon(agent).id}) **${shownStateLabel(agent)}**`);
    if (isDelegating(agent) || shownState(agent) === 'background') md.appendMarkdown(` (its own turn has ended: ${STATE_LABEL[agent.state].toLowerCase()})`);
    if (agent.stateDetail) md.appendMarkdown(` — ${escapeMd(agent.stateDetail)}`);
    md.appendMarkdown('\n\n');
    const rows: [string, string | undefined][] = [
      ['Model', agent.model ? `${shortModel(agent.model)} (${agent.model})` : undefined],
      ['Effort', agent.effort],
      ['Mode', agent.permissionMode],
      ['Context', agent.contextTokens ? `${tokens(agent.contextTokens)} tokens` : undefined],
      ['Branch', agent.gitBranch],
      ['Session', agent.name ? `${agent.name} · ${agent.sessionId}` : agent.sessionId],
      ['PID', agent.pid ? String(agent.pid) : undefined],
      ['Client', [agent.entrypoint, agent.version].filter(Boolean).join(' ')],
      ['Uptime', agent.startedAt ? duration(Date.now() - agent.startedAt) : undefined],
      ['Last activity', agent.lastActivityAt ? relativeTime(agent.lastActivityAt) : undefined],
      ['Registry', agent.registryStatus],
      ['Subagents', allSubs.length ? `${activeSubs} running · ${allSubs.length} total` : undefined],
      ['Background tasks', agent.tasks?.length ? `${activeTasks} running · ${agent.tasks.length} total` : undefined],
    ];
    for (const [k, v] of rows) if (v) md.appendMarkdown(`${k}: ${escapeMd(v)}  \n`);
    if (agent.lastPrompt) {
      const prompt = promptPreview(agent.lastPrompt);
      md.appendMarkdown(`\n> ${escapeMd(prompt.slice(0, 300))}${prompt.length > 300 ? '…' : ''}\n`);
    }
    if (agent.pendingTools.length) {
      md.appendMarkdown('\nPending tools:  \n');
      for (const t of agent.pendingTools) md.appendMarkdown(`- \`${t.name}\`${t.summary ? ` ${escapeMd(t.summary)}` : ''}  \n`);
    }
    item.tooltip = md;
    return item;
  }

  private subagentItem(node: SubagentNode): vscode.TreeItem {
    const { agent, sub } = node;
    const kids = this.visibleSubagents(agent, sub.agentId);
    const activeBelow = subagentDescendants(agent.subagents, sub.agentId).some(subagentActive);
    const item = new vscode.TreeItem(subagentLabel(sub), !kids.length ? vscode.TreeItemCollapsibleState.None : activeBelow ? vscode.TreeItemCollapsibleState.Expanded : vscode.TreeItemCollapsibleState.Collapsed);
    item.id = `subagent:${agent.id}/${sub.agentId}`;
    item.contextValue = `subagent-${sub.state}`;
    item.iconPath = stateIcon(sub.state);

    const bits: string[] = [STATE_LABEL[sub.state]];
    if (sub.type) bits.push(sub.type);
    const model = shortModel(sub.model);
    if (model) bits.push(model);
    if (sub.background) bits.push('background');
    if (sub.lastActivityAt) bits.push(relativeTime(sub.lastActivityAt));
    item.description = bits.join(' · ');
    item.command = { command: 'vineyard.showTranscript', title: 'Show Transcript', arguments: [node] };

    const md = new vscode.MarkdownString('', true);
    md.appendMarkdown(`**${escapeMd(subagentLabel(sub))}**  \nSubagent of ${escapeMd(agentLabel(agent))}  \n`);
    md.appendMarkdown(`$(${stateIcon(sub.state).id}) **${STATE_LABEL[sub.state]}**`);
    if (sub.stateDetail) md.appendMarkdown(` — ${escapeMd(sub.stateDetail)}`);
    md.appendMarkdown('\n\n');
    const rows: [string, string | undefined][] = [
      ['Agent type', sub.type],
      ['Model', sub.model ? `${shortModel(sub.model)} (${sub.model})` : undefined],
      ['Run', sub.background ? 'in the background' : 'in the foreground (parent waits)'],
      ['Depth', sub.depth ? String(sub.depth) : undefined],
      ['Context', sub.contextTokens ? `${tokens(sub.contextTokens)} tokens` : undefined],
      ['Started', sub.startedAt ? relativeTime(sub.startedAt) : undefined],
      ['Last activity', sub.lastActivityAt ? relativeTime(sub.lastActivityAt) : undefined],
      ['Agent id', sub.agentId],
    ];
    for (const [k, v] of rows) if (v) md.appendMarkdown(`${k}: ${escapeMd(v)}  \n`);
    if (sub.pendingTools?.length) {
      md.appendMarkdown('\nPending tools:  \n');
      for (const t of sub.pendingTools) md.appendMarkdown(`- \`${t.name}\`${t.summary ? ` ${escapeMd(t.summary)}` : ''}  \n`);
    }
    item.tooltip = md;
    return item;
  }

  private taskItem(node: TaskNode): vscode.TreeItem {
    const { agent, task } = node;
    const running = taskActive(task);
    const item = new vscode.TreeItem(taskLabel(task), vscode.TreeItemCollapsibleState.None);
    item.id = `task:${agent.id}/${task.toolUseId}`;
    item.contextValue = `task-${task.state}`;
    item.iconPath = running ? new vscode.ThemeIcon('terminal', color('charts.blue')) : task.state === 'completed' ? new vscode.ThemeIcon('pass', color('charts.green')) : new vscode.ThemeIcon('error', color('errorForeground'));
    const bits = [task.kind || 'shell', taskStateLabel(task).toLowerCase()];
    const elapsed = taskElapsed(task);
    if (elapsed) bits.push(clock(elapsed));
    item.description = bits.join(' · ');
    // A task has no transcript of its own; open the session it belongs to.
    item.command = { command: 'vineyard.showTranscript', title: 'Show Transcript', arguments: [node] };

    const md = new vscode.MarkdownString('', true);
    md.appendMarkdown(`**${escapeMd(taskLabel(task))}**  \nBackground ${escapeMd(task.kind || 'shell')} command of ${escapeMd(agentLabel(agent))}  \n`);
    md.appendMarkdown(`$(${running ? 'terminal' : task.state === 'completed' ? 'pass' : 'error'}) **${taskStateLabel(task)}**\n\n`);
    const rows: [string, string | undefined][] = [
      ['Started', task.startedAt ? relativeTime(task.startedAt) : undefined],
      [running ? 'Running for' : 'Ran for', elapsed ? clock(elapsed) : undefined],
      ['Ended', task.endedAt ? relativeTime(task.endedAt) : undefined],
      ['Task id', task.taskId],
      ['Tool use', task.toolUseId],
    ];
    for (const [k, v] of rows) if (v) md.appendMarkdown(`${k}: ${escapeMd(v)}  \n`);
    item.tooltip = md;
    return item;
  }
}

function escapeMd(s: string): string {
  return s.replace(/[\\`*_{}[\]()#+\-!|<>]/g, (c) => `\\${c}`);
}
