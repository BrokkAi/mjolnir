// Operator presence (AFK) for every control that shows or changes it: the
// Priority header, and the desktop app's title bar and AFK screen. The daemon
// owns presence. This module owns only the request in flight and its failure,
// so every control shows the same pending state, and it reports activity for
// auto-AFK wherever the person is in the app.

import { useEffect } from 'react';
import { create } from 'zustand';
import { ApiError, currentApiSignIn, putOperatorAway, type ActionOptions } from '../../api/client';
import type { SnapshotMetadata } from '../../api/types';
import { t } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';

/** What AFK does, worded as the terminal dashboard's AFK dialog words it. */
export function afkExplanation(): string {
  return t(
    'While you are away, an agent that asks a question or needs permission is told that you are away and asked to do other useful work first. If it asks the same thing again, the request waits for you.',
  );
}

interface PresenceRequest {
  away: boolean;
  /** The daemon's presence revision the request was made from. */
  from: number;
  /** The daemon accepted it; the snapshot that shows it may not have arrived. */
  accepted: boolean;
  optimistic?: boolean;
  previous?: PresenceRequest | null;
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
  if (request && !request.accepted && request.optimistic === false) request = request.previous ?? null;
  if (request && (!request.accepted || (meta?.operator_away_revision ?? 0) === request.from)) return request.away;
  return meta?.operator_away === true;
}

interface QueuedIntent {
  signal?: AbortSignal;
  currentSignIn: () => boolean;
}

interface PresenceFlight {
  settled: Promise<{ outcome: 'accepted' | 'refused' | 'unknown'; winner?: QueuedIntent; suppressed?: string; result: string | null }>;
  manual?: QueuedIntent;
  automatic?: QueuedIntent;
}

/** The in-flight request chooses the latest still-valid queued intent. */
let inFlight: PresenceFlight | null = null;

/**
 * Ask the daemon to set presence. Resolves with what went wrong, or null.
 * A request that would not change what is shown does nothing; one that
 * contradicts a request still in flight, such as "I'm back" pressed while
 * going AFK, waits for that one to settle.
 */
export async function setOperatorAway(away: boolean, options?: ActionOptions & { optimistic?: boolean }): Promise<string | null> {
  if (options?.signal?.aborted) return null;
  usePresenceRequest.setState({ error: null });
  const { request } = usePresenceRequest.getState();
  if (request && !request.accepted && inFlight) {
    const flight = inFlight;
    const queued: QueuedIntent = { signal: options?.signal, currentSignIn: currentApiSignIn() };
    if (options?.optimistic === false) flight.automatic = queued;
    else {
      flight.manual = queued;
      flight.automatic = undefined;
    }
    const { outcome, winner, suppressed } = await flight.settled;
    if (winner !== queued || options?.signal?.aborted || !queued.currentSignIn()) return null;
    if (request.away !== away) return send(away, options);
    if (outcome !== 'refused') {
      const meta = useSessionStore.getState().meta;
      const confirmed = meta?.operator_away === away &&
        (meta.operator_away_revision === undefined || meta.operator_away_revision !== request.from);
      if (outcome === 'unknown' && suppressed !== undefined && !confirmed) {
        usePresenceRequest.setState({ error: { away, message: suppressed, from: meta?.operator_away_revision ?? 0 } });
        return suppressed;
      }
      return null;
    }
  }
  if (shownAway(useSessionStore.getState().meta, usePresenceRequest.getState().request) === away) return null;
  return send(away, options);
}

async function send(away: boolean, options?: ActionOptions & { optimistic?: boolean }): Promise<string | null> {
  // An older daemon publishes no revision: the request then shows only
  // until the daemon answers, as before revisions existed.
  const revision = useSessionStore.getState().meta?.operator_away_revision;
  const currentSignIn = currentApiSignIn();
  const current = usePresenceRequest.getState().request;
  const previous = current?.accepted ? current : null;
  const sent: PresenceRequest = { away, from: revision ?? 0, accepted: false, optimistic: options?.optimistic, previous };
  usePresenceRequest.setState({ request: sent, error: null });
  const retire = () => {
    if (usePresenceRequest.getState().request === sent) usePresenceRequest.setState({ request: previous, error: null });
  };
  const dispatched = putOperatorAway(away, options);
  const flight = {} as PresenceFlight;
  const finish = (outcome: 'accepted' | 'refused' | 'unknown', error?: unknown) => {
    const valid = (intent: QueuedIntent | undefined) => intent && !intent.signal?.aborted && intent.currentSignIn();
    const winner = valid(flight.automatic) ? flight.automatic : valid(flight.manual) ? flight.manual : undefined;
    if (inFlight === flight) inFlight = null;
    const cancelled = options?.signal?.aborted && error === options.signal.reason;
    const suppressed = outcome === 'unknown' && options?.signal?.aborted
      ? error instanceof Error ? error.message : String(error)
      : undefined;
    let result: string | null = null;
    if (outcome === 'accepted') {
      if (usePresenceRequest.getState().request === sent) {
        usePresenceRequest.setState({ request: revision === undefined ? null : { away, from: sent.from, accepted: true } });
      }
    } else {
      const meta = useSessionStore.getState().meta;
      const confirmed = meta?.operator_away === away &&
        (meta.operator_away_revision === undefined || meta.operator_away_revision !== sent.from);
      if (cancelled || !currentSignIn() || (options?.signal?.aborted && winner) || (options?.optimistic === false && confirmed)) {
        retire();
      } else {
        result = error instanceof Error ? error.message : String(error);
        if (usePresenceRequest.getState().request === sent) usePresenceRequest.setState({ request: previous, error: { away, message: result, from: meta?.operator_away_revision ?? 0 } });
      }
    }
    return { outcome, winner, suppressed, result };
  };
  flight.settled = dispatched.then(
    () => finish('accepted'),
    (error: unknown) => finish(
      (options?.signal?.aborted && error === options.signal.reason) ||
        (error instanceof ApiError && error.status >= 400 && error.status < 500 && error.status !== 408) ? 'refused' : 'unknown',
      error,
    ),
  );
  inFlight = flight;
  return (await flight.settled).result;
}

/** Whether a pending error still belongs to the current presence choice. */
export function presenceFailureCurrent(message: string): boolean {
  const error = usePresenceRequest.getState().error;
  return error?.message === message && error.from === (useSessionStore.getState().meta?.operator_away_revision ?? 0);
}

/** Whether the person is shown as away now, for code outside React. */
export function operatorAwayShown(): boolean {
  return shownAway(useSessionStore.getState().meta, usePresenceRequest.getState().request);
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

const frameActivity = new Set<() => void>();

/**
 * Trusted input in a frame whose events never reach this document, such as
 * the desktop app's terminal. The frame checks the input is trusted.
 */
export function noteFrameActivity(): void {
  for (const note of frameActivity) note();
}

/**
 * Report trusted input as operator activity, throttled, while auto-AFK is on
 * and the person is not away. Mounted once by the app's shell, so any input
 * anywhere in the app, framed shells included, resets the daemon's
 * inactivity timer.
 */
export function useOperatorActivity(): void {
  const autoAfk = useSessionStore(state => (state.meta?.auto_afk_minutes ?? 0) > 0);
  const { away } = useOperatorAway();
  const enabled = autoAfk && !away;
  useEffect(() => {
    if (!enabled) return;
    let lastSent = 0;
    let sending = false;
    let dirty = false;
    let failing = false;
    let timer: number | undefined;

    function schedule() {
      if (!dirty || sending || timer !== undefined) return;
      const wait = Math.max(0, 1000 - (Date.now() - lastSent));
      timer = window.setTimeout(() => {
        timer = undefined;
        send();
      }, wait);
    }

    function send() {
      if (!dirty || sending) return;
      if (navigator.onLine === false) return;
      dirty = false;
      sending = true;
      lastSent = Date.now();
      useSessionStore
        .getState()
        .dispatchAction({ action: 'record-operator-activity' })
        .then(() => {
          failing = false;
        })
        .catch((error: unknown) => {
          // The next input reports again, as during a daemon restart; say
          // so once per run of failures, not once per keystroke.
          if (!failing) console.warn('Could not report activity for auto-AFK:', error);
          failing = true;
        })
        .finally(() => {
          sending = false;
          schedule();
        });
    }

    const note = () => {
      dirty = true;
      schedule();
    };
    const observe = (event: Event) => {
      if (event.isTrusted) note();
    };

    const types = ['pointerdown', 'keydown', 'paste', 'input'] as const;
    for (const type of types) {
      document.addEventListener(type, observe, { capture: true, passive: true });
    }
    frameActivity.add(note);
    return () => {
      for (const type of types) {
        document.removeEventListener(type, observe, { capture: true });
      }
      frameActivity.delete(note);
      if (timer !== undefined) window.clearTimeout(timer);
    };
  }, [enabled]);
}
