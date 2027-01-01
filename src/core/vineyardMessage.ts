/**
 * What Vineyard itself puts into a session as a prompt: another agent's message, the reply of an agent
 * this one started or messaged, and the notice after a restart. The daemon wraps them in text the model
 * reads (Go: WrapAgentMessage in mesh/agenttools.go, push in agenttools/drive.go, interruptedPrompt in
 * mesh/resume.go, reopenPrompt in mesh/reopen.go); this takes that text apart for people.
 */

import { commandLine, parseCommandText } from './localCommand.ts';
import { compactSummary, interruption, notificationLine, parseTaskNotifications } from './notices.ts';

export type VineyardMessage =
  | { kind: 'message'; machine: string; session?: string; hops: number; body: string }
  | { kind: 'reply'; machine: string; session: string; status: string; body: string; detail?: string; notes: string[] }
  | { kind: 'notice'; title: string; reason?: string; body: string };

const HEAD = /^<vineyard-agent-(message|reply)((?:\s+[a-z-]+="(?:[^"\\]|\\.)*")*)\s*>[ \t]*\n?/;
const ATTR = /([a-z-]+)="((?:[^"\\]|\\.)*)"/g;
/** The sentence every reply ends with; what follows it says something about this one. */
const REPLY_TAIL = /^Delivered by Vineyard: the reply from an agent you started or messaged with its agent tools, not a message from your user\.\s*/;
/** Said to the agent after a finished reply; nothing a person needs to read. */
const NO_ANSWER = /^It needs no answer: message that agent again only if you need something more from it\.\s*/;
const RESTARTED = /^Vineyard restarted this session (.*?) ?while you were working, which cut your last step short\./;
const REOPENED = /^Vineyard's daemon stopped while you were working, which ended this session and cut your last step short\. The user has reopened it\./;

/** Attribute values are written with Go's %q. */
function unquote(v: string): string {
  try {
    return JSON.parse(`"${v}"`) as string;
  } catch {
    return v;
  }
}

/**
 * The Vineyard message a prompt is, or undefined for anything else. A prompt cut short (the lists keep
 * only its start) still parses: everything after the opening tag is then the body.
 */
export function parseVineyardMessage(text: string): VineyardMessage | undefined {
  const t = text.trim();
  const restarted = RESTARTED.exec(t);
  if (restarted) return { kind: 'notice', title: 'Vineyard restarted this session', reason: restarted[1] || undefined, body: t };
  if (REOPENED.test(t)) return { kind: 'notice', title: 'Session reopened after Vineyard stopped', body: t };

  const head = HEAD.exec(t);
  if (!head) return undefined;
  const attrs = new Map<string, string>();
  for (const m of head[2]!.matchAll(ATTR)) attrs.set(m[1]!, unquote(m[2]!));
  // The last closing tag: a body may quote one.
  const end = t.lastIndexOf(`</vineyard-agent-${head[1]}>`);
  let body = (end < 0 ? t.slice(head[0].length) : t.slice(head[0].length, end)).trim();

  if (head[1] === 'message') {
    return { kind: 'message', machine: attrs.get('from-machine') ?? '', session: attrs.get('from-session') || undefined, hops: Number(attrs.get('hops')) || 0, body };
  }
  const status = attrs.get('status') ?? '';
  let detail: string | undefined;
  if (status !== 'done') {
    // Why it stopped goes in brackets on the last line. A finished reply has none, and may well end so itself.
    const m = /(?:^|\n)\[([^\n]*)\]$/.exec(body);
    if (m) {
      detail = m[1];
      body = body.slice(0, m.index).trim();
    }
  }
  const tail = end < 0 ? '' : t.slice(end).replace(/^<[^>]*>\s*/, '').replace(REPLY_TAIL, '').replace(NO_ANSWER, '').trim();
  return { kind: 'reply', machine: attrs.get('machine') ?? '', session: attrs.get('session') ?? '', status, body, detail, notes: tail ? [tail] : [] };
}

/** How a reply's status reads, and how it is coloured. */
export function replyStatus(status: string): { label: string; tone: 'ok' | 'attention' | 'error' } {
  switch (status) {
    case 'done':
      return { label: 'Finished', tone: 'ok' };
    case 'permission':
      return { label: 'Needs permission', tone: 'attention' };
    case 'question':
      return { label: 'Asked a question', tone: 'attention' };
    case 'timeout':
      return { label: 'Still working', tone: 'attention' };
    case 'exited':
      return { label: 'Session ended', tone: 'error' };
    case 'error':
      return { label: 'Failed', tone: 'error' };
    default:
      return { label: status || 'Reply', tone: 'ok' };
  }
}

/** A prompt as one line of plain text for lists and tooltips. */
export function promptPreview(text: string): string {
  const m = parseVineyardMessage(text);
  if (!m) {
    const news = parseTaskNotifications(text);
    if (news?.length) return notificationLine(news[0]!);
    if (compactSummary(text) !== undefined) return 'Conversation summary';
    const stopped = interruption(text);
    if (stopped) return stopped;
    const c = parseCommandText(text);
    return c ? c.rest || commandLine(c) || c.output || text : text;
  }
  if (m.kind === 'notice') return m.reason ? `${m.title} ${m.reason}` : m.title;
  const from = m.kind === 'message' ? `Message from ${m.machine || 'another agent'}` : `Reply from ${m.machine || 'another agent'}`;
  const rest = m.body || (m.kind === 'reply' ? m.detail || replyStatus(m.status).label : '');
  return rest ? `${from}: ${rest}` : from;
}

/** A call to one of Vineyard's own tools, by its MCP name; undefined for any other tool. */
export function vineyardTool(name: string): string | undefined {
  return /^mcp__vineyard__([a-z_]+)$/.exec(name)?.[1];
}
