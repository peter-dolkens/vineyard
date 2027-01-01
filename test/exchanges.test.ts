import { test } from 'node:test';
import assert from 'node:assert/strict';
import { answerExchange, exchangeActions, exchangeNotice, exchangesOf, noticeDue, wantsNotice } from '../src/core/exchanges.ts';
import type { AgentExchange, Snapshot } from '../src/core/model.ts';

const machine = (name: string, sessionId: string, title: string, exchanges: AgentExchange[], online = true) => ({
  id: name, name, online, entry: { snapshot: { agents: [{ sessionId, title, alive: true }], exchanges } as unknown as Snapshot },
});
const pair = (x: Partial<AgentExchange> = {}): AgentExchange => ({ a: 's1', b: 's2', messages: 30, since: 100, ...x });

test('both machines reporting a pair make one exchange', () => {
  const fleet = [machine('barn', 's1', 'Hen', [pair()]), machine('forge', 's2', 'Smith', [pair({ messages: 60, since: 90 })])];
  const all = exchangesOf(fleet);
  assert.equal(all.length, 1);
  assert.deepEqual([all[0]!.messages, all[0]!.since, all[0]!.machines], [60, 90, ['barn', 'forge']]);
  assert.equal(exchangeNotice(fleet, all[0]!), '“Hen” on barn and “Smith” on forge have exchanged at least 60 messages since you last wrote to them.');
});

test('a stop on either side wins, and offline machines and ended sessions are left out', () => {
  const stopped = exchangesOf([machine('barn', 's1', 'Hen', [pair()]), machine('forge', 's2', 'Smith', [pair({ state: 'stopped' })])])[0]!;
  assert.equal(stopped.state, 'stopped');
  assert.equal(wantsNotice(stopped), false);
  assert.deepEqual(exchangeActions(stopped), ['allow']);
  assert.equal(exchangesOf([machine('barn', 's1', 'Hen', [pair()], false)]).length, 0);
  assert.equal(exchangesOf([machine('barn', 'other', 'Hen', [pair({ state: 'muted' })])]).length, 0);
});

test('an exchange is raised once, then each time it doubles or begins again', () => {
  const at = (x: Partial<AgentExchange>) => exchangesOf([machine('barn', 's1', 'Hen', [pair(x)])])[0]!;
  const first = noticeDue(at({}), undefined);
  assert.deepEqual(first, { since: 100, messages: 30 });
  assert.equal(noticeDue(at({}), first), undefined);
  assert.ok(noticeDue(at({ messages: 60 }), first));
  assert.ok(noticeDue(at({ since: 200 }), first));
  assert.equal(noticeDue(at({ state: 'muted' }), undefined), undefined);
  const paused = noticeDue(at({ state: 'paused', until: 900 }), first);
  assert.ok(paused);
  assert.equal(noticeDue(at({ state: 'paused', until: 900 }), paused), undefined);
});

test('the answer goes to both machines, and says where it did not arrive', async () => {
  const fleet = [machine('barn', 's1', 'Hen', [pair()]), machine('forge', 's2', 'Smith', []), machine('mill', 's3', 'Miller', [])];
  const x = exchangesOf(fleet)[0]!;
  const sent: string[] = [];
  assert.equal(await answerExchange(async (id, a) => void sent.push(`${id} ${a.a} ${a.b} ${a.action}`), fleet, x, 'stop'), undefined);
  assert.deepEqual(sent, ['barn s1 s2 stop', 'forge s1 s2 stop']);
  const partly = await answerExchange(async (id) => { if (id === 'forge') throw new Error('unknown op'); }, fleet, x, 'stop');
  assert.match(partly!, /except on forge \(unknown op\)/);
  await assert.rejects(answerExchange(async () => { throw new Error('no'); }, fleet, x, 'stop'), /no/);
});
