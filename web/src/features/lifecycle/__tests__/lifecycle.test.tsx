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
  offers_attached_directories: true,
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
    },
  ],
  nested_repositories: [],
  untracked_stashes: [],
  keep_dirs: [],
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

function openModal(
  kind: 'rename' | 'change-workspace' | 'suspend' | 'container-settings' | 'retry-container-upgrade' | 'destroy',
) {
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
  it('prefills Rename with the default title without its display suffix', () => {
    useSessionStore.setState({ sessionsById: { s1: session({ given_title: undefined, title: 'Task', display_title: 'Task · abcdef01' }) } });
    render(<SessionActionModal />);
    openModal('rename');
    expect(screen.getByRole('textbox')).toHaveValue('Task');
  });

  it.each(['change-workspace', 'suspend', 'container-settings', 'retry-container-upgrade', 'destroy'] as const)(
    'keeps the generated ID suffix of a disambiguated title in the %s dialog subtitle',
    kind => {
      mockFetch({
        '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse(preflight),
        '/api/v1/sessions/s1/container-upgrade-preview': () => jsonResponse(preview),
      });
      useSessionStore.setState({
        sessionsById: { s1: session({ title: 'Fix the build', display_title: 'Fix the build · abcdef01' }) },
      });
      render(<SessionActionModal />);
      openModal(kind);
      const suffix = screen.getByText('· abcdef01', { exact: false });
      expect(suffix).toHaveClass('shrink-0');
      expect(suffix.previousElementSibling).toHaveClass('truncate');
      expect(suffix.previousElementSibling).toHaveTextContent('Fix the build');
    },
  );

  it('draws an unsuffixed title as plain subtitle text', () => {
    mockFetch({});
    render(<SessionActionModal />);
    openModal('destroy');
    const subtitle = screen.getByText('Fix the build', { selector: 'p' });
    expect(subtitle.children).toHaveLength(0);
  });

  it('shows raw checkout files and submits without discard or abort consent', async () => {
    const actions: ControllerAction[] = [];
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () =>
        jsonResponse({ ...preflight, raw: true }),
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return new Response('', { status: 202 });
      },
    });

    render(<SessionActionModal />);
    openModal('suspend');

    expect(await screen.findByText('r1:/repo:scratch.txt')).toBeInTheDocument();
    expect(screen.getByText(/1 untracked item will stay in the raw checkout/)).toBeInTheDocument();
    expect(screen.getByText(/^In-progress Git operation \(.+\) stays in the raw checkout and does not travel with the session\./)).toBeInTheDocument();
    expect(screen.queryByText(/will not be kept/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Suspend session' }));
    await waitFor(() => expect(actions).toEqual([{ action: 'suspend', session_id: 's1' }]));
  });

  // Hard-won: #3182: suspend offered to delete the only copy without warning about lost work.
  it('warns before suspending without a checkpoint when no recovery copy exists', async () => {
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () =>
        jsonResponse({ ...preflight, existing_checkpoint: undefined }),
    });
    render(<SessionActionModal />);
    openModal('suspend');

    fireEvent.click(await screen.findByRole('checkbox', { name: /Suspend without a checkpoint/ }));
    expect(await screen.findByText(/deleted environment is lost forever/)).toBeInTheDocument();
    expect(screen.queryByText(/Save a recovery copy and release the environment/)).toBeNull();
  });

  it('runs suspend preflight and sends session-wide consent', async () => {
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

    expect(await screen.findByText('r1:/repo:scratch.txt')).toBeInTheDocument();
    expect(screen.getByText(/Rebase: uncommitted changes to tracked files are saved, with conflicts as ordinary edits/)).toBeInTheDocument();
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
        name: /^I understand all untracked files/,
      }),
    );
    fireEvent.click(
      screen.getByRole('checkbox', { name: /these Git operations will not be kept/ }),
    );
    fireEvent.click(screen.getByRole('button', { name: 'Suspend session' }));

    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toEqual({
      action: 'suspend',
      session_id: 's1',
      discard_untracked: 'Any',
      abort_operations: 'Any',
    });
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });

  it('retries interrupt refusal preserving consent', async () => {
    const actions: ControllerAction[] = [];
    const inventory = { ...preflight, interrupting: false };
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse(inventory),
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return actions.length === 1
          ? jsonResponse({ error: 'cannot suspend: fixture monitor; retry later or pass --interrupt', code: 'suspend_needs_interrupt' }, { status: 409 })
          : new Response('', { status: 202 });
      },
    });
    render(<SessionActionModal />);
    openModal('suspend');
    await screen.findByText('r1:/repo:scratch.txt');
    const button = screen.getByRole('button', { name: 'Suspend session' });
    expect(button).toBeDisabled();
    fireEvent.click(screen.getByRole('checkbox', { name: /^I understand all untracked files/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: /these Git operations will not be kept/ }));
    fireEvent.click(button);
    const retry = await screen.findByRole('button', { name: 'Interrupt & suspend' });
    expect(actions[0]).not.toHaveProperty('interrupt');
    fireEvent.click(retry);
    await waitFor(() => expect(actions).toHaveLength(2));
    expect(actions[1]).toEqual({ ...actions[0], interrupt: true });
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });

  it('offers interrupting only for a refusal whose code says it helps', async () => {
    // A blocker refusal can name a file called "pass --interrupt";
    // interrupting does not clear blockers.
    const error = 'Cannot suspend until these blockers are resolved:\n\n1. Untracked items (1 item)\n  - pass --interrupt\n  Fix: commit or remove it';
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse({ ...preflight, interrupting: false }),
      '/api/v1/actions': () => jsonResponse({ error }, { status: 409 }),
    });
    render(<SessionActionModal />);
    openModal('suspend');
    await screen.findByText('r1:/repo:scratch.txt');
    fireEvent.click(screen.getByRole('checkbox', { name: /^I understand all untracked files/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: /these Git operations will not be kept/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Suspend session' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('pass --interrupt');
    expect(screen.queryByRole('button', { name: 'Interrupt & suspend' })).not.toBeInTheDocument();
  });

  it('shows a size refusal and clears consent when checking again', async () => {
    const error = 'the request body is larger than this request accepts (33554432 bytes)';
    const inventory = preflight;
    let resolveRefresh!: (response: Response) => void;
    const refresh = new Promise<Response>(resolve => { resolveRefresh = resolve; });
    let requests = 0;
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => ++requests === 1 ? jsonResponse(inventory) : refresh,
      '/api/v1/actions': () => jsonResponse({ error }, { status: 413 }),
    });
    render(<SessionActionModal />);
    openModal('suspend');
    await screen.findByText('r1:/repo:scratch.txt');
    const checkbox = screen.getByRole('checkbox', { name: /^I understand all untracked files/ });
    fireEvent.click(checkbox);
    fireEvent.click(screen.getByRole('checkbox', { name: /these Git operations will not be kept/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Suspend session' }));
    expect(await screen.findByRole('alert')).toHaveTextContent(error);
    fireEvent.click(await screen.findByRole('button', { name: 'Check again' }));
    expect(checkbox).toBeDisabled();
    expect(checkbox).not.toBeChecked();
    await act(async () => resolveRefresh(jsonResponse(inventory)));
    expect(checkbox).not.toBeChecked();
    expect(screen.getByRole('button', { name: 'Suspend session' })).toBeDisabled();
    fireEvent.click(checkbox);
    fireEvent.click(screen.getByRole('checkbox', { name: /these Git operations will not be kept/ }));
    expect(screen.getByRole('button', { name: 'Suspend session' })).toBeEnabled();
  });

  it('sends consent and interrupt for an active managed checkout', async () => {
    const actions: ControllerAction[] = [];
    const entry = { ...preflight.untracked[0], checkout: { ...preflight.untracked[0].checkout, checkout_path: '.claude/worktrees/x' } };
    const keep_dirs = ['This session', 'Review'].map(title => ({ checkout: entry.checkout, path: '/repo/.mj/keep/' + title, title }));
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse({ ...preflight, untracked: [entry], nested_repositories: [entry], keep_dirs }),
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return new Response('', { status: 202 });
      },
    });
    render(<SessionActionModal />);
    openModal('suspend');
    await screen.findByText('r1:.claude/worktrees/x:scratch.txt');
    expect(screen.getByText('r1:.claude/worktrees/x:scratch.txt (nested repository)')).toBeInTheDocument();
    expect(screen.getByText('This session')).toBeInTheDocument();
    expect(screen.getByText('Review')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('checkbox', { name: /^I understand all untracked files/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: /these Git operations will not be kept/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: /Interrupt active work/ }));
    fireEvent.click(screen.getByRole('button', { name: 'Suspend session' }));
    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toMatchObject({ interrupt: true, discard_untracked: 'Any', abort_operations: 'Any' });
  });

  const keep = {
    ...preflight,
    operations: [],
    untracked: [],
    keep_dirs: [
      { checkout: preflight.untracked[0].checkout, session_id: 's1', path: 'C:\\repo\\.mj\\keep\\s1', title: 'This session' },
      { checkout: preflight.untracked[0].checkout, session_id: 's2', path: 'C:\\repo\\.mj\\keep\\s2', title: 'Review' },
    ],
  };
  const file = (name: string) => ({ name, kind: 'file', modified: null, size: 123 });
  const exact = (text: string) => text;

  it('ignores a late listing after closing and reopening a keep directory', async () => {
    let resolveFirst!: (response: Response) => void;
    const first = new Promise<Response>(resolve => { resolveFirst = resolve; });
    let requests = 0;
    const { calls } = mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse(keep),
      '/api/v1/sessions/s1/files': () => ++requests === 1 ? first : jsonResponse({ entries: [file('fresh')] }),
    });
    render(<SessionActionModal />);
    openModal('suspend');
    const row = await screen.findByRole('button', { name: 'This session', expanded: true });
    fireEvent.click(row);
    expect(calls.find(call => call.url.includes('/files?'))?.init?.signal?.aborted).toBe(true);
    fireEvent.click(row);
    await screen.findByText('fresh');
    await act(async () => resolveFirst(jsonResponse({ entries: [file('obsolete')] })));
    expect(screen.queryByText('obsolete')).not.toBeInTheDocument();
    expect(screen.getByText('fresh')).toBeInTheDocument();
  });

  it('shows a repeated keep entry once and counts what later pages hold', async () => {
    const pages = [[file('a')], [file('a'), file('b')], [file('c')]];
    const offsets: string[] = [];
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse(keep),
      '/api/v1/sessions/s1/files': url => {
        offsets.push(new URL(url, location.href).searchParams.get('offset')!);
        return jsonResponse({ entries: pages.shift(), total: 4 });
      },
    });
    render(<SessionActionModal />);
    openModal('suspend');
    fireEvent.click(await screen.findByRole('button', { name: '… and 3 more' }));
    fireEvent.click(await screen.findByRole('button', { name: '… and 1 more' }));
    await screen.findByText('c');
    expect(screen.getAllByText('a')).toHaveLength(1);
    expect(offsets).toEqual(['0', '1', '3']);
  });

  it('draws names with their spaces and quotes names a browser would hide or reorder', async () => {
    const checkout = preflight.untracked[0].checkout;
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse({
        ...keep,
        untracked: [{ checkout, path: 'notes  draft.txt' }],
        nested_repositories: [{ checkout, path: 'abc\u202Efdp.exe' }],
        untracked_stashes: [{ checkout, commit: '0123456789ab', message: 'WIP\x1b[2J' }],
        keep_dirs: [{ checkout, session_id: 's1', path: '/repo/.mj/keep/s1', title: 'This session' }],
        operations: [{ checkout: { ...checkout, checkout_path: 'work  tree' }, kind: 'Merge' }],
        blockers: [{
          kind: 'unsupported_path',
          paths: [' lead', 'tab\there', 'two  spaces', ...Array.from({ length: 21 }, (_, index) => `more-${index}`)],
          remedy: 'rename\nit',
        }],
      }),
      '/api/v1/sessions/s1/files': () => jsonResponse({ total: 2, entries: [
        file('a  b'), { name: 'x\ny', kind: 'directory', modified: null, size: 1 },
      ] }),
    });
    render(<SessionActionModal />);
    openModal('suspend');
    await screen.findByText('a  b', { normalizer: exact });
    for (const shown of [
      'r1:/repo:notes  draft.txt', '"r1:/repo:abc\\u202efdp.exe" (nested repository)', 'r1:/repo: stash 01234567 (WIP\\x1b[2J)',
      '" lead"', '"tab\\there"', 'two  spaces', 'more-20', 'Fix: rename\\nit', 'a  b', '"x\\ny"/',
      'r1:work  tree: Merge: uncommitted changes to tracked files are saved, with conflicts as ordinary edits.',
    ]) {
      expect(screen.getByText(shown, { normalizer: exact }).closest('.whitespace-pre-wrap')).not.toBeNull();
    }
  });

  it('opens keep directories whose names are not UTF-8', async () => {
    const directory = (name: string, encoded_path?: string) => ({ name, encoded_path, kind: 'directory', modified: null, size: 1 });
    const keep_dirs = [{ checkout: preflight.untracked[0].checkout, session_id: 's1', path: '/r/.mj/keep/s1', title: 'This session' }];
    const asked: string[] = [];
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse({ ...keep, keep_dirs }),
      '/api/v1/sessions/s1/files': url => {
        asked.push(url.split('path=')[1].split('&')[0]);
        return jsonResponse({ total: 3, entries: asked.length > 1 ? [] : [
          directory('bad\uFFFD', '/r/.mj/keep/s1/bad%FF'), directory('bad\uFFFD', '/r/.mj/keep/s1/bad%FE'), directory('a&b+%FF'),
        ] });
      },
    });
    render(<SessionActionModal />);
    openModal('suspend');
    const rows = await screen.findAllByRole('button', { name: /bad\uFFFD/ });
    expect(rows).toHaveLength(2);
    fireEvent.click(rows[0]);
    await waitFor(() => expect(asked).toHaveLength(2));
    fireEvent.click(rows[1]);
    await waitFor(() => expect(asked).toHaveLength(3));
    fireEvent.click(screen.getByRole('button', { name: /a&b/ }));
    await waitFor(() => expect(asked).toHaveLength(4));
    expect(asked.slice(1, 3)).toEqual(['/r/.mj/keep/s1/bad%FF', '/r/.mj/keep/s1/bad%FE']);
    expect(decodeURIComponent(asked[3])).toBe('/r/.mj/keep/s1/a&b+%FF');
  });

  it('keeps directories apart when one name is the other percent-encoded', async () => {
    const keep_dirs = [{ path: '/r/bad%FF' }, { path: '/r/bad\uFFFD', encoded_path: '/r/bad%FF' }].map(dir => (
      { checkout: preflight.untracked[0].checkout, session_id: null, title: dir.path, ...dir }));
    const errors = vi.spyOn(console, 'error');
    mockFetch({ '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse({ ...keep, keep_dirs }) });
    render(<SessionActionModal />);
    openModal('suspend');
    expect(await screen.findAllByRole('button', { name: /^\/r\/bad/ })).toHaveLength(2);
    expect(errors.mock.calls.flat().join(' ')).not.toContain('same key');
    errors.mockRestore();
  });

  it('can suspend with consent while a failed keep listing can be retried', async () => {
    let requests = 0;
    mockFetch({
      '/api/v1/sessions/s1/suspend-preflight': () => jsonResponse(keep),
      '/api/v1/sessions/s1/files': () => ++requests === 1
        ? jsonResponse({ error: 'Listing failed' }, { status: 500 })
        : jsonResponse({ entries: [file('recovered')] }),
    });
    render(<SessionActionModal />);
    openModal('suspend');
    await screen.findByText('Listing failed');
    fireEvent.click(screen.getByRole('checkbox', { name: /will be discarded/ }));
    expect(screen.getByRole('button', { name: 'Suspend session' })).toBeEnabled();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await screen.findByText('recovered');
    expect(screen.queryByText('Listing failed')).not.toBeInTheDocument();
  });

  it('does not request discard for raw checkouts', async () => {
    const raw = { ...preflight, raw: true, operations: [] };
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
    await screen.findByText('r1:/repo:scratch.txt');
    fireEvent.click(screen.getByRole('button', { name: 'Suspend session' }));
    await waitFor(() => expect(actions).toEqual([{ action: 'suspend', session_id: 's1' }]));
  });

  it('preserves saved directories on Nitro size changes until explicitly removed', async () => {
    const actions: ControllerAction[] = [];
    mockFetch({
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return new Response('', { status: 202 });
      },
    });
    const saved = [{ source: '/src,old', destination: '/work', read_only: true }];
    useSessionStore.setState({
      sessionsById: { s1: session({ additional_mounts: saved }) },
      meta: metadata({
        targets: [{ ...target, kind: 'ssh-nitro', offers_attached_directories: false }],
      }),
    });
    render(<SessionActionModal />);
    openModal('container-settings');
    fireEvent.change(await screen.findByLabelText('CPUs'), { target: { value: '3' } });
    expect(screen.queryByRole('button', { name: 'Add mount' })).toBeNull();
    expect(screen.queryByText(/Source directories must exist/)).toBeNull();
    expect(screen.queryByRole('textbox')).toBeNull();
    expect(screen.queryByRole('combobox')).toBeNull();
    expect(screen.getByText('/src,old → /work (Read-only)')).toBeInTheDocument();
    expect(screen.getByRole('status')).toHaveTextContent(
      'This target cannot attach directories. The session starts without these: /src,old',
    );
    const save = () => fireEvent.click(screen.getByRole('button', { name: 'Save container settings' }));
    save();
    await waitFor(() => expect(screen.queryByLabelText('CPUs')).toBeNull());
    expect(actions).toEqual([{
      action: 'set-container-settings',
      session_id: 's1',
      resource_allocation: { kind: 'container', cpus: 3, memory_bytes: 4 * GiB },
      mounts: saved,
    }]);

    openModal('container-settings');
    fireEvent.click(await screen.findByRole('button', { name: 'Remove mount 1' }));
    expect(screen.queryByText('Attached directories')).toBeNull();
    expect(screen.queryByRole('status')).toBeNull();
    save();
    await waitFor(() => expect(actions[1]).toMatchObject({ action: 'set-container-settings', mounts: [] }));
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
    expect(screen.getByRole('button', { name: 'Add mount' })).toBeEnabled();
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

  function seedRetry() {
    const row = session({
      lifecycle: 'failed',
      capabilities: { ...session().capabilities, resume: false, retry_container_upgrade: true },
      verdict: { ...session().verdict, container_upgrade: 'committed', container_upgrade_retry: 'ready' },
    });
    useSessionStore.setState({ sessionsById: { s1: row } });
  }

  it('drops the retained preview and acknowledgment when cleanup blocks retry', async () => {
    seedRetry();
    mockFetch({ '/api/v1/sessions/s1/container-upgrade': () => jsonResponse(preview) });
    render(<SessionActionModal />);
    openModal('retry-container-upgrade');
    fireEvent.click(await screen.findByRole('checkbox'));
    expect(screen.getByRole('button', { name: 'Retry upgrade' })).toBeEnabled();
    const held = session({ verdict: { ...session().verdict, container_upgrade: 'held' } });
    act(() => useSessionStore.setState({ sessionsById: { s1: held } }));
    expect(screen.getByRole('button', { name: 'Retry upgrade' })).toBeDisabled();
    expect(screen.getByTestId('container-upgrade-hold')).toHaveTextContent(/Only Destroy/);
    expect(screen.queryByRole('checkbox')).toBeNull();
    act(seedRetry);
    expect(await screen.findByRole('checkbox')).not.toBeChecked();
  });

  it('retries a committed container upgrade by loading the retained preview and sending it back unchanged', async () => {
    seedRetry();
    const retained: ContainerUpgradePreview = {
      ...preview,
      settings: { resource_allocation: null, mounts: [], forgotten_mount_sources: ['/old'] },
    };
    const actions: ControllerAction[] = [];
    const fetchMock = mockFetch({
      '/api/v1/sessions/s1/container-upgrade': () => jsonResponse(retained),
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as ControllerAction);
        return new Response('', { status: 202 });
      },
    });

    render(<SessionActionModal />);
    openModal('retry-container-upgrade');

    expect(screen.getByRole('status')).toHaveTextContent('Loading the container upgrade…');
    expect(await screen.findByText('mjolnir:two')).toBeInTheDocument();
    expect(fetchMock.calls[0]?.url).toBe('/api/v1/sessions/s1/container-upgrade');
    expect(fetchMock.calls[0]?.init?.method ?? 'GET').toBe('GET');

    const submit = screen.getByRole('button', { name: 'Retry upgrade' });
    expect(submit).toBeDisabled();
    fireEvent.click(submit);
    expect(actions).toHaveLength(0);

    fireEvent.click(
      screen.getByRole('checkbox', { name: /I understand that state in the container's writable layer/ }),
    );
    expect(submit).toBeEnabled();
    fireEvent.click(submit);

    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0]).toEqual({
      action: 'upgrade-container',
      request: { selection: retained, acknowledge_writable_layer_loss: true },
    });
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });

  it('shows a refused preview load and loads it again on Retry', async () => {
    seedRetry();
    let attempts = 0;
    mockFetch({
      '/api/v1/sessions/s1/container-upgrade': () =>
        ++attempts === 1
          ? jsonResponse({ error: 'Cleanup of this session has begun' }, { status: 409 })
          : jsonResponse(preview),
    });

    render(<SessionActionModal />);
    openModal('retry-container-upgrade');

    expect(await screen.findByRole('alert')).toHaveTextContent(/Could not load the container upgrade/);
    expect(screen.getByRole('button', { name: 'Retry upgrade' })).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('mjolnir:two')).toBeInTheDocument();
    expect(attempts).toBe(2);
  });

  it('shows a refused upgrade in the dialog and keeps it open', async () => {
    seedRetry();
    mockFetch({
      '/api/v1/sessions/s1/container-upgrade': () => jsonResponse(preview),
      '/api/v1/actions': () => jsonResponse({ error: 'The upgrade cannot start now.' }, { status: 409 }),
    });

    render(<SessionActionModal />);
    openModal('retry-container-upgrade');
    await screen.findByText('mjolnir:two');
    fireEvent.click(screen.getByRole('checkbox'));
    fireEvent.click(screen.getByRole('button', { name: 'Retry upgrade' }));

    expect(await screen.findByRole('alert')).toBeInTheDocument();
    expect(screen.getByRole('dialog')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Retry upgrade' })).toBeEnabled();
  });

  it('keeps the spaces of the location in the destroy dialog and shows every character', async () => {
    const exact = (text: string) => text;
    const name = ' t1/my  app\tx\ny\x1b[2J\u202E ';
    const shown = '" t1/my  app\\tx\\ny\\x1b[2J\\u202e "';
    useSessionStore.setState({ sessionsById: { s1: session({ display_location: name }) } });
    render(<SessionActionModal />);
    openModal('destroy');
    const location = await screen.findByText(shown, { normalizer: exact });
    expect(location.tagName).toBe('DD');
    expect(location).toHaveClass('whitespace-pre', 'text-ellipsis');
    expect(location).not.toHaveClass('truncate');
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
