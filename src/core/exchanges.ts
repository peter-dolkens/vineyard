/**
 * Long exchanges between agents, as the user sees them. Each machine reports the pairs its own
 * sessions are in (Go: mesh/exchanges.go), so a pair across two machines is reported twice: this
 * merges the reports, words them, and sends the user's answer to every machine the pair concerns.
 */

import { agentLabel, findSession } from './format.ts';
import type { Agent, AgentExchange, Snapshot } from './model.ts';

interface Machine {
  id: string;
  name: string;
  online: boolean;
  entry: { snapshot: Snapshot };
}

export interface Exchange extends AgentExchange {
  /** Names both sessions for as long as they are talked about. */
  key: string;
  /** The machines that report it. */
  machines: string[];
}

export type ExchangeAction = 'stop' | 'mute' | 'allow';

const RANK = { '': 0, muted: 1, paused: 2, stopped: 3 } as const;

export function exchangesOf(machines: readonly Machine[]): Exchange[] {
  const out = new Map<string, Exchange>();
  for (const m of machines) {
    if (!m.online) continue;
    for (const e of m.entry.snapshot.exchanges ?? []) {
      const key = `${e.a}|${e.b}`;
      const had = out.get(key);
      if (!had) {
        out.set(key, { ...e, key, machines: [m.id] });
        continue;
      }
      had.machines.push(m.id);
      had.messages = Math.max(had.messages ?? 0, e.messages ?? 0) || undefined;
      had.since = Math.min(had.since ?? Infinity, e.since ?? Infinity);
      if (!Number.isFinite(had.since)) had.since = undefined;
      if (RANK[e.state ?? ''] > RANK[had.state ?? '']) had.state = e.state;
      had.until = Math.max(had.until ?? 0, e.until ?? 0) || undefined;
    }
  }
  // A pair the user stopped or muted outlives its sessions; it is only worth showing while one is there.
  return [...out.values()].filter((x) => [x.a, x.b].some((s) => s && findSession(machines, s)?.agent.alive));
}

/** Whether to put it to the user unasked: long or paused, and not already answered. */
export const wantsNotice = (x: Exchange): boolean => x.state === 'paused' || (!x.state && !!x.messages);

/** What was last said about a pair; the same exchange is raised again only when it has doubled. */
export interface Noticed {
  since: number;
  messages: number;
}

export function noticeDue(x: Exchange, before: Noticed | undefined): Noticed | undefined {
  if (!wantsNotice(x)) return undefined;
  if (x.state === 'paused') return before?.since === x.until ? undefined : { since: x.until ?? 0, messages: 0 };
  const now = { since: x.since ?? 0, messages: x.messages ?? 0 };
  return before && before.since === now.since && before.messages >= now.messages ? undefined : now;
}

function sessionName(machines: readonly Machine[], id: string): string {
  const s = findSession(machines, id);
  return s ? `“${agentLabel(s.agent)}” on ${s.machine.name}` : `session ${id.slice(0, 8)}`;
}

/** The pair's sessions that are still known, the ones a viewer can open. */
export function exchangeSessions<M extends Machine>(machines: readonly M[], x: AgentExchange): { agent: Agent; machine: M }[] {
  return [x.a, x.b].flatMap((id) => (id && findSession(machines, id)) || []);
}

/** "“Echidna” on frogmouth and “Traffic watch” on falcon" */
export function exchangeTitle(machines: readonly Machine[], x: AgentExchange): string {
  if (!x.a || !x.b) return `${sessionName(machines, x.a || x.b)}, starting new sessions`;
  return `${sessionName(machines, x.a)} and ${sessionName(machines, x.b)}`;
}

export function exchangeStatus(x: AgentExchange): string {
  const spawns = !x.a || !x.b;
  switch (x.state) {
    case 'stopped':
      return 'Stopped by you';
    case 'paused':
      return spawns ? 'Paused for 10 minutes: over 30 sessions in a minute' : 'Paused for 10 minutes: over 30 messages in a minute';
    case 'muted':
      return x.messages ? `Muted · at least ${x.messages} messages` : 'Muted';
    default:
      return `At least ${x.messages ?? 0} messages without you`;
  }
}

/** The same without the machines, for a narrow row. */
export function exchangeNames(machines: readonly Machine[], x: AgentExchange): string {
  const names = [x.a, x.b].filter(Boolean).map((id) => {
    const s = findSession(machines, id);
    return s ? agentLabel(s.agent) : id.slice(0, 8);
  });
  return names.join(' ↔ ');
}

/** The whole notice, for a toast. */
export function exchangeNotice(machines: readonly Machine[], x: AgentExchange): string {
  if (x.state === 'paused') return `Vineyard paused ${exchangeTitle(machines, x)}, which looked like a runaway loop.`;
  return `${exchangeTitle(machines, x)} have exchanged at least ${x.messages} messages since you last wrote to them.`;
}

export const EXCHANGE_ACTIONS: Record<ExchangeAction, string> = { stop: 'Stop', mute: 'Mute', allow: 'Allow' };

export function exchangeActions(x: AgentExchange): ExchangeAction[] {
  if (x.state === 'stopped') return ['allow'];
  if (x.state === 'paused') return ['stop', 'allow'];
  return x.state === 'muted' ? ['stop', 'allow'] : ['stop', 'mute'];
}

/**
 * Sends the answer to every machine either session is on. Throws when none took it; returns a
 * sentence when only some did.
 */
export async function answerExchange(
  request: (machine: string, args: { a: string; b: string; action: ExchangeAction }) => Promise<unknown>,
  machines: readonly Machine[],
  x: Exchange,
  action: ExchangeAction,
): Promise<string | undefined> {
  const ids = new Set([...x.machines, ...exchangeSessions(machines, x).map((s) => s.machine.id)]);
  const targets = machines.filter((m) => ids.has(m.id));
  const results = await Promise.allSettled(
    targets.map((m) => (m.online ? request(m.id, { a: x.a, b: x.b, action }) : Promise.reject(new Error(`${m.name} is offline`)))),
  );
  const failed = targets.flatMap((m, i) => {
    const r = results[i]!;
    return r.status === 'rejected' ? [{ m, why: (r.reason as Error).message }] : [];
  });
  if (!failed.length) return undefined;
  if (failed.length === targets.length) throw new Error(failed[0]!.why);
  return `Done, except on ${failed.map((f) => `${f.m.name} (${f.why})`).join(', ')}: messages arriving there are not affected.`;
}
