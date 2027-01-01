/**
 * The vineyard.agentTools settings: which of Vineyard's agent tools the sessions it starts get (the
 * daemon's `vineyardd mcp` server). Like the web app's setting, each choice carries when it was made
 * and a daemon keeps the later one, so this only decides whether a window has something newer and
 * different to tell a machine (src/extension/agentTools.ts sends it).
 */

import type { AgentToolsStatus } from './model.ts';

/** Setting name → the tool group the daemon knows it by (model.AgentTool* in Go). */
export const AGENT_TOOL_SETTINGS: Record<string, string> = {
  listMachines: 'machines',
  listWorkspaces: 'workspaces',
  listSessions: 'sessions',
  fetchTranscripts: 'transcripts',
  driveAgents: 'drive',
  sendFiles: 'files',
};

/** The tool groups that settings turn on, sorted as the daemon reports them. */
export function wantedTools(get: (setting: string) => boolean): string[] {
  return Object.entries(AGENT_TOOL_SETTINGS)
    .filter(([setting]) => get(setting))
    .map(([, tool]) => tool)
    .sort();
}

export const DEFAULT_MAX_HOPS = 5;
const MAX_HOPS = 1000; // as the daemon caps it

/** The hop limit the limitHops and maxHops settings ask for; 0 is no limit. */
export function wantedHopLimit(limitHops: boolean, maxHops: number): number {
  if (!limitHops) return 0;
  return Number.isFinite(maxHops) ? Math.min(Math.max(Math.round(maxHops), 1), MAX_HOPS) : DEFAULT_MAX_HOPS;
}

/**
 * Whether to send `tools` and `hopLimit` (chosen at `at`) to a machine reporting `st`. A daemon older than agent
 * tools reports nothing: asking it to keep none is pointless, asking for some is worth one try. One
 * upgraded since this same choice was made has the tools but not the limit, and still takes it.
 */
export function shouldSendTools(st: AgentToolsStatus | undefined, tools: string[], at: number, hopLimit = 0): boolean {
  if (!at) return false;
  if (!st) return tools.length > 0;
  const heldAt = st.at ?? 0;
  if (heldAt > at) return false;
  if (heldAt === at) return st.hopLimit === undefined && hopLimit > 0;
  if ((st.hopLimit ?? 0) !== hopLimit) return true;
  const have = [...(st.tools ?? [])].sort();
  return have.length !== tools.length || have.some((t, i) => t !== tools[i]);
}
