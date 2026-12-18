/**
 * When VS Code should tell a machine to turn its web app on or off (src/extension/webApp.ts). Each
 * choice carries the time it was made and a daemon keeps the later one, so this only decides whether
 * this window has something newer and different to say.
 */

import type { WebAppStatus } from './model.ts';

export interface WebAppWish {
  /** Whether the setting is on and confirmed in this VS Code install. */
  on: boolean;
  port: number;
  /** Machine names or ids to serve it on; empty means every machine. */
  machines: string[];
  /** Public address per machine name or id (vineyard.webApp.publicAddresses). */
  publicAddresses?: Record<string, string>;
}

function isMachine(key: string, machine: { id: string; name: string }): boolean {
  return key === machine.id || key.toLowerCase() === machine.name.toLowerCase();
}

/** Where this machine should serve the app: ":<port>", or "" for off. */
export function wantedListen(w: WebAppWish, machine: { id: string; name: string }): string {
  if (!w.on) return '';
  if (w.machines.length && !w.machines.some((x) => isMachine(x, machine))) return '';
  return `:${w.port}`;
}

/**
 * The public address this machine's app is reached at from outside, or "": only while it serves the
 * app. The daemon then also carries the mesh there, for members with no other way in.
 */
export function wantedPublic(w: WebAppWish, machine: { id: string; name: string }): string {
  if (!wantedListen(w, machine)) return '';
  for (const [k, v] of Object.entries(w.publicAddresses ?? {})) {
    if (isMachine(k, machine) && typeof v === 'string') return v.trim();
  }
  return '';
}

/**
 * Whether to send `listen` and `pub` (chosen at `at`) to a machine reporting `st`. A daemon older than
 * the web app reports nothing: asking it to stay off is pointless, asking it to turn on is worth one try.
 */
export function shouldSend(st: WebAppStatus | undefined, listen: string, at: number, pub = ''): boolean {
  if (!at) return false; // never chosen in this window
  if (!st) return listen !== '';
  if ((st.at ?? 0) >= at) return false; // decided later elsewhere, or already told
  return (st.listen ?? '') !== listen || (st.public ?? '') !== pub;
}
