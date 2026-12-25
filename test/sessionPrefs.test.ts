import { test } from 'node:test';
import assert from 'node:assert/strict';
import { SessionPrefStore, spawnChoices } from '../src/extension/sessionPrefs.ts';

/** In-memory stand-in for vscode.Memento. */
function memento() {
  const store = new Map<string, unknown>();
  return {
    keys: () => [...store.keys()],
    get: <T>(key: string, def?: T) => (store.has(key) ? (store.get(key) as T) : (def as T)),
    update: async (key: string, value: unknown) => void store.set(key, value),
  };
}

test('remembers model and effort per machine and workspace', async () => {
  const prefs = new SessionPrefStore(memento());
  assert.deepEqual(prefs.get('m1', '/a'), {});
  await prefs.remember('m1', '/a', { model: 'claude-opus-5' });
  await prefs.remember('m1', '/a', { effort: 'high' });
  assert.deepEqual(prefs.get('m1', '/a'), { model: 'claude-opus-5', effort: 'high' });
  assert.deepEqual(prefs.get('m1', '/b'), {});
  assert.deepEqual(prefs.get('m2', '/a'), {});
});

test('choosing the default forgets the field', async () => {
  const prefs = new SessionPrefStore(memento());
  await prefs.remember('m1', '/a', { model: 'claude-opus-5', effort: 'max' });
  await prefs.remember('m1', '/a', { model: '' });
  assert.deepEqual(prefs.get('m1', '/a'), { effort: 'max' });
  await prefs.remember('m1', '/a', { effort: '' });
  assert.deepEqual(prefs.get('m1', '/a'), {});
});

test('an undefined field leaves the memory alone', async () => {
  const prefs = new SessionPrefStore(memento());
  await prefs.remember('m1', '/a', { model: 'claude-sonnet-5' });
  await prefs.remember('m1', '/a', { effort: 'low', model: undefined });
  assert.deepEqual(prefs.get('m1', '/a'), { model: 'claude-sonnet-5', effort: 'low' });
});

const DEFAULTS = { model: 'claude-fable-5-1[1m]', effort: 'high', permissionMode: '' };

test('remembers the permission mode, but not plan or bypass', async () => {
  const prefs = new SessionPrefStore(memento());
  await prefs.remember('m1', '/a', { permissionMode: 'auto' });
  await prefs.remember('m1', '/a', { permissionMode: 'plan' });
  await prefs.remember('m1', '/a', { permissionMode: 'bypassPermissions' });
  assert.deepEqual(prefs.get('m1', '/a'), { permissionMode: 'auto' });
  await prefs.remember('m1', '/a', { permissionMode: 'default' });
  assert.deepEqual(prefs.get('m1', '/a'), { permissionMode: 'default' });
});

test('a choice keeps the settings default it was made against', async () => {
  const prefs = new SessionPrefStore(memento());
  await prefs.remember('m1', '/a', { model: 'opus[1m]' }, DEFAULTS);
  await prefs.remember('m1', '/a', { permissionMode: 'auto' }, DEFAULTS);
  assert.deepEqual(prefs.get('m1', '/a'), { model: 'opus[1m]', permissionMode: 'auto', basis: { model: 'claude-fable-5-1[1m]', permissionMode: '' } });
  await prefs.remember('m1', '/a', { model: '' }, DEFAULTS);
  assert.deepEqual(prefs.get('m1', '/a'), { permissionMode: 'auto', basis: { permissionMode: '' } });
});

test('reconcile forgets stale choices and backfills a missing basis', async () => {
  const prefs = new SessionPrefStore(memento());
  await prefs.remember('m1', '/a', { model: 'opus[1m]', effort: 'max' });
  await prefs.remember('m1', '/a', { permissionMode: 'auto' }, DEFAULTS);
  await prefs.reconcile('m1', '/a', ['permissionMode'], { ...DEFAULTS, permissionMode: 'acceptEdits' });
  assert.deepEqual(prefs.get('m1', '/a'), { model: 'opus[1m]', effort: 'max', basis: { model: 'claude-fable-5-1[1m]', effort: 'high' } });
  await prefs.reconcile('m1', '/a', ['model', 'effort'], DEFAULTS);
  assert.deepEqual(prefs.get('m1', '/a'), {});
});

test('a daemon that remembers choices gets the default mode apart from the picks', () => {
  assert.deepEqual(spawnChoices({ effort: 'medium' }, 'auto', 'v0.3.42'), { effort: 'medium', useChoices: true, defaultMode: 'auto' });
  assert.deepEqual(spawnChoices({ permissionMode: 'plan' }, 'auto', 'v0.4.0-dev.1'), { permissionMode: 'plan', useChoices: true, defaultMode: 'auto' });
  assert.deepEqual(spawnChoices({ effort: 'medium' }, 'auto', 'v0.3.41'), { effort: 'medium', permissionMode: 'auto' });
  assert.deepEqual(spawnChoices({}, 'auto'), { permissionMode: 'auto' });
});
