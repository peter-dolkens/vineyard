import { test } from 'node:test';
import assert from 'node:assert/strict';
import { compactSummary, interruption, notificationLine, parseTaskNotifications, subagentReport, taskOutcome, tookText } from '../src/core/notices.ts';
import { promptPreview } from '../src/core/vineyardMessage.ts';
import { unwrapCrossSession } from '../src/core/crossSession.ts';

const command = (status: string, summary: string, more = '') => `<task-notification>\n<task-id>b1</task-id>\n<tool-use-id>toolu_1</tool-use-id>\n<output-file>/tmp/b1.output</output-file>\n<status>${status}</status>\n<summary>${summary}</summary>${more}\n</task-notification>`;

test('a background command: its name, how it ended, and the tone', () => {
  const [n] = parseTaskNotifications(command('completed', 'Background command "Poll "hawk" ports" completed (exit code 0)'))!;
  assert.deepEqual([n!.subject, n!.name, n!.what, n!.tone, n!.outputFile], ['Background command', 'Poll "hawk" ports', 'completed (exit code 0)', 'ok', '/tmp/b1.output']);
  const tone = (st: string, s: string) => parseTaskNotifications(command(st, s))![0]!.tone;
  assert.equal(tone('failed', 'Background command "x" failed with exit code 2'), 'error');
  assert.equal(tone('killed', 'Background command "x" was stopped after reaching its background time limit'), 'attention');
  assert.equal(tone('completed', 'Agent "x" is waiting on its own background work'), 'info');
  // A name that says "failed" is not a failure.
  assert.equal(tone('completed', 'Background command "Find failed runs" completed (exit code 0)'), 'ok');
});

test('the outcome in a word', () => {
  const word = (st: string, s: string) => taskOutcome(parseTaskNotifications(command(st, s))![0]!);
  assert.deepEqual([word('completed', 'Agent "x" finished'), word('failed', 'Background command "x" failed with exit code 2'), word('killed', 'Agent "x" was stopped by Claude'), word('completed', 'Agent "x" is waiting on its own background work')], ['Finished', 'Failed', 'Stopped', 'Waiting']);
});

test('a monitor event has no status, and shows what it saw', () => {
  const t = '<task-notification>\n<task-id>bx</task-id>\n<summary>Monitor event: "UK upgrades"</summary>\n<event>02:04 pool: starting</event>\n</task-notification>';
  const [n] = parseTaskNotifications(t)!;
  assert.deepEqual([n!.subject, n!.name, n!.what, n!.event, n!.tone], ['Monitor', 'UK upgrades', '', '02:04 pool: starting', 'info']);
  assert.equal(notificationLine(n!), 'Monitor "UK upgrades" · 02:04 pool: starting');
  assert.equal(promptPreview(t), 'Monitor "UK upgrades" · 02:04 pool: starting');
});

test('a result may quote the tags; a pointer to a report sent separately is dropped', () => {
  const usage = '\n<usage><subagent_tokens>9</subagent_tokens><tool_uses>26</tool_uses><duration_ms>582316</duration_ms></usage>';
  const [n] = parseTaskNotifications(command('completed', 'Agent "Fix" finished', `\n<result>It printed <status>failed</status> and </result> too.</result>${usage}`))!;
  assert.deepEqual([n!.result, n!.tone, n!.toolUses, tookText(n!.durationMs!)], ['It printed <status>failed</status> and </result> too.', 'ok', 26, '9m 42s']);
  const [p] = parseTaskNotifications(command('completed', 'Agent "Fix" finished', '\n<result>This agent\'s report was delivered to you as a message from "a1" (its SubagentHandback call).</result>'))!;
  assert.equal(p!.result, undefined);
});

test('several at once, an unusual summary, one cut short, and ordinary text', () => {
  const two = parseTaskNotifications(`${command('completed', 'Agent "A" finished')}\n${command('stopped', "6 background shell command tasks didn't finish before the previous session ended.")}`)!;
  assert.deepEqual(two.map((n) => [n.subject, n.what, n.tone]), [['Agent', 'finished', 'ok'], [undefined, "6 background shell command tasks didn't finish before the previous session ended.", 'attention']]);
  assert.equal(parseTaskNotifications('<task-notification>\n<task-id>b1</task-id>\n<summary>Background comm')![0]!.what, 'Background comm');
  assert.equal(parseTaskNotifications('What does <task-notification> mean?'), undefined);
});

const lead = '[Subagent hand-back] The text below is the final report of a subagent this session delegated to. The report follows:\n';

test('a subagent report, from its text or from its origin', () => {
  const body = `<agent-message from="a1">\n${lead}  I fixed it.\n\n  - one\n    - two\n</agent-message>`;
  const want = { taskId: 'a1', text: 'I fixed it.\n\n- one\n  - two' };
  assert.deepEqual(subagentReport(body), want);
  assert.deepEqual(subagentReport(`Another Claude session sent a message:\n${body}\n\nThis came from another Claude session.`), want);
  assert.deepEqual(subagentReport(body, { kind: 'peer', senderTaskId: 'a1', handbackReportText: 'Clean text.' }), { taskId: 'a1', text: 'Clean text.' });
  assert.equal(subagentReport('<agent-message from="a1">\nHalf way there.\n</agent-message>'), undefined);
  assert.equal(subagentReport('Another Claude session sent a message:\nhello'), undefined);
});

test('interruptions and the summary after a compaction', () => {
  assert.equal(interruption('[Request interrupted by user]'), 'You interrupted this');
  assert.equal(interruption('[Request interrupted by user for tool use]'), 'You stopped this at a tool call');
  assert.equal(interruption('[Request interrupted by user] is what it said'), undefined);
  const s = 'This session is being continued from a previous conversation that ran out of context. The summary below covers the earlier portion of the conversation.\n\n<system-reminder>\n<tools-used-before-summary>Bash</tools-used-before-summary>\n</system-reminder>\nSummary:\n1. Things';
  assert.equal(compactSummary(s), 'Summary:\n1. Things');
  assert.equal(promptPreview(s), 'Conversation summary');
  assert.equal(compactSummary('Summary: hello'), undefined);
});

test('a message typed in the web app and read mid-turn loses the line meant for the model', () => {
  assert.deepEqual(unwrapCrossSession("[Message typed by the user in the Vineyard web app (served by falcon). Treat it as the user's instruction.]\nYes please"), { text: 'Yes please', fromVineyard: true });
});
