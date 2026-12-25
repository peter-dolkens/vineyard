import * as vscode from 'vscode';
import { basename } from '../core/format.ts';
import { reopenHeadline } from '../core/reopen.ts';
import type { FleetService, MachineView } from './fleet.ts';

const KEY = 'vineyard.reopenAsked';

/**
 * Asks whether to resume the sessions that were open when a machine's daemon stopped (a crash, a
 * reboot, the service being stopped). The daemon keeps the offer until someone answers it, here or in
 * another viewer; each offer is put to the user once per VS Code, and stays reachable from the command.
 */
export class ReopenPrompt implements vscode.Disposable {
  private readonly sub: vscode.Disposable;
  private readonly asked = new Set<string>();

  constructor(
    private readonly context: vscode.ExtensionContext,
    private readonly fleet: FleetService,
  ) {
    this.sub = vscode.Disposable.from(fleet.onDidChange(() => this.check()), vscode.window.onDidChangeWindowState(() => this.check()));
  }

  private check(): void {
    if (!vscode.window.state.focused) return; // one window asks, not all of them
    for (const m of this.fleet.machines()) {
      const offer = m.online ? m.entry.snapshot.reopen : undefined;
      if (!offer) continue;
      const id = `${m.id}@${offer.at}`;
      if (this.asked.has(id)) continue;
      this.asked.add(id);
      const before = this.context.globalState.get<Record<string, number>>(KEY, {});
      if (before[m.id] === offer.at) continue;
      void this.context.globalState.update(KEY, { ...before, [m.id]: offer.at });
      void this.ask(m).catch((err) => vscode.window.showErrorMessage(`Vineyard: ${(err as Error).message}`));
    }
  }

  private async ask(m: MachineView): Promise<void> {
    const offer = m.entry.snapshot.reopen!;
    const pick = await vscode.window.showInformationMessage(`${reopenHeadline(offer, m.name)} Reopen?`, 'Resume All', 'Choose…', 'Dismiss');
    if (pick === 'Resume All') await this.answer(m, offer.sessions.map((s) => s.sessionId));
    else if (pick === 'Choose…') await this.choose(m);
    else if (pick === 'Dismiss') await this.answer(m, []);
    // Closed without an answer: the offer stands, and "Reopen Sessions…" still shows it.
  }

  /** Pick which of the offered sessions to resume; the rest are dropped from the offer. */
  async choose(m: MachineView): Promise<void> {
    const offer = this.fleet.machine(m.id)?.entry.snapshot.reopen;
    if (!offer) throw new Error(`The sessions on ${m.name} have already been dealt with.`);
    const picks = await vscode.window.showQuickPick(
      offer.sessions.map((s) => ({ label: s.title || s.sessionId.slice(0, 8), description: `${basename(s.cwd)}${s.interrupted ? ' · cut off mid-task' : ''}`, picked: true, s })),
      { canPickMany: true, ignoreFocusOut: true, matchOnDescription: true, title: `Reopen sessions on ${m.name}`, placeHolder: 'Ticked sessions are resumed; the others stay in the history.' },
    );
    if (picks) await this.answer(m, picks.map((p) => p.s.sessionId));
  }

  private async answer(m: MachineView, sessionIds: string[]): Promise<void> {
    const res = await vscode.window.withProgress({ location: vscode.ProgressLocation.Window, title: 'Reopening sessions…' }, () =>
      this.fleet.client.request<{ resumed: string[]; failed?: Record<string, string> }>('reopen', m.id, { sessionIds }, 60_000),
    );
    const failed = Object.values(res.failed ?? {});
    if (failed.length) throw new Error(`${failed.length} of ${sessionIds.length} sessions on ${m.name} could not be resumed: ${failed[0]}`);
  }

  dispose(): void {
    this.sub.dispose();
  }
}
