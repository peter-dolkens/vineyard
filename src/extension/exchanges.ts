import * as vscode from 'vscode';
import {
  EXCHANGE_ACTIONS, answerExchange, exchangeActions, exchangeNotice, exchangeSessions, exchangeStatus, exchangeTitle, exchangesOf, noticeDue,
  type Exchange, type ExchangeAction, type Noticed,
} from '../core/exchanges.ts';
import type { FleetService } from './fleet.ts';

const KEY = 'vineyard.exchangesNoticed';

/**
 * Tells the user about agents that have been messaging each other for a long time without them, and
 * lets them stop or mute the pair. Each exchange is raised once per VS Code, and again each time it
 * doubles; the command lists them all, with those stopped or muted.
 */
export class ExchangeNotices implements vscode.Disposable {
  private readonly sub: vscode.Disposable;
  private readonly noticed = new Map<string, Noticed>();

  constructor(
    private readonly context: vscode.ExtensionContext,
    private readonly fleet: FleetService,
  ) {
    this.sub = vscode.Disposable.from(fleet.onDidChange(() => this.check()), vscode.window.onDidChangeWindowState(() => this.check()));
  }

  private check(): void {
    if (!vscode.window.state.focused) return; // one window asks, not all of them
    if (!vscode.workspace.getConfiguration('vineyard').get<boolean>('notify.longExchanges', true)) return;
    for (const x of exchangesOf(this.fleet.machines())) {
      if (!noticeDue(x, this.noticed.get(x.key))) continue;
      const stored = this.context.globalState.get<Record<string, Noticed>>(KEY, {});
      const due = noticeDue(x, stored[x.key]);
      this.noticed.set(x.key, due ?? stored[x.key]!);
      if (!due) continue; // another window said so
      // The newest 100 are plenty to remember.
      const keep = Object.entries(stored).filter(([k]) => k !== x.key).slice(-99);
      void this.context.globalState.update(KEY, Object.fromEntries([...keep, [x.key, due]]));
      void this.notify(x).catch((err) => vscode.window.showErrorMessage(`Vineyard: ${(err as Error).message}`));
    }
  }

  private async notify(x: Exchange): Promise<void> {
    const actions = exchangeActions(x);
    const pick = await vscode.window.showWarningMessage(exchangeNotice(this.fleet.machines(), x), 'View', ...actions.map((a) => EXCHANGE_ACTIONS[a]));
    if (pick === 'View') return this.view(x);
    const action = actions.find((a) => EXCHANGE_ACTIONS[a] === pick);
    if (action) await this.answer(x, action);
  }

  /** The command: every exchange, then what to do about the one picked. */
  async list(): Promise<void> {
    const all = exchangesOf(this.fleet.machines());
    if (!all.length) {
      void vscode.window.showInformationMessage('No agents have been messaging each other for long without you.');
      return;
    }
    const picked = await vscode.window.showQuickPick(all.map((x) => ({ label: exchangeTitle(this.fleet.machines(), x), detail: exchangeStatus(x), x })), { title: 'Agents Talking to Each Other' });
    if (!picked) return;
    const todo = await vscode.window.showQuickPick(
      [...exchangeActions(picked.x).map((a) => ({ label: EXCHANGE_ACTIONS[a], description: EXPLAIN[a], a })), { label: 'View', description: 'open one of the sessions', a: undefined }],
      { title: picked.label },
    );
    if (!todo) return;
    if (todo.a) await this.answer(picked.x, todo.a);
    else await this.view(picked.x);
  }

  private async view(x: Exchange): Promise<void> {
    const sessions = exchangeSessions(this.fleet.machines(), x);
    const s = sessions.length < 2 ? sessions[0] : (await vscode.window.showQuickPick(sessions.map((s) => ({ label: s.agent.title ?? s.agent.sessionId, description: s.machine.name, s })), { title: 'Open which session?' }))?.s;
    if (!s) return;
    const workspace = s.machine.entry.snapshot.workspaces.find((w) => w.path === s.agent.workspacePath);
    await vscode.commands.executeCommand('vineyard.showTranscript', { kind: 'agent', machine: s.machine, workspace, agent: s.agent });
  }

  private async answer(x: Exchange, action: ExchangeAction): Promise<void> {
    const partly = await answerExchange((id, args) => this.fleet.client.request('agentpair', id, args, 15_000), this.fleet.machines(), x, action);
    if (partly) void vscode.window.showWarningMessage(`Vineyard: ${partly}`);
  }

  dispose(): void {
    this.sub.dispose();
  }
}

const EXPLAIN: Record<ExchangeAction, string> = {
  stop: 'refuse messages between them until you allow them again',
  mute: 'let them carry on and say nothing for 30 days',
  allow: 'let them carry on, and say so if it gets long again',
};
