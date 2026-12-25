import type { ReopenOffer } from './model.ts';

/** "21 sessions were open when the daemon on forge stopped, 1 of them mid-task." */
export function reopenHeadline(offer: ReopenOffer, machine: string): string {
  const n = offer.sessions.length;
  const cut = offer.sessions.filter((s) => s.interrupted).length;
  const what = n === 1 ? '1 session was' : `${n} sessions were`;
  const mid = !cut ? '' : n === 1 ? ', mid-task' : `, ${cut} of them mid-task`;
  return `${what} open when Vineyard’s daemon on ${machine} stopped${mid}.`;
}
