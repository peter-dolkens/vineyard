import { test } from 'node:test';
import assert from 'node:assert/strict';
import { commandLine, parseCommandText, settingCommand } from '../src/core/localCommand.ts';
import { promptPreview } from '../src/core/vineyardMessage.ts';

// As Claude Code 2.1.355 writes them, each on a line of its own.
const caveat = '<local-command-caveat>The command below was run directly in Claude Code, not sent to you as a request.</local-command-caveat>';
const model = '<command-name>/model</command-name>\n            <command-message>model</command-message>\n            <command-args>opus</command-args>';
const stdout = '<local-command-stdout>Set model to `opus (claude-opus-5-6)`</local-command-stdout>';

test('the lines of a /model change', () => {
  assert.deepEqual(parseCommandText(caveat), { caveat: true, rest: '' });
  const c = parseCommandText(model)!;
  assert.deepEqual(c, { caveat: false, rest: '', name: '/model', args: 'opus' });
  assert.equal(commandLine(c), '/model opus');
  assert.equal(settingCommand(c.name)?.label, 'Model');
  assert.deepEqual(parseCommandText(stdout), { caveat: false, rest: '', output: 'Set model to `opus (claude-opus-5-6)`' });
});

test('all of it in one text, with the prompt that followed', () => {
  const c = parseCommandText(`${caveat}\n${model}\n${stdout}\nshow me a sample`)!;
  assert.deepEqual([c.caveat, c.name, c.output, c.rest], [true, '/model', 'Set model to `opus (claude-opus-5-6)`', 'show me a sample']);
});

test('a skill puts its message first and may have no arguments', () => {
  const c = parseCommandText('<command-message>code-review</command-message>\n<command-name>/code-review</command-name>')!;
  assert.deepEqual([commandLine(c), c.output, settingCommand(c.name)], ['/code-review', undefined, undefined]);
});

test('colour codes go, an error is marked, and no output is not an error', () => {
  assert.equal(parseCommandText('<local-command-stdout>Set to \x1b[1mhigh\x1b[22m</local-command-stdout>')!.output, 'Set to high');
  assert.equal(parseCommandText('<local-command-stderr>no such model</local-command-stderr>')!.failed, true);
  const quiet = parseCommandText('<local-command-stdout></local-command-stdout>')!;
  assert.deepEqual([quiet.output, quiet.failed], ['', undefined]);
});

test('ordinary prompts are left alone', () => {
  for (const t of ['/model opus', 'what does <command-name>/model</command-name> mean?', 'hello', '']) assert.equal(parseCommandText(t), undefined);
  assert.equal(settingCommand('constructor'), undefined);
});

test('lists show the command, even cut short', () => {
  assert.equal(promptPreview(model), '/model opus');
  assert.equal(promptPreview('<command-message>code-review</command-mess…'), '/code-review');
  assert.equal(promptPreview(stdout), 'Set model to `opus (claude-opus-5-6)`');
});
