import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  RawConversionPreview,
  SessionRowResponse,
  ViewerProfile,
  ViewerSession,
  ViewerTarget,
  WikiHitTranscript,
  WikiRow,
  WikiSearchPage,
  WikiSessionInfo,
} from '../../../api/types';
import { isSuspendedCatalogRow } from '../../../api/types';
import { configureLanguage } from '../../../l10n';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { useLifecycleModal } from '../../lifecycle/useLifecycleModal';
import { jsonResponse, liveRow, mockFetch, snapshot } from '../../../test-utils';
import ResumeView from '../ResumeView';
import { SuspendedSessions } from '../SuspendedSessions';
import { RawConversionPreview as Preview } from '../RawConversionPreview';

const GIB = 1024 ** 3;

function viewerProfile(id: string): ViewerProfile {
  return {
    id,
    harness_kind: 'claude',
    capabilities_key: `${id}-caps`,
    availability: { status: 'available' },
  };
}

function viewerTarget(id: string, overrides: Partial<ViewerTarget> = {}): ViewerTarget {
  return {
    id,
    kind: 'local-docker',
    yolo: false,
    subagents_configured: true,
    oracle_configured: true,
    resource_allocation_kind: 'container',
    offers_attached_directories: true,
    requires_project_directory: false,
    remembered_container_size: { cpus: 2, memory_bytes: 8 * GIB },
    default_resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 8 * GIB },
    availability: { status: 'available' },
    recent_project_directories: [],
    ...overrides,
  };
}

const CONVERSION: RawConversionPreview = {
  checkout: '/home/me/app',
  destination: '/workspace/app',
  branch: 'feature/raw',
  fetch_url: 'https://github.com/owner/app.git',
  push_urls: ['https://github.com/owner/app.git'],
  default_branch: 'main',
  unpushed_commits: 3,
  staged_files: 1,
  unstaged_files: 2,
  untracked_files: 4,
  untracked_bytes: 2048,
  host_checkout_retained: true,
};

function suspendedSummary(): ViewerSession {
  return {
    ...liveRow('s1', {
      title: 'Paused work',
      lifecycle: 'suspended',
      capabilities: { ...liveRow('s1').capabilities, resume: true, open: false },
    }),
    detail: false,
    queued_prompt_count: 0,
    pending_elicitation_count: 0,
    pending_elicitation_ids: [],
  } as unknown as ViewerSession;
}

function suspendedDetail(): ViewerSession {
  return liveRow('s1', {
    title: 'Paused work',
    lifecycle: 'suspended',
    profile_id: 'p1',
    target_id: 't1',
    compatible_resume_targets: ['t2'],
    incompatible_resume_targets: ['t3'],
    capabilities: { ...liveRow('s1').capabilities, resume: true, open: true },
  });
}

const WIKI_ROW: WikiRow = {
  id: 'wiki-1',
  tool: 'claude',
  project: 'app',
  title: 'Archived chat',
  started: '2026-01-01T00:00:00Z',
  msgs: 12,
  preview: 'A previous conversation',
  archived: true,
  native_id: null,
  snippet: 'the needle sits here',
  hel_session_id: null,
  target: 't1',
  profile: 'p1',
};

const WIKI_INFO: WikiSessionInfo = {
  wiki_id: 'wiki-1',
  tool: 'claude',
  path: '/archive/wiki-1',
  status: 'archived',
  mjolnir_session_id: null,
  profile_id: 'p1',
  target_template_id: 't1',
  harness: 'claude',
  title: 'Archived chat',
  project: 'app',
};

const WIKI_HITS: WikiHitTranscript = {
  blocks: [
    {
      role: 'assistant',
      text: 'the needle sits here',
      hits: [[4, 10]],
      omitted_before: 2,
      truncated: false,
    },
  ],
  omitted_after: 1,
};

function seedStore(sessions: ViewerSession[], targets?: ViewerTarget[], profiles?: ViewerProfile[]) {
  useSessionStore.getState().applySnapshot(
    snapshot(sessions, {
      meta: {
        profiles: profiles ?? [viewerProfile('p1')],
        targets: targets ?? [viewerTarget('t1'), viewerTarget('t2'), viewerTarget('t3')],
        bundles: [],
      },
    }),
  );
}

beforeEach(() => {
  useSessionStore.setState({ auth: 'signed_in' });
  location.hash = '';
  useUiStore.setState({
    toasts: [],
    layers: [],
    drawerOpen: false,
    route: { name: 'workspace' },
  });
});

afterEach(() => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
  useUiStore.setState({ toasts: [], layers: [], drawerOpen: false });
  location.hash = '';
  vi.unstubAllGlobals();
});

describe('resume and session history', () => {
  it('removes a resumed live session immediately', async () => {
    seedStore([]);
    mockFetch({ '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }) });
    render(<SuspendedSessions workspaceId="w1" />);
    expect(await screen.findByRole('button', { name: /Paused work/ })).toBeInTheDocument();
    act(() => useSessionStore.setState({ sessionsById: { s1: liveRow('s1', { capabilities: { ...liveRow('s1').capabilities, resume: false } }) } }));
    expect(screen.queryByRole('button', { name: /Paused work/ })).not.toBeInTheDocument();
    expect(screen.getByText('0 suspended sessions')).toBeInTheDocument();
  });

  it('loads suspended sessions in pages', async () => {
    seedStore([]);
    const { urls } = mockFetch({
      '/api/v1/viewer/sessions': url => {
        const cursor = new URL(url, 'http://localhost').searchParams.get('cursor');
        return jsonResponse(cursor === 'page-2'
          ? { sessions: [liveRow('s2', { title: 'Second page' })], total: 2, has_more: false }
          : { sessions: [suspendedSummary()], total: 2, has_more: true, next_cursor: 'page-2' });
      },
    });
    render(<SuspendedSessions workspaceId="w1" />);
    expect(await screen.findByRole('button', { name: /Paused work/ })).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Load more' }));
    expect(await screen.findByRole('button', { name: /Second page/ })).toBeInTheDocument();
    expect(urls().some(url => url.includes('cursor=page-2'))).toBe(true);
  });

  it('shows loading and error states instead of empty or absent copy while suspended pages and details load', async () => {
    seedStore([]);
    let resolvePage!: (response: Response) => void;
    let resolveDetail!: (response: Response) => void;
    mockFetch({
      '/api/v1/viewer/sessions': () =>
        new Promise<Response>(resolve => {
          resolvePage = resolve;
        }),
      '/api/v1/sessions/s-deep/row': () =>
        new Promise<Response>(resolve => {
          resolveDetail = resolve;
        }),
    });

    const view = render(<SuspendedSessions workspaceId="w1" sessionId="s-deep" />);
    expect(screen.getByText('Loading…')).toBeInTheDocument();
    expect(screen.queryByText(/No suspended sessions/)).not.toBeInTheDocument();
    expect(screen.queryByText('0 suspended sessions')).not.toBeInTheDocument();
    expect(screen.getByText('Loading session details…')).toBeInTheDocument();
    expect(screen.queryByText(/no longer in the snapshot/i)).not.toBeInTheDocument();

    await act(async () => resolvePage(jsonResponse({ error: 'catalog unavailable' }, { status: 500 })));
    await act(async () => resolveDetail(jsonResponse({ error: 'row missing' }, { status: 500 })));
    expect(await screen.findByText('catalog unavailable')).toBeInTheDocument();
    expect(screen.getByText('row missing')).toBeInTheDocument();
    expect(screen.queryByText(/No suspended sessions/)).not.toBeInTheDocument();
    expect(screen.queryByText('0 suspended sessions')).not.toBeInTheDocument();
    view.unmount();

    mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [], total: 0, has_more: false }),
    });
    render(<SuspendedSessions workspaceId="w1" />);
    expect(await screen.findByText('No suspended sessions in this workspace.')).toBeInTheDocument();
    expect(screen.getByText('0 suspended sessions')).toBeInTheDocument();
  });

  it('stops showing the catalog row once the selected session turns out to be gone', async () => {
    seedStore([]);
    const { urls } = mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () => jsonResponse({ error: 'gone' }, { status: 404 }),
    });
    const rowReads = () => urls().filter(url => url === '/api/v1/sessions/s1/row').length;

    render(<SuspendedSessions workspaceId="w1" sessionId="s1" />);
    expect(await screen.findByText('This session no longer exists.')).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByText('Loading session details…')).not.toBeInTheDocument());
    expect(screen.queryByRole('button', { name: 'Resume session' })).not.toBeInTheDocument();
    // Retry asks the server again even though the session is marked missing.
    const before = rowReads();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(rowReads()).toBe(before + 1));
  });

  it('hides a missing selection through retry and reselection while the catalog refresh waits', async () => {
    seedStore([]);
    let catalogCalls = 0;
    let releaseCatalog!: (response: Response) => void;
    let releaseRetry!: (response: Response) => void;
    let detailCalls = 0;
    mockFetch({
      '/api/v1/viewer/sessions': () => ++catalogCalls === 1
        ? jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false })
        : new Promise<Response>(resolve => { releaseCatalog = resolve; }),
      '/api/v1/sessions/s1/row': () => ++detailCalls === 1
        ? jsonResponse({ error: 'gone' }, { status: 404 })
        : new Promise<Response>(resolve => { releaseRetry = resolve; }),
    });
    const view = render(<SuspendedSessions workspaceId="w1" sessionId="s1" />);
    expect(await screen.findByText('This session no longer exists.')).toBeInTheDocument();
    await waitFor(() => expect(catalogCalls).toBe(2));
    expect(screen.queryByRole('button', { name: /Paused work/ })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(screen.queryByRole('button', { name: 'Resume session' })).not.toBeInTheDocument();
    view.rerender(<SuspendedSessions workspaceId="w1" />);
    view.rerender(<SuspendedSessions workspaceId="w1" sessionId="s1" />);
    expect(screen.queryByRole('button', { name: 'Resume session' })).not.toBeInTheDocument();
    await act(async () => releaseRetry(jsonResponse({ row: suspendedDetail() })));
    await act(async () => releaseCatalog(jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false })));
    expect(await screen.findByRole('button', { name: /Paused work/ })).toBeInTheDocument();
  });

  it('keeps failed launch retries on the recorded target and profile even when unlisted', async () => {
    seedStore([suspendedSummary()], [viewerTarget('t1'), viewerTarget('t2')], [viewerProfile('p2')]);
    const placement = { target_id: 't1', profile_id: 'p1' };
    const checks: unknown[] = [];
    const actions: unknown[] = [];
    mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () => jsonResponse({
        revision: 1,
        row: {
          ...suspendedDetail(), state: 'error', lifecycle: 'failed', failed_launch_retry: true,
          incompatible_resume_targets: [placement.target_id],
          queued_prompts: [{ id: 'q', text: 'Continue', created_at: '2026-01-01T00:00:00Z' }],
        },
      } as SessionRowResponse),
      '/api/v1/preflight/resume': (_url, init) => {
        checks.push(JSON.parse(String(init?.body)));
        return jsonResponse({ kind: 'ready' });
      },
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)));
        return new Response('', { status: 202 });
      },
    });
    render(<ResumeView workspaceId="w1" sessionId="s1" />);
    await screen.findByText(/This resume keeps/);
    expect(screen.queryByText(/Not compatible with this session/)).not.toBeInTheDocument();
    expect(screen.queryByText('Resource overrides')).not.toBeInTheDocument();
    expect(screen.queryByText('Discard them')).not.toBeInTheDocument();
    expect(checks).toEqual([expect.objectContaining(placement)]);
    for (const [name, value] of [['Resume target', 't1'], ['Profile', 'p1']]) {
      const picker = screen.getByRole('combobox', { name });
      expect(picker).toHaveValue(value);
      expect(picker).toBeDisabled();
    }
    fireEvent.click(screen.getByRole('button', { name: 'Resume session' }));
    await waitFor(() => expect(actions).toEqual([expect.objectContaining({ action: 'resume', queue: 'start', ...placement })]));
    expect(actions[0]).not.toHaveProperty('additional_mounts');
    expect(actions[0]).not.toHaveProperty('resource_allocation');
  });

  it('checks the selected profile again and clears the repair refusal when switching back', async () => {
    seedStore([suspendedSummary()], undefined, [viewerProfile('p1'), viewerProfile('p2')]);
    const refusal = 'Resume with the recorded profile.';
    mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () =>
        jsonResponse({ revision: 1, row: suspendedDetail() } as SessionRowResponse),
      '/api/v1/preflight/resume': (_url, init) => {
        const { profile_id } = JSON.parse(String(init?.body));
        return jsonResponse(profile_id === 'p2' ? { kind: 'unavailable', detail: refusal } : { kind: 'ready' });
      },
    });
    render(<ResumeView workspaceId="w1" sessionId="s1" />);
    const ready = /This resume keeps/;
    expect(await screen.findByText(ready)).toBeInTheDocument();
    const picker = screen.getByRole('combobox', { name: 'Profile' });
    fireEvent.change(picker, { target: { value: 'p2' } });
    expect(await screen.findByText(refusal)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Resume session' })).toBeDisabled();
    fireEvent.change(picker, { target: { value: 'p1' } });
    expect(await screen.findByText(ready)).toBeInTheDocument();
    expect(screen.queryByText(refusal)).not.toBeInTheDocument();
  });

  it('excludes Lost roots held for a container upgrade from the suspended catalog', () => {
    const row = suspendedDetail();
    expect(isSuspendedCatalogRow({
      ...row,
      state: 'lost',
      lifecycle: 'failed',
      capabilities: { ...row.capabilities, resume: false },
      verdict: { ...row.verdict, container_upgrade: 'held' },
    })).toBe(false);
  });

  it.each([
    [{ failed_destroy: true }, /Destroy failed.*Choose Destroy to finish cleanup/, false, 'catalog-only'],
    [{ failed_destroy: true }, /Destroy failed.*Choose Destroy to finish cleanup/, false, 'cached'],
    [{ failed_destroy: true }, /Destroy failed.*Choose Destroy to finish cleanup/, false],
    [{ failed_destroy: true, transition_failure: 'destroying' }, /Destroy failed.*Choose Destroy to finish cleanup/, false],
    [{ failed_destroy: true, transition: 'destroying' }, /Destroying/, false],
    [{ failed_destroy: true, transition: 'stopping' }, /Stopping/, false],
    [{ container_upgrade: 'held', transition: 'destroying' }, /Destroying/, false],
    [{ container_upgrade: 'held' }, /Only Destroy can go on/, false],
    [{ container_upgrade: 'committed', transition: null }, /Retry the upgrade or destroy the session/, true],
    [{ container_upgrade: 'committed', transition: 'moving' }, /A container upgrade is in progress/, false],
  ] as const)('explains the hold %# %j and offers only available actions', async (verdict, text, retry, lostSource = undefined) => {
    const held = (): ViewerSession => {
      const row = suspendedDetail();
      return {
        ...row,
        state: lostSource ? 'lost' : 'error',
        lifecycle: 'failed',
        capabilities: { ...row.capabilities, resume: false, retry_container_upgrade: retry || undefined },
        verdict: { ...row.verdict, ...verdict },
      };
    };
    seedStore(lostSource === 'catalog-only' ? [] : [held()]);
    const fetchMock = mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [held()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () => jsonResponse({ revision: 1, row: held() } as SessionRowResponse),
    });
    useLifecycleModal.setState({ modal: null });

    render(<SuspendedSessions workspaceId="w1" />);
    fireEvent.click(await screen.findByRole('button', { name: /Paused work/ }));

    const notice = await screen.findByTestId('container-upgrade-hold');
    expect(notice).toHaveTextContent(text);
    expect(isSuspendedCatalogRow(held())).toBe(true);
    expect(fetchMock.calls.some(call => call.url.includes('/preflight/resume'))).toBe(false);
    expect(screen.queryByText(/Use the terminal to finish recovery/)).toBeNull();
    expect(screen.queryByRole('button', { name: 'Resume session' })).toBeNull();
    const retryButton = screen.queryByRole('button', { name: 'Retry container upgrade…' });
    expect(Boolean(retryButton)).toBe(retry);
    if (retryButton) {
      fireEvent.click(retryButton);
      expect(useLifecycleModal.getState().modal).toEqual({ kind: 'retry-container-upgrade', sessionId: 's1' });
    }
    if ('transition' in verdict && verdict.transition) {
      expect(notice).not.toHaveTextContent(/failed|Choose Destroy|Only Destroy|Retry the upgrade/i);
      expect(screen.queryByRole('button', { name: 'Destroy…' })).toBeNull();
      return;
    }
    fireEvent.click(screen.getByRole('button', { name: 'Destroy…' }));
    expect(useLifecycleModal.getState().modal).toEqual({ kind: 'destroy', sessionId: 's1' });
    useLifecycleModal.setState({ modal: null });
  });

  it('runs the resume preflight, shows a raw-checkout conversion, and acknowledges before resuming', async () => {
    seedStore([suspendedSummary()]);
    const bodies: Record<string, unknown>[] = [];
    const { urls } = mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () =>
        jsonResponse({ revision: 1, row: suspendedDetail() } as SessionRowResponse),
      '/api/v1/preflight/resume': () =>
        jsonResponse({ kind: 'converting-raw-checkout', preview: CONVERSION }),
      '/api/v1/actions': (_url, init) => {
        bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return new Response('', { status: 202 });
      },
    });

    render(<ResumeView workspaceId="w1" sessionId="s1" />);

    expect(screen.getByRole('heading', { name: 'Resume & History' })).toBeInTheDocument();
    expect(await screen.findByRole('button', { name: /Paused work/ })).toBeInTheDocument();
    expect(urls()).toContain('/api/v1/sessions/s1/row');
    expect(await screen.findByText(/Unpushed commits/)).toBeInTheDocument();
    expect(screen.getByText('This checkout will move into an isolated workspace.')).toBeInTheDocument();
    expect(screen.getByText(/Host checkout retained/)).toBeInTheDocument();

    const resumeButton = screen.getByRole('button', { name: 'Resume session' });
    expect(resumeButton).toBeDisabled();

    fireEvent.click(
      screen.getByRole('checkbox', {
        name: /checkout will move into an isolated workspace/i,
      }),
    );
    await waitFor(() => expect(resumeButton).toBeEnabled());
    fireEvent.click(resumeButton);

    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toMatchObject({
      action: 'resume',
      session_id: 's1',
      workspace_id: 'w1',
      profile_id: 'p1',
      target_id: 't2',
      queue: 'start',
    });
    expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 's1' });
  });

  it('resumes with a typed size below the new-container minimum, within the host total', async () => {
    const totals = { container_host_limits: { cpus: 8, memory_bytes: 16 * GIB } };
    seedStore([suspendedSummary()], [viewerTarget('t1', totals), viewerTarget('t2', totals)]);
    const bodies: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () => jsonResponse({
        revision: 1,
        row: { ...suspendedDetail(), resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 3 * GIB } },
      } as SessionRowResponse),
      '/api/v1/preflight/resume': () => jsonResponse({ kind: 'ready' }),
      '/api/v1/actions': (_url, init) => {
        bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return new Response('', { status: 202 });
      },
    });
    render(<ResumeView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByLabelText('Override container size'));
    const memory = screen.getByLabelText('Memory (GiB)');
    expect(memory).toHaveValue(3);
    fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '1' } });
    fireEvent.change(memory, { target: { value: '17' } });
    const resumeButton = screen.getByRole('button', { name: 'Resume session' });
    expect(screen.getByText('Memory exceeds the 16 GiB on this host.')).toBeInTheDocument();
    expect(resumeButton).toBeDisabled();
    fireEvent.change(memory, { target: { value: '3' } });
    await waitFor(() => expect(resumeButton).toBeEnabled());
    fireEvent.click(resumeButton);
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0].resource_allocation).toEqual({ kind: 'container', cpus: 1, memory_bytes: 3 * GIB });
  });

  it('warns about saved directories on Nitro before opening overrides and permits removal only', async () => {
    seedStore([suspendedSummary()], [viewerTarget('t2', { kind: 'ssh-nitro', offers_attached_directories: false })]);
    mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () => jsonResponse({
        revision: 1,
        row: {
          ...suspendedDetail(),
          compatible_resume_targets: ['t2'],
          resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 4 * GIB },
          additional_mounts: [{ source: '/host/x', destination: '/work/x', access: 'ro' }],
        },
      }),
      '/api/v1/preflight/resume': () => jsonResponse({ kind: 'ready' }),
    });
    render(<ResumeView workspaceId="w1" sessionId="s1" />);
    const replace = await screen.findByLabelText('Replace additional mounts');
    expect(screen.getByText(/cannot attach directories.*[/]host[/]x/)).toBeInTheDocument();
    fireEvent.click(replace);
    expect(screen.queryByText('Add mount')).not.toBeInTheDocument();
    expect(screen.queryByLabelText(/^Mount (source|destination|access)/)).not.toBeInTheDocument();
    expect(screen.getByText(/cannot attach directories.*[/]host[/]x/)).toBeInTheDocument();
    fireEvent.click(screen.getByLabelText('Remove mount 1'));
    expect(screen.queryByText(/cannot attach directories/)).not.toBeInTheDocument();
  });

  it('submits only original saved directories after editing resume overrides and switching to Nitro', async () => {
    seedStore([suspendedSummary()], [viewerTarget('t2'), viewerTarget('nitro', { kind: 'ssh-nitro', offers_attached_directories: false })]);
    const bodies: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () => jsonResponse({
        revision: 1,
        row: {
          ...suspendedDetail(),
          compatible_resume_targets: ['t2', 'nitro'],
          resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 4 * GIB },
          additional_mounts: [{ source: '/saved', destination: '/work', read_only: true }],
        },
      } as SessionRowResponse),
      '/api/v1/preflight/resume': () => jsonResponse({ kind: 'ready' }),
      '/api/v1/actions': (_url, init) => {
        bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return new Response('', { status: 202 });
      },
    });
    render(<ResumeView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByLabelText('Replace additional mounts'));
    fireEvent.change(screen.getByLabelText('Mount source 1'), { target: { value: '/edited' } });
    fireEvent.click(screen.getByText('Add mount'));
    fireEvent.change(screen.getByLabelText('Mount source 2'), { target: { value: '/host/x' } });
    fireEvent.change(screen.getByLabelText('Mount destination 2'), { target: { value: '/work/x' } });
    fireEvent.change(screen.getByLabelText('Resume target'), { target: { value: 'nitro' } });
    expect(screen.getAllByLabelText(/^Remove mount/)).toHaveLength(1);
    expect(screen.getByText(/[/]saved → [/]work/)).toBeInTheDocument();
    expect(screen.getByText(/cannot attach directories.*[/]saved, [/]edited, [/]host[/]x/)).toBeInTheDocument();
    const resumeButton = screen.getByRole('button', { name: 'Resume session' });
    await waitFor(() => expect(resumeButton).toBeEnabled());
    fireEvent.click(resumeButton);
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toMatchObject({ target_id: 'nitro' });
    expect(bodies[0].additional_mounts).toEqual([{ source: '/saved', destination: '/work', read_only: true }]);
  });

  it('omits a draft override when switching to Nitro with no saved directories', async () => {
    seedStore([suspendedSummary()], [viewerTarget('t2'), viewerTarget('nitro', { kind: 'ssh-nitro', offers_attached_directories: false })]);
    const bodies: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () => jsonResponse({
        revision: 1,
        row: {
          ...suspendedDetail(),
          compatible_resume_targets: ['t2', 'nitro'],
          resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 4 * GIB },
          additional_mounts: [],
        },
      } as SessionRowResponse),
      '/api/v1/preflight/resume': () => jsonResponse({ kind: 'ready' }),
      '/api/v1/actions': (_url, init) => {
        bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return new Response('', { status: 202 });
      },
    });
    render(<ResumeView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByLabelText('Replace additional mounts'));
    fireEvent.click(screen.getByText('Add mount'));
    fireEvent.change(screen.getByLabelText('Mount source 1'), { target: { value: '/host/x' } });
    fireEvent.change(screen.getByLabelText('Mount destination 1'), { target: { value: '/work/x' } });
    fireEvent.change(screen.getByLabelText('Resume target'), { target: { value: 'nitro' } });
    expect(screen.queryByLabelText('Replace additional mounts')).not.toBeInTheDocument();
    expect(screen.getByText(/cannot attach directories.*[/]host[/]x/)).toBeInTheDocument();
    const resumeButton = screen.getByRole('button', { name: 'Resume session' });
    await waitFor(() => expect(resumeButton).toBeEnabled());
    fireEvent.click(resumeButton);
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toMatchObject({ target_id: 'nitro' });
    expect(bodies[0]).not.toHaveProperty('additional_mounts');
  });

  // Compatible targets come from every configured target, but the snapshot
  // lists only enabled ones, so a destination can be missing from it.
  it('leaves edited container settings out of a resume on a target the snapshot does not list', async () => {
    seedStore([suspendedSummary()], [viewerTarget('t2')]);
    const bodies: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () => jsonResponse({
        revision: 1,
        row: {
          ...suspendedDetail(),
          compatible_resume_targets: ['t2', 'off'],
          resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 4 * GIB },
          additional_mounts: [{ source: '/host/x', destination: '/work/x', access: 'ro' }],
        },
      } as SessionRowResponse),
      '/api/v1/preflight/resume': () => jsonResponse({ kind: 'ready' }),
      '/api/v1/actions': (_url, init) => {
        bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return new Response('', { status: 202 });
      },
    });
    render(<ResumeView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByLabelText('Override container size'));
    fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '3' } });
    fireEvent.click(screen.getByLabelText('Replace additional mounts'));
    fireEvent.change(screen.getByLabelText('Mount source 1'), { target: { value: '/host/typed' } });
    fireEvent.change(screen.getByLabelText('Resume target'), { target: { value: 'off' } });
    expect(screen.queryByLabelText('Replace additional mounts')).not.toBeInTheDocument();
    const resumeButton = screen.getByRole('button', { name: 'Resume session' });
    await waitFor(() => expect(resumeButton).toBeEnabled());
    fireEvent.click(resumeButton);
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toMatchObject({ target_id: 'off' });
    expect(bodies[0]).not.toHaveProperty('additional_mounts');
    expect(bodies[0]).not.toHaveProperty('resource_allocation');
    expect(screen.getByText('off is not among the enabled targets, so its container size and attached directories cannot be changed here.')).toBeInTheDocument();
  });

  it('leaves edited container settings out of a resume on a bare target and says that the saved ones are kept', async () => {
    seedStore([suspendedSummary()], [viewerTarget('t2'), viewerTarget('bare', { kind: 'local-bare', resource_allocation_kind: 'fixed', offers_attached_directories: false, requires_project_directory: true })]);
    const bodies: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () => jsonResponse({
        revision: 1,
        row: {
          ...suspendedDetail(),
          compatible_resume_targets: ['t2', 'bare'],
          resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 4 * GIB },
          additional_mounts: [{ source: '/host/x', destination: '/work/x', access: 'ro' }],
        },
      } as SessionRowResponse),
      '/api/v1/preflight/resume': () => jsonResponse({ kind: 'ready' }),
      '/api/v1/actions': (_url, init) => {
        bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return new Response('', { status: 202 });
      },
    });
    render(<ResumeView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByLabelText('Override container size'));
    fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '3' } });
    fireEvent.click(screen.getByLabelText('Replace additional mounts'));
    fireEvent.change(screen.getByLabelText('Mount source 1'), { target: { value: '/host/typed' } });
    expect(screen.queryByText(/stay saved/)).not.toBeInTheDocument();
    fireEvent.change(screen.getByLabelText('Resume target'), { target: { value: 'bare' } });
    expect(screen.getByText('A bare target cannot attach directories. The session starts without its saved directories: /host/x. They stay saved for a later resume in a container.')).toBeInTheDocument();
    expect(screen.getByText('A bare target does not use a container size. The saved size stays for a later resume in a container.')).toBeInTheDocument();
    const resumeButton = screen.getByRole('button', { name: 'Resume session' });
    await waitFor(() => expect(resumeButton).toBeEnabled());
    fireEvent.click(resumeButton);
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toMatchObject({ target_id: 'bare' });
    expect(bodies[0]).not.toHaveProperty('additional_mounts');
    expect(bodies[0]).not.toHaveProperty('resource_allocation');
  });

  it('shows partial history and labels the latest scan when the watch skips a completion', async () => {
    seedStore([]);
    let recovered = false;
    const { urls } = mockFetch({
      '/api/v1/wiki/search': () => jsonResponse({
        rows: [WIKI_ROW],
        status: recovered ? { state: 'ready' } : { state: 'indexing', error: 'Unreadable archive' },
      }),
      '/api/v1/wiki/sync': () => jsonResponse({ epoch: 'a', version: 1, target: 2, finished: 1 }),
      '/api/v1/wiki/sync/watch': () => {
        recovered = true;
        return jsonResponse({ epoch: 'a', version: 5, finished: 3, successful: 2, outcome: { failed: 'Unreadable file' } });
      },
    });
    render(<ResumeView workspaceId="w1" />);
    fireEvent.click(screen.getByRole('tab', { name: 'Session history' }));
    expect(await screen.findByText(/Unreadable archive/)).toBeInTheDocument();
    expect(urls().some(url => url.includes('archive_error=true'))).toBe(true);
    expect(screen.getByRole('button', { name: /Archived chat/ })).toBeInTheDocument();
    expect(urls().some(url => url.includes('/wiki/sync'))).toBe(false);
    fireEvent.click(screen.getByRole('button', { name: 'Index native sessions' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Latest native scan failed. Unreadable file');
    expect(urls()).toContain('/api/v1/wiki/sync?native=true');
    await waitFor(() => expect(screen.queryByText(/Unreadable archive/)).not.toBeInTheDocument());
  });

  it.each([
    { name: 'finishes', outcome: 'succeeded', status: { state: 'ready' } },
    { name: 'fails', outcome: { failed: 'Unreadable archive' }, status: { state: 'indexing', error: 'Unreadable archive' } },
  ])('searches again when the startup archive import $name', async ({ outcome, status }) => {
    seedStore([]);
    let finished = false;
    let finish!: () => void;
    const aborted: string[] = [];
    const { urls } = mockFetch({
      '/api/v1/wiki/search': () => jsonResponse(finished
        ? { rows: [{ ...WIKI_ROW, id: 'wiki-2', title: 'Imported chat' }], status }
        : { rows: [WIKI_ROW], status: { state: 'indexing' } }),
      '/api/v1/wiki/sync': () => jsonResponse({ epoch: 'a', version: 2, requested: 1, target: 1, finished: 0, outcome: null }),
      '/api/v1/wiki/sync/watch': (url, init) => new Promise<Response>((resolve, reject) => {
        init?.signal?.addEventListener('abort', () => {
          aborted.push(url);
          reject(new DOMException('Aborted', 'AbortError'));
        });
        finish = () => {
          finished = true;
          resolve(jsonResponse({ epoch: 'a', version: 3, requested: 1, target: null, finished: 1, outcome }));
        };
      }),
    });
    const { unmount } = render(<ResumeView workspaceId="w1" />);
    fireEvent.click(screen.getByRole('tab', { name: 'Session history' }));
    const box = await screen.findByRole('textbox', { name: 'Search session history' });
    await waitFor(() => expect(urls().filter(url => url.includes('/wiki/sync/watch'))).toHaveLength(1));
    // A new search takes over the wait from the search before it.
    fireEvent.change(box, { target: { value: 'chat' } });
    await waitFor(() => expect(urls().filter(url => url.includes('/wiki/sync/watch'))).toHaveLength(2));
    expect(aborted).toHaveLength(1);
    expect(screen.getByRole('button', { name: /Archived chat/ })).toBeInTheDocument();
    expect(screen.getByText(/The index is updating/)).toBeInTheDocument();

    act(() => finish());
    expect(await screen.findByRole('button', { name: /Imported chat/ })).toBeInTheDocument();
    expect(screen.queryByText(/The index is updating/)).not.toBeInTheDocument();
    expect(screen.queryAllByText(/Unreadable archive/)).toHaveLength(status.error ? 1 : 0);
    const searches = urls().filter(url => url.includes('/wiki/search'));
    expect(searches).toHaveLength(3);
    expect(searches[2]).toContain('q=chat');
    expect(urls().some(url => url.includes('native=true'))).toBe(false);

    // A finished import is not followed again.
    const requests = urls().length;
    await new Promise(resolve => setTimeout(resolve, 400));
    expect(urls()).toHaveLength(requests);
    unmount();
  });

  it('reports a lost archive watch as a connection error and follows again on the next search', async () => {
    seedStore([]);
    let watches = 0;
    mockFetch({
      '/api/v1/wiki/search': () => jsonResponse({ rows: [WIKI_ROW], status: { state: 'indexing' } }),
      '/api/v1/wiki/sync': () => jsonResponse({ epoch: 'a', version: 2, requested: 1, target: 1, finished: 0, outcome: null }),
      '/api/v1/wiki/sync/watch': () => {
        watches += 1;
        return watches === 1 ? Promise.reject(new TypeError('Failed to fetch')) : new Promise<Response>(() => {});
      },
    });
    render(<ResumeView workspaceId="w1" />);
    fireEvent.click(screen.getByRole('tab', { name: 'Session history' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Failed to fetch');
    expect(screen.queryByText(/may be missing/)).not.toBeInTheDocument();
    expect(screen.getByText(/The index is updating/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /Archived chat/ })).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Search' }));
    await waitFor(() => expect(watches).toBe(2));
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
  });

  it('stops following the archive import when the page closes', async () => {
    seedStore([]);
    let signal: AbortSignal | null | undefined;
    mockFetch({
      '/api/v1/wiki/search': () => jsonResponse({ rows: [WIKI_ROW], status: { state: 'indexing' } }),
      '/api/v1/wiki/sync': () => jsonResponse({ epoch: 'a', version: 2, requested: 1, target: 1, finished: 0, outcome: null }),
      '/api/v1/wiki/sync/watch': (_url, init) => {
        signal = init?.signal;
        return new Promise<Response>(() => {});
      },
    });
    const { unmount } = render(<ResumeView workspaceId="w1" />);
    fireEvent.click(screen.getByRole('tab', { name: 'Session history' }));
    await waitFor(() => expect(signal?.aborted).toBe(false));
    unmount();
    expect(signal?.aborted).toBe(true);
  });

  it.each([
    { notice: undefined, kind: 'success' },
    { notice: 'Session created. Check your saved projects before the next launch.', kind: 'info' },
  ])('searches the wiki, renders the brief and hits, and restores with toast kind $kind', async ({ notice, kind }) => {
    seedStore([]);
    const restoreBodies: Record<string, unknown>[] = [];
    const searches: string[] = [];
    mockFetch({
      '/api/v1/wiki/search': url => {
        searches.push(url);
        const page: WikiSearchPage = { rows: [WIKI_ROW], status: { state: 'ready' } };
        return jsonResponse(page);
      },
      '/api/v1/wiki/sessions/wiki-1': () => jsonResponse(WIKI_INFO),
      '/api/v1/wiki/sessions/wiki-1/brief': () =>
        jsonResponse({ markdown: '# Brief\nImportant **summary** of the work.' }),
      '/api/v1/wiki/sessions/wiki-1/hits': () => jsonResponse(WIKI_HITS),
      '/api/v1/wiki/sessions/wiki-1/restore': (_url, init) => {
        restoreBodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return jsonResponse({ session_id: 'restored-1', notice });
      },
    });

    render(<ResumeView workspaceId="w1" />);
    fireEvent.click(screen.getByRole('tab', { name: 'Session history' }));

    expect(screen.getByRole('list', { name: 'Session history results' })).toBeInTheDocument();
    const result = await screen.findByRole('button', { name: /Archived chat/ }, { timeout: 3000 });
    expect(result).toHaveTextContent('app');
    expect(result).toHaveTextContent('12 messages');

    fireEvent.change(screen.getByLabelText('Search session history'), {
      target: { value: 'needle' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Search' }));
    await waitFor(() => expect(searches.some(url => url.includes('q=needle'))).toBe(true));

    fireEvent.click(await screen.findByRole('button', { name: /Archived chat/ }));
    expect(await screen.findByText('summary')).toBeInTheDocument();
    expect(await screen.findByText('needle')).toBeInTheDocument();
    expect(screen.getByText(/2 earlier messages omitted/)).toBeInTheDocument();

    const restore = screen.getByRole('button', { name: 'Restore session' });
    await waitFor(() => expect(restore).toBeEnabled());
    fireEvent.click(restore);
    await waitFor(() => expect(restoreBodies).toHaveLength(1));
    expect(restoreBodies[0]).toEqual({
      workspace_id: 'w1',
      profile_id: 'p1',
      target_id: 't1',
    });
    expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 'restored-1' });
    expect(useUiStore.getState().toasts).toMatchObject([
      { kind, text: notice ?? 'Restored the archived session.' },
    ]);
  });

  it('opens the wiki tab directly when the route carries a wiki id', async () => {
    seedStore([]);
    const { urls } = mockFetch({
      '/api/v1/wiki/sessions/wiki-1': () => jsonResponse(WIKI_INFO),
      '/api/v1/wiki/sessions/wiki-1/brief': () => jsonResponse({ markdown: '# Archived brief' }),
    });

    render(<ResumeView workspaceId="w1" wikiId="wiki-1" />);

    expect(screen.getByRole('tab', { name: 'Session history' })).toHaveAttribute('aria-selected', 'true');
    expect(await screen.findByText('Archived brief')).toBeInTheDocument();
    expect(urls().some(url => url.startsWith('/api/v1/wiki/search'))).toBe(false);
  });

  it('names who wrote each matching message in the reader\u2019s language', async () => {
    seedStore([]);
    const blocks = ['user', 'assistant', 'tool'].map(role => ({ ...WIKI_HITS.blocks[0], role, text: `${role} body`, hits: [] }));
    mockFetch({
      '/api/v1/wiki/search': () => jsonResponse({ rows: [WIKI_ROW], status: { state: 'ready' } }),
      '/api/v1/wiki/sessions/wiki-1': () => jsonResponse(WIKI_INFO),
      '/api/v1/wiki/sessions/wiki-1/brief': () => jsonResponse({ markdown: '' }),
      '/api/v1/wiki/sessions/wiki-1/hits': () => jsonResponse({ ...WIKI_HITS, blocks }),
    });
    await configureLanguage('pt-BR');
    try {
      const { container } = render(<ResumeView workspaceId="w1" />);
      fireEvent.click(screen.getAllByRole('tab')[1]);
      fireEvent.change(container.querySelector('form input')!, { target: { value: 'body' } });
      fireEvent.submit(container.querySelector('form')!);
      fireEvent.click(await screen.findByRole('button', { name: /Archived chat/ }, { timeout: 3000 }));
      expect(await screen.findByText('Usuário')).toBeInTheDocument();
      expect(screen.getByText('Assistente')).toBeInTheDocument();
      expect(screen.getByText('Ferramenta')).toBeInTheDocument();
    } finally {
      await configureLanguage('en');
    }
  });
});

it('shows captured checkout details without live counts', () => {
  render(<Preview preview={{ ...CONVERSION, capture_description: 'Captured at noon; live counts unknown.' }} />);
  expect(screen.getByText('Captured at noon; live counts unknown.')).toBeInTheDocument();
  expect(screen.queryByText('Unpushed commits')).not.toBeInTheDocument();
  expect(screen.queryByText('Host checkout retained')).not.toBeInTheDocument();
});

it('keeps the spaces of checkout names and shows every character', () => {
  const exact = (text: string) => text;
  render(<Preview preview={{
    ...CONVERSION,
    checkout: '/home/me/my  app\u202E',
    destination: '/workspace/my  app',
    branch: 'feat\u202Eure',
    fetch_url: '/srv/git/my  app',
    push_urls: ['/srv/push\tdir', 'esc\x1b[2J'],
    default_branch: 'ma\nin',
  }} />);
  for (const [shown, tag] of [
    ['Clone /srv/git/my  app (default branch "ma\\nin") into /workspace/my  app on branch "feat\\u202eure"; push to "/srv/push\\tdir", "esc\\x1b[2J".', 'P'],
    ['"/home/me/my  app\\u202e"', 'DD'],
    ['"feat\\u202eure"', 'DD'],
    ['"/home/me/my  app\\u202e" stays on its original host and will no longer track this session. Push the branch to share changes made in the container.', 'P'],
  ]) {
    const element = screen.getByText(shown, { normalizer: exact });
    expect(element.tagName).toBe(tag);
    expect(element).toHaveClass('whitespace-pre-wrap');
  }
});

it('keeps the spaces of suspended session locations and saved directories and shows every character', async () => {
  const exact = (text: string) => text;
  const name = ' t1/my  app\tx\ny\x1b[2J\u202E ';
  const shown = '" t1/my  app\\tx\\ny\\x1b[2J\\u202e "';
  const summary = { ...suspendedSummary(), display_location: name } as ViewerSession;
  seedStore([summary], [viewerTarget('t2'), viewerTarget('bare', { kind: 'local-bare', resource_allocation_kind: 'fixed', offers_attached_directories: false, requires_project_directory: true })]);
  mockFetch({
    '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [summary], total: 1, has_more: false }),
    '/api/v1/sessions/s1/row': () => jsonResponse({
      revision: 1,
      row: {
        ...suspendedDetail(),
        display_location: name,
        compatible_resume_targets: ['t2', 'bare'],
        additional_mounts: [
          { source: '/host/my  dir', destination: '/work/a', access: 'ro' },
          { source: name, destination: '/work/b', access: 'ro' },
        ],
      },
    } as SessionRowResponse),
    '/api/v1/preflight/resume': () => jsonResponse({ kind: 'ready' }),
  });
  render(<ResumeView workspaceId="w1" sessionId="s1" />);
  const header = await screen.findByText(`suspended · ${shown} · p1`, { normalizer: exact });
  expect(header).toHaveClass('whitespace-pre-wrap');
  const row = screen.getByText(`${shown} · p1 · running`, { normalizer: exact });
  expect(row).toHaveClass('whitespace-pre', 'text-ellipsis');
  expect(row).not.toHaveClass('truncate');
  fireEvent.change(screen.getByLabelText('Resume target'), { target: { value: 'bare' } });
  const saved = screen.getByText(
    `A bare target cannot attach directories. The session starts without its saved directories: /host/my  dir, ${shown}. They stay saved for a later resume in a container.`,
    { normalizer: exact },
  );
  expect(saved).toHaveClass('whitespace-pre-wrap');
});

// Hard-won: #2570: the preview said that untracked files are copied into the container
it('says which uncommitted work a converted checkout loses', () => {
  const warnings = (preview: Partial<RawConversionPreview>) => {
    const { container, unmount } = render(<Preview preview={{ ...CONVERSION, unpushed_commits: 0, ...preview }} />);
    const text = [...container.querySelectorAll('p.text-xs')].map(line => line.textContent);
    unmount();
    return text;
  };
  const staysHere =
    '/home/me/app stays on its original host and will no longer track this session. Push the branch to share changes made in the container.';
  const copied = 'Staged and unstaged changes are copied into the container.';
  const ignored = 'Ignored files such as build output, .env, and node_modules are not copied.';

  expect(warnings({})).toEqual([
    copied,
    'Untracked files are not copied. They stay in the original checkout.',
    ignored,
    staysHere,
  ]);
  expect(warnings({ staged_files: 0, unstaged_files: 0, host_checkout_retained: false })).toEqual([
    'Untracked files are not copied and will be lost.',
    ignored,
  ]);
  expect(warnings({ untracked_files: 0 })).toEqual([copied, ignored, staysHere]);
});

describe('resume into another directory when the working directory is gone', () => {
  const MISSING = { kind: 'missing-directory', original_directory: '/old/worktree', target_id: 't2' };
  const SAVED_EDITS = { ...MISSING, has_saved_uncommitted_edits: true };

  function validated(directory: string, plain?: string) {
    return {
      project_directory: directory,
      ...(plain && { plain_directory: plain }),
      managed_worktree: { available: false, default_create: false },
      remote_repairs: [],
      dirty_repositories: [],
      remote_repositories: [],
      local_changes_excluded: false,
    };
  }

  function setup(options: {
    preflight?: unknown;
    validate?: (body: Record<string, unknown>) => Response | Promise<Response>;
    compatible?: string[];
  } = {}) {
    seedStore([suspendedSummary()]);
    const validations: Record<string, unknown>[] = [];
    const actions: Record<string, unknown>[] = [];
    const preflights: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [suspendedSummary()], total: 1, has_more: false }),
      '/api/v1/sessions/s1/row': () =>
        jsonResponse({
          revision: 1,
          row: { ...suspendedDetail(), compatible_resume_targets: options.compatible ?? ['t2', 't3'] },
        } as SessionRowResponse),
      '/api/v1/preflight/resume': (_url, init) => {
        preflights.push(JSON.parse(String(init?.body)));
        return jsonResponse(options.preflight ?? MISSING);
      },
      '/api/v1/preflight/new': (_url, init) => {
        const body = JSON.parse(String(init?.body)) as Record<string, unknown>;
        validations.push(body);
        const plain = String(body.project_directory).startsWith('/plain') ? 'no_repository' : undefined;
        return (options.validate ?? (() => jsonResponse(validated(`/canonical${body.project_directory}`, plain))))(body);
      },
      '/api/v1/paths/complete': () => jsonResponse({ candidates: [], truncated: false }),
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)));
        return new Response('', { status: 202 });
      },
    });
    render(<ResumeView workspaceId="w1" sessionId="s1" />);
    return { validations, actions, preflights };
  }

  const type = (value: string) =>
    fireEvent.change(screen.getByRole('textbox', { name: 'Replacement directory' }), { target: { value } });
  const resumeButton = () => screen.getByRole('button', { name: 'Resume session' });

  it('shows the missing path and target, and keeps Resume off until the typed directory validates', async () => {
    const { validations } = setup();
    expect(await screen.findByText('Missing directory: /old/worktree')).toBeInTheDocument();
    expect(screen.getByText('Target: t2')).toBeInTheDocument();
    expect(resumeButton()).toBeDisabled();
    type('/new/dir');
    expect(resumeButton()).toBeDisabled();
    expect(await screen.findByText('Resume will use /canonical/new/dir.')).toBeInTheDocument();
    expect(validations).toEqual([
      { profile_id: 'p1', bundle_id: '', target_id: 't2', project_directory: '/new/dir' },
    ]);
    expect(resumeButton()).toBeEnabled();
    expect(screen.queryByRole('checkbox', { name: /Restore saved uncommitted edits/ })).not.toBeInTheDocument();
  });

  it('refuses to resume when the replacement directory fails validation', async () => {
    setup({ validate: () => jsonResponse({ error: 'project validation failed' }, { status: 400 }) });
    await screen.findByText('Missing directory: /old/worktree');
    type('/not/there');
    expect(await screen.findByRole('alert')).toHaveTextContent('project validation failed');
    expect(screen.queryByText(/Resume will use/)).not.toBeInTheDocument();
    expect(resumeButton()).toBeDisabled();
  });

  it('dispatches the canonical directory and sends no restore flag unless asked', async () => {
    const { actions } = setup();
    await screen.findByText('Missing directory: /old/worktree');
    type('/new/dir');
    await screen.findByText('Resume will use /canonical/new/dir.');
    fireEvent.click(resumeButton());
    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toMatchObject({ action: 'resume', session_id: 's1', target_id: 't2', project_directory: '/canonical/new/dir' });
    expect(actions[0]).not.toHaveProperty('restore_uncommitted_edits');
  });

  it('ignores a validation reply for text that was replaced by newer input', async () => {
    const replies = new Map<string, (response: Response) => void>();
    setup({
      validate: body =>
        new Promise<Response>(resolve => replies.set(String(body.project_directory), resolve)),
    });
    await screen.findByText('Missing directory: /old/worktree');
    type('/first');
    await waitFor(() => expect(replies.has('/first')).toBe(true));
    type('/second');
    await waitFor(() => expect(replies.has('/second')).toBe(true));
    await act(async () => {
      replies.get('/first')?.(jsonResponse(validated('/canonical/first')));
    });
    expect(screen.queryByText(/Resume will use/)).not.toBeInTheDocument();
    expect(resumeButton()).toBeDisabled();
    await act(async () => {
      replies.get('/second')?.(jsonResponse(validated('/canonical/second')));
    });
    expect(await screen.findByText('Resume will use /canonical/second.')).toBeInTheDocument();
    expect(resumeButton()).toBeEnabled();
  });

  it('turns Resume off again as soon as the validated text is edited', async () => {
    setup();
    await screen.findByText('Missing directory: /old/worktree');
    type('/new/dir');
    await screen.findByText('Resume will use /canonical/new/dir.');
    type('/new/dir2');
    expect(resumeButton()).toBeDisabled();
    expect(screen.queryByText('Resume will use /canonical/new/dir.')).not.toBeInTheDocument();
  });

  it('offers restoring saved edits, unchecked, only when edits were saved', async () => {
    setup({ preflight: SAVED_EDITS });
    await screen.findByText('Missing directory: /old/worktree');
    expect(screen.queryByRole('checkbox', { name: /Restore saved uncommitted edits/ })).not.toBeInTheDocument();
    type('/new/dir');
    const restore = await screen.findByRole('checkbox', { name: /Restore saved uncommitted edits/ });
    expect(restore).not.toBeChecked();
    expect(screen.getByText(/Staging is not kept\. Resume checks that they apply before writing anything/)).toBeInTheDocument();
  });

  it('does not offer restoring saved edits into a plain directory and says why', async () => {
    const { actions } = setup({ preflight: SAVED_EDITS });
    await screen.findByText('Missing directory: /old/worktree');
    type('/plain/dir');
    await screen.findByText('Resume will use /canonical/plain/dir.');
    expect(screen.queryByRole('checkbox', { name: /Restore saved uncommitted edits/ })).not.toBeInTheDocument();
    expect(screen.getByText('Saved edits can only be restored into a Git checkout.')).toBeInTheDocument();
    fireEvent.click(resumeButton());
    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toMatchObject({ project_directory: '/canonical/plain/dir' });
    expect(actions[0]).not.toHaveProperty('restore_uncommitted_edits');
  });

  it('drops a restore choice made for a Git checkout when the directory changes to a plain one', async () => {
    const { actions } = setup({ preflight: SAVED_EDITS });
    await screen.findByText('Missing directory: /old/worktree');
    type('/new/dir');
    fireEvent.click(await screen.findByRole('checkbox', { name: /Restore saved uncommitted edits/ }));
    type('/plain/dir');
    await screen.findByText('Resume will use /canonical/plain/dir.');
    fireEvent.click(resumeButton());
    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).not.toHaveProperty('restore_uncommitted_edits');
  });

  it('sends the restore flag only when the person ticked it, and unticks it when the directory changes', async () => {
    const { actions } = setup({ preflight: SAVED_EDITS });
    await screen.findByText('Missing directory: /old/worktree');
    type('/new/dir');
    fireEvent.click(await screen.findByRole('checkbox', { name: /Restore saved uncommitted edits/ }));
    type('/other/dir');
    await screen.findByText('Resume will use /canonical/other/dir.');
    expect(screen.getByRole('checkbox', { name: /Restore saved uncommitted edits/ })).not.toBeChecked();
    fireEvent.click(screen.getByRole('checkbox', { name: /Restore saved uncommitted edits/ }));
    fireEvent.click(resumeButton());
    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toMatchObject({
      project_directory: '/canonical/other/dir',
      restore_uncommitted_edits: true,
    });
  });

  it('starts over when the target changes: field, validation and restore choice reset and Resume is checked again', async () => {
    const { preflights } = setup({ preflight: SAVED_EDITS });
    await screen.findByText('Missing directory: /old/worktree');
    type('/new/dir');
    fireEvent.click(await screen.findByRole('checkbox', { name: /Restore saved uncommitted edits/ }));
    fireEvent.change(screen.getByRole('combobox', { name: 'Resume target' }), { target: { value: 't3' } });
    await waitFor(() => expect(preflights.map(body => body.target_id)).toEqual(['t2', 't3']));
    await screen.findByText('Missing directory: /old/worktree');
    expect(screen.getByRole('textbox', { name: 'Replacement directory' })).toHaveValue('');
    expect(screen.queryByText(/Resume will use/)).not.toBeInTheDocument();
    expect(screen.queryByRole('checkbox', { name: /Restore saved uncommitted edits/ })).not.toBeInTheDocument();
    expect(resumeButton()).toBeDisabled();
  });
});
