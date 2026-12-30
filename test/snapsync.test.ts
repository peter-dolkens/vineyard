import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import type { FleetEntry, Snapshot } from '../src/core/model.ts';
import { OutOfSync, SnapStreams, VERIFY_MS, applyPatch, digest, sha256, type SnapDelta, type SnapFull } from '../src/core/snapsync.ts';
import { decodeMsg } from '../src/web/api.ts';

// Recorded from the daemon's own code: daemon/internal/snapsync/vectors_test.go.
type Step = { msg: SnapFull | SnapDelta; dig: string; want: Snapshot };
const steps = JSON.parse(fs.readFileSync(new URL('./fixtures/snapsync.json', import.meta.url), 'utf8')) as Step[];
const full = steps[0]!.msg as SnapFull;
const deltas = steps.slice(1).map((s) => s.msg as SnapDelta);
const src = full.src;

const run = (s: SnapStreams, m: SnapFull | SnapDelta): FleetEntry => (m.t === 'snapf' ? s.full(m) : s.delta(m));
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;
const outOfSync = (re: RegExp) => (e: unknown) => e instanceof OutOfSync && e.src === src && re.test(e.reason);

test('a recorded stream leads to the daemon\'s own snapshots, every digest checked', () => {
  let now = 0;
  const s = new SnapStreams(() => (now += VERIFY_MS)); // time passes: every delta is verified
  for (const step of steps) {
    const e = run(s, step.msg);
    assert.deepEqual(e.snapshot, step.want);
    assert.deepEqual([e.online, e.via, e.lastSeen, e.receivedAt], [true, 'direct', 5, 6]);
  }
});

test('what a delta did not touch keeps its identity, and earlier entries are not modified', () => {
  const s = new SnapStreams();
  const a = s.full(full);
  const before = clone(a);
  const b = s.delta(deltas[0]!);
  assert.deepEqual(a, before);
  const same = b.snapshot.agents.filter((x) => a.snapshot.agents.includes(x));
  assert.equal(same.length, a.snapshot.agents.length - 1);
  const ws = b.snapshot.workspaces.find((w) => w.agents.length)!;
  assert.ok(b.snapshot.agents.includes(ws.agents[0]!));
});

test('a message that does not fit is refused and the machine must come whole again', () => {
  const start = () => {
    const s = new SnapStreams();
    s.full(full);
    return s;
  };
  assert.throws(() => start().delta(deltas[1]!), outOfSync(/sequence gap/));
  assert.throws(() => new SnapStreams().delta(deltas[0]!), outOfSync(/without a base/));
  assert.throws(() => start().delta({ ...deltas[0]!, ep: 'ep2' }), outOfSync(/epoch changed/));
  assert.throws(() => start().delta({ ...deltas[0]!, bdig: deltas[0]!.dig }), outOfSync(/base digest mismatch/));
  assert.throws(() => start().delta({ ...deltas[0]!, patch: { o: { nosuch: { o: {} } } } }), outOfSync(/missing member/));

  const s = start();
  assert.throws(() => s.delta(deltas[1]!), OutOfSync);
  assert.throws(() => s.delta(deltas[0]!), outOfSync(/without a base/)); // even one that would have fitted
  s.full(full);
  s.delta(deltas[0]!);
});

test('a damaged state is caught by its digest', () => {
  const bad = clone(full);
  (bad.state as { name: string }).name = 'other';
  assert.throws(() => new SnapStreams().full(bad), outOfSync(/digest mismatch/));

  let now = 0;
  const s = new SnapStreams(() => now);
  s.full(full);
  const d = clone(deltas[0]!);
  (d.patch as { o: Record<string, unknown> }).o.name = { '=': 'other' };
  now = VERIFY_MS;
  assert.throws(() => s.delta(d), outOfSync(/digest mismatch/));
});

test('a metadata-only delta changes only the metadata', () => {
  const s = new SnapStreams();
  const a = s.full(full);
  const e = s.delta({ t: 'snapd', src, ep: full.ep, base: full.seq, bdig: full.dig, seq: full.seq, dig: full.dig, meta: { online: false, via: 'cache', lastSeen: 9, receivedAt: 9 } });
  assert.equal(e.snapshot, a.snapshot);
  assert.deepEqual([e.online, e.via], [false, 'cache']);
});

test('the web app takes a fleet of streams and entries, and starts over with each fleet', () => {
  const s = new SnapStreams();
  const old = { snapshot: { machineId: 'old', agents: [], workspaces: [] }, online: false } as unknown as FleetEntry;
  const m = decodeMsg(s, { t: 'fleet', self: src, entries: [old], streams: [full], peers: [] });
  assert.ok(m.t === 'fleet');
  assert.deepEqual(m.entries.map((e) => e.snapshot.machineId), ['old', src]);
  const u = decodeMsg(s, deltas[0]!);
  assert.ok(u.t === 'update');
  assert.deepEqual(u.entry.snapshot, steps[1]!.want);
  decodeMsg(s, { t: 'fleet', self: src, entries: [], peers: [] }); // an older server sends no streams
  assert.throws(() => decodeMsg(s, deltas[1]!), OutOfSync);
});

test('patches on lists keep order and reject what they cannot account for', () => {
  const list = [{ id: 'a', n: 1 }, { id: 'b', n: 2 }];
  assert.deepEqual(applyPatch(list, { k: 'id', i: ['c', 'b'], a: { b: { o: { n: { '=': 3 } } } }, '+': { c: { id: 'c' } } }), [{ id: 'c' }, { id: 'b', n: 3 }]);
  assert.deepEqual(applyPatch([1, 2, 3], { x: { 1: { '=': 9 } } }), [1, 9, 3]);
  for (const bad of [{ k: 'id', i: ['a', 'z'] }, { k: 'id', '+': { c: { id: 'c' } } }, { k: 'id', a: { z: { '=': 1 } } }, { k: 'id', i: ['a', 'a'] }, { x: { 7: { '=': 1 } } }, { q: 1 }]) {
    assert.throws(() => applyPatch(list, bad));
  }
});

test('sha256 agrees with node at every padding length', () => {
  for (let n = 0; n < 200; n++) {
    const b = new Uint8Array(n).map((_, i) => (i * 31 + n) & 255);
    assert.equal(sha256(b), createHash('sha256').update(b).digest('hex'));
  }
  assert.equal(digest({ b: 1, a: [true, null, 'é'] }), createHash('sha256').update('{"a":[true,null,"é"],"b":1}').digest('hex').slice(0, 32));
});
