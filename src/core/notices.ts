/**
 * What Claude Code itself puts into a session in the user's place: a background task's news, a
 * subagent's report, a prompt the session scheduled, the summary after a compaction, the mark an
 * interruption leaves. None of it was typed by a person, so the chat draws each as a note of its own.
 */

export interface TaskNotification {
  taskId: string;
  /** What the news is about, "Agent" or "Background command", when the summary has the usual form. */
  subject?: string;
  /** The task's own description. */
  name?: string;
  /** The rest of the summary: "completed (exit code 0)". The whole of it when the form is another. */
  what: string;
  tone: 'ok' | 'info' | 'attention' | 'error';
  /** The line a monitor reported. */
  event?: string;
  /** A subagent's final text, unless it only says that the report came separately. */
  result?: string;
  note?: string;
  outputFile?: string;
  durationMs?: number;
  toolUses?: number;
}

const OPEN = '<task-notification>';
/** Set by Claude Code when the report came as a message of its own (see subagentReport). */
const ELSEWHERE = /^This agent's report was delivered to you as a message from /;
const SUMMARY = /^(Agent|Background agent|Background command|Monitor event:|Monitor)\s+"([\s\S]*)"\s*([^"]*)$/;

/** The notifications a text is made of; undefined when it is something else. Cut short in a list, one still parses. */
export function parseTaskNotifications(text: string): TaskNotification[] | undefined {
  const t = text.trim();
  if (!t.startsWith(OPEN)) return undefined;
  return t.split(/<\/task-notification>\s*(?=<task-notification>|$)/).filter((p) => p.trim()).map(parseOne);
}

function parseOne(part: string): TaskNotification {
  // The result is free text and may quote any tag: take it out, by its last closing tag, before the rest is read.
  let head = part;
  let result: string | undefined;
  const from = part.indexOf('<result>');
  if (from >= 0) {
    const to = part.lastIndexOf('</result>');
    result = part.slice(from + '<result>'.length, to > from ? to : undefined).trim();
    head = part.slice(0, from) + (to > from ? part.slice(to) : '');
  }
  const tag = (name: string) => new RegExp(`<${name}>([\\s\\S]*?)(?:</${name}>|$)`).exec(head)?.[1]?.trim() || undefined;
  const num = (name: string) => Number(tag(name)) || undefined;
  const status = tag('status');
  const summary = tag('summary') ?? 'Background task';
  const m = SUMMARY.exec(summary);
  const what = m ? m[3]!.trim() : summary;
  return {
    taskId: tag('task-id') ?? '',
    subject: m?.[1]!.replace(/ event:$/, ''),
    name: m?.[2],
    what,
    tone: status === 'failed' || /\bfailed\b/.test(what) ? 'error' : status === 'killed' || status === 'stopped' ? 'attention' : status === 'completed' && !/\bis waiting\b/.test(what) ? 'ok' : 'info',
    event: tag('event'),
    result: result && !ELSEWHERE.test(result) ? result : undefined,
    note: tag('note'),
    outputFile: tag('output-file'),
    durationMs: num('duration_ms'),
    toolUses: num('tool_uses'),
  };
}

export interface SubagentReport {
  taskId: string;
  text: string;
}

const REPORT_LEAD = /^\[Subagent hand-back\][\s\S]*?The report follows:[ \t]*\n/;

/** The report a subagent of this session handed back; undefined for anything else, its progress messages included. */
export function subagentReport(text: string, origin?: any): SubagentReport | undefined {
  const m = /^(?:Another Claude session sent a message:\s*)?<agent-message from="([^"]*)"[^>]*>\s*/.exec(text.trim());
  const taskId = String(origin?.senderTaskId ?? m?.[1] ?? '');
  if (typeof origin?.handbackReportText === 'string' && origin.handbackReportText.trim()) return { taskId, text: origin.handbackReportText.trim() };
  if (!m) return undefined;
  const t = text.trim().slice(m[0].length);
  const end = t.lastIndexOf('</agent-message>');
  const body = end < 0 ? t : t.slice(0, end);
  if (!REPORT_LEAD.test(body)) return undefined;
  // Claude Code indents every line of the report by two spaces.
  return { taskId, text: body.replace(REPORT_LEAD, '').replace(/^ {2}/gm, '').trim() };
}

/** "[Request interrupted by user]" and its form for a tool call, as the chat says it. */
export function interruption(text: string): string | undefined {
  const m = /^\[Request interrupted by user( for tool use)?\]$/.exec(text.trim());
  return m ? (m[1] ? 'You stopped this at a tool call' : 'You interrupted this') : undefined;
}

const SUMMARY_LEAD = /^This session is being continued from a previous conversation that ran out of context\.[^\n]*\n*/;

/** The summary a compacted conversation goes on from, without the lead-in and tags meant for the model. */
export function compactSummary(text: string): string | undefined {
  const t = text.trim();
  if (!SUMMARY_LEAD.test(t)) return undefined;
  return t.replace(SUMMARY_LEAD, '').replace(/^<system-reminder>[\s\S]*?<\/system-reminder>\s*/, '').trim();
}

/** How the task stands, in a word; undefined for a monitor's event, which ends nothing. */
export function taskOutcome(n: TaskNotification): string | undefined {
  if (n.tone === 'info') return /\bis waiting\b/.test(n.what) ? 'Waiting' : undefined;
  return n.tone === 'ok' ? 'Finished' : n.tone === 'error' ? 'Failed' : 'Stopped';
}

/** A notification in one line: 'Agent "Fix the race" finished'. */
export function notificationLine(n: TaskNotification): string {
  return [n.subject, n.name && `"${n.name}"`, n.what, n.event && `· ${n.event}`].filter(Boolean).join(' ');
}

/** 582316 → "9m 42s". */
export function tookText(ms: number): string {
  const s = Math.round(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  return m < 60 ? `${m}m ${s % 60}s` : `${Math.floor(m / 60)}h ${m % 60}m`;
}
