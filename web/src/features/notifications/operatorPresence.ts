// Operator presence (AFK) for every control that shows or changes it: the
// Priority header, and the desktop app's title bar and AFK screen. The daemon
// owns presence. This module owns only the request in flight and its failure,
// so every control shows the same pending state, and it reports activity for
// auto-AFK wherever the person is in the app.

import { useEffect } from 'react';
import { create } from 'zustand';
import type { SnapshotMetadata } from '../../api/types';
import { useSessionStore } from '../../stores/useSessionStore';

/** What AFK does, worded as the terminal dashboard's AFK dialog words it. */
export const AFK_EXPLANATION =
  'While you are away, an agent that asks a question or needs permission is told that you are away and asked to do other useful work first. If it asks the same thing again, the request waits for you.';

interface PresenceRequest {
  away: boolean;
  /** The daemon's presence revision the request was made from. */
  from: number;
  /** The daemon accepted it; the snapshot that shows it may not have arrived. */
  accepted: boolean;
}

/** A request the daemon refused, and the presence it asked for. */
export interface PresenceFailure {
  away: boolean;
  message: string;
}

interface PresenceRequestState {
  request: PresenceRequest | null;
  /** The last refusal, and the presence revision its request was made from. */
  error: (PresenceFailure & { from: number }) | null;
}

const usePresenceRequest = create<PresenceRequestState>(() => ({ request: null, error: null }));

type Presence = Pick<SnapshotMetadata, 'operator_away' | 'operator_away_revision'> | null | undefined;

/**
 * Whether the person is shown as away. A request shows what it asked for
 * until the daemon has published a presence change after the one it was made
 * from, so a snapshot that predates the request cannot reopen (or close) the
 * AFK screen, while a new period started anywhere else still opens it.
 */
export function shownAway(meta: Presence, request: PresenceRequest | null): boolean {
  if (request && (!request.accepted || (meta?.operator_away_revision ?? 0) === request.from)) return request.away;
  return meta?.operator_away === true;
}

/**
 * Ask the daemon to set presence. Resolves with what went wrong, or null.
 * A request already in flight, or one that would not change what is shown,
 * does nothing.
 */
export async function setOperatorAway(away: boolean): Promise<string | null> {
  const { request } = usePresenceRequest.getState();
  const meta = useSessionStore.getState().meta;
  if ((request && !request.accepted) || shownAway(meta, request) === away) return null;
  // An older daemon publishes no revision: the request then shows only
  // until the daemon answers, as before revisions existed.
  const revision = meta?.operator_away_revision;
  const sent: PresenceRequest = { away, from: revision ?? 0, accepted: false };
  usePresenceRequest.setState({ request: sent, error: null });
  try {
    await useSessionStore.getState().dispatchAction({ action: 'set-operator-away', away });
    if (usePresenceRequest.getState().request === sent) {
      usePresenceRequest.setState({ request: revision === undefined ? null : { ...sent, accepted: true } });
    }
    return null;
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    if (usePresenceRequest.getState().request === sent) usePresenceRequest.setState({ request: null, error: { away, message, from: sent.from } });
    return message;
  }
}

export interface OperatorAway {
  away: boolean;
  /** The presence a request in flight asks for, or null. */
  pending: boolean | null;
  /** Why the last request failed, until presence changes after it. */
  error: PresenceFailure | null;
}

export function useOperatorAway(): OperatorAway {
  const daemonAway = useSessionStore(state => state.meta?.operator_away === true);
  const revision = useSessionStore(state => state.meta?.operator_away_revision);
  const request = usePresenceRequest(state => state.request);
  const error = usePresenceRequest(state => state.error);
  return {
    away: shownAway({ operator_away: daemonAway, operator_away_revision: revision }, request),
    pending: request && !request.accepted ? request.away : null,
    // A refusal belongs to the period it was made in: once presence changes
    // anywhere, a later AFK screen must not show it.
    error: error && (revision ?? 0) === error.from ? { away: error.away, message: error.message } : null,
  };
}

/**
 * Report trusted input as operator activity, throttled, while auto-AFK is on
 * and the person is not away. Mounted once by the app's shell, so any input
 * anywhere in the app resets the daemon's inactivity timer.
 */
export function useOperatorActivity(): void {
  const autoAfk = useSessionStore(state => (state.meta?.auto_afk_minutes ?? 0) > 0);
  const { away } = useOperatorAway();
  const enabled = autoAfk && !away;
  useEffect(() => {
    if (!enabled) return;
    let lastSent = 0;
    let inFlight = false;
    let dirty = false;
    let failed = false;
    let timer: number | undefined;

    function schedule() {
      if (!dirty || inFlight || failed || timer !== undefined) return;
      const wait = Math.max(0, 1000 - (Date.now() - lastSent));
      timer = window.setTimeout(() => {
        timer = undefined;
        send();
      }, wait);
    }

    function send() {
      if (!dirty || inFlight || failed) return;
      if (navigator.onLine === false) return;
      dirty = false;
      inFlight = true;
      lastSent = Date.now();
      useSessionStore
        .getState()
        .dispatchAction({ action: 'record-operator-activity' })
        .catch(() => {
          // A failed background signal must not surface once per keystroke.
          failed = true;
        })
        .finally(() => {
          inFlight = false;
          schedule();
        });
    }

    const observe = (event: Event) => {
      if (!event.isTrusted || failed) return;
      dirty = true;
      schedule();
    };

    const types = ['pointerdown', 'keydown', 'paste', 'input'] as const;
    for (const type of types) {
      document.addEventListener(type, observe, { capture: true, passive: true });
    }
    return () => {
      for (const type of types) {
        document.removeEventListener(type, observe, { capture: true });
      }
      if (timer !== undefined) window.clearTimeout(timer);
    };
  }, [enabled]);
}
