import { act, render, screen } from '@testing-library/react';
import { it, expect } from 'vitest';
import type { SnapshotMetadata } from '../../api/types';
import { useSessionStore } from '../../stores/useSessionStore';
import { cursor, snapshot } from '../../test-utils';
import { UpgradeBanner } from './UpgradeBanner';

it('keeps the staging warning across notice turnover and reconnect until the daemon clears it', () => {
  const warning = 'La préparation a échoué.';
  const { applySnapshot, applyFrame } = useSessionStore.getState();
  function delta(from: number, metadata: Partial<SnapshotMetadata>) {
    act(() => {
      applyFrame({
        kind: 'delta', from: cursor(from), cursor: cursor(from + 1),
        metadata, sessions: [], detail_changed: [], interned: {},
      });
    });
  }

  applySnapshot(snapshot([], { meta: { staging_warning: warning } }));
  render(<UpgradeBanner />);
  expect(screen.getByText(warning)).toBeVisible();

  delta(1, { notices: Array.from({ length: 32 }, (_, id) => ({ id, session_id: '', text: 'Notice' })) });
  expect(screen.getByText(warning)).toBeVisible();
  act(() => {
    useSessionStore.setState({ streamStatus: 'reconnecting' });
    applyFrame({ kind: 'reset_required' });
  });
  expect(screen.getByText('Reconnecting…')).toBeVisible();
  expect(screen.getByText(warning)).toBeVisible();

  const fresh = snapshot([], { sequence: 3, meta: { staging_warning: warning } });
  act(() => {
    applyFrame({ kind: 'snapshot', cursor: fresh.cursor, snapshot: fresh });
  });
  expect(screen.getByText(warning)).toBeVisible();
  delta(3, { staging_warning: '' });
  expect(screen.queryByText(warning)).toBeNull();
  delta(4, { staging_warning: warning });
  expect(screen.getByText(warning)).toBeVisible();
  act(() => applySnapshot(snapshot([], { sequence: 6 })));
  expect(screen.queryByText(warning)).toBeNull();
});
