import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  ContainerUpgradePreview,
  ControllerAction,
  SuspendPreflight,
  ViewerSession,
  ViewerTarget,
} from '../../../api/types';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { jsonResponse, liveRow, metadata, mockFetch } from '../../../test-utils';
import { hasUnreadableUntracked } from '../SuspendDialog';
import { SessionActionModal } from '../SessionActionModal';
import { useLifecycleModal } from '../useLifecycleModal';

const GiB = 1024 ** 3;

const session = (overrides: Partial<ViewerSession> = {}): ViewerSession =>
  liveRow('s1', {
    title: 'Fix the build',
    given_title: 'Fix the build',
    workspace_id: 'w1',
    target_id: 't1',
    additional_mounts: [{ source: '/src', destination: '/work', read_only: true }],
    resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 4 * GiB },
    container_upgrade_supported: true,
    ...overrides,
  });

const target: ViewerTarget = {
  id: 't1',
  kind: 'container',
  permission_mode: 'default',
  yolo: false,
  subagents_configured: false,
  oracle_configured: false,
  resource_allocation_kind: 'container',
  requires_project_directory: true,
  container_host_limits: { cpus: 8, memory_bytes: 16 * GiB },
  availability: { status: 'available' },
  recent_project_directories: [],
};

const preflight: SuspendPreflight = {
  session_id: 's1',
  untracked: [
    {
      checkout: { repository_id: 'r1', checkout_path: '/repo' },
      path: 'scratch.txt',
      bytes: 12,
      identity: 'sha256:abc',
    },
  ],
  nested_repositories: [],
  untracked_stashes: [],
  keep_dir_entries: [],
  keep_dir_bytes: 0,
  operations: [
    {
      checkout: { repository_id: 'r1', checkout_path: '/repo' },
      kind: 'Rebase',
    },
  ],
  raw: false,
  interrupting: true,
  children_not_handed_back: ['child-1'],
  owning_children_to_suspend: 1,
  blockers: [],
  existing_checkpoint: { verified: true, age_seconds: 120 },
};

const preview: ContainerUpgradePreview = {
  session_id: 's1',
  source_container_id: 'container-1',
  current_image: 'mjolnir:one',
  current_image_id: 'sha256:one',
  target_image: 'mjolnir:two',
  target_image_id: null,
  available: true,
  retained_mounts: ['/work'],
  warning:
    "State in the container's writable layer, including manually installed packages, may be lost.",
  settings: {
    resource_allocation: { kind: 'container', cpus: 4, memory_bytes: 8 * GiB },
    mounts: [{ source: '/src', destination: '/work', read_only: true }],
  },
};

function openModal(kind: 'suspend' | 'container-settings' | 'destroy') {
  act(() => {
    useLifecycleModal.getState().openModal({ kind, sessionId: 's1' });
  });
}

beforeEach(() => {
  useSessionStore.setState({
    sessionsById: { s1: session() },
    meta: metadata({
      workspaces: [{ id: 'w1', name: 'Main', last_opened_at: '2026-01-01T00:00:00Z' }],
      targets: [target],
    }),
    details: {},
  });
  useUiStore.setState({ route: { name: 'conversation', sessionId: 's1' }, layers: [] });
  location.hash = '#conversation/s1';
});

afterEach(() => {
  act(() => useLifecycleModal.getState().closeModal());
  cleanup();
  useSessionStore.setState({ sessionsById: {}, meta: null, details: {} });
  useUiStore.setState({ route: { name: 'workspace' }, layers: [], toasts: [] });
  vi.unstubAllGlobals();
});

describe('Session lifecycle dialogs', () => {
  it('shows raw checkout files and submits without discard consent', async () => {
    const actions: ControllerAction[] = [];
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () =>
        jsonResponse({ ...preflight, raw: true, operations: [] }),
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return new Response('', { status: 202 });
      },
    });

    render(<SessionActionModal />);
    openModal('suspend');

    expect(await screen.findByText('scratch.txt')).toBeInTheDocument();
    expect(screen.getByText(/1 untracked item will stay in the raw checkout/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Suspend session' }));
    await waitFor(() => expect(actions).toEqual([{ action: 'suspend', session_id: 's1' }]));
  });

  it('runs suspend preflight and sends PascalCase shown consent', async () => {
    const actions: ControllerAction[] = [];
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse(preflight),
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return new Response('', { status: 202 });
      },
    });

    render(<SessionActionModal />);
    openModal('suspend');

    expect(await screen.findByText('scratch.txt')).toBeInTheDocument();
    expect(screen.getByText(/Rebase: conflict resolution is discarded/)).toBeInTheDocument();
    expect(screen.getByText(/1 sub-agent has not handed back/)).toBeInTheDocument();
    expect(screen.getByText(/Existing checkpoint/)).toBeInTheDocument();
    expect(
      screen.getByText(/Suspending also suspends 1 child with their own environment/),
    ).toBeInTheDocument();

    // The preflight is asked for with the currently selected options.
    const preflightCall = fetchMock.calls.find(call =>
      call.url.includes('/suspend-preflight'),
    );
    expect(preflightCall?.init?.method ?? 'GET').toBe('GET');
    expect(preflightCall?.url).toContain('without_checkpoint=false');
    expect(preflightCall?.url).toContain('history_only=false');

    fireEvent.click(
      screen.getByRole('checkbox', {
        name: /untracked files, nested repositories, stashes and keep files will be discarded/,
      }),
    );
    fireEvent.click(
      screen.getByRole('checkbox', { name: /these Git operations will be aborted/ }),
    );
    fireEvent.click(screen.getByRole('button', { name: 'Suspend session' }));

    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toEqual({
      action: 'suspend',
      session_id: 's1',
      discard_untracked: {
        Shown: [
          {
            Path: {
              checkout: { repository_id: 'r1', checkout_path: '/repo' },
              path: 'scratch.txt',
              identity: 'sha256:abc',
            },
          },
        ],
      },
      abort_operations: {
        Shown: [
          {
            checkout: { repository_id: 'r1', checkout_path: '/repo' },
            kind: 'Rebase',
          },
        ],
      },
    });
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });

  it.each([false, true])('retries interrupt refusal preserving consent (unreadable=%s)', async unreadable => {
    const actions: ControllerAction[] = [];
    const inventory = { ...preflight, interrupting: false, untracked: [{ ...preflight.untracked[0], identity: unreadable ? 'unreadable:12:100' : 'sha256:abc' }] };
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse(inventory),
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return actions.length === 1
          ? jsonResponse({ error: 'session has a running monitor; pass --interrupt to stop it and suspend' }, { status: 409 })
          : new Response('', { status: 202 });
      },
    });
    render(<SessionActionModal />);
    openModal('suspend');
    await screen.findByText(unreadable ? 'scratch.txt (unreadable)' : 'scratch.txt');
    const button = screen.getByRole('button', { name: unreadable ? 'Discard all untracked and suspend' : 'Suspend session' });
    expect(button).toBeDisabled();
    if (unreadable) expect(screen.getByText(/contents cannot be verified/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('checkbox', { name: unreadable ? /all untracked files, nested repositories/ : /these untracked files, nested repositories/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: /these Git operations will be aborted/ }));
    fireEvent.click(button);
    const retry = await screen.findByRole('button', { name: 'Interrupt & suspend' });
    expect(actions[0]).not.toHaveProperty('interrupt');
    if (unreadable) expect(actions[0]).toHaveProperty('discard_untracked', 'Any');
    fireEvent.click(retry);
    await waitFor(() => expect(actions).toHaveLength(2));
    expect(actions[1]).toEqual({ ...actions[0], interrupt: true });
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });

  it('requires fresh discard-all consent after a pending preflight refresh', async () => {
    const inventory = { ...preflight, untracked: [{ ...preflight.untracked[0], identity: 'unreadable:12:100' }] };
    let resolveRefresh!: (response: Response) => void;
    const refresh = new Promise<Response>(resolve => { resolveRefresh = resolve; });
    let requests = 0;
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => ++requests === 1 ? jsonResponse(inventory) : refresh,
      '/api/v1/actions': () => jsonResponse({ error: 'failed' }, { status: 409 }),
    });
    render(<SessionActionModal />);
    openModal('suspend');
    await screen.findByText('scratch.txt (unreadable)');
    const checkbox = screen.getByRole('checkbox', { name: /all untracked files, nested repositories/ });
    fireEvent.click(checkbox);
    fireEvent.click(screen.getByRole('checkbox', { name: /these Git operations will be aborted/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Discard all untracked and suspend' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Check again' }));
    expect(checkbox).toBeDisabled();
    expect(checkbox).not.toBeChecked();
    await act(async () => resolveRefresh(jsonResponse(inventory)));
    expect(checkbox).not.toBeChecked();
    expect(screen.getByRole('button', { name: 'Discard all untracked and suspend' })).toBeDisabled();
    fireEvent.click(checkbox);
    fireEvent.click(screen.getByRole('checkbox', { name: /these Git operations will be aborted/ }));
    expect(screen.getByRole('button', { name: 'Discard all untracked and suspend' })).toBeEnabled();
  });

  it('sends discard-all and interrupt for an active managed checkout', async () => {
    const actions: ControllerAction[] = [];
    const entry = { ...preflight.untracked[0], identity: 'unreadable:12:100' };
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse({ ...preflight, untracked: [entry], nested_repositories: [entry], keep_dir_entries: [entry] }),
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return new Response('', { status: 202 });
      },
    });
    render(<SessionActionModal />);
    openModal('suspend');
    await screen.findByText('scratch.txt (unreadable)');
    expect(screen.getByText('scratch.txt (nested repository, unreadable)')).toBeInTheDocument();
    expect(screen.getByText('.mj/keep/scratch.txt (unreadable)')).toBeInTheDocument();
    expect(screen.getByText(/Suspending requires discarding all untracked files across this session \(all repositories and linked worktrees\)/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('checkbox', { name: /all untracked files, nested repositories, stashes and keep files across this session \(all repositories and linked worktrees\)/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: /these Git operations will be aborted/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: /Interrupt active work/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Discard all untracked and suspend' }));
    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toMatchObject({ interrupt: true, discard_untracked: 'Any', abort_operations: { Shown: preflight.operations } });
  });

  it('handles unreadable entries in managed inventories and ignores them for raw checkouts', async () => {
    const entry = { ...preflight.untracked[0], identity: 'unreadable:12:100' };
    expect(hasUnreadableUntracked({ ...preflight, untracked: [], nested_repositories: [entry] })).toBe(true);
    expect(hasUnreadableUntracked({ ...preflight, untracked: [], keep_dir_entries: [entry] })).toBe(true);
    const raw = { ...preflight, raw: true, untracked: [entry], operations: [] };
    expect(hasUnreadableUntracked(raw)).toBe(false);
    const actions: ControllerAction[] = [];
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse(raw),
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return new Response('', { status: 202 });
      },
    });
    render(<SessionActionModal />);
    openModal('suspend');
    await screen.findByText('scratch.txt (unreadable)');
    fireEvent.click(screen.getByRole('button', { name: 'Suspend session' }));
    await waitFor(() => expect(actions).toEqual([{ action: 'suspend', session_id: 's1' }]));
  });

  it('gives a session without a size none when only a mount changes', async () => {
    const actions: ControllerAction[] = [];
    mockFetch({
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return new Response('', { status: 202 });
      },
    });
    useSessionStore.setState({
      sessionsById: { s1: session({ resource_allocation: undefined }) },
      meta: metadata({
        targets: [{
          ...target,
          remembered_container_size: { cpus: 6, memory_bytes: 12 * GiB },
          default_resource_allocation: { kind: 'container', cpus: 6, memory_bytes: 12 * GiB },
        }],
      }),
    });
    render(<SessionActionModal />);
    openModal('container-settings');
    fireEvent.change(await screen.findByLabelText('Mount 1 source'), { target: { value: '/other' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save container settings' }));
    await waitFor(() => expect(actions).toEqual([{
      action: 'set-container-settings',
      session_id: 's1',
      resource_allocation: null,
      mounts: [{ source: '/other', destination: '/work', read_only: true }],
    }]));
  });

  it('limits a container to the total of the host budget, shown so that it is accepted when typed', async () => {
    const actions: ControllerAction[] = [];
    mockFetch({
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return new Response('', { status: 202 });
      },
    });
    const none = { cpus: 0, memory_bytes: 0 };
    const publish = (overrides: Partial<ViewerTarget>) => act(() => useSessionStore.setState({
      meta: metadata({ targets: [{ ...target, ...overrides }] }),
    }));
    // Rounded to a whole number this host would have 32 GiB.
    const total = { cpus: 6, memory_bytes: Math.ceil(31.9 * GiB) };
    publish({ container_capacity: { total, reserved: none, committed: none, remaining: total, complete: true } });
    render(<SessionActionModal />);
    openModal('container-settings');
    expect(await screen.findByText('Host limit: 6 CPUs and 31.9 GiB RAM per container.')).toBeInTheDocument();

    const save = (cpus: string, memory: string) => {
      fireEvent.change(screen.getByLabelText('CPUs'), { target: { value: cpus } });
      fireEvent.change(screen.getByLabelText('Memory (GiB)'), { target: { value: memory } });
      fireEvent.click(screen.getByRole('button', { name: 'Save container settings' }));
    };
    save('6', '32');
    expect(screen.getByRole('alert')).toHaveTextContent('Memory exceeds the 31.9 GiB on this host.');
    save('7', '31.9');
    expect(screen.getByRole('alert')).toHaveTextContent('CPU exceeds the 6 CPUs on this host.');

    // An older daemon reports the totals alone.
    publish({});
    expect(screen.getByText('Host limit: 8 CPUs and 16 GiB RAM per container.')).toBeInTheDocument();
    save('6', '31.9');
    expect(screen.getByRole('alert')).toHaveTextContent('Memory exceeds the 16 GiB on this host.');
    expect(actions).toHaveLength(0);

    publish({ container_capacity: { total, reserved: none, committed: none, remaining: total, complete: true } });
    save('6', '31.9');
    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toMatchObject({
      resource_allocation: { kind: 'container', cpus: 6, memory_bytes: Math.round(31.9 * GiB) },
    });
  });

  it('keeps a recorded size below the minimum, but refuses a change that stays below it', async () => {
    const actions: ControllerAction[] = [];
    mockFetch({
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return new Response('', { status: 202 });
      },
    });
    const recorded = { kind: 'container' as const, cpus: 2, memory_bytes: 3 * GiB };
    useSessionStore.setState({ sessionsById: { s1: session({ resource_allocation: recorded }) } });
    render(<SessionActionModal />);
    openModal('container-settings');
    fireEvent.change(await screen.findByLabelText('CPUs'), { target: { value: '3' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save container settings' }));
    expect(screen.getByRole('alert')).toHaveTextContent('Memory must be at least 4 GiB.');
    expect(actions).toHaveLength(0);

    fireEvent.change(screen.getByLabelText('CPUs'), { target: { value: '2' } });
    fireEvent.change(screen.getByLabelText('Mount 1 source'), { target: { value: '/other' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save container settings' }));
    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toMatchObject({ resource_allocation: recorded });
  });

  it('serializes mounts, previews a container upgrade, then confirms writable-layer loss', async () => {
    const actions: ControllerAction[] = [];
    mockFetch({
      '/api/v1/actions': (_url, init) => {
        const action = JSON.parse(String(init?.body)) as ControllerAction;
        actions.push(action);
        if (action.action === 'set-container-settings') return jsonResponse(preview);
        return new Response('', { status: 202 });
      },
    });

    render(<SessionActionModal />);
    openModal('container-settings');

    const cpus = await screen.findByLabelText('CPUs');
    const memory = screen.getByLabelText('Memory (GiB)');
    expect(cpus).toHaveValue(2);
    expect(memory).toHaveValue(4);
    expect(screen.getByLabelText('Mount 1 source')).toHaveValue('/src');
    expect(screen.getByLabelText('Mount 1 destination')).toHaveValue('/work');
    expect(screen.getByLabelText('Mount 1 access')).toHaveValue('ro');

    fireEvent.change(cpus, { target: { value: '4' } });
    fireEvent.change(memory, { target: { value: '8' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save container settings' }));

    expect(await screen.findByText('mjolnir:two')).toBeInTheDocument();
    expect(screen.getAllByText(/writable layer, including manually installed packages/).length).toBeGreaterThan(0);
    expect(actions).toHaveLength(1);
    expect(actions[0]).toEqual({
      action: 'set-container-settings',
      session_id: 's1',
      resource_allocation: { kind: 'container', cpus: 4, memory_bytes: 8 * GiB },
      mounts: [{ source: '/src', destination: '/work', read_only: true }],
    });

    fireEvent.click(
      screen.getByRole('checkbox', {
        name: /I understand that state in the container's writable layer/,
      }),
    );
    fireEvent.click(screen.getByRole('button', { name: 'Upgrade container' }));

    await waitFor(() => expect(actions).toHaveLength(2));
    expect(actions[1]).toEqual({
      action: 'upgrade-container',
      request: { selection: preview, acknowledge_writable_layer_loss: true },
    });
  });

  it('destroys through the dedicated route and navigates away from the session', async () => {
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/destroy': () => new Response('', { status: 202 }),
    });

    render(<SessionActionModal />);
    openModal('destroy');

    expect(
      await screen.findByText(/Permanently remove this session, its environment/),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Destroy session' }));

    await waitFor(() => expect(fetchMock.calls).toHaveLength(1));
    expect(fetchMock.calls[0]?.url).toBe('/api/v1/sessions/s1/destroy');
    expect(fetchMock.calls[0]?.init?.method).toBe('POST');
    expect(fetchMock.calls.some(call => call.url.includes('/api/v1/actions'))).toBe(false);

    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(useUiStore.getState().route).toEqual({ name: 'workspace', workspaceId: 'w1' });
  });
});
