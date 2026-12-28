import { DirectoriesLeftOut, MountsEditor } from '../MountsEditor';
import { visiblePath } from '../../../visibleText';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  LaunchOptions,
  PreflightNew,
  ProjectBundleSnapshot,
  ProjectCatalogView,
  ViewerProfile,
  ViewerTarget,
} from '../../../api/types';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { jsonResponse, liveRow, mockFetch, snapshot } from '../../../test-utils';
import { displayGiBLimit, formatGiB, parseGiB } from '../../gib';
import NewSessionView from '../NewSessionView';

const GIB = 1024 ** 3;

function viewerProfile(id: string, overrides: Partial<ViewerProfile> = {}): ViewerProfile {
  return {
    id,
    harness_kind: 'claude',
    capabilities_key: `${id}-caps`,
    availability: { status: 'available' },
    ...overrides,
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
    container_host_limits: { cpus: 8, memory_bytes: 32 * GIB },
    default_resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 8 * GIB },
    availability: { status: 'available' },
    recent_project_directories: ['/home/me/app'],
    ...overrides,
  };
}

const PROJECT_BUNDLE: ProjectBundleSnapshot = {
  bundle: {
    primary_repo: 'app',
    repositories: [{ id: 'app', github: 'owner/app', destination: '.' }],
  },
  identities: {},
};

const LAUNCH_OPTIONS: LaunchOptions = {
  revision: 7,
  primary_configured: false,
  profiles: [{ id: 'p1', harness: 'claude' }],
  targets: [
    {
      id: 't1',
      kind: 'local-docker',
      offers_attached_directories: true,
      requires_project_directory: false,
      availability: 'ready',
    },
  ],
  bundles: [
    {
      id: 'b1',
      primary_repository: 'app',
      repositories: [{ id: 'app', github: 'owner/app', destination: '.' }],
    },
  ],
  default: { profile_id: 'p1', target_id: 't1' },
};

const PROJECT_CATALOG: ProjectCatalogView = {
  projects: [{ bundle_id: 'b1', name: 'App', project: PROJECT_BUNDLE }],
  locations: [],
  status: { state: 'ready' },
};

function preflight(overrides: Partial<PreflightNew> = {}): PreflightNew {
  return {
    managed_worktree: { available: false, default_create: false },
    remote_repairs: [],
    dirty_repositories: [],
    remote_repositories: [],
    local_changes_excluded: false,
    ...overrides,
  };
}

function seedStore() {
  useSessionStore.getState().applySnapshot(
    snapshot([], {
      meta: {
        profiles: [viewerProfile('p1')],
        targets: [viewerTarget('t1')],
        bundles: [{ id: 'b1', primary_repository: 'app', repositories: [] }],
      },
    }),
  );
}

function launchButton(): HTMLButtonElement {
  return screen.getByRole('button', { name: 'Launch' }) as HTMLButtonElement;
}

beforeEach(() => {
  seedStore();
  location.hash = '';
  useUiStore.setState({ toasts: [], layers: [], drawerOpen: false, route: { name: 'workspace' } });
});

afterEach(() => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
  useUiStore.setState({ toasts: [], layers: [], drawerOpen: false });
  location.hash = '';
  vi.unstubAllGlobals();
});

describe('new session wizard', () => {
  // The daemon saves a created bundle under its own ID, with the credentials
  // removed from its sources, and answers with that project when asked.
  const SAVED_FRESH = {
    bundle_id: 'org-repo',
    name: 'Repo',
    project: {
      bundle: {
        primary_repo: 'repo',
        repositories: [
          { id: 'repo', github: 'https://github.com/org/repo.git', destination: 'repo' },
          { id: 'tools', github: 'https://github.com/org/tools.git', destination: 'tools' },
        ],
      },
      identities: {},
    },
  };

  function createBundleRoute(bodies: Record<string, unknown>[], notice?: string) {
    return (_url: string, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body));
      bodies.push(body);
      return jsonResponse({ bundle_id: SAVED_FRESH.bundle_id, notice, ...(body.include_project ? { project: SAVED_FRESH } : {}) });
    };
  }

  it('shows the notice from creating a bundle', async () => {
    const notice = 'Credentials removed';
    mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/bundles': createBundleRoute([], notice),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    fireEvent.click(await screen.findByRole('button', { name: '+ Create bundle from repository' }));
    fireEvent.change(screen.getByLabelText('Repository source'), { target: { value: 'owner/fresh' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create bundle' }));
    await waitFor(() => expect(useUiStore.getState().toasts.at(-1)?.text).toBe(notice));
  });

  const failedCatalog = { ...PROJECT_CATALOG, status: { state: 'failed', errors: ['Catalog scan failed'] } };

  // Retry only read the failed catalog without restarting discovery.
  it('posts a catalog retry and polls until discovery finishes', async () => {
    let reads = 0;
    const { calls } = mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/projects': () => jsonResponse([
        failedCatalog, { ...PROJECT_CATALOG, status: { state: 'refreshing' } }, PROJECT_CATALOG,
      ][reads++]),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Retry project catalog' }));
    expect(calls.find(call => call.url === '/api/v1/projects?retry=true')?.init?.method).toBe('POST');
    await waitFor(() => expect(reads).toBe(3));
    expect(screen.queryByText('Catalog scan failed')).not.toBeInTheDocument();
  });

  // A second click while a retry polled aborted it and queued another scan.
  it('shows a catalog retry as busy and ignores clicks until it finishes', async () => {
    let release!: (response: Response) => void;
    const pending = new Promise<Response>(resolve => { release = resolve; });
    let reads = 0;
    const { calls } = mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/projects': () => [
        jsonResponse(failedCatalog), jsonResponse({ ...PROJECT_CATALOG, status: { state: 'refreshing' } }), pending,
      ][reads++],
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    const retry = await screen.findByRole('button', { name: 'Retry project catalog' });
    fireEvent.click(retry);
    expect(retry).toBeDisabled();
    expect(retry).toHaveAttribute('aria-busy', 'true');
    await waitFor(() => expect(reads).toBe(3));
    fireEvent.click(retry);
    expect(calls.filter(call => call.url === '/api/v1/projects?retry=true')).toHaveLength(1);
    await act(async () => release(jsonResponse(PROJECT_CATALOG)));
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Retry project catalog' })).toBeNull());
  });

  // A failed retry request was sent again when a bundle changed meanwhile.
  it('sends a catalog retry once and shows its failure when a bundle changes meanwhile', async () => {
    let release!: (response: Response) => void;
    const retried = new Promise<Response>(resolve => { release = resolve; });
    let reads = 0;
    const { calls } = mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/projects': () => reads++ ? retried : jsonResponse(failedCatalog),
      '/api/v1/bundles/b1': () => new Response(null, { status: 204 }),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    const retry = await screen.findByRole('button', { name: 'Retry project catalog' });
    fireEvent.click(retry);
    fireEvent.click(screen.getByRole('option', { name: /b1/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Delete bundle b1' }));
    await waitFor(() => expect(screen.queryByRole('option', { name: /b1/ })).toBeNull());
    await act(async () => release(jsonResponse({ error: 'Retry failed' }, { status: 500 })));
    await screen.findByText('Retry failed');
    expect(calls.filter(call => call.url === '/api/v1/projects?retry=true')).toHaveLength(1);
    expect(retry).toBeEnabled();
  });

  // A late options read brought a deleted bundle back.
  it('discards launch options read before a bundle deletion', async () => {
    let release!: (response: Response) => void;
    const stale = new Promise<Response>(resolve => { release = resolve; });
    let reads = 0;
    let initial = true;
    mockFetch({
      '/api/v1/options': () => [jsonResponse(LAUNCH_OPTIONS), stale, jsonResponse({ ...LAUNCH_OPTIONS, bundles: [] })][reads++],
      '/api/v1/projects': () => {
        const catalog = initial ? failedCatalog : { ...PROJECT_CATALOG, projects: [] };
        initial = false;
        return jsonResponse(catalog);
      },
      '/api/v1/bundles/b1': () => new Response(null, { status: 204 }),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Retry project catalog' }));
    await waitFor(() => expect(reads).toBe(2));
    fireEvent.click(screen.getByRole('option', { name: /b1/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Delete bundle b1' }));
    await waitFor(() => expect(screen.queryByRole('option', { name: /b1/ })).toBeNull());
    await act(async () => release(jsonResponse(LAUNCH_OPTIONS)));
    expect(screen.queryByRole('option', { name: /b1/ })).toBeNull();
    expect(reads).toBe(3);
  });

  // A failed retry replaced the delete error.
  it('keeps catalog retry errors separate from bundle errors', async () => {
    let reads = 0;
    mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/projects': () => reads++ ? jsonResponse({ error: 'Retry failed' }, { status: 500 }) : jsonResponse(failedCatalog),
      '/api/v1/bundles/b1': () => jsonResponse({ error: 'In use' }, { status: 409 }),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    fireEvent.click(await screen.findByRole('option', { name: /b1/ }));
    const remove = screen.getByRole('button', { name: 'Delete bundle b1' });
    fireEvent.click(remove);
    await screen.findByText('In use');
    fireEvent.click(screen.getByRole('button', { name: 'Retry project catalog' }));
    await screen.findByText('Retry failed');
    expect(screen.getByText('In use')).toBeInTheDocument();
    fireEvent.click(remove);
    await screen.findByText('In use');
    expect(screen.getByText('Retry failed')).toBeInTheDocument();
  });

  // A late retry restored the previous source for the same ID.
  it('keeps the saved source when a catalog retry predates a bundle replacement', async () => {
    // The daemon keeps the project ID b1 and replaces its source.
    const saved = {
      bundle_id: 'b1',
      name: 'App',
      project: {
        bundle: { primary_repo: 'app', repositories: [{ id: 'app', github: 'git@github.com:owner/app.git', destination: '.' }] },
        identities: {},
      },
    };
    let release!: (response: Response) => void;
    const stale = new Promise<Response>(resolve => { release = resolve; });
    let reads = 0;
    mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/projects': () => [jsonResponse(failedCatalog), stale, jsonResponse({ ...PROJECT_CATALOG, projects: [saved] })][reads++],
      '/api/v1/bundles': () => jsonResponse({ bundle_id: 'b1', project: saved }),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Retry project catalog' }));
    fireEvent.click(await screen.findByRole('button', { name: '+ Create bundle from repository' }));
    fireEvent.change(screen.getByLabelText('Repository source'), { target: { value: 'git@github.com:owner/app.git' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create bundle' }));
    const list = screen.getByRole('listbox', { name: 'Project bundles' });
    await waitFor(() => expect(within(list).getByRole('option', { selected: true })).toHaveTextContent('App b1 · git@github.com:owner/app.git'));
    release(jsonResponse(PROJECT_CATALOG));
    await waitFor(() => expect(screen.queryByText('Catalog scan failed')).toBeNull());
    expect(within(list).getByRole('option', { selected: true })).toHaveTextContent('git@github.com:owner/app.git');
    expect(within(list).getAllByRole('option')).toHaveLength(1);
  });

  it('shows a created bundle as the daemon saved it, never the typed credentials', async () => {
    // A catalog retry that started before the bundle was created reads the
    // catalog without it and answers last, after a delete failed.
    const bodies: Record<string, unknown>[] = [];
    let releaseStale: (response: Response) => void = () => {};
    const stale = new Promise<Response>(resolve => { releaseStale = resolve; });
    const catalogs = [
      () => jsonResponse({ ...PROJECT_CATALOG, status: { state: 'failed', errors: ['Catalog scan failed'] } }),
      () => stale,
      () => jsonResponse(PROJECT_CATALOG),
    ];
    let catalogReads = 0;
    mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/projects': () => catalogs[catalogReads++](),
      '/api/v1/bundles': createBundleRoute(bodies),
      '/api/v1/bundles/b1': () => jsonResponse({ error: 'Bundle b1 is in use' }, { status: 409 }),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Retry project catalog' }));
    fireEvent.click(screen.getByRole('button', { name: '+ Create bundle from repository' }));
    fireEvent.change(screen.getByLabelText('Repository source'), {
      target: { value: 'org/repo\nhttps://user:secret@github.com/org/tools.git' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Create bundle' }));
    const list = screen.getByRole('listbox', { name: 'Project bundles' });
    await waitFor(() => expect(within(list).getByRole('option', { selected: true })).toHaveTextContent('org-repo'));
    expect(screen.getByLabelText('Repository source')).toHaveValue('');
    fireEvent.click(within(list).getByRole('option', { name: /b1/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Delete bundle b1' }));
    expect(await screen.findByText('Bundle b1 is in use')).toBeInTheDocument();
    releaseStale(jsonResponse(PROJECT_CATALOG));
    await waitFor(() => expect(screen.queryByText('Catalog scan failed')).not.toBeInTheDocument());
    expect(catalogReads).toBe(3);
    expect(bodies).toEqual([{ sources: ['org/repo', 'https://user:secret@github.com/org/tools.git'], include_project: true }]);
    expect(within(list).getByRole('option', { name: /org-repo/ })).toHaveTextContent(
      'Repo org-repo · https://github.com/org/repo.git · https://github.com/org/tools.git',
    );
    expect(screen.getByText('Bundle b1 is in use')).toBeInTheDocument();
    expect(document.body.textContent).not.toContain('secret');
  });

  it('orders and filters bundles and resolves provider auto for the current target', async () => {
    const calls: Record<string, unknown>[] = [];
    const preflights: Record<string, unknown>[] = [];
    let releaseOld: (response: Response) => void = () => {};
    const oldResponse = new Promise<Response>(resolve => { releaseOld = resolve; });
    const options = {
      ...LAUNCH_OPTIONS,
      primary_configured: true,
      profiles: [{ id: 'p1', harness: 'claude' }, { id: 'p2', harness: 'claude' }, { id: 'p3', harness: 'codex' }],
      targets: [...LAUNCH_OPTIONS.targets, { ...LAUNCH_OPTIONS.targets[0], id: 't2' }],
      bundles: [LAUNCH_OPTIONS.bundles[0], { id: 'z-recent', primary_repository: 'needle', repositories: [{ id: 'repo', github: 'owner/thing', destination: '/special' }] }],
    };
    useSessionStore.setState(state => ({ sessionsById: { ...state.sessionsById, recent: { ...liveRow('recent'), bundle_id: 'z-recent', last_activity_at_ms: 123 } } }));
    useSessionStore.setState(state => ({
      meta: state.meta && {
        ...state.meta,
        last_subagent_policies: { 'provider:"Anthropic"': { mode: 'none' } },
      },
    }));
    mockFetch({
      '/api/v1/options': () => jsonResponse(options),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic', p2: 'Anthropic', p3: 'OpenAI' } }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/profiles/select': (_url, init) => { const body = JSON.parse(String(init?.body)); calls.push(body); return body.target_template_id === 't1' ? oldResponse : jsonResponse('p2'); },
      '/api/v1/preflight/new': (_url, init) => { preflights.push(JSON.parse(String(init?.body))); return jsonResponse(preflight()); },
    });
    render(<NewSessionView workspaceId="w1" />);
    await screen.findByRole('button', { name: 'Auto (OpenAI)' });
    const headings = screen.getAllByRole('heading', { level: 2 }).map(heading => heading.textContent);
    expect(headings.indexOf('1 · Target')).toBeLessThan(headings.indexOf('2 · Project'));
    const list = screen.getByRole('listbox', { name: 'Project bundles' });
    expect(list).toHaveClass('max-h-60', 'overflow-y-auto');
    const bundleOptions = within(list).getAllByRole('option');
    expect(bundleOptions[0]).toHaveTextContent('z-recent');
    // Hard-won: c4cc5f0c3: every bundle was a separate Tab stop with no arrow navigation.
    expect(bundleOptions.filter(option => option.tabIndex === 0)).toHaveLength(1);
    await waitFor(() => expect(bundleOptions[1]).toHaveAttribute('aria-selected', 'true'));
    expect(bundleOptions[1]).toHaveAttribute('tabindex', '0');
    act(() => bundleOptions[1].focus());
    fireEvent.keyDown(bundleOptions[1], { key: 'ArrowUp' });
    expect(bundleOptions[0]).toHaveFocus();
    expect(bundleOptions[0]).toHaveAttribute('tabindex', '0');
    expect(bundleOptions[1]).toHaveAttribute('tabindex', '-1');
    fireEvent.keyDown(bundleOptions[0], { key: 'ArrowDown' });
    expect(bundleOptions[1]).toHaveFocus();
    fireEvent.keyDown(bundleOptions[1], { key: 'Home' });
    expect(bundleOptions[0]).toHaveFocus();
    fireEvent.keyDown(bundleOptions[0], { key: 'End' });
    expect(bundleOptions[1]).toHaveFocus();
    fireEvent.change(screen.getByLabelText('Search bundles'), { target: { value: '/SPECIAL' } });
    expect(within(list).getAllByRole('option')).toHaveLength(1);
    expect(within(list).getByRole('option')).toHaveTextContent('z-recent');
    expect(within(list).getByRole('option')).toHaveAttribute('tabindex', '0');
    expect(screen.queryByLabelText('Repository source')).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: '+ Create bundle from repository' }));
    expect(screen.getByLabelText('Repository source')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Auto (Anthropic)' }));
    await waitFor(() => expect(calls).toHaveLength(1));
    fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't2' } });
    await waitFor(() => expect(calls).toHaveLength(2));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p2' });
    releaseOld(jsonResponse('p1'));
    await waitFor(() => expect(screen.getByRole('button', { name: 'Auto (Anthropic) → p2' })).toBeInTheDocument());
    expect(calls[1]).toEqual({ provider: 'Anthropic', profile_id: null, target_template_id: 't2', bundle_id: 'b1', has_additional_mounts: false });
    await waitFor(() => expect(preflights).toContainEqual(expect.objectContaining({ profile_id: 'p2', target_id: 't2' })));
    fireEvent.click(screen.getByRole('button', { name: 'p1 (claude)' }));
    expect(screen.getByRole('button', { name: 'p1 (claude)' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByLabelText('Workers')).not.toBeChecked();
    expect(screen.getByLabelText('Oracle')).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: 'Expand OpenAI accounts' }));
    fireEvent.click(screen.getByRole('button', { name: 'p3 (codex)' }));
  });

  it('ranks and badges recently used bundles from launch options even when only stopped sessions used them, reorders on newer live activity, and keeps it after the session leaves the feed', async () => {
    const options = {
      ...LAUNCH_OPTIONS,
      bundles: [
        LAUNCH_OPTIONS.bundles[0],
        { id: 'z-stopped-recent', primary_repository: 'stopped', repositories: [{ id: 'repo', github: 'owner/stopped', destination: '/stopped' }] },
      ],
      recent_bundles: [{ bundle_id: 'z-stopped-recent', last_activity_at_ms: 5_000 }],
    };
    useSessionStore.setState({ sessionsById: {} });
    mockFetch({
      '/api/v1/options': () => jsonResponse(options),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: {} }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    const list = await screen.findByRole('listbox', { name: 'Project bundles' });
    const bundleOptions = within(list).getAllByRole('option');
    expect(bundleOptions[0]).toHaveTextContent('z-stopped-recent');
    expect(bundleOptions[0]).toHaveTextContent('Recent');

    // Newer live activity in another bundle reorders the open form. Two rows
    // of that bundle arrive in one update, newest first.
    act(() => {
      useSessionStore.setState({
        sessionsById: {
          live: { ...liveRow('live'), bundle_id: LAUNCH_OPTIONS.bundles[0].id, last_activity_at_ms: 9_000 },
          older: { ...liveRow('older'), bundle_id: LAUNCH_OPTIONS.bundles[0].id, last_activity_at_ms: 1_000 },
        },
      });
    });
    await waitFor(() =>
      expect(within(list).getAllByRole('option')[0]).toHaveTextContent(LAUNCH_OPTIONS.bundles[0].id));
    expect(within(list).getAllByRole('option')[1]).toHaveTextContent('z-stopped-recent');

    // Leaving the live feed (suspended elsewhere) keeps the activity it showed.
    act(() => {
      useSessionStore.setState({ sessionsById: {} });
    });
    expect(within(list).getAllByRole('option')[0]).toHaveTextContent(LAUNCH_OPTIONS.bundles[0].id);
    expect(within(list).getAllByRole('option')[0]).toHaveTextContent('Recent');
  });

  it('reports a provider lookup failure, permits manual selection, and retries the lookup', async () => {
    let requests = 0;
    mockFetch({
      '/api/v1/options': () => jsonResponse({ ...LAUNCH_OPTIONS, profiles: [{ id: 'constructor', harness: 'claude' }], primary_configured: true, default: { target_id: 't1' } }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/profiles/providers': () => ++requests === 1
        ? new Response(JSON.stringify({ error: 'provider service unavailable' }), { status: 503 })
        : jsonResponse({ providers: { constructor: 'Anthropic' } }),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    const notice = await screen.findByRole('alert');
    expect(notice).toHaveTextContent('Could not load provider groups: provider service unavailable');
    expect(screen.queryByRole('button', { name: /Auto \(Anthropic\)/ })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'constructor (claude)' }));
    expect(screen.getByRole('button', { name: 'constructor (claude)' })).toHaveAttribute('aria-pressed', 'true');
    fireEvent.click(within(notice).getByRole('button', { name: 'Retry' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic)' });
    expect(requests).toBe(2);
    expect(await screen.findByRole('button', { name: 'constructor (claude)' })).toHaveAttribute('aria-pressed', 'true');
  });

  // Hard-won: #2010: the one-time defaults replaced the account the user had
  // already picked.
  it('keeps the account picked before the defaults are applied', async () => {
    let releaseProviders: () => void = () => {};
    const providersReady = new Promise<void>(resolve => { releaseProviders = resolve; });
    mockFetch({
      '/api/v1/options': () => jsonResponse({ ...LAUNCH_OPTIONS, primary_configured: true }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/profiles/providers': async () => {
        await providersReady;
        return jsonResponse({ providers: { p1: 'Anthropic' } });
      },
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    // Auto (Primary) is on screen while the provider lookup is pending, and the
    // defaults (account p1) wait for that lookup.
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Primary)' }));
    releaseProviders();
    // The defaults expand the preferred account's group once they are applied.
    expect(await screen.findByRole('button', { name: 'p1 (claude)' })).toHaveAttribute('aria-pressed', 'false');
    expect(screen.getByRole('button', { name: 'Auto (Primary)' })).toHaveAttribute('aria-pressed', 'true');
  });

  it('keeps an explicit account picked while provider discovery is pending', async () => {
    let releaseProviders: () => void = () => {};
    const providersReady = new Promise<void>(resolve => { releaseProviders = resolve; });
    mockFetch({
      '/api/v1/options': () => jsonResponse({ ...LAUNCH_OPTIONS, profiles: [
        { id: 'p1', harness: 'claude' }, { id: 'p2', harness: 'codex' },
      ] }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/profiles/providers': async () => {
        await providersReady;
        return jsonResponse({ providers: { p1: 'Anthropic', p2: 'OpenAI' } });
      },
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'p2 (codex)' }));
    releaseProviders();
    expect(await screen.findByRole('button', { name: 'p2 (codex)' })).toHaveAttribute('aria-pressed', 'true');
    expect(await screen.findByRole('button', { name: 'Auto (OpenAI)' })).toBeInTheDocument();
  });

  it('keeps profiles missing from the provider map available for manual selection', async () => {
    mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: {} }),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    expect(await screen.findByRole('alert')).toHaveTextContent('No provider returned for p1');
    await waitFor(() => expect(screen.getByRole('button', { name: 'p1 (claude)' })).toHaveAttribute('aria-pressed', 'true'));
    expect(screen.queryByRole('button', { name: 'Auto (Anthropic)' })).not.toBeInTheDocument();
  });

  it('retries a failed provider Auto selection without switching accounts', async () => {
    let selections = 0;
    mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/profiles/select': () => ++selections === 1
        ? new Response(JSON.stringify({ error: 'quota unavailable' }), { status: 503 })
        : jsonResponse('p1'),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });
    render(<NewSessionView workspaceId="w1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    const notice = await screen.findByRole('alert');
    expect(notice).toHaveTextContent('quota unavailable');
    fireEvent.click(within(notice).getByRole('button', { name: 'Retry' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    expect(selections).toBe(2);
    await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
  });

  it('formats fractional GiB without gluing the whole and fraction digits together', () => {
    expect([4, 4.5, 0.5, 1.25, 10].map(gib => formatGiB(gib * GIB))).toEqual(['4', '4.5', '0.5', '1.25', '10']);
    // A field nobody typed in reads back as the bytes it was filled from.
    const sizes = [1, GIB - 1, GIB + 1, 33_608_118_272, 2 ** 40 + 1, 2 ** 50 - 1];
    expect(sizes.map(bytes => parseGiB(formatGiB(bytes)))).toEqual(sizes);
    // A number field also takes an exponent or a bare fraction.
    expect(['8e0', '.5', '0', '', '-4', '1e300'].map(parseGiB)).toEqual([8 * GIB, GIB / 2, null, null, null, null]);
    // The most a message says can be typed is accepted.
    expect(displayGiBLimit(31.3 * GIB - 1000)).toBe('31.2999');
  });

  it('scopes Auto Primary delegation models and ignores stale effort responses', async () => {
    const actions: Record<string, unknown>[] = [];
    let releaseOld!: (response: Response) => void;
    const old = new Promise<Response>(resolve => { releaseOld = resolve; });
    const models = [
      ['claude', 'Claude Code', 'claude-opus-5-5'], ['antigravity', 'Antigravity', 'claude-opus-5-5'],
      ['dsh', 'DSH', 'deepseek-flash'], ['mcode', 'Muse', 'deepseek-flash'],
    ].map(([harness, harness_name, value]) => ({ harness, harness_name, value, name: value, description: null }));
    const calls = mockFetch({
      '/api/v1/options': () => jsonResponse({ ...LAUNCH_OPTIONS, primary_configured: true, default: { target_id: 't1' } }),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
      '/api/v1/actions': (_url, init) => { actions.push(JSON.parse(String(init?.body))); return new Response('', { status: 202 }); },
      '/api/v1/subagent-options': url => {
        const query = new URL(url, 'http://localhost').searchParams;
        if (query.get('harness') === 'claude') return old;
        return jsonResponse({ models, efforts: query.has('model') ? [{ value: 'high', name: 'High', description: null }] : [], unavailable: [] });
      },
    });
    render(<NewSessionView workspaceId="w1" />);
    await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
    fireEvent.click(screen.getByLabelText('Oracle'));
    fireEvent.click(screen.getByText('Worker models'));
    const model = screen.getByLabelText('Straightforward model');
    await within(model).findByRole('option', { name: 'claude-opus-5-5 [Claude Code]' });
    expect(within(model).getByRole('option', { name: 'claude-opus-5-5 [Antigravity]' })).toBeInTheDocument();
    expect(within(model).getByRole('option', { name: 'deepseek-flash [DSH]' })).toBeInTheDocument();
    expect(within(model).getByRole('option', { name: 'deepseek-flash [Muse]' })).toBeInTheDocument();
    fireEvent.change(model, { target: { value: JSON.stringify({ harness: 'claude', model: 'claude-opus-5-5' }) } });
    await waitFor(() => expect(calls.urls().some(url => url.includes('harness=claude'))).toBe(true));
    fireEvent.change(model, { target: { value: JSON.stringify({ harness: 'antigravity', model: 'claude-opus-5-5' }) } });
    const effort = screen.getByLabelText('Straightforward effort');
    await within(effort).findByRole('option', { name: 'High' });
    fireEvent.change(effort, { target: { value: 'high' } });
    await act(async () => releaseOld(jsonResponse({ models, efforts: [{ value: 'low', name: 'Low' }], unavailable: [] })));
    expect(within(effort).queryByRole('option', { name: 'Low' })).not.toBeInTheDocument();
    fireEvent.change(model, { target: { value: JSON.stringify({ harness: 'dsh', model: 'deepseek-flash' }) } });
    expect(effort).toHaveValue('');
    await within(effort).findByRole('option', { name: 'High' });
    fireEvent.change(effort, { target: { value: 'high' } });
    fireEvent.click(launchButton());
    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toMatchObject({ subagents: { mode: 'mjolnir', no_oracle: true, straightforward: { harness: 'dsh', model: 'deepseek-flash', effort: 'high' } } });
  });

  it('launches Auto (Primary) with an empty profile_id and shows the accepted launch notice', async () => {
    const notice = 'This profile does not support Mjolnir delegation.';
    const preflightBodies: Record<string, unknown>[] = [];
    const actions: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/options': () =>
        jsonResponse({ ...LAUNCH_OPTIONS, primary_configured: true, default: { target_id: 't1' } }),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/preflight/new': (_url, init) => {
        preflightBodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return jsonResponse(preflight());
      },
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return jsonResponse({ notice }, { status: 202 });
      },
    });

    render(<NewSessionView workspaceId="w1" />);
    await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
    expect(screen.getByRole('button', { name: 'Auto (Primary)' })).toHaveAttribute('aria-pressed', 'true');
    expect(preflightBodies.at(-1)?.profile_id).toBe('');

    fireEvent.click(launchButton());
    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toMatchObject({ action: 'new', profile_id: '', target_id: 't1' });
    expect(screen.getByLabelText('Oracle')).toBeChecked();
    expect(actions[0]).not.toHaveProperty('oracle');
    expect(actions[0]).not.toHaveProperty('oracle_choice');
    await waitFor(() => expect(useUiStore.getState().toasts.at(-1)?.text).toContain(notice));
  });

  it('lazy-loads launch options and projects only when the view mounts', async () => {
    const { urls } = mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
      '/api/v1/actions': () => new Response('', { status: 202 }),
    });
    expect(urls()).toEqual([]);

    render(<NewSessionView workspaceId="w1" />);

    await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
    expect(urls().filter(url => url === '/api/v1/options')).toHaveLength(1);
    expect(urls().filter(url => url === '/api/v1/projects')).toHaveLength(1);
    expect(screen.getByRole('button', { name: 'p1 (claude)' })).toHaveAttribute('aria-pressed', 'true');
    expect((screen.getByLabelText('Target') as HTMLSelectElement).value).toBe('t1');
    expect(screen.getByText('App')).toBeInTheDocument();
  });

  // New session opens on a target that can run a session: a saved default
  // that cannot falls back to this computer, and a runtime whose engine this
  // host lacks is not offered at all, whether Mjolnir supplied it by default
  // or the user configured it.
  it('starts on a target that can run and leaves out a runtime this host lacks', async () => {
    const target = (id: string, kind: string, overrides: Partial<LaunchOptions['targets'][number]> = {}) =>
      ({ id, kind, offers_attached_directories: true, requires_project_directory: false, availability: 'ready' as const, ...overrides });
    mockFetch({
      '/api/v1/options': () => jsonResponse({
        ...LAUNCH_OPTIONS,
        targets: [
          target('a-broken', 'ssh-bare', { availability: 'unavailable', unavailable_reason: 'builder did not answer' }),
          target('docker', 'local-docker', { availability: 'unavailable', unavailable_reason: 'Docker is not installed on this host', runtime_missing: true, default_candidate: true }),
          target('my-docker', 'local-docker', { availability: 'unavailable', unavailable_reason: 'Docker is not installed on this host', runtime_missing: true }),
          target('localhost', 'local-bare'),
          target('podman', 'local-podman'),
        ],
        default: { profile_id: 'p1', target_id: 'a-broken' },
      }),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
    });

    render(<NewSessionView workspaceId="w1" />);

    const select = await screen.findByLabelText('Target') as HTMLSelectElement;
    await waitFor(() => expect(select.value).toBe('localhost'));
    expect([...select.options].map(option => [option.value, option.disabled])).toEqual([
      ['a-broken', true],
      ['localhost', false],
      ['podman', false],
    ]);
  });

  it('submits remembered delegation grants and worker models without a checkbox edit', async () => {
    const policy = { mode: 'mjolnir' as const, no_oracle: true, orchestrators: true, straightforward: { model: 'pinned' } };
    useSessionStore.setState(state => ({
      meta: state.meta && { ...state.meta, orchestrators_configured: true, last_subagent_policies: { 'provider:"Anthropic"': policy } },
    }));
    const actions: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
      '/api/v1/actions': (_url, init) => { actions.push(JSON.parse(String(init?.body))); return new Response('', { status: 202 }); },
    });
    render(<NewSessionView workspaceId="w1" />);
    await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
    expect(screen.getByLabelText('Orchestrators')).toBeChecked();
    expect(screen.getByLabelText('Oracle')).not.toBeChecked();
    fireEvent.click(launchButton());
    await waitFor(() => expect(actions[0]?.subagents).toEqual(policy));
  });

  it('submits the exact AdditionalMount wire payload on the new action', async () => {
    const bodies: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/preflight/new': () => jsonResponse(preflight()),
      '/api/v1/actions': (_url, init) => {
        bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return new Response('', { status: 202 });
      },
    });

    render(<NewSessionView workspaceId="w1" />);
    await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });

    fireEvent.click(screen.getByRole('button', { name: 'Add mount' }));
    fireEvent.change(screen.getByLabelText('Mount source 1'), { target: { value: '/host/data' } });
    fireEvent.change(screen.getByLabelText('Mount destination 1'), {
      target: { value: '/workspace/data' },
    });
    await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });

    fireEvent.click(launchButton());
    await waitFor(() => expect(bodies).toHaveLength(1));

    const action = bodies[0];
    expect(action.action).toBe('new');
    expect(action.workspace_id).toBe('w1');
    expect(action.profile_id).toBe('p1');
    expect(action.target_id).toBe('t1');
    expect(action.bundle_id).toBe('b1');
    expect(action).not.toHaveProperty('resource_allocation');
    expect(action.additional_mounts).toEqual([
      { source: '/host/data', destination: '/workspace/data', read_only: true },
    ]);
    expect(Object.keys((action.additional_mounts as Record<string, unknown>[])[0])).toEqual([
      'source',
      'destination',
      'read_only',
    ]);
  });

  describe('Muse Code', () => {
    // Registration refuses Muse Code over ACP a second workspace root.
    const BARE = { kind: 'local-bare', resource_allocation_kind: 'fixed', offers_attached_directories: false, requires_project_directory: true } as const;
    const MULTI = {
      id: 'b2',
      primary_repository: 'app',
      repositories: [
        { id: 'app', github: 'owner/app', destination: 'app' },
        { id: 'lib', github: 'owner/lib', destination: 'lib' },
      ],
    };
    let bodies: Record<string, unknown>[];
    let selects: Record<string, unknown>[];
    let preflights: { bundle_id: string; additional_mounts?: unknown[] }[];
    // With `repairs`, the multi-repository bundle's checkouts need Git
    // tracking repairs, and the preflight then lists no repositories.
    // `catalog` answers the project catalog; `pick` answers an automatic
    // provider draw.
    const serve = (
      repairs = false,
      catalog: () => ProjectCatalogView = () => PROJECT_CATALOG,
      pick: (request: Record<string, unknown>) => string = request => (request.has_additional_mounts ? 'n1' : 'm1'),
    ) => {
      bodies = [];
      selects = [];
      preflights = [];
      mockFetch({
        '/api/v1/options': () => jsonResponse({
          ...LAUNCH_OPTIONS,
          profiles: [{ id: 'p1', harness: 'claude' }, { id: 'm1', harness: 'muse' }, { id: 'n1', harness: 'muse-native' }],
          bundles: [...LAUNCH_OPTIONS.bundles, MULTI],
          targets: [...LAUNCH_OPTIONS.targets, { id: 'nitro', kind: 'ssh-nitro', offers_attached_directories: false, requires_project_directory: false, availability: 'ready' }, { id: 't2', ...BARE, availability: 'ready' }],
          default: { profile_id: 'm1', target_id: 't1' },
        }),
        '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic', m1: 'Muse', n1: 'Muse' } }),
        '/api/v1/profiles/select': (_url, init) => {
          const request = JSON.parse(String(init?.body)) as Record<string, unknown>;
          selects.push(request);
          return jsonResponse(pick(request));
        },
        '/api/v1/projects': () => jsonResponse(catalog()),
        '/api/v1/paths/complete': () => jsonResponse({ candidates: [], truncated: false }),
        '/api/v1/preflight/new': (_url, init) => {
          const request = JSON.parse(String(init?.body)) as { project_directory?: string; bundle_id: string };
          preflights.push(request);
          const ids = request.project_directory ? [] : request.bundle_id === 'b2' ? ['app', 'lib'] : ['app'];
          if (repairs && request.bundle_id === 'b2') {
            return jsonResponse(preflight({
              local_changes_excluded: true,
              remote_repairs: [{
                path: '/home/me/lib',
                branch: 'main',
                missing_remote: 'upstream',
                replacement_remote: 'origin',
                fetch_url: 'https://github.com/owner/lib.git',
                push_urls: ['https://github.com/owner/lib.git'],
              }],
            }));
          }
          return jsonResponse(preflight({
            remote_repositories: ids.map(id => ({
              id,
              fetch_url: `https://github.com/owner/${id}.git`,
              default_branch: 'main',
              push_urls: [`https://github.com/owner/${id}.git`],
            })),
          }));
        },
        '/api/v1/actions': (_url, init) => {
          bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
          return new Response('', { status: 202 });
        },
      });
    };
    const multiRepositoryAlert = () => screen.queryByText(
      'Muse Code supports one workspace root, so it cannot open a multi-repository project. Choose another account or a single-repository project.',
    );
    const mountsAlert = () => screen.queryByText(
      'Muse Code supports one workspace root, so it cannot use additional mounts. Remove the additional mounts or choose another account.',
    );
    const reason = () => screen.queryByText('Choose another account, or change the project or mounts above.');
    const ready = () => screen.queryByText('Preflight passed. This project is ready to launch.');
    const repairReason = () => screen.queryByText('Repair Git tracking before launching.');
    const repairPanel = () => screen.queryByText('Git tracking needs repair before this project can launch.');
    // Waits until the preflight for the current choices has answered.
    const preflightAnswered = async (matches: (request: (typeof preflights)[number]) => boolean) => {
      await waitFor(() => expect(preflights.some(matches)).toBe(true), { timeout: 3000 });
      await waitFor(() => expect(screen.queryByText('Checking this project…')).not.toBeInTheDocument(), { timeout: 3000 });
    };
    const addMount = () => {
      fireEvent.click(screen.getByRole('button', { name: 'Add mount' }));
      fireEvent.change(screen.getByLabelText('Mount source 1'), { target: { value: '/host/data' } });
      fireEvent.change(screen.getByLabelText('Mount destination 1'), { target: { value: '/workspace/data' } });
    };

    beforeEach(() => {
      useSessionStore.setState(state => ({
        meta: state.meta && {
          ...state.meta,
          profiles: [viewerProfile('p1'), viewerProfile('m1', { harness_kind: 'muse' }), viewerProfile('n1', { harness_kind: 'muse-native' })],
          targets: [viewerTarget('t1'), viewerTarget('t2', BARE)],
          bundles: [...(state.meta.bundles ?? []), { id: 'b2', primary_repository: 'app', repositories: [] }],
        },
      }));
    });

    it('blocks a multi-repository project until the project or the account changes', async () => {
      serve();
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      expect(multiRepositoryAlert()).not.toBeInTheDocument();
      expect(ready()).toBeInTheDocument();

      // The bundle's own list answers before the preflight does.
      fireEvent.click(screen.getByRole('option', { name: /^b2/ }));
      expect(multiRepositoryAlert()).toBeInTheDocument();
      expect(multiRepositoryAlert()).toHaveAttribute('role', 'alert');
      expect(launchButton()).toBeDisabled();
      await preflightAnswered(request => request.bundle_id === 'b2');
      expect(reason()).toBeInTheDocument();
      expect(multiRepositoryAlert()).toBeInTheDocument();
      expect(ready()).not.toBeInTheDocument();

      // Muse Code through its own `muse acp` takes several roots.
      fireEvent.click(screen.getByRole('button', { name: 'n1 (muse-native)' }));
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      expect(multiRepositoryAlert()).not.toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: 'm1 (muse)' }));
      await waitFor(() => expect(multiRepositoryAlert()).toBeInTheDocument(), { timeout: 3000 });

      fireEvent.click(screen.getByRole('button', { name: 'Expand Anthropic accounts' }));
      fireEvent.click(screen.getByRole('button', { name: 'p1 (claude)' }));
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      expect(multiRepositoryAlert()).not.toBeInTheDocument();
      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0]).toMatchObject({ profile_id: 'p1', bundle_id: 'b2' });
    });

    it.each(['nitro', 't2'])('leaves draft directories out of %s launch (Nitro absent from snapshot, t2 bare)', async target => {
      serve();
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      addMount();
      fireEvent.change(screen.getByLabelText('Target'), { target: { value: target } });
      if (target === 't2') fireEvent.change(screen.getByLabelText('Project directory'), { target: { value: '/home/me/app' } });
      expect(screen.queryByText('Add mount')).not.toBeInTheDocument();
      expect(screen.queryByLabelText(/^Mount (source|destination|access)/)).not.toBeInTheDocument();
      expect(screen.getByText(/cannot attach directories.*[/]host[/]data/)).toBeInTheDocument();
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      expect(preflights.at(-1)).toMatchObject({ target_id: target });
      expect(preflights.at(-1)).not.toHaveProperty('additional_mounts');
      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0]).toMatchObject({ target_id: target });
      expect(bodies[0]).not.toHaveProperty('additional_mounts');
    });

    it('blocks additional mounts and keeps them while the account or target changes', async () => {
      serve();
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      // An empty row already warns, before it asks to be finished.
      fireEvent.click(screen.getByRole('button', { name: 'Add mount' }));
      expect(mountsAlert()).toBeInTheDocument();
      expect(screen.getByText('Choose another account, or change the project or mounts above.')).toBeInTheDocument();
      fireEvent.click(screen.getByRole('button', { name: 'Remove mount 1' }));
      expect(mountsAlert()).not.toBeInTheDocument();
      addMount();
      expect(mountsAlert()).toBeInTheDocument();
      expect(mountsAlert()).toHaveAttribute('role', 'alert');
      expect(launchButton()).toBeDisabled();
      await preflightAnswered(request => (request.additional_mounts?.length ?? 0) > 0);
      expect(reason()).toBeInTheDocument();
      expect(ready()).not.toBeInTheDocument();

      // A bare target sends no mounts, so Muse Code opens its one directory,
      // and an unfinished row it hides does not block it either.
      fireEvent.click(screen.getByRole('button', { name: 'Add mount' }));
      fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't2' } });
      fireEvent.change(screen.getByLabelText('Project directory'), { target: { value: '/home/me/app' } });
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      expect(mountsAlert()).not.toBeInTheDocument();
      fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't1' } });
      await waitFor(() => expect(mountsAlert()).toBeInTheDocument(), { timeout: 3000 });
      expect(screen.getByLabelText('Mount source 1')).toHaveValue('/host/data');
      expect(screen.getByLabelText('Mount source 2')).toHaveValue('');
      fireEvent.click(screen.getByRole('button', { name: 'Remove mount 2' }));

      fireEvent.click(screen.getByRole('button', { name: 'Expand Anthropic accounts' }));
      fireEvent.click(screen.getByRole('button', { name: 'p1 (claude)' }));
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      expect(mountsAlert()).not.toBeInTheDocument();
      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0]).toMatchObject({
        profile_id: 'p1',
        additional_mounts: [{ source: '/host/data', destination: '/workspace/data', read_only: true }],
      });
    });

    it('names the multi-repository restriction before asking for Git tracking repairs', async () => {
      serve(true);
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      fireEvent.click(screen.getByRole('option', { name: /^b2/ }));
      await waitFor(() => expect(repairPanel()).toBeInTheDocument(), { timeout: 3000 });
      expect(multiRepositoryAlert()).toBeInTheDocument();
      // No repair makes Muse Code open this project, so the account comes first.
      expect(reason()).toBeInTheDocument();
      expect(repairReason()).not.toBeInTheDocument();
      expect(launchButton()).toBeDisabled();

      fireEvent.click(screen.getByRole('button', { name: 'Expand Anthropic accounts' }));
      fireEvent.click(screen.getByRole('button', { name: 'p1 (claude)' }));
      await waitFor(() => expect(repairReason()).toBeInTheDocument(), { timeout: 3000 });
      expect(repairPanel()).toBeInTheDocument();
      expect(multiRepositoryAlert()).not.toBeInTheDocument();
      expect(reason()).not.toBeInTheDocument();
      expect(launchButton()).toBeDisabled();
    });

    it('redraws Auto when a catalog reload changes the selected project under the same ID', async () => {
      let current: ProjectCatalogView = { ...PROJECT_CATALOG, status: { state: 'failed', errors: ['catalog unavailable'] } };
      // The daemon sees the second repository once the project has it.
      serve(false, () => current, () => (selects.length > 1 ? 'n1' : 'm1'));
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      fireEvent.click(screen.getByRole('button', { name: 'Auto (Muse)' }));
      await screen.findByRole('button', { name: 'Auto (Muse) → m1' });
      expect(selects).toHaveLength(1);

      // The same project reloads unchanged: the account stays without a draw.
      current = { ...PROJECT_CATALOG, status: { state: 'failed', errors: ['catalog still unavailable'] } };
      fireEvent.click(screen.getByRole('button', { name: 'Retry project catalog' }));
      await screen.findByText('catalog still unavailable');
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      expect(selects).toHaveLength(1);

      // It reloads with a second repository under the same ID.
      current = {
        projects: [{
          bundle_id: 'b1',
          name: 'App',
          project: {
            ...PROJECT_BUNDLE,
            bundle: {
              primary_repo: 'app',
              repositories: [...PROJECT_BUNDLE.bundle.repositories, { id: 'lib', github: 'owner/lib', destination: 'lib' }],
            },
          },
        }],
        locations: [],
        status: { state: 'ready' },
      };
      fireEvent.click(screen.getByRole('button', { name: 'Retry project catalog' }));
      await screen.findByRole('button', { name: 'Auto (Muse) → n1' });
      expect(selects).toHaveLength(2);
      expect(selects[1]).toMatchObject({ profile_id: 'm1', bundle_id: 'b1', has_additional_mounts: false });
      expect(multiRepositoryAlert()).not.toBeInTheDocument();
    });

    // Withholding GitHub credentials changes which accounts Auto may choose (#3395).
    it('redraws Auto when withholding GitHub credentials', async () => {
      serve(false, undefined, request => request.no_github_credentials ? 'n1' : 'm1');
      render(<NewSessionView workspaceId="w1" />);
      fireEvent.click(await screen.findByRole('button', { name: 'Auto (Muse)' }));
      await screen.findByRole('button', { name: 'Auto (Muse) → m1' });
      expect(selects[0]).not.toHaveProperty('no_github_credentials');
      fireEvent.click(screen.getByText('Advanced options'));
      fireEvent.click(screen.getByLabelText('Withhold GitHub credentials'));
      await screen.findByRole('button', { name: 'Auto (Muse) → n1' });
      expect(selects[1]).toMatchObject({ profile_id: 'm1', no_github_credentials: true });
    });

    it('redraws Auto as soon as a mount row is added and omits workspace fields on bare targets', async () => {
      serve();
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      fireEvent.click(screen.getByRole('button', { name: 'Auto (Muse)' }));
      await screen.findByRole('button', { name: 'Auto (Muse) → m1' });
      expect(selects[0]).toMatchObject({ bundle_id: 'b1', has_additional_mounts: false });
      // An empty row already counts, as the Muse Code warning counts it, so
      // the native account replaces the ACP one without a conflict alert.
      fireEvent.click(screen.getByRole('button', { name: 'Add mount' }));
      expect(launchButton()).toBeDisabled();
      await screen.findByRole('button', { name: 'Auto (Muse) → n1' });
      expect(selects[1]).toMatchObject({ profile_id: 'm1', bundle_id: 'b1', has_additional_mounts: true });
      expect(mountsAlert()).not.toBeInTheDocument();
      fireEvent.change(screen.getByLabelText('Mount source 1'), { target: { value: '/host/data' } });
      fireEvent.change(screen.getByLabelText('Mount destination 1'), { target: { value: '/workspace/data' } });
      expect(selects).toHaveLength(2);
      fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't2' } });
      await screen.findByRole('button', { name: 'Auto (Muse) → m1' });
      expect(selects[2]).not.toHaveProperty('bundle_id');
      expect(selects[2]).not.toHaveProperty('has_additional_mounts');
      fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't1' } });
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies[0]).toMatchObject({ profile_id: 'n1', bundle_id: 'b1' }));
    });
  });

  describe('container size', () => {
    let bodies: Record<string, unknown>[];
    const publish = (sequence: number, target: Partial<ViewerTarget> = {}) =>
      act(() => useSessionStore.getState().applySnapshot(
        snapshot([], {
          sequence,
          meta: {
            profiles: [viewerProfile('p1')],
            targets: [viewerTarget('t1', { default_container_size_source: 'target', ...target })],
            bundles: [
              // The project asks for more memory than the host has.
              { id: 'b1', primary_repository: 'app', repositories: [], default_container_size: { cpus: 6, memory_bytes: 64 * GIB } },
              { id: 'plain', primary_repository: 'app', repositories: [] },
            ],
          },
        }),
      ));
    const none = { cpus: 0, memory_bytes: 0 };
    const nearlyFull: Partial<ViewerTarget> = {
      container_memory_hard_limit_reason: 'this target is configured to enforce RAM limits',
      container_capacity: {
        total: { cpus: 8, memory_bytes: 32 * GIB },
        reserved: none,
        committed: none,
        remaining: { cpus: 8, memory_bytes: 5 * GIB },
        complete: true,
      },
    };
    const shows = (cpu: number, memory: number) => {
      expect(screen.getByLabelText('CPU cores')).toHaveValue(cpu);
      expect(screen.getByLabelText('Memory (GiB)')).toHaveValue(memory);
    };
    const launchable = () => waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });

    beforeEach(() => {
      bodies = [];
      mockFetch({
        '/api/v1/options': () => jsonResponse({
          ...LAUNCH_OPTIONS,
          targets: [LAUNCH_OPTIONS.targets[0], { ...LAUNCH_OPTIONS.targets[0], id: 't2' }],
          bundles: [...LAUNCH_OPTIONS.bundles, { ...LAUNCH_OPTIONS.bundles[0], id: 'plain' }],
          default: { ...LAUNCH_OPTIONS.default, bundle_id: 'b1' },
        }),
        '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
        '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
        '/api/v1/preflight/new': () => jsonResponse(preflight()),
        '/api/v1/actions': (_url, init) => {
          bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
          return new Response('', { status: 202 });
        },
      });
    });

    it('shows the default of the chosen project and leaves it to the daemon', async () => {
      publish(2);
      render(<NewSessionView workspaceId="w1" />);
      await launchable();
      shows(6, 32);
      expect(screen.getByText("This is the project's default size.")).toBeInTheDocument();

      // The daemon decides about a default, so one it would refuse now only warns.
      publish(3, nearlyFull);
      expect(screen.getByText('This launch would be refused: This host has 5 GiB of RAM left; choose less.')).toBeInTheDocument();
      expect(launchButton()).toBeEnabled();

      fireEvent.click(screen.getByRole('option', { name: /^plain/ }));
      shows(2, 8);
      expect(screen.getByText("This is the target's default size.")).toBeInTheDocument();
      await launchable();
      fireEvent.click(screen.getByLabelText('Remember this size for this host'));
      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0]).not.toHaveProperty('resource_allocation');
      expect(bodies[0].remember_container_size).toBe(true);
    });

    it('checks a typed size at once, keeps it when the project changes, and sends it', async () => {
      publish(2, nearlyFull);
      render(<NewSessionView workspaceId="w1" />);
      await launchable();
      fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '3' } });
      expect(screen.getByText('This host has 5 GiB of RAM left; choose less.')).toBeInTheDocument();
      expect(launchButton()).toBeDisabled();
      fireEvent.change(screen.getByLabelText('Memory (GiB)'), { target: { value: '3' } });
      expect(screen.getByText('Memory must be at least 4 GiB.')).toBeInTheDocument();
      expect(launchButton()).toBeDisabled();
      fireEvent.change(screen.getByLabelText('Memory (GiB)'), { target: { value: '4.5' } });
      fireEvent.click(screen.getByRole('option', { name: /^plain/ }));
      shows(3, 4.5);
      await launchable();
      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0].resource_allocation).toEqual({ kind: 'container', cpus: 3, memory_bytes: 4.5 * GIB });
    });

    it('keeps all of the host memory when only the CPU is typed, and drops both on another target', async () => {
      // Rounded for reading this is 31.3 GiB, which is more than the host has.
      const memory_bytes = Math.round(31.3 * GIB) - 1000;
      publish(2, { container_host_limits: { cpus: 8, memory_bytes } });
      render(<NewSessionView workspaceId="w1" />);
      await launchable();
      const edit = () => {
        fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '3' } });
        fireEvent.click(screen.getByLabelText('Remember this size for this host'));
      };
      edit();
      for (const id of ['t2', 't1']) fireEvent.change(screen.getByLabelText('Target'), { target: { value: id } });
      shows(6, memory_bytes / GIB);
      expect(screen.getByLabelText('Remember this size for this host')).not.toBeChecked();

      edit();
      await launchable();
      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0].resource_allocation).toEqual({ kind: 'container', cpus: 3, memory_bytes });
    });
  });

  it('creates a GitHub project for an isolated target, or takes the one that already has its name', async () => {
    const requests: Record<string, unknown>[] = [];
    const preflights: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/preflight/new': (_url, init) => {
        preflights.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return jsonResponse(preflight());
      },
      '/api/v1/projects/create': (_url, init) => {
        const request = JSON.parse(String(init?.body)) as Record<string, unknown>;
        requests.push(request);
        return request.use_existing
          ? jsonResponse({
              repository: 'me/fresh',
              project: { bundle_id: 'fresh', name: 'fresh', project: PROJECT_BUNDLE },
              directory: null,
            })
          : jsonResponse({ error: 'fresh already exists on GitHub.', code: 'github_repository_exists' }, { status: 409 });
      },
    });

    render(<NewSessionView workspaceId="w1" />);
    fireEvent.click(await screen.findByRole('button', { name: '+ Create a new GitHub repository' }));
    fireEvent.change(screen.getByLabelText('GitHub repository name'), { target: { value: 'fresh' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create project' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('fresh already exists on GitHub.');
    fireEvent.click(screen.getByRole('button', { name: 'Use the existing repository' }));

    await waitFor(() => expect(preflights.at(-1)?.bundle_id).toBe('fresh'), { timeout: 3000 });
    expect(requests).toEqual([
      { repository: 'fresh', public: false, use_existing: false },
      { repository: 'fresh', public: false, use_existing: true },
    ]);
    expect(screen.queryByLabelText('GitHub repository name')).not.toBeInTheDocument();
  });

  it('checks a folder again once a new repository was cloned into it', async () => {
    useSessionStore.setState(state => ({
      meta: state.meta && {
        ...state.meta,
        targets: [viewerTarget('t1', { kind: 'local-bare', offers_attached_directories: false, requires_project_directory: true, recent_project_directories: [] })],
      },
    }));
    const requests: Record<string, unknown>[] = [];
    let exists = false;
    let answer = () => {};
    const answered = new Promise<void>(resolve => { answer = resolve; });
    mockFetch({
      '/api/v1/options': () => jsonResponse({
        ...LAUNCH_OPTIONS,
        targets: [{ ...LAUNCH_OPTIONS.targets[0], kind: 'local-bare', offers_attached_directories: false, requires_project_directory: true }],
      }),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/paths/complete': () => jsonResponse({ candidates: [], truncated: false }),
      '/api/v1/preflight/new': () => exists
        ? jsonResponse(preflight({ project_directory: '/home/me/fresh' }))
        : jsonResponse({ error: 'no such folder' }, { status: 409 }),
      '/api/v1/projects/create': (_url, init) => {
        const request = JSON.parse(String(init?.body)) as Record<string, unknown>;
        requests.push(request);
        if (request.repository === 'taken') {
          return jsonResponse({ error: 'taken already exists on GitHub.', code: 'github_repository_exists' }, { status: 409 });
        }
        return answered.then(() => {
          exists = true;
          return jsonResponse({ repository: 'me/fresh', project: null, directory: '/home/me/fresh' });
        });
      },
    });

    render(<NewSessionView workspaceId="w1" />);
    fireEvent.change(await screen.findByLabelText('Project directory'), { target: { value: '/home/me/taken' } });
    expect(await screen.findByText('no such folder', {}, { timeout: 3000 })).toBeInTheDocument();
    expect(launchButton()).toBeDisabled();
    fireEvent.click(screen.getByLabelText('Create a new GitHub repository here'));
    fireEvent.click(screen.getByRole('button', { name: 'Create project' }));
    expect(await screen.findByRole('button', { name: 'Use the existing repository' })).toBeEnabled();

    // An unnamed repository is called after its folder, so the offer to use
    // `taken` does not outlive the folder it was about.
    fireEvent.change(screen.getByLabelText('Project directory'), { target: { value: '/home/me/fresh' } });
    expect(screen.queryByRole('button', { name: 'Use the existing repository' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Create project' }));
    // Nothing that decides where the repository goes can change meanwhile.
    expect(screen.getByLabelText('Project directory')).toBeDisabled();
    expect(screen.getByLabelText('Target')).toBeDisabled();
    expect(screen.getByLabelText('Create a new GitHub repository here')).toBeDisabled();
    answer();

    await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
    expect(requests).toEqual([
      { repository: 'taken', public: false, use_existing: false, target_id: 't1', directory: '/home/me/taken' },
      { repository: 'fresh', public: false, use_existing: false, target_id: 't1', directory: '/home/me/fresh' },
    ]);
  });

  it('gates launching a dirty project on acknowledging each repository', async () => {
    const bodies: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/options': () => jsonResponse(LAUNCH_OPTIONS),
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
      '/api/v1/preflight/new': () =>
        jsonResponse(preflight({ dirty_repositories: ['repo-a', 'repo-b'] })),
      '/api/v1/actions': (_url, init) => {
        bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return new Response('', { status: 202 });
      },
    });

    render(<NewSessionView workspaceId="w1" />);
    const repoA = await screen.findByRole('checkbox', { name: /repo-a/ }, { timeout: 3000 });
    const repoB = screen.getByRole('checkbox', { name: /repo-b/ });
    expect(launchButton()).toBeDisabled();

    fireEvent.click(repoA);
    expect(launchButton()).toBeDisabled();

    fireEvent.click(repoB);
    await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
    fireEvent.click(launchButton());

    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0].dirty_ack).toEqual(['repo-a', 'repo-b']);
  });

  describe('Git start point', () => {
    const BARE = { kind: 'local-bare', offers_attached_directories: false, requires_project_directory: true } as const;
    // Full commit IDs: registration refuses a shorter At, and a shorter Diff
    // base with the history limit.
    const AT = '0123456789abcdef0123456789abcdef01234567';
    const BASE = 'fedcba9876543210fedcba9876543210fedcba98';
    let bodies: Record<string, unknown>[];
    const serve = (
      worktree: PreflightNew['managed_worktree'],
      bundles: LaunchOptions['bundles'] = LAUNCH_OPTIONS.bundles,
      repositories: (bundleId: string) => string[] = () => ['app'],
    ) => {
      bodies = [];
      mockFetch({
        '/api/v1/options': () => jsonResponse({
          ...LAUNCH_OPTIONS,
          bundles,
          targets: [...LAUNCH_OPTIONS.targets, { id: 't2', ...BARE, availability: 'ready' }],
        }),
        '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
        '/api/v1/projects': () => jsonResponse(PROJECT_CATALOG),
        '/api/v1/paths/complete': () => jsonResponse({ candidates: [], truncated: false }),
        '/api/v1/preflight/new': (_url, init) => {
          const request = JSON.parse(String(init?.body)) as { project_directory?: string; bundle_id: string };
          return jsonResponse(
            request.project_directory
              ? preflight({ managed_worktree: worktree })
              : preflight({
                remote_repositories: repositories(request.bundle_id).map(id => ({
                  id,
                  fetch_url: `https://github.com/owner/${id}.git`,
                  default_branch: 'main',
                  push_urls: [`https://github.com/owner/${id}.git`],
                })),
              }),
          );
        },
        '/api/v1/actions': (_url, init) => {
          bodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
          return new Response('', { status: 202 });
        },
      });
    };
    const typeStartPoint = () => {
      fireEvent.change(screen.getByLabelText('At (commit)'), { target: { value: AT } });
      fireEvent.click(screen.getByLabelText('Keep only commits reachable from At and Diff base'));
      fireEvent.change(screen.getByLabelText('Branch'), { target: { value: 'topic' } });
      fireEvent.change(screen.getByLabelText('Diff base'), { target: { value: BASE } });
    };
    const hint = () => screen.queryByText('Branch and Diff base apply only with an isolated managed checkout.');
    const atHint = () =>
      screen.queryByText('At (commit) and Keep only commits reachable from At and Diff base apply only on an isolated target.');
    const historyLimit = () => screen.getByLabelText('Keep only commits reachable from At and Diff base');
    const singleRepositoryHint = () =>
      screen.queryByText('Keep only commits reachable from At and Diff base applies only to a single-repository project.');
    const atError = () => screen.queryByText('At (commit) must be a full commit ID.');
    const baseError = () =>
      screen.queryByText('With Keep only commits reachable from At and Diff base, Diff base must be a full commit ID.');
    const expectAtDisabledButKept = () => {
      expect(screen.getByLabelText('At (commit)')).toBeDisabled();
      expect(screen.getByLabelText('At (commit)')).toHaveValue(AT);
      expect(screen.getByLabelText('Keep only commits reachable from At and Diff base')).toBeDisabled();
      // It shows that the launch has no history limit.
      expect(screen.getByLabelText('Keep only commits reachable from At and Diff base')).not.toBeChecked();
      expect(atHint()).toBeInTheDocument();
    };

    beforeEach(() => {
      useSessionStore.setState(state => ({
        meta: state.meta && { ...state.meta, targets: [viewerTarget('t1'), viewerTarget('t2', BARE)] },
      }));
    });

    it('sends them on a container target, which checks them out whatever the managed checkout says', async () => {
      serve({ available: false, default_create: false });
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      typeStartPoint();
      expect(screen.getByLabelText('At (commit)')).toBeEnabled();
      expect(screen.getByLabelText('Keep only commits reachable from At and Diff base')).toBeEnabled();
      expect(screen.getByLabelText('Branch')).toBeEnabled();
      expect(screen.getByLabelText('Diff base')).toBeEnabled();
      expect(hint()).not.toBeInTheDocument();
      expect(atHint()).not.toBeInTheDocument();

      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0]).toMatchObject({
        target_id: 't1',
        at: AT,
        no_later_history: true,
        branch: 'topic',
        base: BASE,
      });
      expect(bodies[0]).not.toHaveProperty('create_managed_worktree');
    });

    it('disables them on a bare target without a managed checkout and leaves them out of the launch', async () => {
      serve({ available: true, default_create: true });
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      typeStartPoint();
      fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't2' } });
      const checkout = screen.getByLabelText('Create an isolated managed checkout');
      await waitFor(() => expect(checkout).toBeChecked(), { timeout: 3000 });
      expect(screen.getByLabelText('Branch')).toBeEnabled();
      expect(hint()).not.toBeInTheDocument();
      // Registration refuses At without a project bundle, which a bare
      // target never sends, managed checkout or not.
      expectAtDisabledButKept();

      // Turning the checkout off keeps what was typed for when it comes back.
      fireEvent.click(checkout);
      expect(screen.getByLabelText('Branch')).toBeDisabled();
      expect(screen.getByLabelText('Diff base')).toBeDisabled();
      expect(screen.getByLabelText('Branch')).toHaveValue('topic');
      expect(hint()).toBeInTheDocument();

      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0]).toMatchObject({ target_id: 't2', project_directory: '/home/me/app', create_managed_worktree: false });
      expect(bodies[0]).not.toHaveProperty('branch');
      expect(bodies[0]).not.toHaveProperty('base');
      expect(bodies[0]).not.toHaveProperty('at');
      expect(bodies[0]).not.toHaveProperty('no_later_history');
    });

    it('disables them on a bare target where a managed checkout is unavailable', async () => {
      serve({ available: false, default_create: false });
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      typeStartPoint();
      fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't2' } });
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      expect(screen.getByLabelText('Create an isolated managed checkout')).toBeDisabled();
      expect(screen.getByLabelText('Branch')).toBeDisabled();
      expect(screen.getByLabelText('Diff base')).toBeDisabled();
      expect(hint()).toBeInTheDocument();
      expectAtDisabledButKept();

      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0]).toMatchObject({ target_id: 't2', create_managed_worktree: false });
      expect(bodies[0]).not.toHaveProperty('branch');
      expect(bodies[0]).not.toHaveProperty('base');
      expect(bodies[0]).not.toHaveProperty('at');
      expect(bodies[0]).not.toHaveProperty('no_later_history');
    });

    it('brings back what was typed when switching from a bare target to a container target', async () => {
      serve({ available: false, default_create: false });
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      typeStartPoint();
      fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't2' } });
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      expectAtDisabledButKept();

      fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't1' } });
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      expect(screen.getByLabelText('At (commit)')).toBeEnabled();
      expect(screen.getByLabelText('Keep only commits reachable from At and Diff base')).toBeEnabled();
      expect(screen.getByLabelText('Keep only commits reachable from At and Diff base')).toBeChecked();
      expect(atHint()).not.toBeInTheDocument();
      expect(hint()).not.toBeInTheDocument();

      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0]).toMatchObject({
        target_id: 't1',
        at: AT,
        no_later_history: true,
        branch: 'topic',
        base: BASE,
      });
    });

    it('blocks the launch until At, and Diff base with the history limit, are full commit IDs', async () => {
      serve({ available: false, default_create: false });
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      typeStartPoint();
      fireEvent.change(screen.getByLabelText('At (commit)'), { target: { value: 'abc1234' } });
      fireEvent.change(screen.getByLabelText('Diff base'), { target: { value: 'HEAD~1' } });
      expect(atError()).toBeInTheDocument();
      expect(baseError()).toBeInTheDocument();
      expect(screen.getByLabelText('At (commit)')).toHaveAttribute('aria-invalid', 'true');
      expect(screen.getByLabelText('Diff base')).toHaveAttribute('aria-invalid', 'true');
      expect(launchButton()).toBeDisabled();
      expect(screen.getByText('Correct the Git start point above.')).toBeInTheDocument();

      fireEvent.change(screen.getByLabelText('At (commit)'), { target: { value: ` ${AT.toUpperCase()} ` } });
      expect(atError()).not.toBeInTheDocument();
      expect(baseError()).toBeInTheDocument();
      expect(launchButton()).toBeDisabled();

      // Without the history limit any revision names Diff base.
      fireEvent.click(historyLimit());
      expect(baseError()).not.toBeInTheDocument();
      expect(screen.getByLabelText('Diff base')).not.toHaveAttribute('aria-invalid');
      expect(launchButton()).toBeEnabled();

      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0]).toMatchObject({ target_id: 't1', at: AT.toUpperCase(), branch: 'topic', base: 'HEAD~1' });
      expect(bodies[0]).not.toHaveProperty('no_later_history');
    });

    it('disables the history limit for a multi-repository project and keeps it for a single-repository one', async () => {
      serve(
        { available: false, default_create: false },
        [...LAUNCH_OPTIONS.bundles, {
          id: 'b2',
          primary_repository: 'app',
          repositories: [
            { id: 'app', github: 'owner/app', destination: 'app' },
            { id: 'lib', github: 'owner/lib', destination: 'lib' },
          ],
        }],
        bundleId => (bundleId === 'b2' ? ['app', 'lib'] : ['app']),
      );
      render(<NewSessionView workspaceId="w1" />);
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      typeStartPoint();
      fireEvent.change(screen.getByLabelText('Diff base'), { target: { value: 'HEAD~1' } });
      expect(baseError()).toBeInTheDocument();

      fireEvent.click(screen.getByRole('option', { name: /^b2/ }));
      await waitFor(() => expect(historyLimit()).toBeDisabled(), { timeout: 3000 });
      expect(historyLimit()).not.toBeChecked();
      expect(singleRepositoryHint()).toBeInTheDocument();
      expect(atHint()).not.toBeInTheDocument();
      expect(screen.getByLabelText('At (commit)')).toBeEnabled();
      // Without the history limit the short Diff base is fine.
      expect(baseError()).not.toBeInTheDocument();
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(1));
      expect(bodies[0]).toMatchObject({ bundle_id: 'b2', at: AT, branch: 'topic', base: 'HEAD~1' });
      expect(bodies[0]).not.toHaveProperty('no_later_history');

      // A bare target says only why At is unavailable.
      fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't2' } });
      await waitFor(() => expect(atHint()).toBeInTheDocument(), { timeout: 3000 });
      expect(singleRepositoryHint()).not.toBeInTheDocument();
      fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't1' } });
      await waitFor(() => expect(singleRepositoryHint()).toBeInTheDocument(), { timeout: 3000 });

      fireEvent.click(screen.getByRole('option', { name: /^App/ }));
      await waitFor(() => expect(historyLimit()).toBeEnabled(), { timeout: 3000 });
      expect(historyLimit()).toBeChecked();
      expect(singleRepositoryHint()).not.toBeInTheDocument();
      fireEvent.change(screen.getByLabelText('Diff base'), { target: { value: BASE } });
      await waitFor(() => expect(launchButton()).toBeEnabled(), { timeout: 3000 });
      fireEvent.click(launchButton());
      await waitFor(() => expect(bodies).toHaveLength(2));
      expect(bodies[1]).toMatchObject({ bundle_id: 'b1', at: AT, no_later_history: true, branch: 'topic', base: BASE });
    });
  });
});

it('preserves whitespace and escapes invisible characters in omitted and read-only directories', () => {
  const source = ' /two  spaces\u202e ';
  const destination = '/work\nspace';
  render(<>
    <DirectoriesLeftOut sources={['  ', source]} />
    <MountsEditor mounts={[{ source, destination, access: 'ro' }]} addable={false} onChange={() => {}} />
  </>);
  const warning = screen.getByRole('status');
  expect(warning).toHaveClass('whitespace-pre-wrap');
  expect(warning.textContent).toMatch('these: ' + visiblePath(source));
  const row = screen.getByText(/→/);
  expect(row).toHaveClass('whitespace-pre-wrap');
  expect(row.textContent).toContain(visiblePath(source) + ' → ' + visiblePath(destination));
});
