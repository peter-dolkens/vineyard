import { test } from 'node:test';
import assert from 'node:assert/strict';
import { shouldSendTools, wantedHopLimit, wantedTools } from '../src/core/agentTools.ts';

test('settings map to the daemon tool groups, sorted', () => {
  assert.deepEqual(wantedTools(() => false), []);
  const on = new Set(['driveAgents', 'listMachines', 'sendFiles']);
  assert.deepEqual(wantedTools((s) => on.has(s)), ['drive', 'files', 'machines']);
});

test('only a newer, different choice is sent', () => {
  assert.equal(shouldSendTools({ tools: [], at: 0 }, ['drive'], 0), false, 'never chosen here');
  assert.equal(shouldSendTools({ tools: [], at: 0 }, ['drive'], 100), true);
  assert.equal(shouldSendTools({ tools: ['machines', 'drive'], at: 50 }, ['drive', 'machines'], 100), false, 'same set, any order');
  assert.equal(shouldSendTools({ tools: ['drive'], at: 200 }, [], 100), false, 'a later choice from another window wins');
  assert.equal(shouldSendTools({ tools: ['drive'], at: 50 }, [], 100), true);
  assert.equal(shouldSendTools(undefined, [], 100), false, 'old daemon, none wanted');
  assert.equal(shouldSendTools(undefined, ['drive'], 100), true, 'old daemon, some wanted: one try');
});

test('the hop limit is off unless asked for, and kept in range', () => {
  assert.equal(wantedHopLimit(false, 5), 0);
  assert.equal(wantedHopLimit(true, 5), 5);
  assert.equal(wantedHopLimit(true, 0), 1);
  assert.equal(wantedHopLimit(true, 1e9), 1000);
  assert.equal(wantedHopLimit(true, NaN), 5);
});

test('a changed hop limit is sent, once per choice', () => {
  const st = (at: number, hopLimit?: number) => ({ tools: ['drive'], at, hopLimit });
  assert.equal(shouldSendTools(st(50), ['drive'], 100, 0), false, 'never chosen is no limit already');
  assert.equal(shouldSendTools(st(50), ['drive'], 100, 5), true);
  assert.equal(shouldSendTools(st(50, 5), ['drive'], 100, 0), true, 'turned off again');
  assert.equal(shouldSendTools(st(50, 5), ['drive'], 100, 5), false);
  assert.equal(shouldSendTools(st(200), ['drive'], 100, 5), false, 'a later choice elsewhere wins');
  assert.equal(shouldSendTools(st(100), ['drive'], 100, 5), true, 'upgraded since the choice');
  assert.equal(shouldSendTools(st(100, 3), ['drive'], 100, 5), false, 'this choice is already held');
});
