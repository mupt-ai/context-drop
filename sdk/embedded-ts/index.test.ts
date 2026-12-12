import assert from 'node:assert/strict';
import { DatabaseSync } from 'node:sqlite';
import { test } from 'node:test';
import { EmbeddedDrop } from './index.ts';

const message = { id: '1', thread: 'plan', text: 'Ready?', to: ['b', 'c'] };

test('membership is per message, acknowledgments are per recipient, and IDs are per namespace', () => {
  const db = new DatabaseSync(':memory:');
  const drop = new EmbeddedDrop(db, 'one');
  const a = drop.register('a'), b = drop.register('b');
  assert.throws(() => a.send(message), /Unknown recipient/);
  assert.deepEqual(b.pending(), []);
  const c = drop.register('c');
  assert.deepEqual(drop.list(), ['a', 'b', 'c']);
  assert.ok(a.send(message));
  b.ack('1');
  assert.equal(a.send({ ...message, to: ['c', 'b'] }), false);
  assert.throws(() => a.send({ ...message, text: 'different' }), /Conflicting/);
  assert.deepEqual(b.pending(), []);
  assert.equal(c.pending('plan').length, 1);
  b.send({ ...message, id: '2', to: ['a'] });
  assert.deepEqual(c.history('plan').map(m => m.id), ['1']);
  assert.deepEqual(a.history('plan').map(m => m.from), ['a', 'b']);
  const other = new EmbeddedDrop(db, 'two');
  assert.deepEqual(other.register('c').history('plan'), []);
  other.register('b');
  assert.ok(other.register('a').send(message));
  assert.equal(new EmbeddedDrop(db, 'one').register('b').pending().length, 0);
  db.close();
});

test('delivery rolls back with host writes and hints never consume mail', async () => {
  const db = new DatabaseSync(':memory:');
  const drop = new EmbeddedDrop(db, 'one');
  const a = drop.register('a'), b = drop.register('b');
  drop.register('c');
  const hints: string[] = [];
  const stop = drop.onWake((who, thread) => hints.push(`${who}:${thread}`));
  db.exec('begin');
  a.send(message);
  db.exec('rollback');
  await Promise.resolve();
  assert.deepEqual(hints, []);
  assert.deepEqual(b.pending(), []);
  a.send(message);
  a.send(message);
  await Promise.resolve();
  assert.deepEqual(hints, ['b:plan', 'c:plan']);
  stop();
  a.send({ ...message, id: '2' });
  await Promise.resolve();
  assert.equal(hints.length, 2);
  assert.equal(b.pending().length, 2);
  db.close();
});
