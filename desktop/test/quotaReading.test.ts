import assert from 'node:assert/strict';
import { test } from 'node:test';
import { quotaBars } from '../../web/src/features/quota/quotaReading.ts';
import type { ViewerProfile } from '../../web/src/api/types.ts';

function profile(id: string, identity: string | undefined, remaining: number, refreshed: number): ViewerProfile {
  return {
    id,
    availability: { status: 'available' },
    capabilities_key: id,
    harness_kind: 'muse',
    quota: {
      summary: '',
      stale: false,
      refreshed_at_epoch_seconds: refreshed,
      has_error: false,
      account_identity_hash: identity,
      windows: [{ label: 'Week', reset_countdown_style: 'long', percent_used: 100 - remaining, projects_exhaustion_before_reset: false }],
    },
  };
}

test('profiles sharing a quota identity show one status-bar bar with the freshest reading', () => {
  const bars = quotaBars([
    profile('muse', 'same-account', 90, 100),
    profile('muse-native', 'same-account', 80, 200),
  ]);
  assert.equal(bars.length, 1);
  assert.equal(bars[0].label, 'muse');
  assert.deepEqual(bars[0].profiles, ['muse', 'muse-native']);
  assert.equal(bars[0].remaining, 80);
});

test('profiles with different or unknown identities keep their own bars', () => {
  const bars = quotaBars([
    profile('muse-work', 'work', 90, 100),
    profile('muse-personal', 'personal', 50, 100),
    profile('muse-unknown', undefined, 70, 100),
  ]);
  assert.deepEqual(bars.map(bar => [bar.label, bar.remaining]), [
    ['muse-work', 90],
    ['muse-personal', 50],
    ['muse-unknown', 70],
  ]);
});
