// AFK requests against snapshots that arrive late, coalesced, or from a
// presence change another client made.

import { act, cleanup, renderHook } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { configureApi } from '../../../api/client';
import type { SnapshotMetadata } from '../../../api/types';
import { useSessionStore } from '../../../stores/useSessionStore';
import { metadata, mockFetch } from '../../../test-utils';
import { noteFrameActivity, presenceFailureCurrent, setOperatorAway, useOperatorActivity, useOperatorAway } from '../operatorPresence';

function signIn(overrides: Partial<SnapshotMetadata>) {
  useSessionStore.getState().handleSignedOut();
  useSessionStore.setState({ auth: 'signed_in', meta: metadata(overrides), sessionsById: {} });
}

/** What the stream does with a metadata delta. */
function publish(patch: Partial<SnapshotMetadata>) {
  act(() => useSessionStore.setState(state => ({ meta: { ...(state.meta as SnapshotMetadata), ...patch } })));
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe('operator presence', () => {
  it('cancels a refused presence request on unlock without sending a return', async () => {
    signIn({ operator_away: false, operator_away_revision: 2 });
    const lock = new AbortController();
    const fetchMock = mockFetch({
      '/api/v1/operator/away': () => new Response(null, { status: 503, headers: { 'x-mj-upgrade': 'pending' } }),
    });
    const { result } = renderHook(() => useOperatorAway());
    await act(async () => {
      const request = setOperatorAway(true, { signal: lock.signal, headers: { 'x-mj-desktop-lock': 'lock' } });
      await vi.waitFor(() => expect(fetchMock.calls).toHaveLength(1));
      lock.abort();
      expect(await request).toBeNull();
    });
    expect(fetchMock.calls).toHaveLength(1);
    expect(new Headers(fetchMock.calls[0]?.init?.headers).get('x-mj-desktop-lock')).toBe('lock');
    expect(result.current).toEqual({ away: false, pending: null, error: null });
  });

  it('serializes a relock and explicit return behind an admitted lock write', async () => {
    signIn({ operator_away: false, operator_away_revision: 2 });
    const answers: (() => void)[] = [];
    const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>(resolve => {
      answers.push(() => resolve(new Response(null, { status: 204 })));
    }) });
    const firstLock = new AbortController();
    const secondLock = new AbortController();
    const { result } = renderHook(() => useOperatorAway());
    let first!: Promise<string | null>;
    let second!: Promise<string | null>;
    let back!: Promise<string | null>;
    act(() => {
      first = setOperatorAway(true, { signal: firstLock.signal, optimistic: false });
      firstLock.abort();
      second = setOperatorAway(true, { signal: secondLock.signal, optimistic: false });
    });
    expect(answers).toHaveLength(1);
    expect(fetchMock.calls[0].init?.signal).toBeUndefined();
    expect(result.current.away).toBe(false);
    publish({ operator_away: true, operator_away_revision: 3 });
    expect(result.current.away).toBe(true);
    act(() => { back = setOperatorAway(false); });
    expect(answers).toHaveLength(1);
    await act(async () => { answers[0](); await first; await second; });
    await vi.waitFor(() => expect(answers).toHaveLength(2));
    expect(fetchMock.calls.map(call => JSON.parse(String(call.init?.body)).away)).toEqual([true, false]);
    await act(async () => { answers[1](); await back; });
    expect(result.current.away).toBe(false);
  });

  it.each([false, true])('reports an uncertain cancelled lock to its active replacement unless confirmed: %s', async confirmed => {
    const revision = confirmed ? 410 : 400;
    signIn({ operator_away: false, operator_away_revision: revision });
    let fail!: () => void;
    const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>((_resolve, reject) => {
      fail = () => reject(new TypeError('lost lock response'));
    }) });
    const firstLock = new AbortController();
    const nextLock = new AbortController();
    const { result } = renderHook(() => useOperatorAway());
    let first!: Promise<string | null>;
    let next!: Promise<string | null>;
    act(() => {
      first = setOperatorAway(true, { signal: firstLock.signal, optimistic: false });
      firstLock.abort();
      next = setOperatorAway(true, { signal: nextLock.signal, optimistic: false });
    });
    if (confirmed) publish({ operator_away: true, operator_away_revision: revision + 1 });
    await act(async () => {
      fail();
      expect(await first).toBeNull();
      expect(await next).toBe(confirmed ? null : 'lost lock response');
    });
    expect(fetchMock.calls).toHaveLength(1);
    expect(result.current.error).toEqual(confirmed ? null : { away: true, message: 'lost lock response' });
  });

  it.each(['network', 'refusal', 'confirmed', 'sign-in'])('handles a lock failure after unlock: %s', async outcome => {
    const revision = outcome === 'network' ? 500 : outcome === 'refusal' ? 510 : outcome === 'confirmed' ? 520 : 530;
    signIn({ operator_away: false, operator_away_revision: revision });
    let generation = 1;
    configureApi({ signIn: () => generation });
    try {
      let fail!: () => void;
      const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>((resolve, reject) => {
        fail = () => outcome === 'refusal' ? resolve(new Response('refused', { status: 409 })) : reject(new TypeError('lost response'));
      }) });
      const lock = new AbortController();
      const request = setOperatorAway(true, { signal: lock.signal, optimistic: false });
      lock.abort();
      if (outcome === 'confirmed') publish({ operator_away: true, operator_away_revision: revision + 1 });
      if (outcome === 'sign-in') generation++;
      fail();
      const failure = await request;
      if (outcome === 'network' || outcome === 'refusal') {
        expect(failure).toBe(outcome === 'network' ? 'lost response' : 'refused');
        expect(presenceFailureCurrent(failure!)).toBe(true);
        await setOperatorAway(false);
        expect(presenceFailureCurrent(failure!)).toBe(false);
      } else expect(failure).toBeNull();
      expect(fetchMock.calls).toHaveLength(1);
    } finally { configureApi({ signIn: () => 0 }); }
  });

  it('does not report an old lock failure when a newer manual choice owns the outcome', async () => {
    signIn({ operator_away: false, operator_away_revision: 540 });
    let fail!: () => void;
    const answers: (() => void)[] = [];
    const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>((resolve, reject) => {
      if (!fail) fail = () => reject(new TypeError('lost response'));
      else answers.push(() => resolve(new Response(null, { status: 204 })));
    }) });
    const lock = new AbortController();
    const first = setOperatorAway(true, { signal: lock.signal, optimistic: false });
    lock.abort();
    const manual = setOperatorAway(false);
    fail();
    expect(await first).toBeNull();
    await vi.waitFor(() => expect(answers).toHaveLength(1));
    answers[0]();
    expect(await manual).toBeNull();
    expect(fetchMock.calls).toHaveLength(2);
    expect(presenceFailureCurrent('lost response')).toBe(false);
  });

  it('retains a manual return when a later relock is cancelled', async () => {
    signIn({ operator_away: false, operator_away_revision: 300 });
    const answers: ((status: number) => void)[] = [];
    const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>(resolve => {
      answers.push(status => resolve(new Response(null, { status })));
    }) });
    const firstLock = new AbortController();
    const secondLock = new AbortController();
    const first = setOperatorAway(true, { signal: firstLock.signal, optimistic: false });
    publish({ operator_away: true, operator_away_revision: 301 });
    firstLock.abort();
    const back = setOperatorAway(false);
    const second = setOperatorAway(true, { signal: secondLock.signal, optimistic: false });
    secondLock.abort();
    expect(answers).toHaveLength(1);
    answers[0](204);
    await first;
    await second;
    await vi.waitFor(() => expect(answers).toHaveLength(2));
    expect(fetchMock.calls.map(call => JSON.parse(String(call.init?.body)).away)).toEqual([true, false]);
    answers[1](204);
    await back;
    publish({ operator_away: false, operator_away_revision: 302 });
  });

  it.each(['network', 'proxy', 'server', 'timeout'])('sends an explicit return after an uncertain %s response', async failure => {
    signIn({ operator_away: false, operator_away_revision: failure === 'network' ? 320 : failure === 'proxy' ? 330 : failure === 'server' ? 360 : 380 });
    const answers: ((status: number) => void)[] = [];
    let fail!: () => void;
    const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>((resolve, reject) => {
      answers.push(status => resolve(new Response(null, { status })));
      if (answers.length === 1) fail = () => failure === 'network' ? reject(new TypeError('lost response')) : answers[0](failure === 'proxy' ? 502 : failure === 'server' ? 500 : 408);
    }) });
    const going = setOperatorAway(true);
    const back = setOperatorAway(false);
    fail();
    expect(await going).toBeTruthy();
    await vi.waitFor(() => expect(answers).toHaveLength(2));
    expect(fetchMock.calls.map(call => JSON.parse(String(call.init?.body)).away)).toEqual([true, false]);
    answers[1](204);
    expect(await back).toBeNull();
  });

  it.each(['network', 'proxy', 'server', 'timeout'])('does not replay the same manual request after an uncertain %s response', async failure => {
    signIn({ operator_away: false, operator_away_revision: failure === 'network' ? 340 : failure === 'proxy' ? 350 : failure === 'server' ? 370 : 390 });
    let fail!: () => void;
    const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>((resolve, reject) => {
      fail = () => failure === 'network' ? reject(new TypeError('lost response')) : resolve(new Response(null, { status: failure === 'proxy' ? 502 : failure === 'server' ? 500 : 408 }));
    }) });
    const going = setOperatorAway(true);
    const repeated = setOperatorAway(true);
    fail();
    expect(await going).toBeTruthy();
    expect(await repeated).toBeNull();
    expect(fetchMock.calls).toHaveLength(1);
  });

  it('sends an active lock after an earlier manual Away fails', async () => {
    signIn({ operator_away: false, operator_away_revision: 310 });
    const answers: ((status: number) => void)[] = [];
    const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>(resolve => {
      answers.push(status => resolve(new Response(null, { status })));
    }) });
    const manual = setOperatorAway(true);
    const lock = new AbortController();
    const automatic = setOperatorAway(true, { signal: lock.signal, optimistic: false });
    expect(answers).toHaveLength(1);
    answers[0](409);
    expect(await manual).toBeTruthy();
    await vi.waitFor(() => expect(answers).toHaveLength(2));
    expect(fetchMock.calls.map(call => JSON.parse(String(call.init?.body)).away)).toEqual([true, true]);
    answers[1](204);
    expect(await automatic).toBeNull();
    publish({ operator_away: true, operator_away_revision: 311 });
  });

  it('cancels a refused lock retry and sends only the current lock', async () => {
    signIn({ operator_away: false, operator_away_revision: 5 });
    const lockA = new AbortController();
    const lockB = new AbortController();
    let finishB!: () => void;
    const fetchMock = mockFetch({ '/api/v1/operator/away': () =>
      fetchMock.calls.length === 1
        ? new Response(null, { status: 503, headers: { 'x-mj-upgrade': 'pending' } })
        : new Promise<Response>(resolve => { finishB = () => resolve(new Response(null, { status: 204 })); }),
    });
    const a = setOperatorAway(true, { signal: lockA.signal, optimistic: false });
    await vi.waitFor(() => expect(fetchMock.calls).toHaveLength(1));
    const b = setOperatorAway(true, { signal: lockB.signal, optimistic: false });
    lockA.abort();
    await a;
    await vi.waitFor(() => expect(fetchMock.calls).toHaveLength(2));
    finishB();
    await b;
    expect(fetchMock.calls.map(call => JSON.parse(String(call.init?.body)).away)).toEqual([true, true]);
    publish({ operator_away: true, operator_away_revision: 6 });
  });

  it('lets a repeated pending intent supersede a queued contrary press', async () => {
    signIn({ operator_away: false, operator_away_revision: 10 });
    let answer!: () => void;
    const fetchMock = mockFetch({
      '/api/v1/operator/away': () => new Promise<Response>(resolve => { answer = () => resolve(new Response(null, { status: 204 })); }),
    });
    const first = setOperatorAway(true);
    const back = setOperatorAway(false);
    const repeated = setOperatorAway(true);
    answer();
    expect(await repeated).toBeNull();
    expect(await first).toBeNull();
    expect(await back).toBeNull();
    expect(fetchMock.calls).toHaveLength(1);
    publish({ operator_away: true, operator_away_revision: 11 });
  });

  it.each([60, undefined])('shows only confirmed Away during a lock request (revision %s)', async revision => {
    signIn({ operator_away: false, operator_away_revision: revision });
    let answer!: () => void;
    const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>(resolve => {
      answer = () => resolve(new Response(null, { status: 204 }));
    }) });
    const lock = new AbortController();
    const { result } = renderHook(() => useOperatorAway());
    let request!: Promise<string | null>;
    act(() => { request = setOperatorAway(true, { signal: lock.signal, optimistic: false }); });
    expect(result.current).toEqual({ away: false, pending: true, error: null });
    act(() => lock.abort());
    expect(result.current.away).toBe(false);
    await act(async () => { answer(); await request; });
    expect(fetchMock.calls).toHaveLength(1);
    publish({ operator_away: true, operator_away_revision: revision === undefined ? undefined : revision + 1 });
    expect(result.current.away).toBe(true);
    let back!: Promise<string | null>;
    act(() => { back = setOperatorAway(false); });
    expect(fetchMock.calls).toHaveLength(2);
    await act(async () => { answer(); await back; });
  });

  it('shows the persisted lock request while waiting for its snapshot', async () => {
    signIn({ operator_away: false, operator_away_revision: 65 });
    let answer!: () => void;
    mockFetch({ '/api/v1/operator/away': () => new Promise<Response>(resolve => {
      answer = () => resolve(new Response(null, { status: 204 }));
    }) });
    const { result } = renderHook(() => useOperatorAway());
    let request!: Promise<string | null>;
    act(() => { request = setOperatorAway(true, { optimistic: false }); });
    expect(result.current.away).toBe(false);
    await act(async () => { answer(); await request; });
    expect(result.current).toEqual({ away: true, pending: null, error: null });
    publish({ operator_away: true, operator_away_revision: 66 });
    expect(result.current.away).toBe(true);
  });

  it.each(['abort', 'reject', 'accept'])('handles manual Away while an automatic request ends by %s', async outcome => {
    const revision = outcome === 'abort' ? 200 : outcome === 'reject' ? 210 : 220;
    signIn({ operator_away: false, operator_away_revision: revision });
    const answers: ((status: number) => void)[] = [];
    const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>(resolve => {
      answers.push(status => resolve(new Response(null, { status })));
    }) });
    const lock = new AbortController();
    const automatic = setOperatorAway(true, { signal: lock.signal, optimistic: false });
    const manual = setOperatorAway(true);
    expect(fetchMock.calls).toHaveLength(1);
    if (outcome === 'abort') lock.abort();
    answers[0](outcome === 'reject' ? 409 : 204);
    await automatic;
    if (outcome === 'reject') {
      await vi.waitFor(() => expect(answers).toHaveLength(2));
      expect(fetchMock.calls.map(call => JSON.parse(String(call.init?.body)).away)).toEqual([true, true]);
      answers[1](204);
    }
    expect(await manual).toBeNull();
    expect(fetchMock.calls).toHaveLength(outcome === 'reject' ? 2 : 1);
    publish({ operator_away: true, operator_away_revision: revision + 1 });
  });

  it('does not send a queued manual request under a later sign-in', async () => {
    signIn({ operator_away: false, operator_away_revision: 230 });
    let generation = 1;
    configureApi({ signIn: () => generation });
    try {
      let answer!: () => void;
      const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>(resolve => {
        answer = () => resolve(new Response(null, { status: 204 }));
      }) });
      const automatic = setOperatorAway(true, { optimistic: false });
      const manual = setOperatorAway(true);
      generation++;
      answer();
      await automatic;
      expect(await manual).toBeNull();
      expect(fetchMock.calls).toHaveLength(1);
    } finally {
      configureApi({ signIn: () => 0 });
    }
  });

  it('sends a queued explicit return once when Away is confirmed before unlock', async () => {
    signIn({ operator_away: false, operator_away_revision: 70 });
    const answers: (() => void)[] = [];
    const fetchMock = mockFetch({ '/api/v1/operator/away': () => new Promise<Response>(resolve => {
      answers.push(() => resolve(new Response(null, { status: 204 })));
    }) });
    const lock = new AbortController();
    const { result } = renderHook(() => useOperatorAway());
    let request!: Promise<string | null>;
    act(() => { request = setOperatorAway(true, { signal: lock.signal, optimistic: false }); });
    expect(result.current.away).toBe(false);
    publish({ operator_away: true, operator_away_revision: 71 });
    expect(result.current.away).toBe(true);
    let back!: Promise<string | null>;
    act(() => { back = setOperatorAway(false); lock.abort(); });
    await act(async () => { answers[0](); await request; });
    await vi.waitFor(() => expect(answers).toHaveLength(2));
    expect(fetchMock.calls.map(call => JSON.parse(String(call.init?.body)).away)).toEqual([true, false]);
    await act(async () => { answers[1](); await back; });
    expect(result.current.away).toBe(false);
  });

  it.each(['abort', 'reject'])('keeps the accepted return when a later lock request ends by %s', async outcome => {
    const revision = outcome === 'abort' ? 80 : 90;
    signIn({ operator_away: true, operator_away_revision: revision });
    const answers: ((status: number) => void)[] = [];
    mockFetch({ '/api/v1/operator/away': () => new Promise<Response>(resolve => {
      answers.push(status => resolve(new Response(null, { status })));
    }) });
    const { result } = renderHook(() => useOperatorAway());
    let back!: Promise<string | null>;
    act(() => { back = setOperatorAway(false); });
    await act(async () => { answers[0](204); await back; });
    expect(result.current.away).toBe(false);
    const lock = new AbortController();
    let request!: Promise<string | null>;
    act(() => { request = setOperatorAway(true, { signal: lock.signal, optimistic: false }); });
    expect(result.current.away).toBe(false);
    if (outcome === 'abort') act(() => lock.abort());
    await act(async () => { answers[1](outcome === 'abort' ? 503 : 500); await request; });
    expect(result.current.away).toBe(false);
    publish({ operator_away: false, operator_away_revision: revision + 1 });
  });

  it('keeps a snapshot from before the return from reopening AFK, and opens the next period', async () => {
    signIn({ operator_away: true, operator_away_revision: 4 });
    mockFetch({ '/api/v1/operator/away': () => new Response(null, { status: 204 }) });
    const { result } = renderHook(() => useOperatorAway());
    expect(result.current.away).toBe(true);

    await act(async () => {
      expect(await setOperatorAway(false)).toBeNull();
    });
    expect(result.current.away).toBe(false);
    // Published before the daemon applied the return.
    publish({ operator_away: true, operator_away_revision: 4, revision: 9 });
    expect(result.current.away).toBe(false);
    publish({ operator_away: false, operator_away_revision: 5, revision: 10 });
    expect(result.current.away).toBe(false);
    // Auto-AFK or another client starts a new period.
    publish({ operator_away: true, operator_away_revision: 6, revision: 11 });
    expect(result.current.away).toBe(true);

    // The return and the next period can reach this client as one delta.
    await act(async () => {
      await setOperatorAway(false);
    });
    publish({ operator_away: true, operator_away_revision: 8, revision: 14 });
    expect(result.current.away).toBe(true);
  });

  // An older daemon publishes no presence revision.
  it.each([30, undefined])('sends a return pressed while going AFK is still in flight once that settles (revision %s)', async revision => {
    signIn({ operator_away: false, operator_away_revision: revision });
    const answers: (() => void)[] = [];
    const fetchMock = mockFetch({
      '/api/v1/operator/away': () => new Promise<Response>(resolve => answers.push(() => resolve(new Response(null, { status: 204 })))),
    });
    const { result } = renderHook(() => useOperatorAway());
    const sent = () => fetchMock.calls.map(call => JSON.parse(String(call.init?.body)) as { away: boolean });

    let going!: Promise<string | null>;
    let back!: Promise<string | null>;
    act(() => {
      going = setOperatorAway(true);
      back = setOperatorAway(false);
    });
    expect(result.current.away).toBe(true);
    expect(sent().map(action => action.away)).toEqual([true]);
    await act(async () => {
      answers.shift()!();
      await going;
    });
    // The snapshot showing the AFK period has not arrived yet.
    await vi.waitFor(() => expect(sent().map(action => action.away)).toEqual([true, false]));
    await act(async () => {
      answers.shift()!();
      expect(await back).toBeNull();
    });
    expect(result.current.away).toBe(false);
  });

  it('reports activity again after a report fails, as across a daemon restart', async () => {
    signIn({ auto_afk_minutes: 5, operator_away: false, operator_away_revision: 40 });
    const answers = [500, 202];
    const fetchMock = mockFetch({ '/api/v1/actions': () => new Response(null, { status: answers.shift() ?? 202 }) });
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    renderHook(() => useOperatorActivity());

    act(() => noteFrameActivity());
    await vi.waitFor(() => expect(fetchMock.calls).toHaveLength(1));
    await vi.waitFor(() => expect(warn).toHaveBeenCalledTimes(1));
    act(() => noteFrameActivity());
    await vi.waitFor(() => expect(fetchMock.calls).toHaveLength(2), { timeout: 3000 });
    expect(JSON.parse(String(fetchMock.calls[1].init?.body))).toEqual({ action: 'record-operator-activity' });
    warn.mockRestore();
  });

  it('shows AFK again, with the reason, when the daemon refuses the return', async () => {
    signIn({ operator_away: true, operator_away_revision: 20 });
    mockFetch({ '/api/v1/operator/away': () => new Response('presence store unavailable', { status: 500 }) });
    const { result } = renderHook(() => useOperatorAway());

    let failure: string | null = null;
    await act(async () => {
      failure = await setOperatorAway(false);
    });
    expect(failure).toBeTruthy();
    expect(result.current.away).toBe(true);
    expect(result.current.pending).toBeNull();
    expect(result.current.error).toEqual({ away: false, message: failure });
    // Another client ends this period and a new one starts: the old refusal
    // is not this period's.
    publish({ operator_away: false, operator_away_revision: 21 });
    publish({ operator_away: true, operator_away_revision: 22 });
    expect(result.current.away).toBe(true);
    expect(result.current.error).toBeNull();
  });
});
