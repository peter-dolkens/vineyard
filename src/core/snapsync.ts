/**
 * The receiving end of the daemon's snapshot streams (Go: daemon/internal/snapsync), shared by the web
 * app and the VS Code extension. A machine's snapshot arrives whole once ("snapf") and then as deltas
 * ("snapd"). Each delta names the state it applies to by the source's epoch, sequence number and
 * digest; anything that does not fit throws OutOfSync, and the caller asks for a whole snapshot again.
 *
 * The digest is SHA-256 over a canonical form both languages produce byte for byte. It is computed here
 * for every whole snapshot, and for deltas at most every VERIFY_MS per machine: canonicalizing a large
 * machine takes a phone some milliseconds, and the sequence and base checks already catch lost messages.
 * The hash is written out below because browsers offer crypto.subtle only over HTTPS, and the web app is
 * often plain HTTP on a private network.
 */

import type { Agent, FleetEntry, Snapshot, Workspace } from './model.ts';

/** The capability a viewer's hello lists to get streams instead of whole snapshots. */
export const SNAP_CAP = 'snapd1';

export const VERIFY_MS = 30_000;

type Obj = Record<string, unknown>;

export interface EntryMeta {
  online: boolean;
  via: string;
  lastSeen: number;
  receivedAt: number;
}

export interface SnapFull {
  t: 'snapf';
  src: string;
  ep: string;
  seq: number;
  dig: string;
  state: unknown;
  meta?: EntryMeta;
}

export interface SnapDelta {
  t: 'snapd';
  src: string;
  ep: string;
  base: number;
  bdig: string;
  seq: number;
  dig: string;
  patch?: unknown;
  meta?: EntryMeta;
}

/** What we hold of a machine is not what the sender built on; `src` needs a whole snapshot. */
export class OutOfSync extends Error {
  readonly src: string;
  readonly reason: string;

  constructor(src: string, reason: string) {
    super(`${src}: ${reason}`);
    this.src = src;
    this.reason = reason;
  }
}

interface State {
  epoch: string;
  seq: number;
  digest: string;
  tree: unknown;
  snapshot: Snapshot;
  verifiedAt: number;
}

const own = (o: object, k: string): boolean => Object.prototype.hasOwnProperty.call(o, k);
const isObj = (v: unknown): v is Obj => typeof v === 'object' && v !== null && !Array.isArray(v);

/** Set an own member whatever its name; plain assignment to "__proto__" would change the prototype. */
function put(o: Obj, k: string, v: unknown): void {
  if (k === '__proto__') Object.defineProperty(o, k, { value: v, enumerable: true, configurable: true, writable: true });
  else o[k] = v;
}

/** The streams of one connection, by machine. */
export class SnapStreams {
  private states = new Map<string, State>();
  /** Expanded agents by their wire form: subtrees a delta did not touch keep their identity. */
  private expanded = new WeakMap<object, Agent>();

  private readonly now: () => number;

  constructor(now: () => number = Date.now) {
    this.now = now;
  }

  /** Forget everything, for a new connection. */
  reset(): void {
    this.states.clear();
  }

  drop(src: string): void {
    this.states.delete(src);
  }

  full(m: SnapFull): FleetEntry {
    this.states.delete(m.src);
    const got = digest(m.state);
    if (got !== m.dig) throw new OutOfSync(m.src, `digest mismatch in a full snapshot (state ${got}, sender said ${m.dig})`);
    return this.keep(m.src, m.state, m.ep, m.seq, m.dig, this.now(), m.meta);
  }

  delta(m: SnapDelta): FleetEntry {
    const held = this.states.get(m.src);
    try {
      if (!held) throw new Error(`delta from ${m.base} without a base`);
      if (m.ep !== held.epoch) throw new Error('epoch changed: the source restarted');
      if (m.base !== held.seq) throw new Error(`sequence gap: have ${held.seq}, delta from ${m.base}`);
      if (m.bdig !== held.digest) throw new Error(`base digest mismatch at ${held.seq}`);
      if (m.patch === undefined || m.patch === null) {
        if (m.seq !== m.base || m.dig !== held.digest) throw new Error(`empty delta that claims a change (${m.base}->${m.seq})`);
        return toEntry(held.snapshot, m.meta);
      }
      if (m.seq <= m.base) throw new Error(`delta does not move forward (${m.base}->${m.seq})`);
      const tree = applyPatch(held.tree, m.patch);
      let verifiedAt = held.verifiedAt;
      if (this.now() - verifiedAt >= VERIFY_MS) {
        const got = digest(tree);
        if (got !== m.dig) throw new Error(`digest mismatch (state ${got}, sender said ${m.dig})`);
        verifiedAt = this.now();
      }
      return this.keep(m.src, tree, m.ep, m.seq, m.dig, verifiedAt, m.meta);
    } catch (e) {
      this.states.delete(m.src);
      throw e instanceof OutOfSync ? e : new OutOfSync(m.src, e instanceof Error ? e.message : String(e));
    }
  }

  private keep(src: string, tree: unknown, epoch: string, seq: number, dig: string, verifiedAt: number, meta?: EntryMeta): FleetEntry {
    let snapshot: Snapshot;
    try {
      snapshot = this.expand(tree);
    } catch (e) {
      throw new OutOfSync(src, `cannot expand snapshot: ${e instanceof Error ? e.message : String(e)}`);
    }
    this.states.set(src, { epoch, seq, digest: dig, tree, snapshot, verifiedAt });
    return toEntry(snapshot, meta);
  }

  /** The wire shape back to the snapshot everything else uses (Go: shape.go describes both). */
  private expand(tree: unknown): Snapshot {
    if (!isObj(tree)) throw new Error('snapshot is not an object');
    const machine = String(tree.machineId ?? '');
    const cat = isObj(tree.cat) ? tree.cat : {};
    const out: Obj = { ...tree };
    delete out.cat;
    const byId = new Map<string, Agent>();
    const agents = Array.isArray(tree.agents) ? tree.agents.map((a) => this.expandAgent(a, machine, cat)) : [];
    for (const a of agents) byId.set(a.id, a);
    out.agents = agents;
    out.workspaces = Array.isArray(tree.workspaces) ? tree.workspaces.map((w) => expandWorkspace(w, machine, byId)) : [];
    return out as unknown as Snapshot;
  }

  private expandAgent(a: unknown, machine: string, cat: Obj): Agent {
    if (!isObj(a)) throw new Error('agent is not an object');
    const known = this.expanded.get(a);
    if (known) return known;
    const c: Obj = { ...a };
    if (!own(a, 'id')) {
      if (typeof a.sessionId !== 'string') throw new Error('agent without id or sessionId');
      c.id = `${machine}::${a.sessionId}`;
    }
    if (!own(a, 'machineId')) c.machineId = machine;
    if (isObj(a.managed)) {
      const m: Obj = { ...a.managed };
      for (const f of ['commands', 'models']) {
        const ref = m[`${f}Ref`];
        if (ref === undefined) continue;
        if (typeof ref !== 'string' || !own(cat, ref)) throw new Error(`agent ${String(c.id)} refers to a catalogue entry that is not in the snapshot`);
        delete m[`${f}Ref`];
        m[f] = cat[ref];
      }
      c.managed = m;
    }
    const parent = typeof a.transcriptPath === 'string' ? a.transcriptPath : '';
    if (parent && Array.isArray(a.subagents)) {
      const dir = `${parent.endsWith('.jsonl') ? parent.slice(0, -'.jsonl'.length) : parent}/subagents/agent-`;
      c.subagents = a.subagents.map((s: unknown) => (isObj(s) && !own(s, 'transcriptPath') && s.agentId ? { ...s, transcriptPath: `${dir}${String(s.agentId)}.jsonl` } : s));
    }
    const agent = c as unknown as Agent;
    this.expanded.set(a, agent);
    return agent;
  }
}

function toEntry(snapshot: Snapshot, meta: EntryMeta | undefined): FleetEntry {
  return { snapshot, online: meta?.online ?? false, via: meta?.via ?? '', lastSeen: meta?.lastSeen ?? 0, receivedAt: meta?.receivedAt ?? 0 };
}

function expandWorkspace(w: unknown, machine: string, byId: Map<string, Agent>): Workspace {
  if (!isObj(w)) throw new Error('workspace is not an object');
  const c: Obj = { ...w };
  if (!own(w, 'id')) {
    if (typeof w.path !== 'string') throw new Error('workspace without id or path');
    c.id = `${machine}::${w.path}`;
  }
  if (!own(w, 'machineId')) c.machineId = machine;
  if (own(w, 'agentIds')) {
    if (!Array.isArray(w.agentIds)) throw new Error('workspace agentIds is not an array');
    c.agents = w.agentIds.map((id: unknown) => {
      const a = byId.get(id as string);
      if (!a) throw new Error(`workspace ${String(c.id)} lists agent ${String(id)}, which is not in the snapshot`);
      return a;
    });
    delete c.agentIds;
  }
  return c as unknown as Workspace;
}

/** base with patch applied (Go: diff.go describes the forms). base is not modified. */
export function applyPatch(base: unknown, patch: unknown): unknown {
  if (!isObj(patch)) throw new Error('patch is not an object');
  if (own(patch, '=')) {
    only(patch, ['=']);
    return patch['='];
  }
  if (own(patch, 'k')) return applyKeyed(base, patch);
  if (own(patch, 'x')) return applyIndexed(base, patch);
  return applyObject(base, patch);
}

function only(p: Obj, members: string[]): void {
  for (const k of Object.keys(p)) if (!members.includes(k)) throw new Error(`unknown patch member "${k}"`);
}

function applyObject(base: unknown, p: Obj): Obj {
  if (!isObj(base)) throw new Error('object patch on a non-object');
  only(p, ['o', '-']);
  const out: Obj = { ...base };
  if (p['-'] !== undefined) {
    if (!Array.isArray(p['-'])) throw new Error('delete list is not an array');
    for (const k of p['-']) {
      if (typeof k !== 'string' || !own(out, k)) throw new Error(`delete of missing member "${String(k)}"`);
      delete out[k];
    }
  }
  if (p.o !== undefined) {
    if (!isObj(p.o)) throw new Error('member patches are not an object');
    for (const k of Object.keys(p.o)) {
      const sub = p.o[k];
      const has = own(out, k);
      if (!has && !(isObj(sub) && own(sub, '='))) throw new Error(`patch of missing member "${k}"`);
      put(out, k, applyPatch(has ? out[k] : undefined, sub));
    }
  }
  return out;
}

function applyIndexed(base: unknown, p: Obj): unknown[] {
  only(p, ['x']);
  if (!Array.isArray(base)) throw new Error('index patch on a non-array');
  if (!isObj(p.x)) throw new Error('index patches are not an object');
  const out = base.slice();
  for (const k of Object.keys(p.x)) {
    const i = Number(k);
    if (!Number.isInteger(i) || i < 0 || i >= out.length || String(i) !== k) throw new Error(`bad index "${k}"`);
    out[i] = applyPatch(out[i], p.x[k]);
  }
  return out;
}

function applyKeyed(base: unknown, p: Obj): unknown[] {
  only(p, ['k', 'i', 'a', '+']);
  if (!Array.isArray(base)) throw new Error('keyed patch on a non-array');
  const key = p.k;
  if (typeof key !== 'string' || !key) throw new Error('keyed patch without a key');
  const added = p['+'] ?? {};
  const patches = p.a ?? {};
  if (!isObj(added) || !isObj(patches)) throw new Error('element patches are not an object');
  const old = new Map<string, unknown>();
  for (const e of base) {
    const id = isObj(e) ? e[key] : undefined;
    if (typeof id !== 'string' || !id) throw new Error(`element without "${key}"`);
    if (old.has(id)) throw new Error(`duplicate ${key} "${id}"`);
    old.set(id, e);
  }
  let order: string[];
  if (p.i !== undefined) {
    if (!Array.isArray(p.i) || p.i.some((v) => typeof v !== 'string' || !v)) throw new Error('order is not a list of ids');
    order = p.i as string[];
    if (new Set(order).size !== order.length) throw new Error('order repeats an id');
  } else {
    if (Object.keys(added).length) throw new Error('elements added without an order');
    order = [...old.keys()];
  }
  let used = 0;
  const out = order.map((id) => {
    let v: unknown;
    if (own(added, id)) {
      if (old.has(id)) throw new Error(`added ${key} "${id}" already exists`);
      v = added[id];
      used++;
    } else {
      if (!old.has(id)) throw new Error(`unknown ${key} "${id}"`);
      v = old.get(id);
      if (!own(patches, id)) return v;
      v = applyPatch(v, patches[id]);
      used++;
    }
    if (!isObj(v) || v[key] !== id) throw new Error(`element "${id}" does not carry its id`);
    return v;
  });
  if (used !== Object.keys(added).length + Object.keys(patches).length) throw new Error('a patched or added element is not in the result');
  return out;
}

/** The canonical form: keys sorted by UTF-16 code units, no whitespace (Go: tree.go). */
export function canonical(v: unknown): string {
  if (Array.isArray(v)) return `[${v.map(canonical).join(',')}]`;
  if (isObj(v)) {
    const parts = Object.keys(v)
      .sort()
      .map((k) => `${JSON.stringify(k)}:${canonical(v[k])}`);
    return `{${parts.join(',')}}`;
  }
  return JSON.stringify(v) ?? 'null';
}

/** Hex SHA-256 of the canonical form, cut to 128 bits. */
export function digest(v: unknown): string {
  return sha256(new TextEncoder().encode(canonical(v))).slice(0, 32);
}

const K = /* @__PURE__ */ (() => {
  // The first 32 bits of the fractional parts of the cube roots of the first 64 primes.
  const k = new Uint32Array(64);
  let n = 0;
  for (let c = 2; n < 64; c++) {
    let prime = true;
    for (let d = 2; d * d <= c; d++) if (c % d === 0) prime = false;
    if (prime) k[n++] = (Math.cbrt(c) % 1) * 2 ** 32;
  }
  return k;
})();

export function sha256(data: Uint8Array): string {
  const h = new Uint32Array([0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a, 0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19]);
  const padded = new Uint8Array(((data.length + 8) >> 6) * 64 + 64);
  padded.set(data);
  padded[data.length] = 0x80;
  const view = new DataView(padded.buffer);
  view.setUint32(padded.length - 8, Math.floor(data.length / 2 ** 29));
  view.setUint32(padded.length - 4, (data.length << 3) >>> 0);
  const w = new Int32Array(64);
  for (let off = 0; off < padded.length; off += 64) {
    for (let i = 0; i < 16; i++) w[i] = view.getInt32(off + i * 4);
    for (let i = 16; i < 64; i++) {
      const x = w[i - 15]!;
      const y = w[i - 2]!;
      const s0 = ((x >>> 7) | (x << 25)) ^ ((x >>> 18) | (x << 14)) ^ (x >>> 3);
      const s1 = ((y >>> 17) | (y << 15)) ^ ((y >>> 19) | (y << 13)) ^ (y >>> 10);
      w[i] = (w[i - 16]! + s0 + w[i - 7]! + s1) | 0;
    }
    let a = h[0]! | 0, b = h[1]! | 0, c = h[2]! | 0, d = h[3]! | 0, e = h[4]! | 0, f = h[5]! | 0, g = h[6]! | 0, q = h[7]! | 0;
    for (let i = 0; i < 64; i++) {
      const s1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
      const t1 = (q + s1 + ((e & f) ^ (~e & g)) + K[i]! + w[i]!) | 0;
      const s0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
      const t2 = (s0 + ((a & b) ^ (a & c) ^ (b & c))) | 0;
      q = g; g = f; f = e; e = (d + t1) | 0; d = c; c = b; b = a; a = (t1 + t2) | 0;
    }
    h[0]! += a; h[1]! += b; h[2]! += c; h[3]! += d; h[4]! += e; h[5]! += f; h[6]! += g; h[7]! += q;
  }
  return [...h].map((x) => x.toString(16).padStart(8, '0')).join('');
}
