import { test } from 'node:test';
import assert from 'node:assert/strict';
import { reopenHeadline } from '../src/core/reopen.ts';

test('says how many sessions ended and how many were cut off', () => {
  const s = (sessionId: string, interrupted?: boolean) => ({ sessionId, cwd: '/a', interrupted });
  assert.equal(reopenHeadline({ at: 1, sessions: [s('a')] }, 'forge'), '1 session was open when Vineyard’s daemon on forge stopped.');
  assert.equal(reopenHeadline({ at: 1, sessions: [s('a', true)] }, 'forge'), '1 session was open when Vineyard’s daemon on forge stopped, mid-task.');
  assert.equal(reopenHeadline({ at: 1, sessions: [s('a', true), s('b')] }, 'forge'), '2 sessions were open when Vineyard’s daemon on forge stopped, 1 of them mid-task.');
});
