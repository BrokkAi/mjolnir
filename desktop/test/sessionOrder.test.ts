import assert from 'node:assert/strict';
import { test } from 'node:test';
import { compareSessionCreation } from '../../web/src/features/conversation/sessionOrder.ts';

const row = (id: string, created_at: string) => ({ id, created_at });

test('sessions sort oldest first with an id tiebreak and unreadable timestamps last', () => {
  const rows = [
    row('b', '2026-01-01T00:00:00Z'),
    row('unreadable', 'not a timestamp'),
    row('offset', '2026-01-01T00:30:00+01:00'),
    row('a', '2026-01-01T00:00:00.900Z'),
    row('older', '2025-12-31T23:00:00Z'),
    row('c', '2026-01-01T00:00:00.100Z'),
  ];
  const expected = ['older', 'offset', 'a', 'b', 'c', 'unreadable'];
  assert.deepEqual([...rows].sort(compareSessionCreation).map(item => item.id), expected);
  assert.deepEqual([...rows].reverse().sort(compareSessionCreation).map(item => item.id), expected);
});
