import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  MovePreparation,
  MoveSelection,
  ViewerProfile,
  ViewerTarget,
} from '../../../api/types';
import { configureLanguage } from '../../../l10n';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { jsonResponse, liveRow, mockFetch as setupFetch, snapshot } from '../../../test-utils';
import MoveView from '../MoveView';

const GIB = 1024 ** 3;

const mockFetch: typeof setupFetch = routes => setupFetch({
  '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
  ...routes,
});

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

const SESSION = liveRow('s1', {
  title: 'Move me',
  profile_id: 'p1',
  target_id: 't1',
  compatible_resume_targets: ['t2'],
  incompatible_resume_targets: [],
  resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 8 * GIB },
  additional_mounts: [{ source: '/host/x', destination: '/work/x', read_only: true }],
  subagents: { mode: 'native' },
  oracle_choice: { model: 'cli-selected-model', effort: 'high' },
});

function baseSelection(): MoveSelection {
  return {
    session_id: 's1',
    profile_id: 'p1',
    target_template_id: 't2',
    clear_resource_allocation: false,
    additional_mounts: [{ source: '/host/x', destination: '/work/x', read_only: true }],
    resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 8 * GIB },
    skip_keep_paths: [],
  };
}

function preparation(skip: string[]): MovePreparation {
  return {
    destination_checks: 'checked',
    route_preview: 'direct_or_daemon_stream',
    in_place: false,
    cross_harness: true,
    stops_subagents: true,
    active: true,
    queued_commands: [
      {
        command_id: 'c1',
        content: [{ type: 'text', text: 'do the thing' }],
        queued_at_ms: 1,
      },
    ],
    skip_keep_sizes: [['cache/big.bin', 2048]],
    suspend_preflight: {
      session_id: 's1',
      untracked: [],
      nested_repositories: [],
      untracked_stashes: [],
      keep_dirs: [],
      operations: [],
      raw: false,
      interrupting: true,
      children_not_handed_back: [],
      blockers: [],
      dry_run: { transfer_route: 'direct_push', keep_dir_bytes: 0 },
    },
    selection: { ...baseSelection(), skip_keep_paths: skip },
    source_profile_id: 'p1',
    source_target_template_id: 't1',
    fingerprint: 'fingerprint-1',
    operation_id: 'operation-1',
  };
}

const SETTINGS_UPGRADE = {
  session_id: 's1',
  source_container_id: 'container-1',
  current_image: 'mjolnir:current',
  current_image_id: 'sha256:current',
  target_image: 'mjolnir:current',
  target_image_id: 'sha256:current',
  available: true,
  retained_mounts: ['/workspace'],
  warning: 'State in the writable layer may be lost.',
  settings: {
    resource_allocation: { kind: 'container' as const, cpus: 3, memory_bytes: 8 * GIB },
    mounts: [{ source: '/host/x', destination: '/work/x', read_only: true }],
  },
};

/** What the daemon prepares when a Move keeps the target and changes only the container's size or mounts. */
function settingsReplacement(): MovePreparation {
  return {
    ...preparation([]),
    container_upgrade: SETTINGS_UPGRADE,
    route_preview: 'same_host',
    cross_harness: false,
    active: true,
    skip_keep_sizes: [],
    suspend_preflight: undefined,
    selection: { ...baseSelection(), target_template_id: 't1', resource_allocation: SETTINGS_UPGRADE.settings.resource_allocation },
  };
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
  useSessionStore.getState().applySnapshot(
    snapshot([SESSION], {
      meta: {
        profiles: [viewerProfile('p1')],
        targets: [viewerTarget('t1'), viewerTarget('t2')],
        bundles: [],
      },
    }),
  );
});

afterEach(() => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
  useUiStore.setState({ toasts: [], layers: [], drawerOpen: false });
  location.hash = '';
  vi.unstubAllGlobals();
});

describe('move session', () => {
  it.each([
    ['capturing', "capture de l'instantané de la source"],
    ['transferring', "transfert de l'instantané"],
    ['restoring', 'restauration de la destination'],
    ['destination_starting', 'démarrage du worker de destination'],
    ['destination_owns', 'retrait de la source'],
    ['source_retired', "admission de la file d'attente de la destination"],
    ['queue_admitted', 'finalisation du déplacement'],
    ['dispatch_released', 'reprise de la distribution sur place'],
    ['completed', 'terminé'],
    ['failed', 'échec'],
    ['cancelled', 'annulé'],
    ['future_phase', 'phase inconnue'],
  ])('localizes the previous move phase %s', async (phase, label) => {
    const failure = phase === 'failed' ? 'Destination indisponible.' : undefined;
    const row = liveRow('s1', {
      ...SESSION,
      move_recovery: {
        operation_id: 'op', phase, failure_notice: failure, queue: 'discard', selection: baseSelection(),
        source_profile_id: 'p1', source_target_template_id: 't1', destination_profile_id: 'p1', destination_target_template_id: 't2',
        source_additional_mounts: [], destination_additional_mounts: [], clear_resource_allocation: false,
        source_resource_allocation: null, destination_resource_allocation: null,
        checkpoint_retained: false, environment_retained: false, destination_ready: false,
        queue_admission_started: false, queue_admission_finished: false,
      },
    });
    mockFetch({});
    await configureLanguage('fr');
    try {
      useSessionStore.getState().applySnapshot(snapshot([row], { meta: {
        profiles: [viewerProfile('p1')], targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [],
      } }));
      render(<MoveView workspaceId="w1" sessionId="s1" />);
      expect(screen.getByText(/^Déplacement précédent/).textContent).toBe(
        `Déplacement précédent : ${label}.${failure ? ' ' + failure : ''}`,
      );
    } finally {
      await configureLanguage('en');
    }
  });

  it('describes checkout conversion without calling the move a resume', async () => {
    const prepared: MovePreparation = {
      ...preparation([]),
      conversion: {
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
      },
    };
    mockFetch({
      '/api/v1/moves/prepare': () => jsonResponse(prepared),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));

    const preview = (await screen.findByText(/Unpushed commits/)).closest('div');
    expect.soft(preview).not.toHaveTextContent(/resume/i);
    expect(preview).toHaveTextContent('This checkout will move into an isolated workspace.');
  });

  it('shows queued configuration changes as the composer commands that make them', async () => {
    const prepared: MovePreparation = {
      ...preparation([]),
      queued_commands: [
        { command_id: 'c1', kind: { set_session_mode: { mode_id: 'plan' } }, content: [{ type: 'text', text: 'shown' }], queued_at_ms: 1 },
        { command_id: 'c2', kind: { set_session_mode: { mode_id: 'default' } }, content: [{ type: 'text', text: 'shown' }], queued_at_ms: 2 },
        { command_id: 'c3', kind: 'restore_execution_mode', content: [{ type: 'text', text: 'shown' }], queued_at_ms: 3 },
        { command_id: 'c4', kind: { set_config: { key: 'model', value: 'opus' } }, content: [{ type: 'text', text: 'shown' }], queued_at_ms: 4 },
      ],
    };
    mockFetch({ '/api/v1/moves/prepare': () => jsonResponse(prepared) });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));

    const list = (await screen.findByText(/1\. \/plan on/)).closest('ol, ul, div');
    expect(list).toHaveTextContent('1. /plan on');
    expect(list).toHaveTextContent('2. /plan off');
    expect(list).toHaveTextContent('3. /plan off');
    expect(list).toHaveTextContent('4. /model opus');
    expect(list).not.toHaveTextContent(/\/mode\b/);
  });

  it('lists carried commands above the queued ones and leaves the queue choice to the queued commands', async () => {
    const prompt = (id: string, text: string) => ({
      command_id: id, kind: 'prompt', content: [{ type: 'text', text }], queued_at_ms: 1,
    }) as MovePreparation['queued_commands'][number];
    const prepared: MovePreparation = {
      ...preparation([]),
      carried_commands: [prompt('k1', 'unsent prompt')],
      queued_commands: [prompt('q1', 'queued prompt')],
    };
    mockFetch({ '/api/v1/moves/prepare': () => jsonResponse(prepared) });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));

    const carried = await screen.findByText('Always sent after the move (1 command):');
    const queued = screen.getByText('1 queued command');
    expect(carried.parentElement).toHaveTextContent('1. unsent prompt');
    expect(carried.parentElement).not.toHaveTextContent('queued prompt');
    expect(queued.parentElement).toHaveTextContent('1. queued prompt');
    expect(queued.parentElement).not.toHaveTextContent('unsent prompt');
    expect(carried.compareDocumentPosition(queued) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getAllByRole('radio', { name: /queued work/ })).toHaveLength(2);
    // Discard still sends the carried work, so it promises no idle destination.
    expect(screen.getByRole('radio', { name: 'Discard queued work' })).toBeInTheDocument();
    expect(screen.queryByText(/idle/)).not.toBeInTheDocument();
  });

  it('keeps the spaces of the session location and shows every character', () => {
    const exact = (text: string) => text;
    const name = ' t1/my  app\tx\ny\x1b[2J\u202E ';
    const shown = '" t1/my  app\\tx\\ny\\x1b[2J\\u202e "';
    useSessionStore.getState().applySnapshot(snapshot([liveRow('s1', { ...SESSION, display_location: name })], {
      meta: { profiles: [viewerProfile('p1')], targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [] },
    }));
    mockFetch({});
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    expect(screen.getByText(`p1 · t1 · ${shown}`, { normalizer: exact })).toHaveClass('whitespace-pre-wrap');
  });

  it('preserves pinned models, applies checkbox dependencies and omits a reverted edit', async () => {
    const row = liveRow('s1', { ...SESSION, subagents: {
      mode: 'mjolnir', straightforward: { model: 'pinned' }, orchestrators: true,
    } });
    useSessionStore.getState().applySnapshot(snapshot([row], {
      meta: { profiles: [viewerProfile('p1')], targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [], orchestrators_configured: true },
    }));
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        const selection = JSON.parse(String(init?.body)) as MoveSelection;
        selections.push(selection);
        return jsonResponse(preparation(selection.skip_keep_paths ?? []));
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(selections).toHaveLength(1));
    expect(selections[0]).not.toHaveProperty('subagents');

    fireEvent.click(screen.getByLabelText('Workers'));
    expect(screen.getByLabelText('Orchestrators')).not.toBeChecked();
    expect(screen.getByLabelText('Orchestrators')).toBeEnabled();
    expect(screen.getByLabelText('Oracle')).toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(selections).toHaveLength(2));
    expect(selections[1].subagents).toEqual({ mode: 'mjolnir', no_workers: true, straightforward: { model: 'pinned' } });

    fireEvent.click(screen.getByLabelText('Orchestrators'));
    expect(screen.getByLabelText('Workers')).toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(selections).toHaveLength(3));
    expect(selections[2]).not.toHaveProperty('subagents');
  });

  it('submits the unchecked Oracle box when its model is no longer configured', async () => {
    const row = liveRow('s1', { ...SESSION, subagents: { mode: 'mjolnir' }, oracle_choice: undefined });
    useSessionStore.getState().applySnapshot(snapshot([row], {
      meta: { profiles: [viewerProfile('p1')], targets: [viewerTarget('t2', { oracle_configured: false })], bundles: [] },
    }));
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        selections.push(JSON.parse(String(init?.body)));
        return jsonResponse(preparation([]));
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    expect(screen.getByLabelText('Oracle')).not.toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(selections[0]?.subagents).toEqual({ mode: 'mjolnir', no_oracle: true }));
  });

  it('requires clearing carried grants on a profile without delegation tools', async () => {
    const row = liveRow('s1', { ...SESSION, subagents: { mode: 'mjolnir' } });
    const profile = { ...viewerProfile('p1'), harness_kind: 'kimi', delegation_unavailable: true };
    useSessionStore.getState().applySnapshot(snapshot([row], {
      meta: { profiles: [profile], targets: [viewerTarget('t2')], bundles: [] },
    }));
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        selections.push(JSON.parse(String(init?.body)));
        return jsonResponse(preparation([]));
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    const prepare = screen.getByRole('button', { name: 'Prepare move' });
    expect(prepare).toBeDisabled();
    expect(screen.getByText(/does not support Mjolnir delegation/)).toBeVisible();
    fireEvent.click(screen.getByLabelText('Workers'));
    expect(prepare).toBeDisabled();
    fireEvent.click(screen.getByLabelText('Oracle'));
    fireEvent.click(prepare);
    await waitFor(() => expect(selections[0]?.subagents).toEqual({ mode: 'none' }));
  });

  it('requires a fresh preparation when a metadata refresh unchecks Oracle', async () => {
    const row = liveRow('s1', { ...SESSION, subagents: { mode: 'mjolnir' }, oracle_choice: undefined });
    const refresh = (configured: boolean) => useSessionStore.getState().applySnapshot(snapshot([row], {
      meta: { profiles: [viewerProfile('p1')], targets: [viewerTarget('t2', { oracle_configured: configured })], bundles: [] },
    }));
    refresh(true);
    mockFetch({ '/api/v1/moves/prepare': () => jsonResponse({ ...preparation([]), active: false }) });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    expect(screen.getByLabelText('Oracle')).toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    expect(await screen.findByRole('button', { name: 'Confirm move' })).toBeEnabled();
    act(() => refresh(false));
    expect(screen.getByLabelText('Oracle')).not.toBeChecked();
    expect(screen.getByRole('button', { name: 'Confirm move' })).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());
  });

  it('requires clearing inherited Workers when the last configured worker model disappears', async () => {
    const row = liveRow('s1', { ...SESSION, subagents: { mode: 'mjolnir' } });
    const refresh = (configured: boolean) => useSessionStore.getState().applySnapshot(snapshot([row], {
      meta: { profiles: [viewerProfile('p1')], targets: [viewerTarget('t2', { subagents_configured: configured })], bundles: [] },
    }));
    refresh(true);
    mockFetch({ '/api/v1/moves/prepare': () => jsonResponse({ ...preparation([]), active: false }) });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    const prepare = screen.getByRole('button', { name: 'Prepare move' });
    fireEvent.click(prepare);
    expect(await screen.findByRole('button', { name: 'Confirm move' })).toBeEnabled();
    act(() => refresh(false));
    expect(screen.getByRole('button', { name: 'Confirm move' })).toBeDisabled();
    expect(prepare).toBeDisabled();
    expect(screen.getByText(/Set up workers/)).toBeVisible();
    fireEvent.click(screen.getByLabelText('Workers'));
    expect(screen.getByLabelText('Oracle')).toBeChecked();
    expect(prepare).toBeEnabled();
  });

  it.each(['editable', 'locked', 'configured', 'borrowed', 'queue', 'inherited', 'unsupported', 'missing'])('replays the accepted Move selection (%s)', async phase => {
    const locked = phase !== 'editable';
    const queued = phase === 'queue';
    const inherited = phase === 'inherited' || phase === 'unsupported' || phase === 'missing';
    const source = { mode: 'mjolnir' as const, straightforward: { model: 'pinned' }, orchestrators: inherited || undefined };
    const accepted: MoveSelection = {
      session_id: 's1', profile_id: 'p2', target_template_id: 't2', skip_keep_paths: ['out'],
      consent: { discard_untracked: 'Any', abort_operations: 'Any' },
      additional_mounts: null, resource_allocation: null,
      subagents: inherited ? undefined : queued ? { mode: 'native' } : { ...source, no_workers: true },
      oracle_choice: phase === 'locked' || queued ? null : { model: 'advisor' },
    };
    const row = liveRow('s1', {
      ...SESSION, subagents: source, oracle_choice: undefined, compatible_resume_targets: ['t1', 't2'],
      borrowed_workspace: phase === 'borrowed',
      move_recovery: {
        operation_id: 'op', phase: 'failed', queue: queued ? 'start' : 'discard',
        source_profile_id: 'p1', source_target_template_id: 't1', destination_profile_id: 'p2', destination_target_template_id: 't2',
        source_additional_mounts: [], destination_additional_mounts: [], clear_resource_allocation: false,
        source_resource_allocation: null, destination_resource_allocation: { kind: 'container', cpus: 3, memory_bytes: 10 * GIB },
        checkpoint_retained: !queued, environment_retained: !queued, destination_ready: queued,
        queue_admission_started: queued, queue_admission_finished: false,
        destination_locked: true, delegation_locked: locked, selection: accepted,
      },
    });
    useSessionStore.getState().applySnapshot(snapshot([row], {
      meta: {
        profiles: phase === 'missing' ? [viewerProfile('p1')]
          : [viewerProfile('p1'), { ...viewerProfile('p2'), delegation_unavailable: phase === 'unsupported' }],
        targets: [viewerTarget('t1'), viewerTarget('t2', { oracle_configured: false })],
        orchestrators_configured: true, bundles: [],
      },
    }));
    const selections: MoveSelection[] = [];
    const actions: unknown[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        selections.push(JSON.parse(String(init?.body)));
        return jsonResponse(queued
          ? {
              ...preparation([]), operation_id: 'op', active: false, selection: accepted, locked_queue: 'start',
              suspend_preflight: {
                ...preparation([]).suspend_preflight!,
                untracked: [{ checkout: { repository_id: 'main', checkout_path: '' }, path: 'left.txt' }],
              },
            }
          : preparation([]));
      },
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)));
        return new Response(null, { status: 202 });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    expect(screen.getByLabelText('Workers')).toHaveProperty('checked', phase === 'inherited');
    expect(screen.getByLabelText('Orchestrators')).toHaveProperty('checked', phase === 'inherited');
    expect(screen.getByLabelText('Oracle')).toHaveProperty('checked', !locked || phase === 'configured' || phase === 'inherited');
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(selections[0]).toEqual(accepted));
    expect(screen.getByText(/Container: 3 CPUs/)).toBeVisible();
    if (queued) {
      expect(await screen.findByText(/Queue choice locked to start/)).toBeVisible();
      // The sealed retry keeps its consent, so there is no question to answer.
      expect(screen.queryByLabelText(/^I understand all untracked files/)).toBeNull();
      fireEvent.click(screen.getByRole('button', { name: 'Confirm move' }));
      await waitFor(() => expect(actions).toMatchObject([
        { action: 'move', request: { queue: 'start', preparation: { selection: accepted } } },
      ]));
    }
    if (locked) {
      for (const label of ['Workers', 'Orchestrators', 'Oracle']) expect(screen.getByLabelText(label)).toBeDisabled();
      return;
    }
    fireEvent.click(screen.getByLabelText('Workers'));
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(selections[1]).toEqual({ ...accepted, subagents: source }));
  });

  describe('consent to lose what Git does not track', () => {
    type Preflight = NonNullable<MovePreparation['suspend_preflight']>;
    const DISCARD = /^I understand all untracked files/;
    const ABORT = /^I understand that Git operations in progress/;

    // Answers like the daemon: the preparation repeats the selection it was asked for.
    function daemon(found: () => Partial<Preflight> | null | 'fails', change: Partial<MovePreparation> = {}, refuseFirst = false) {
      const selections: MoveSelection[] = [];
      const moves: { request: { preparation: MovePreparation; acknowledge_interruption: boolean } }[] = [];
      mockFetch({
        '/api/v1/moves/prepare': (_url, init) => {
          const selection = JSON.parse(String(init?.body)) as MoveSelection;
          selections.push(selection);
          const base = preparation([]);
          const listed = found();
          if (listed === 'fails') return jsonResponse({ error: 'prepare failed' }, { status: 500 });
          return jsonResponse({
            ...base, active: false, ...change, selection, fingerprint: `fingerprint-${selections.length}`,
            suspend_preflight: listed && { ...base.suspend_preflight!, ...listed },
          });
        },
        '/api/v1/actions': (_url, init) => {
          moves.push(JSON.parse(String(init?.body)));
          if (refuseFirst && moves.length === 1) {
            return jsonResponse({ error: 'Review main:late.txt', code: 'move_consent_required' }, { status: 409 });
          }
          return new Response(null, { status: 202 });
        },
      });
      return { selections, moves };
    }
    const openPrepared = async () => {
      render(<MoveView workspaceId="w1" sessionId="s1" />);
      fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
      return screen.findByRole('button', { name: 'Confirm move' });
    };
    const checkout = { repository_id: 'main', checkout_path: '' };
    const file = (path: string) => ({ checkout, path });
    const keepDir = { checkout, path: '/repo/.mj/keep/child', title: 'Review the parser' };

    it('names each checkout when relative paths match', async () => {
      daemon(() => ({
        untracked: [file('notes.txt'), { checkout: { repository_id: 'other', checkout_path: 'wt' }, path: 'notes.txt' }],
      }));
      await openPrepared();
      expect(screen.getByText('main:notes.txt')).toBeVisible();
      expect(screen.getByText('other:wt:notes.txt')).toBeVisible();
    });

    it('reviews new files on a consent refusal and waits for confirmation', async () => {
      const found: Partial<Preflight> = { operations: [{ checkout, kind: 'Merge' }] };
      const { moves } = daemon(() => found, {}, true);
      const confirm = await openPrepared();
      fireEvent.click(screen.getByLabelText(ABORT));
      await waitFor(() => expect(confirm).toBeEnabled());
      found.untracked = [file('late.txt')];
      fireEvent.click(confirm);
      const answer = await screen.findByLabelText(DISCARD);
      expect(screen.getByText('main:late.txt')).toBeVisible();
      expect(confirm).toBeDisabled();
      fireEvent.click(answer);
      await waitFor(() => expect(confirm).toBeEnabled());
      expect(moves).toHaveLength(1);
      fireEvent.click(confirm);
      await waitFor(() => expect(moves).toHaveLength(2));
      expect(moves[1].request.preparation.selection.consent).toEqual({ discard_untracked: 'Any', abort_operations: 'Any' });
    });

    it('explains the refusal even if the file disappears before the new review', async () => {
      const { moves, selections } = daemon(() => ({}), {}, true);
      const confirm = await openPrepared();
      fireEvent.click(confirm);
      await waitFor(() => expect(selections).toHaveLength(2));
      await waitFor(() => expect(confirm).toBeEnabled());
      expect(screen.getByText(/Review main:late.txt/)).toBeVisible();
      expect(moves).toHaveLength(1);
    });

    it('keeps the file reason when the new review fails', async () => {
      let fail = false;
      daemon(() => fail ? 'fails' : {}, {}, true);
      const confirm = await openPrepared();
      fail = true;
      fireEvent.click(confirm);
      expect(await screen.findByText(/prepare failed/)).toBeVisible();
      expect(screen.getByText(/Review main:late.txt/)).toBeVisible();
      expect(confirm).toBeDisabled();
    });

    it('blocks a failed discard check and retries with the current answer', async () => {
      const change: Partial<MovePreparation> = {};
      const { selections } = daemon(() => change.suspend_preflight_failure ? null : { untracked: [file('notes')] }, change);
      await openPrepared();
      change.suspend_preflight_failure = { detail: 'checkout unavailable' };
      fireEvent.click(screen.getByLabelText(DISCARD));
      expect(await screen.findByRole('alert')).toHaveTextContent('Could not check what this Move would discard: checkout unavailable');
      expect(screen.getByRole('button', { name: 'Confirm move' })).toBeDisabled();
      expect(selections[1].consent).toEqual({ discard_untracked: 'Any' });
      fireEvent.click(screen.getByRole('button', { name: 'Check again' }));
      await waitFor(() => expect(selections[2]).toEqual(selections[1]));
    });

    it.each([false, true])('reports a failed discard check without detail when source_unavailable is %s', async unavailable => {
      daemon(() => null, { suspend_preflight_failure: {}, source_unavailable: unavailable });
      const confirm = await openPrepared();
      expect(screen.getByRole('alert')).toHaveTextContent('Could not check what this Move would discard. The daemon log has the reason.');
      if (unavailable) expect(confirm).toBeEnabled();
      else expect(confirm).toBeDisabled();
    });

    // Hard-won: #2459: the Move page never sent consent, so the Move failed after it was confirmed
    it.each<[string, Partial<Preflight>, string]>([
      ['file', { untracked: [file('notes.txt')] }, 'main:notes.txt'],
      ['nested repository', { nested_repositories: [file('vendor/lib')] }, 'main:vendor/lib (nested repository)'],
      ['stash', { untracked_stashes: [{ checkout, commit: '0123456789ab', message: 'WIP' }] }, 'main: stash 01234567 (WIP)'],
      ['keep directory', { keep_dirs: [keepDir], keep_dir_bytes: 2048 }, 'Review the parser'],
      ['partly unreadable keep directory', { keep_dirs: [keepDir], keep_dir_bytes: 2047, keep_dir_bytes_incomplete: true },
        'Keep directory contents to discard (at least 1.9 KiB):'],
      ['wholly unreadable keep directory', { keep_dirs: [keepDir], keep_dir_bytes_incomplete: true },
        'Keep directory contents to discard (size unknown):'],
      ['partly unreadable skipped path', { keep_dirs: [keepDir], incomplete_skip_keep_paths: ['cache/big.bin'] }, '(at least 2.0 KiB)'],
      ['file in a linked worktree', { untracked: [{ checkout: { ...checkout, checkout_path: 'wt/x' }, path: 'notes.txt' }] }, 'main:wt/x:notes.txt'],
    ])('asks once before discarding a %s and sends the answer', async (_kind, found, shown) => {
      const { selections, moves } = daemon(() => found);
      const confirm = await openPrepared();
      expect(screen.getByText(shown)).toBeVisible();
      expect(confirm).toBeDisabled();
      expect(selections[0].consent).toBeUndefined();
      fireEvent.click(screen.getByLabelText(DISCARD));
      await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());
      expect(selections[1].consent).toEqual({ discard_untracked: 'Any' });
      expect(screen.queryByLabelText(ABORT)).toBeNull();
      fireEvent.click(screen.getByRole('button', { name: 'Confirm move' }));
      await waitFor(() => expect(moves).toHaveLength(1));
      expect(moves[0].request.preparation).toMatchObject({ fingerprint: 'fingerprint-2', selection: selections[1] });
    });

    it('draws names with their spaces and quotes names a browser would hide or reorder', async () => {
      const exact = (text: string) => text;
      daemon(() => ({
        untracked: [file('notes  draft.txt')],
        nested_repositories: [{ checkout: { ...checkout, checkout_path: ' wt' }, path: 'abc\u202Efdp.exe' }],
        untracked_stashes: [{ checkout: { ...checkout, checkout_path: 'wt\n2' }, commit: '0123456789ab', message: 'WIP\x1b[2J' }],
        operations: [{ checkout: { ...checkout, checkout_path: 'work  tree' }, kind: 'Merge' }],
        blockers: [{
          kind: 'unsupported_path',
          paths: [' lead', 'a, b', 'two  spaces', ...Array.from({ length: 21 }, (_, index) => `more-${index}`)],
          remedy: 'rename\nit',
        }],
      }), { skip_keep_sizes: [['cache  big\t.bin', 2048]] });
      await openPrepared();
      for (const shown of [
        'main:notes  draft.txt', '"main: wt:abc\\u202efdp.exe" (nested repository)', '"main:wt\\n2": stash 01234567 (WIP\\x1b[2J)',
        '" lead"', 'a, b', 'two  spaces', 'more-20', 'Fix: rename\\nit', '"cache  big\\t.bin"',
        'In-flight Merge in main:work  tree.',
      ]) {
        expect(screen.getByText(shown, { normalizer: exact }).closest('.whitespace-pre-wrap')).not.toBeNull();
      }
    });

    it('keeps every earlier answer when another one, or a changed file list, prepares again', async () => {
      const files = [file('first.txt')];
      const { selections, moves } = daemon(
        () => ({ untracked: [...files], operations: [{ kind: 'Merge', checkout }] }),
        { active: true },
      );
      await openPrepared();
      fireEvent.click(screen.getByLabelText(/^I understand the active turn/));
      fireEvent.click(screen.getByLabelText(DISCARD));
      await waitFor(() => expect(screen.getByLabelText(ABORT)).toBeEnabled());
      expect(screen.getByRole('button', { name: 'Confirm move' })).toBeDisabled();
      files.push(file('second.txt'));
      fireEvent.click(screen.getByLabelText(ABORT));
      expect(await screen.findByText('main:second.txt')).toBeVisible();
      await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());
      expect(selections[2].consent).toEqual({ discard_untracked: 'Any', abort_operations: 'Any' });
      fireEvent.click(screen.getByRole('button', { name: 'Confirm move' }));
      await waitFor(() => expect(moves).toHaveLength(1));
      expect(moves[0].request.acknowledge_interruption).toBe(true);
    });

    it('drops the answer when it is withdrawn or the destination changes, and never asks about nothing', async () => {
      let found: Partial<Preflight> = { untracked: [file('notes.txt')] };
      const { selections } = daemon(() => found);
      await openPrepared();
      fireEvent.click(screen.getByLabelText(DISCARD));
      await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());
      fireEvent.click(screen.getByLabelText(DISCARD));
      await waitFor(() => expect(selections).toHaveLength(3));
      expect(selections[2].consent).toEqual({ discard_untracked: 'None' });
      await waitFor(() => expect(screen.getByLabelText(DISCARD)).toBeEnabled());
      expect(screen.getByRole('button', { name: 'Confirm move' })).toBeDisabled();
      fireEvent.click(screen.getByLabelText(DISCARD));
      await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());

      fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '4' } });
      expect(screen.queryByLabelText(DISCARD)).toBeNull();
      found = {};
      fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
      expect(await screen.findByRole('button', { name: 'Confirm move' })).toBeEnabled();
      expect(selections.at(-1)!.consent).toBeUndefined();
      expect(screen.queryByLabelText(DISCARD)).toBeNull();
    });

    it('stays unconfirmable when preparing without a withdrawn answer fails', async () => {
      let found: Partial<Preflight> | 'fails' = { untracked: [file('notes.txt')] };
      const { selections } = daemon(() => found);
      await openPrepared();
      fireEvent.click(screen.getByLabelText(DISCARD));
      await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());
      found = 'fails';
      fireEvent.click(screen.getByLabelText(DISCARD));
      await waitFor(() => {
        expect(screen.getByRole('button', { name: 'Confirm move' })).toBeDisabled();
        expect(screen.getByRole('button', { name: 'Prepare move' })).toBeEnabled();
      });
      expect(selections).toHaveLength(3);
      expect(screen.getByLabelText(DISCARD)).not.toBeChecked();
      // The source is clean by the next attempt, which must not bring the answer back.
      found = {};
      fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
      await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());
      expect(selections[3].consent?.discard_untracked).not.toBe('Any');
    });

    it('takes no answer on a preparation outdated by a background refresh', async () => {
      const row = liveRow('s1', { ...SESSION, subagents: { mode: 'mjolnir' }, oracle_choice: undefined });
      const refresh = (configured: boolean) => useSessionStore.getState().applySnapshot(snapshot([row], {
        meta: { profiles: [viewerProfile('p1')], targets: [viewerTarget('t2', { oracle_configured: configured })], bundles: [] },
      }));
      refresh(true);
      const { selections } = daemon(() => ({ untracked: [file('notes.txt')] }), { active: true });
      await openPrepared();
      const interrupt = () => screen.getByLabelText(/^I understand the active turn/);
      fireEvent.click(interrupt());
      fireEvent.click(screen.getByLabelText(DISCARD));
      await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());

      act(() => refresh(false));
      expect(screen.getByText('The destination changed. Prepare the move again.')).toBeVisible();
      const card = screen.getByRole('heading', { name: 'Preparation' }).closest('fieldset')!;
      for (const control of card.querySelectorAll('input, button')) expect(control).toBeDisabled();

      fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
      await waitFor(() => expect(screen.getByLabelText(DISCARD)).toBeEnabled());
      expect(selections).toHaveLength(3);
      expect(selections[2].consent).toBeUndefined();
      expect(screen.getByLabelText(DISCARD)).not.toBeChecked();
      expect(interrupt()).not.toBeChecked();
      expect(screen.getByRole('button', { name: 'Confirm move' })).toBeDisabled();
    });

    it('does not confirm the earlier preparation when changing a skipped keep path fails', async () => {
      let found: Partial<Preflight> | 'fails' = { keep_dirs: [keepDir] };
      const { selections } = daemon(() => found);
      await openPrepared();
      const skip = () => screen.getByRole('checkbox', { name: /^Skip cache\/big\.bin/ });
      fireEvent.click(skip());
      await waitFor(() => expect(selections).toHaveLength(2));
      await waitFor(() => expect(screen.getByLabelText(DISCARD)).toBeEnabled());
      fireEvent.click(screen.getByLabelText(DISCARD));
      await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());

      found = 'fails';
      fireEvent.click(skip());
      expect(await screen.findByText('prepare failed')).toBeVisible();
      expect(skip()).not.toBeChecked();
      expect(screen.getByRole('button', { name: 'Confirm move' })).toBeDisabled();

      found = {};
      fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
      await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());
      expect(selections.at(-1)!.skip_keep_paths).toEqual([]);
    });

    it('keeps a given answer on screen when the source can no longer be listed', async () => {
      let found: Partial<Preflight> | null = {
        untracked: [file('notes.txt')], operations: [{ kind: 'Merge', checkout }],
      };
      const { selections } = daemon(() => found);
      await openPrepared();
      fireEvent.click(screen.getByLabelText(DISCARD));
      await waitFor(() => expect(screen.getByLabelText(ABORT)).toBeEnabled());
      fireEvent.click(screen.getByLabelText(ABORT));
      await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());
      found = null;
      fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
      await waitFor(() => expect(screen.queryByRole('heading', { name: 'Checkout check' })).toBeNull());
      await waitFor(() => expect(screen.getByLabelText(DISCARD)).toBeEnabled());
      expect(screen.getByLabelText(DISCARD)).toBeChecked();
      expect(screen.getByLabelText(ABORT)).toBeChecked();
      fireEvent.click(screen.getByLabelText(DISCARD));
      await waitFor(() => expect(screen.queryByLabelText(DISCARD)).toBeNull());
      await waitFor(() => expect(screen.getByRole('button', { name: 'Confirm move' })).toBeEnabled());
      expect(selections.at(-1)!.consent).toEqual({ discard_untracked: 'None', abort_operations: 'Any' });
    });

    // A Move leaves a raw checkout as it is, so it aborts and discards nothing there.
    it('asks nothing about a raw checkout, but says what stays there', async () => {
      const { selections, moves } = daemon(() => ({
        raw: true, untracked: [file('notes.txt')], operations: [{ kind: 'Merge', checkout }],
      }));
      const confirm = await openPrepared();
      expect(screen.getByText(/^In-progress Git operation \(main: Merge\) stays in the raw checkout and does not travel with the session\./)).toBeVisible();
      expect(screen.queryByLabelText(ABORT)).toBeNull();
      expect(screen.queryByLabelText(DISCARD)).toBeNull();
      expect(confirm).toBeEnabled();
      fireEvent.click(confirm);
      await waitFor(() => expect(moves).toHaveLength(1));
      expect(selections).toHaveLength(1);
      expect(moves[0].request.preparation.selection.consent).toBeUndefined();
    });

    it('cannot be confirmed while the checkout check lists a blocker', async () => {
      daemon(() => ({ blockers: [{ kind: 'conflict', paths: ['a.txt'], remedy: 'resolve it' }] }));
      expect(await openPrepared()).toBeDisabled();
      const check = screen.getByRole('heading', { name: 'Checkout check' }).parentElement;
      expect(check).toHaveTextContent(/a\.txt/);
      expect(check).not.toHaveTextContent(/suspend|preflight/i);
    });
  });

  it('offers only eligible accounts in provider groups and defaults to an eligible profile', async () => {
    const targets = [viewerTarget('t1'), viewerTarget('t2')];
    const profiles = [
      viewerProfile('p1'),
      { ...viewerProfile('p2'), harness_kind: 'codex' },
      { ...viewerProfile('p3'), harness_kind: 'muse' },
    ];
    const row = liveRow('s1', { ...SESSION, move_excluded_harnesses: ['claude', 'muse'] });
    useSessionStore.getState().applySnapshot(snapshot([row], { meta: { profiles, targets, bundles: [] } }));
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: {
        p1: 'Anthropic', p2: 'Anthropic', p3: 'Google',
      } }),
      '/api/v1/moves/prepare': (_url, init) => {
        selections.push(JSON.parse(String(init?.body)) as MoveSelection);
        return jsonResponse(preparation([]));
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    await screen.findByRole('button', { name: 'Auto (Anthropic)' });
    expect(await screen.findByRole('button', { name: 'p2 (codex)' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.queryByRole('button', { name: 'p1 (claude)' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Auto (Google)' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Collapse Anthropic accounts' })).toHaveTextContent('1 account');
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(selections).toHaveLength(1));
    expect(selections[0].profile_id).toBe('p2');

    const none = liveRow('s1', { ...row, move_excluded_harnesses: ['claude', 'codex', 'muse'] });
    act(() => useSessionStore.getState().applySnapshot(snapshot([none], { meta: { profiles, targets, bundles: [] } })));
    expect(screen.getByText('No eligible profiles available.')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    expect(screen.queryByRole('button', { name: 'Confirm move' })).not.toBeInTheDocument();
  });

  it('prepares a named account while provider discovery is pending and keeps it afterwards', async () => {
    useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p1'), viewerProfile('p2')],
      targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [],
    } }));
    let finish: (response: Response) => void = () => {};
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/profiles/providers': () => new Promise<Response>(resolve => { finish = resolve; }),
      '/api/v1/moves/prepare': (_url, init) => {
        selections.push(JSON.parse(String(init?.body)) as MoveSelection);
        return jsonResponse(preparation([]));
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    expect(screen.getByText('Loading providers…')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'p2 (claude)' }));
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(selections).toHaveLength(1));
    expect(selections[0].profile_id).toBe('p2');
    await act(async () => finish(jsonResponse({ providers: { p1: 'Anthropic', p2: 'Anthropic' } })));
    expect(screen.getByRole('button', { name: 'p2 (claude)' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByRole('heading', { name: 'Preparation' })).toBeInTheDocument();
  });

  it.each([false, true])('uses saved directories for Nitro retries unless locked (locked: %s)', async locked => {
    const target = locked ? 'nitro' : 't2';
    const attempted = [{ source: '/previous', destination: '/work/previous', read_only: true }];
    const row = liveRow('s1', {
      ...SESSION, compatible_resume_targets: ['t2', 'nitro'],
      move_recovery: {
        operation_id: 'op', phase: 'failed', queue: 'discard',
        source_profile_id: 'p1', source_target_template_id: 't1', destination_profile_id: 'p1', destination_target_template_id: target,
        source_additional_mounts: [], destination_additional_mounts: attempted, clear_resource_allocation: false,
        source_resource_allocation: null, destination_resource_allocation: null,
        checkpoint_retained: locked, environment_retained: locked, destination_ready: false,
        queue_admission_started: false, queue_admission_finished: false, destination_locked: locked,
        selection: { ...baseSelection(), target_template_id: target, additional_mounts: locked ? null : attempted },
      },
    });
    useSessionStore.getState().applySnapshot(snapshot([row], { meta: {
      profiles: [viewerProfile('p1')],
      targets: [viewerTarget('t2'), viewerTarget('nitro', { kind: 'ssh-nitro', offers_attached_directories: false })],
      bundles: [],
    } }));
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        const selection = JSON.parse(String(init?.body));
        selections.push(selection);
        return jsonResponse({ ...preparation([]), selection });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    if (locked) {
      expect(screen.getByText(/cannot attach directories.*[/]previous/)).toBeInTheDocument();
      expect(screen.getByText(/previous → .*previous/)).toHaveClass('whitespace-pre-wrap');
      return;
    }
    fireEvent.change(screen.getByLabelText('Target'), { target: { value: 'nitro' } });
    expect(screen.getByText(/cannot attach directories.*[/]host[/]x/)).toBeInTheDocument();
    expect(screen.queryByText(/[/]previous/)).not.toBeInTheDocument();
    const prepare = screen.getByRole('button', { name: 'Prepare move' });
    await waitFor(() => expect(prepare).toBeEnabled());
    fireEvent.click(prepare);
    await waitFor(() => expect(selections).toHaveLength(1));
    expect(selections[0].additional_mounts).toEqual(SESSION.additional_mounts);
  });

  it('keeps container edits out of Nitro move preparation and restores the draft on return', async () => {
    const row = liveRow('s1', { ...SESSION, compatible_resume_targets: ['t2', 'nitro'] });
    useSessionStore.getState().applySnapshot(snapshot([row], { meta: {
      profiles: [viewerProfile('p1')],
      targets: [viewerTarget('t2'), viewerTarget('nitro', { kind: 'ssh-nitro', offers_attached_directories: false })],
      bundles: [],
    } }));
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        const selection = JSON.parse(String(init?.body));
        selections.push(selection);
        return jsonResponse({ ...preparation([]), selection });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    const target = screen.getByLabelText('Target');
    fireEvent.change(target, { target: { value: 't2' } });
    fireEvent.change(screen.getByLabelText('Mount source 1'), { target: { value: '/edited' } });
    fireEvent.click(screen.getByText('Add mount'));
    fireEvent.change(screen.getByLabelText('Mount source 2'), { target: { value: '/added' } });
    fireEvent.change(screen.getByLabelText('Mount destination 2'), { target: { value: '/new' } });
    fireEvent.click(screen.getByText('Add mount'));
    fireEvent.change(target, { target: { value: 'nitro' } });
    expect(screen.getByText(/cannot attach directories.*[/]host[/]x, [/]edited, [/]added/)).toBeInTheDocument();
    expect(screen.getAllByLabelText(/^Remove mount/)).toHaveLength(1);
    expect(screen.queryByLabelText('Mount source 1')).not.toBeInTheDocument();
    fireEvent.change(target, { target: { value: 't2' } });
    expect(screen.getByLabelText('Mount source 1')).toHaveValue('/edited');
    expect(screen.getByLabelText('Mount source 2')).toHaveValue('/added');
    expect(screen.getByLabelText('Mount source 3')).toHaveValue('');
    fireEvent.change(target, { target: { value: 'nitro' } });
    const prepare = screen.getByRole('button', { name: 'Prepare move' });
    await waitFor(() => expect(prepare).toBeEnabled());
    fireEvent.click(prepare);
    await waitFor(() => expect(selections).toHaveLength(1));
    expect(selections[0].additional_mounts).toEqual(SESSION.additional_mounts);
  });

  it('allows only removal on Nitro and redraws Auto for Muse ACP after the last removal', async () => {
    useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [{ ...viewerProfile('m1'), harness_kind: 'muse' }, { ...viewerProfile('n1'), harness_kind: 'muse-native' }],
      targets: [viewerTarget('t2', { kind: 'ssh-nitro', offers_attached_directories: false })], bundles: [],
    } }));
    const requests: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { m1: 'Muse', n1: 'Muse' } }),
      '/api/v1/profiles/select': (_url, init) => {
        const request = JSON.parse(String(init?.body));
        requests.push(request);
        return jsonResponse(request.has_additional_mounts ? 'n1' : 'm1');
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Muse)' }));
    await screen.findByRole('button', { name: 'Auto (Muse) → n1' });
    expect(requests[0]).toMatchObject({ has_additional_mounts: true });
    expect(screen.queryByText('Add mount')).not.toBeInTheDocument();
    expect(screen.queryByLabelText(/^Mount (source|destination|access)/)).not.toBeInTheDocument();
    expect(screen.getByText(/cannot attach directories.*[/]host[/]x/)).toBeInTheDocument();
    fireEvent.click(screen.getByLabelText('Remove mount 1'));
    expect(screen.queryByText(/cannot attach directories/)).not.toBeInTheDocument();
    expect(screen.queryByText('Attached directories')).not.toBeInTheDocument();
    await screen.findByRole('button', { name: 'Auto (Muse) → m1' });
    expect(requests[1]).toMatchObject({ has_additional_mounts: false });
    await waitFor(() => expect(screen.getByRole('button', { name: 'Prepare move' })).toBeEnabled());
  });

  // A sub-agent in another session's environment moves only in place. The form
  // shows the environment it runs in, not the settings saved for a later
  // container, and names neither, so the daemon keeps the one and leaves the
  // other saved.
  it.each([
    ['container', 't1', false],
    // Nitro is sized like a container but attaches no directories.
    ['Nitro', 'nitro', true],
  ])('keeps the target, size and attached directories of a sub-agent on a %s target', async (_kind, targetId, leftOut) => {
    const applied = { kind: 'container' as const, cpus: 2, memory_bytes: 8 * GIB };
    const row = liveRow('s1', {
      ...SESSION,
      target_id: targetId,
      subagent_parent_id: 'parent',
      borrowed_workspace: true,
      compatible_resume_targets: ['t2', targetId],
      resource_allocation: { kind: 'container', cpus: 8, memory_bytes: 16 * GIB },
      additional_mounts: [...SESSION.additional_mounts!, { source: '/pending', destination: '/pending', read_only: false }],
      move_keeps_target: { resource_allocation: applied, additional_mounts: SESSION.additional_mounts },
    });
    useSessionStore.getState().applySnapshot(snapshot([row], { meta: {
      profiles: [viewerProfile('p1')],
      targets: [
        viewerTarget('t1'),
        viewerTarget('t2'),
        viewerTarget('nitro', { kind: 'ssh-nitro', offers_attached_directories: false }),
      ],
      bundles: [],
    } }));
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        const selection = JSON.parse(String(init?.body));
        selections.push(selection);
        return jsonResponse({ ...preparation([]), in_place: true, selection });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    const prepare = screen.getByRole('button', { name: 'Prepare move' });
    await waitFor(() => expect(prepare).toBeEnabled());
    expect(screen.queryByLabelText('Target')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('CPU cores')).not.toBeInTheDocument();
    expect(screen.queryByText("Use the destination's default resource sizing")).not.toBeInTheDocument();
    expect(screen.queryByText('Add mount')).not.toBeInTheDocument();
    expect(screen.queryByLabelText(/^Remove mount/)).not.toBeInTheDocument();
    expect(screen.queryByLabelText(/^Mount (source|destination|access)/)).not.toBeInTheDocument();
    expect(screen.getByText('/host/x → /work/x (ro)')).toBeInTheDocument();
    expect(screen.queryByText(/[/]pending/)).not.toBeInTheDocument();
    expect(screen.queryByText(/cannot attach directories.*[/]host[/]x/) !== null).toBe(leftOut);
    fireEvent.click(prepare);
    await waitFor(() => expect(selections).toHaveLength(1));
    expect(selections[0]).toEqual({
      session_id: 's1',
      profile_id: 'p1',
      target_template_id: targetId,
      clear_resource_allocation: false,
      additional_mounts: null,
      resource_allocation: null,
      skip_keep_paths: [],
    });
  });

  // A bare environment has no size, and the saved EC2 size is for a later
  // container, so the request leaves it alone.
  it('keeps the saved size of a sub-agent on a bare target', async () => {
    const row = liveRow('s1', {
      ...SESSION,
      target_id: 'bare',
      subagent_parent_id: 'parent',
      borrowed_workspace: true,
      compatible_resume_targets: ['bare'],
      resource_allocation: { kind: 'aws-ec2', instance_type: 'm7i.xlarge', vcpus: 4, memory_bytes: 16 * GIB },
      move_keeps_target: {},
    });
    useSessionStore.getState().applySnapshot(snapshot([row], { meta: {
      profiles: [viewerProfile('p1')],
      targets: [viewerTarget('bare', { kind: 'local-bare', resource_allocation_kind: 'fixed', offers_attached_directories: false, requires_project_directory: true })],
      bundles: [],
    } }));
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        const selection = JSON.parse(String(init?.body));
        selections.push(selection);
        return jsonResponse({ ...preparation([]), in_place: true, selection });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    const prepare = screen.getByRole('button', { name: 'Prepare move' });
    await waitFor(() => expect(prepare).toBeEnabled());
    expect(screen.queryByText('Attached directories')).not.toBeInTheDocument();
    fireEvent.click(prepare);
    await waitFor(() => expect(selections).toHaveLength(1));
    expect(selections[0]).toMatchObject({
      target_template_id: 'bare',
      clear_resource_allocation: false,
      resource_allocation: null,
      additional_mounts: null,
    });
  });

  // Compatible targets come from every configured target, but the snapshot
  // lists only enabled ones, so a destination can be missing from it.
  it('names no container settings for a destination the snapshot does not list', async () => {
    const row = liveRow('s1', { ...SESSION, compatible_resume_targets: ['t2', 'off'] });
    useSessionStore.getState().applySnapshot(snapshot([row], { meta: {
      profiles: [viewerProfile('p1')],
      targets: [viewerTarget('t2')],
      bundles: [],
    } }));
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        const selection = JSON.parse(String(init?.body));
        selections.push(selection);
        return jsonResponse({ ...preparation([]), selection });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    const target = screen.getByLabelText('Target');
    fireEvent.change(target, { target: { value: 't2' } });
    fireEvent.change(screen.getByLabelText('Mount source 1'), { target: { value: '/edited' } });
    fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '3' } });
    fireEvent.change(target, { target: { value: 'off' } });
    expect(screen.queryByText('Attached directories')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('CPU cores')).not.toBeInTheDocument();
    expect(screen.queryByText("Use the destination's default resource sizing")).not.toBeInTheDocument();
    const prepare = screen.getByRole('button', { name: 'Prepare move' });
    await waitFor(() => expect(prepare).toBeEnabled());
    fireEvent.click(prepare);
    await waitFor(() => expect(selections).toHaveLength(1));
    expect(selections[0]).toMatchObject({
      target_template_id: 'off',
      clear_resource_allocation: false,
      resource_allocation: null,
      additional_mounts: null,
    });
    expect(screen.getByText('off is not among the enabled targets, so its container size and attached directories cannot be changed here.')).toBeInTheDocument();
    fireEvent.change(target, { target: { value: 't2' } });
    expect(screen.getByLabelText('Mount source 1')).toHaveValue('/edited');
  });

  it('lets a standalone orchestrator change its target, size and attached directories', async () => {
    const row = liveRow('s1', { ...SESSION, subagent_parent_id: 'parent', subagent_orchestrator: true });
    useSessionStore.getState().applySnapshot(snapshot([row], { meta: {
      profiles: [viewerProfile('p1')], targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [],
    } }));
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        const selection = JSON.parse(String(init?.body));
        selections.push(selection);
        return jsonResponse({ ...preparation([]), selection });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't2' } });
    fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '3' } });
    fireEvent.click(screen.getByLabelText('Remove mount 1'));
    const prepare = screen.getByRole('button', { name: 'Prepare move' });
    await waitFor(() => expect(prepare).toBeEnabled());
    fireEvent.click(prepare);
    await waitFor(() => expect(selections).toHaveLength(1));
    expect(selections[0]).toMatchObject({
      target_template_id: 't2',
      additional_mounts: [],
      resource_allocation: { kind: 'container', cpus: 3, memory_bytes: 8 * GIB },
    });
  });

  it('refreshes provider membership and invalidates Auto when a profile configuration changes', async () => {
    const targets = [viewerTarget('t1'), viewerTarget('t2')];
    const rowWithProfile = (capabilitiesKey: string) => snapshot([SESSION], { meta: {
      profiles: [{ ...viewerProfile('p1'), capabilities_key: capabilitiesKey }], targets, bundles: [],
    } });
    useSessionStore.getState().applySnapshot(rowWithProfile('old'));
    let finish: (response: Response) => void = () => {};
    let lookups = 0;
    const requests: Array<Record<string, unknown>> = [];
    mockFetch({
      '/api/v1/profiles/providers': () => ++lookups === 1
        ? jsonResponse({ providers: { p1: 'Anthropic' } })
        : new Promise<Response>(resolve => { finish = resolve; }),
      '/api/v1/profiles/select': (_url, init) => {
        requests.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return jsonResponse('p1');
      },
      '/api/v1/moves/prepare': () => jsonResponse(preparation([])),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    expect(requests[0]).toMatchObject({ move_session_id: 's1', provider: 'Anthropic', has_additional_mounts: true });
    fireEvent.change(screen.getByLabelText('Mount source 1'), { target: { value: '/host/typed' } });
    await waitFor(() => expect(requests[1]).toMatchObject({
      profile_id: null, additional_mounts: [{ source: '/host/typed', destination: '/work/x', read_only: true }],
    }));
    fireEvent.click(screen.getByRole('button', { name: 'Remove mount 1' }));
    await waitFor(() => expect(requests[2]).toMatchObject({ profile_id: null, additional_mounts: [] }));
    fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '3' } });
    await waitFor(() => expect(requests[3]).toMatchObject({
      profile_id: null, resource_allocation: { kind: 'container', cpus: 3, memory_bytes: 8 * GIB },
      clear_resource_allocation: false,
    }));
    fireEvent.click(screen.getByLabelText("Use the destination's default resource sizing"));
    await waitFor(() => expect(requests[4]).toMatchObject({
      profile_id: null, resource_allocation: null, clear_resource_allocation: true,
    }));
    await waitFor(() => expect(screen.getByRole('button', { name: 'Prepare move' })).toBeEnabled());
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await screen.findByRole('heading', { name: 'Preparation' });

    act(() => useSessionStore.getState().applySnapshot(rowWithProfile('new')));
    expect(screen.getByText('Loading providers…')).toBeInTheDocument();
    expect(screen.queryByText('The selected provider is no longer available.')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    expect(screen.queryByRole('button', { name: 'Confirm move' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'p1 (claude)' })).toBeInTheDocument();
    await act(async () => finish(jsonResponse({ providers: { p1: 'OpenAI' } })));
    expect(screen.getByText('The selected provider is no longer available.')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
  });

  it('does not redraw Auto when its resolved account disappears but the provider remains', async () => {
    const targets = [viewerTarget('t1'), viewerTarget('t2')];
    useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p1'), viewerProfile('p2')], targets, bundles: [],
    } }));
    let selections = 0;
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic', p2: 'Anthropic' } }),
      '/api/v1/profiles/select': () => jsonResponse(++selections === 1 ? 'p1' : 'p2'),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    act(() => useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p2')], targets, bundles: [],
    } })));
    await screen.findByText(/Select this account again to continue/);
    expect(selections).toBe(1);
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p2' });
    expect(selections).toBe(2);
  });

  it('refreshes provider groups after a pinned Prepare rejects a file-backed provider change', async () => {
    let lookups = 0;
    const selectionRequests: Array<Record<string, unknown>> = [];
    const prepared: MoveSelection[] = [];
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: ++lookups === 1 ? 'Anthropic' : 'OpenAI' } }),
      '/api/v1/profiles/select': (_url, init) => {
        const request = JSON.parse(String(init?.body)) as Record<string, unknown>;
        selectionRequests.push(request);
        if (request.profile_id && request.provider === 'Anthropic') {
          return new Response(JSON.stringify({ error: 'provider changed' }), { status: 409 });
        }
        return jsonResponse('p1');
      },
      '/api/v1/moves/prepare': (_url, init) => {
        prepared.push(JSON.parse(String(init?.body)) as MoveSelection);
        return jsonResponse(preparation([]));
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await screen.findByRole('button', { name: 'Auto (OpenAI)' });
    expect(lookups).toBe(2);
    expect(prepared).toHaveLength(0);
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    expect(selectionRequests[1]).toMatchObject({ provider: 'Anthropic', profile_id: 'p1', move_session_id: 's1' });
    fireEvent.click(screen.getByRole('button', { name: 'Auto (OpenAI)' }));
    await screen.findByRole('button', { name: 'Auto (OpenAI) → p1' });
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(prepared).toHaveLength(1));
    expect(prepared[0].profile_id).toBe('p1');
  });

  it('checks the pinned Auto account before preparing, then submits once with the expected provider', async () => {
    const pinned: Array<Record<string, unknown>> = [];
    const prepared: MoveSelection[] = [];
    const actions: Array<{ request: Record<string, unknown> }> = [];
    let finish: (response: Response) => void = () => {};
    mockFetch({
      '/api/v1/profiles/select': (_url, init) => {
        const request = JSON.parse(String(init?.body)) as Record<string, unknown>;
        if (request.profile_id) pinned.push(request);
        return jsonResponse('p1');
      },
      '/api/v1/moves/prepare': (_url, init) => {
        prepared.push(JSON.parse(String(init?.body)) as MoveSelection);
        return jsonResponse(preparation([]));
      },
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)) as { request: Record<string, unknown> });
        return new Promise<Response>(resolve => { finish = resolve; });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await screen.findByRole('heading', { name: 'Preparation' });
    const { additional_mounts, resource_allocation, clear_resource_allocation } = prepared[0];
    expect(pinned[0]).toMatchObject({ additional_mounts, resource_allocation, clear_resource_allocation });
    expect(pinned).toHaveLength(1);
    expect(pinned[0]).toMatchObject({ provider: 'Anthropic', profile_id: 'p1', target_template_id: 't2', move_session_id: 's1', has_additional_mounts: true });
    const acknowledgement = screen.getByRole('checkbox', { name: /active turn is interrupted and the session is checkpointed/i });
    fireEvent.click(acknowledgement);
    fireEvent.click(screen.getByRole('button', { name: 'Confirm move' }));
    await waitFor(() => expect(actions).toHaveLength(1));
    expect(actions[0].request).toMatchObject({ expected_provider: 'Anthropic', acknowledge_interruption: true });
    expect(pinned).toHaveLength(1);
    expect(screen.getByLabelText('Target')).toBeDisabled();
    expect(screen.getByLabelText('CPU cores')).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Auto (Anthropic) → p1' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    expect(screen.getByRole('checkbox', { name: /cache\/big\.bin/ })).toBeDisabled();
    expect(screen.getByRole('radio', { name: /Run queued work/ })).toBeDisabled();
    expect(acknowledgement).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Confirm move' })).toBeDisabled();

    act(() => useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p2')], targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [],
    } })));
    expect(screen.getByRole('heading', { name: 'Preparation' })).toBeInTheDocument();
    expect(acknowledgement).toBeChecked();
    await act(async () => finish(new Response(JSON.stringify({ error: 'provider changed', code: 'move_provider_changed' }), { status: 409 })));
    expect(await screen.findByText(/provider changed/)).toBeInTheDocument();
    expect(screen.queryByRole('heading', { name: 'Preparation' })).not.toBeInTheDocument();
    expect(actions).toHaveLength(1);
  });

  it.each([undefined, 'move_consent_required'])('keeps a submitted review and its error (%s) when the feed changes', async code => {
    let finish: (response: Response) => void = () => {};
    let started = false;
    mockFetch({
      '/api/v1/moves/prepare': () => jsonResponse(preparation([])),
      '/api/v1/actions': () => new Promise<Response>(resolve => { started = true; finish = resolve; }),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await screen.findByRole('heading', { name: 'Preparation' });
    const acknowledgement = screen.getByRole('checkbox', { name: /active turn is interrupted and the session is checkpointed/i });
    fireEvent.click(acknowledgement);
    fireEvent.click(screen.getByRole('button', { name: 'Confirm move' }));
    await waitFor(() => expect(started).toBe(true));
    act(() => useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [], targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [],
    } })));
    await act(async () => finish(jsonResponse({ error: 'move refused', code }, { status: code ? 409 : 500 })));
    expect(await screen.findByText('move refused')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Preparation' })).toBeInTheDocument();
    expect(acknowledgement).toBeChecked();
    expect(screen.getByRole('button', { name: 'Confirm move' })).toBeDisabled();
  });

  it('does not reconfirm a submitted review after the Auto choice refreshes during a failed Move', async () => {
    let finish: (response: Response) => void = () => {};
    let started = false;
    mockFetch({
      '/api/v1/profiles/select': () => jsonResponse('p1'),
      '/api/v1/moves/prepare': () => jsonResponse(preparation([])),
      '/api/v1/actions': () => new Promise<Response>(resolve => { started = true; finish = resolve; }),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await screen.findByRole('heading', { name: 'Preparation' });
    fireEvent.click(screen.getByRole('checkbox', { name: /active turn is interrupted and the session is checkpointed/i }));
    fireEvent.click(screen.getByRole('button', { name: 'Confirm move' }));
    await waitFor(() => expect(started).toBe(true));
    act(() => useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [{ ...viewerProfile('p1'), capabilities_key: 'changed' }],
      targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [],
    } })));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    await act(async () => finish(new Response(JSON.stringify({ error: 'move refused' }), { status: 500 })));
    expect(await screen.findByText('move refused')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Preparation' })).toBeInTheDocument();
    expect(screen.getByText('The destination changed. Prepare the move again.')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Confirm move' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeEnabled();
  });

  it('cannot prepare from a pinned check overtaken by a target change', async () => {
    let finish: (response: Response) => void = () => {};
    const prepared: MoveSelection[] = [];
    let started = false;
    let lookups = 0;
    mockFetch({
      '/api/v1/profiles/providers': () => { lookups++; return jsonResponse({ providers: { p1: 'Anthropic' } }); },
      '/api/v1/profiles/select': (_url, init) => {
        const request = JSON.parse(String(init?.body)) as Record<string, unknown>;
        return request.profile_id ? new Promise<Response>(resolve => { started = true; finish = resolve; }) : jsonResponse('p1');
      },
      '/api/v1/moves/prepare': (_url, init) => {
        prepared.push(JSON.parse(String(init?.body)) as MoveSelection);
        return jsonResponse(preparation([]));
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(started).toBe(true));
    fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't1' } });
    await act(async () => finish(new Response(JSON.stringify({ error: 'old failure' }), { status: 409 })));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    expect(prepared).toHaveLength(0);
    expect(lookups).toBe(1);
    expect(screen.queryByText(/old failure/)).not.toBeInTheDocument();
  });

  it('requires a fresh provider choice after disappearance during an Auto request', async () => {
    const targets = [viewerTarget('t1'), viewerTarget('t2')];
    const rowWithProfile = (key: string) => snapshot([SESSION], { meta: {
      profiles: [{ ...viewerProfile('p1'), capabilities_key: key }], targets, bundles: [],
    } });
    useSessionStore.getState().applySnapshot(rowWithProfile('one'));
    let lookups = 0;
    let selections = 0;
    let finishOld: (response: Response) => void = () => {};
    const prepared: MoveSelection[] = [];
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: {
        p1: ++lookups === 2 ? 'OpenAI' : 'Anthropic',
      } }),
      '/api/v1/profiles/select': () => ++selections === 1
        ? new Promise<Response>(resolve => { finishOld = resolve; }) : jsonResponse('p1'),
      '/api/v1/moves/prepare': (_url, init) => {
        prepared.push(JSON.parse(String(init?.body)) as MoveSelection);
        return jsonResponse(preparation([]));
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await waitFor(() => expect(selections).toBe(1));
    act(() => useSessionStore.getState().applySnapshot(rowWithProfile('two')));
    await screen.findByText('The selected provider is no longer available.');
    act(() => useSessionStore.getState().applySnapshot(rowWithProfile('three')));
    await screen.findByRole('button', { name: 'Auto (Anthropic)' });
    expect(screen.getByText(/Select this account again to continue/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    await act(async () => finishOld(jsonResponse('p1')));
    expect(selections).toBe(1);
    fireEvent.click(screen.getByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(prepared).toHaveLength(1));
    expect(prepared[0].profile_id).toBe('p1');
  });

  // Hard-won: #2267: Prepare was enabled before the account was checked again.
  it('keeps the provider choice through an unknown lookup failure', async () => {
    const targets = [viewerTarget('t1'), viewerTarget('t2')];
    const rowWithProfile = (key: string) => snapshot([SESSION], { meta: {
      profiles: [{ ...viewerProfile('p1'), capabilities_key: key }, viewerProfile('p2')], targets, bundles: [],
    } });
    useSessionStore.getState().applySnapshot(rowWithProfile('one'));
    let lookups = 0;
    let finishCheck: (response: Response) => void = () => {};
    const requests: Array<Record<string, unknown>> = [];
    mockFetch({
      '/api/v1/profiles/providers': () => ++lookups === 2
        ? new Response(JSON.stringify({ error: 'discovery failed' }), { status: 503 })
        : jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/profiles/select': (_url, init) => {
        requests.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return requests.length === 1
          ? jsonResponse('p1') : new Promise<Response>(resolve => { finishCheck = resolve; });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText(/discovery failed/)).toBeInTheDocument();
    expect(screen.queryByText('The selected provider is no longer available.')).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(requests[1]).toMatchObject({ profile_id: 'p1', move_session_id: 's1' });
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    await act(async () => finishCheck(jsonResponse('p1')));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeEnabled();
  });

  it('checks the account again when the target changes and changes back', async () => {
    const pending: Array<(response: Response) => void> = [];
    let selections = 0;
    mockFetch({
      '/api/v1/profiles/select': () => ++selections === 1
        ? jsonResponse('p1') : new Promise<Response>(resolve => { pending.push(resolve); }),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't1' } });
    await waitFor(() => expect(pending).toHaveLength(1));
    fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't2' } });
    await waitFor(() => expect(pending).toHaveLength(2));
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    await act(async () => pending[1](jsonResponse('p1')));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeEnabled();
  });

  it('pins the resolved account across an unrelated profile catalog change', async () => {
    const targets = [viewerTarget('t1'), viewerTarget('t2')];
    const rowWithProfiles = (key: string) => snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p1'), { ...viewerProfile('p2'), capabilities_key: key }], targets, bundles: [],
    } });
    useSessionStore.getState().applySnapshot(rowWithProfiles('old'));
    const requests: Array<Record<string, unknown>> = [];
    const prepared: MoveSelection[] = [];
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic', p2: 'Anthropic' } }),
      '/api/v1/profiles/select': (_url, init) => {
        const request = JSON.parse(String(init?.body)) as Record<string, unknown>;
        requests.push(request);
        // A new draw would choose p2; a pinned check must keep p1.
        return jsonResponse(request.profile_id || (requests.length === 1 ? 'p1' : 'p2'));
      },
      '/api/v1/moves/prepare': (_url, init) => {
        prepared.push(JSON.parse(String(init?.body)) as MoveSelection);
        return jsonResponse(preparation([]));
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    act(() => useSessionStore.getState().applySnapshot(rowWithProfiles('new')));
    await waitFor(() => expect(requests).toHaveLength(2));
    expect(requests[1]).toMatchObject({ provider: 'Anthropic', profile_id: 'p1', target_template_id: 't2', move_session_id: 's1' });
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(prepared).toHaveLength(1));
    expect(prepared[0].profile_id).toBe('p1');
  });

  it.each(['changed account', 'error'])('requires reselection when a pinned catalog refresh returns %s', async failure => {
    const targets = [viewerTarget('t1'), viewerTarget('t2')];
    const rowWithProfile = (key: string) => snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p1'), { ...viewerProfile('p2'), capabilities_key: key }], targets, bundles: [],
    } });
    useSessionStore.getState().applySnapshot(rowWithProfile('old'));
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic', p2: 'Anthropic' } }),
      '/api/v1/profiles/select': (_url, init) => {
        const request = JSON.parse(String(init?.body)) as Record<string, unknown>;
        if (!request.profile_id) return jsonResponse('p1');
        return failure === 'error'
          ? new Response(JSON.stringify({ error: 'provider changed' }), { status: 409 })
          : jsonResponse('p2');
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    act(() => useSessionStore.getState().applySnapshot(rowWithProfile('new')));
    expect(await screen.findByText(failure === 'error' ? /provider changed/ : /selected account is no longer available/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: 'p2 (claude)' }));
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeEnabled();
  });

  it('waits for a new Auto result when membership refresh keeps the same provider', async () => {
    const targets = [viewerTarget('t1'), viewerTarget('t2')];
    const rowWithProfile = (capabilitiesKey: string) => snapshot([SESSION], { meta: {
      profiles: [{ ...viewerProfile('p1'), capabilities_key: capabilitiesKey }], targets, bundles: [],
    } });
    useSessionStore.getState().applySnapshot(rowWithProfile('old'));
    let finishSelection: (response: Response) => void = () => {};
    let selections = 0;
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic' } }),
      '/api/v1/profiles/select': () => ++selections === 1
        ? jsonResponse('p1') : new Promise<Response>(resolve => { finishSelection = resolve; }),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeEnabled();
    act(() => useSessionStore.getState().applySnapshot(rowWithProfile('new')));
    await waitFor(() => expect(selections).toBe(2));
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    await act(async () => finishSelection(jsonResponse('p1')));
    await screen.findByRole('button', { name: 'Auto (Anthropic) → p1' });
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeEnabled();
  });

  it('ignores a stale provider selection after a target change and pins the new result', async () => {
    useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p1'), viewerProfile('p2')],
      targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [],
    } }));
    const pending: Array<(response: Response) => void> = [];
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic', p2: 'Anthropic' } }),
      '/api/v1/profiles/select': (_url, init) => JSON.parse(String(init?.body)).profile_id
        ? jsonResponse('p2') : new Promise<Response>(resolve => pending.push(resolve)),
      '/api/v1/moves/prepare': (_url, init) => {
        selections.push(JSON.parse(String(init?.body)) as MoveSelection);
        return jsonResponse(preparation([]));
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    await waitFor(() => expect(pending).toHaveLength(1));
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't1' } });
    await waitFor(() => expect(pending).toHaveLength(2));
    await act(async () => pending[1](jsonResponse('p2')));
    expect(await screen.findByRole('button', { name: 'Auto (Anthropic) → p2' })).toBeInTheDocument();
    await act(async () => pending[0](jsonResponse('p1')));
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(selections).toHaveLength(1));
    expect(selections[0]).toMatchObject({ profile_id: 'p2', target_template_id: 't1' });
  });

  it('invalidates a prepared move when the named account disappears and requires a replacement', async () => {
    const targets = [viewerTarget('t1'), viewerTarget('t2')];
    useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p1'), viewerProfile('p2')], targets, bundles: [],
    } }));
    const selections: MoveSelection[] = [];
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic', p2: 'Anthropic' } }),
      '/api/v1/moves/prepare': (_url, init) => {
        const selection = JSON.parse(String(init?.body)) as MoveSelection;
        selections.push(selection);
        return jsonResponse({ ...preparation([]), selection });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await screen.findByRole('heading', { name: 'Preparation' });
    expect(selections[0].profile_id).toBe('p1');

    act(() => useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [], targets, bundles: [],
    } })));
    expect(screen.getByText('No profiles configured')).toBeInTheDocument();
    expect(screen.getByRole('alert')).toHaveTextContent('p1: The selected account is no longer available.');
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    expect(screen.queryByRole('button', { name: 'Confirm move' })).not.toBeInTheDocument();

    act(() => useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p1'), viewerProfile('p2')], targets, bundles: [],
    } })));
    await screen.findByRole('button', { name: 'Auto (Anthropic)' });
    expect(screen.getByText(/Select this account again to continue/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    fireEvent.click(await screen.findByRole('button', { name: 'p1 (claude)' }));
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(selections).toHaveLength(2));
    expect(selections[1].profile_id).toBe('p1');

    act(() => useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p2')], targets, bundles: [],
    } })));
    await screen.findByRole('button', { name: 'Auto (Anthropic)' });
    const expand = screen.queryByRole('button', { name: 'Expand Anthropic accounts' });
    if (expand) fireEvent.click(expand);
    fireEvent.click(screen.getByRole('button', { name: 'p2 (claude)' }));
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(selections).toHaveLength(3));
    expect(selections[2].profile_id).toBe('p2');
  });

  it('requires a new choice when an automatic account is no longer offered', async () => {
    const profiles = [viewerProfile('p1'), viewerProfile('p2')];
    useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles, targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [],
    } }));
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic', p2: 'Anthropic' } }),
      '/api/v1/profiles/select': () => jsonResponse('removed'),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    expect(await screen.findByText(/selected account is no longer available/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: 'p2 (claude)' }));
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeEnabled();
  });

  it('does not substitute the old account when the selected provider disappears', async () => {
    let finish: (response: Response) => void = () => {};
    useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p1'), viewerProfile('p2')],
      targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [],
    } }));
    mockFetch({
      '/api/v1/profiles/providers': () => jsonResponse({ providers: { p1: 'Anthropic', p2: 'OpenAI' } }),
      '/api/v1/profiles/select': () => new Promise<Response>(resolve => { finish = resolve; }),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Auto (Anthropic)' }));
    act(() => useSessionStore.getState().applySnapshot(snapshot([SESSION], { meta: {
      profiles: [viewerProfile('p2')], targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [],
    } })));
    expect(await screen.findByText('The selected provider is no longer available.')).toBeInTheDocument();
    await act(async () => finish(jsonResponse('p1')));
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: 'Expand OpenAI accounts' }));
    fireEvent.click(screen.getByRole('button', { name: 'p2 (claude)' }));
    expect(screen.getByRole('button', { name: 'Prepare move' })).toBeEnabled();
  });

  it('shows a fractional GiB allocation as a decimal, not a digit string', () => {
    const fractional = liveRow('s1', {
      ...SESSION,
      resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 4.5 * GIB },
    });
    useSessionStore.getState().applySnapshot(
      snapshot([fractional], {
        meta: {
          profiles: [viewerProfile('p1')],
          targets: [viewerTarget('t1'), viewerTarget('t2')],
          bundles: [],
        },
      }),
    );
    mockFetch({});
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    expect(screen.getByText(/2 CPUs · 4\.5 GiB RAM/)).toBeInTheDocument();
    expect((screen.getByLabelText('Memory (GiB)') as HTMLInputElement).value).toBe('4.5');
  });

  it('keeps memory below the new-container minimum when only the CPU is typed', async () => {
    const prepareBodies: MoveSelection[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        prepareBodies.push(JSON.parse(String(init?.body)) as MoveSelection);
        return jsonResponse(preparation([]));
      },
    });
    const small = liveRow('s1', {
      ...SESSION,
      resource_allocation: { kind: 'container', cpus: 2, memory_bytes: 3 * GIB },
    });
    useSessionStore.getState().applySnapshot(snapshot([small], { meta: {
      profiles: [viewerProfile('p1')],
      targets: ['t1', 't2'].map(id => viewerTarget(id, { container_host_limits: { cpus: 8, memory_bytes: 16 * GIB } })),
      bundles: [],
    } }));
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    const cpu = screen.getByLabelText('CPU cores');
    const memory = screen.getByLabelText('Memory (GiB)');
    const prepare = screen.getByRole('button', { name: 'Prepare move' });

    fireEvent.change(cpu, { target: { value: '0' } });
    expect(screen.getByRole('alert')).toHaveTextContent('CPU must be a whole number of at least 1.');
    fireEvent.change(cpu, { target: { value: '3' } });
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    fireEvent.change(memory, { target: { value: '17' } });
    expect(screen.getByRole('alert')).toHaveTextContent('Memory exceeds the 16 GiB on this host.');
    fireEvent.change(memory, { target: { value: '3' } });

    fireEvent.click(prepare);
    await waitFor(() => expect(prepareBodies).toHaveLength(1));
    expect(prepareBodies[0].resource_allocation).toEqual({ kind: 'container', cpus: 3, memory_bytes: 3 * GIB });
  });

  // Hard-won: #2375: the saved directories went into a Move to a bare target, which the daemon refuses.
  it.each([false, true])('sends no container settings to a bare target and shows what the daemon says the session loses (after a failed Move: %s)', async failed => {
    const prepareBodies: MoveSelection[] = [];
    const loss = "This Move drops this session's saved size and attached directories /host/x, which don't apply on a bare target.";
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        const selection = JSON.parse(String(init?.body)) as MoveSelection;
        prepareBodies.push(selection);
        return jsonResponse({ ...preparation([]), selection, dropped_settings: selection.target_template_id === 'bare' ? loss : undefined });
      },
    });
    const accepted: MoveSelection = { ...baseSelection(), target_template_id: 'bare', additional_mounts: [], resource_allocation: null, clear_resource_allocation: true };
    const row = liveRow('s1', {
      ...SESSION,
      compatible_resume_targets: ['t2', 'bare'],
      move_recovery: !failed ? undefined : {
        operation_id: 'op', phase: 'failed', queue: 'discard',
        source_profile_id: 'p1', source_target_template_id: 't1', destination_profile_id: 'p1', destination_target_template_id: 'bare',
        source_additional_mounts: [], destination_additional_mounts: [], clear_resource_allocation: true,
        source_resource_allocation: null, destination_resource_allocation: null,
        checkpoint_retained: false, environment_retained: false, destination_ready: false,
        queue_admission_started: false, queue_admission_finished: false,
        destination_locked: false, selection: accepted,
      },
    });
    useSessionStore.getState().applySnapshot(snapshot([row], { meta: {
      profiles: [viewerProfile('p1')],
      targets: [viewerTarget('t1'), viewerTarget('t2'), viewerTarget('bare', { kind: 'local-bare', resource_allocation_kind: 'fixed', offers_attached_directories: false, requires_project_directory: true })],
      bundles: [],
    } }));
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    const target = screen.getByLabelText('Target');
    const prepare = screen.getByRole('button', { name: 'Prepare move' });
    if (failed) {
      expect(target).toHaveValue('bare');
      fireEvent.change(target, { target: { value: 't2' } });
    }
    expect(screen.getByLabelText('Mount source 1')).toHaveValue('/host/x');

    // The warning names what is saved, not what was typed for a container.
    fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '3' } });
    fireEvent.change(screen.getByLabelText('Mount source 1'), { target: { value: '/host/typed' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add mount' }));
    expect(prepare).toBeDisabled();
    fireEvent.change(target, { target: { value: 'bare' } });
    expect(screen.queryByLabelText('Mount source 1')).not.toBeInTheDocument();
    // What the session loses is the daemon's to say, once it has prepared the Move.
    expect(screen.queryByText(loss)).not.toBeInTheDocument();
    expect(prepare).toBeEnabled();
    fireEvent.click(prepare);
    expect(await screen.findByText(loss)).toBeInTheDocument();
    expect(prepareBodies).toHaveLength(1);
    expect(prepareBodies[0]).toMatchObject({
      target_template_id: 'bare', additional_mounts: null, resource_allocation: null, clear_resource_allocation: true,
    });

    // The typed directories wait for a container. An emptied list removes the saved ones.
    fireEvent.change(target, { target: { value: 't2' } });
    expect(screen.getByLabelText('Mount source 1')).toHaveValue('/host/typed');
    fireEvent.click(screen.getByRole('button', { name: 'Remove mount 2' }));
    fireEvent.click(screen.getByRole('button', { name: 'Remove mount 1' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(prepareBodies).toHaveLength(2));
    expect(prepareBodies[1]).toMatchObject({ target_template_id: 't2', additional_mounts: [] });
  });

  // The view words no loss of its own, though preparation sets clear_resource_allocation for a session with no size.
  it.each([false, true])("shows only the daemon's dropped settings for a Move to a bare target (retained destination: %s)", async retainedDestination => {
    const said = 'The daemon says what this Move drops.';
    const answers: (string | undefined)[] = [undefined, said];
    const accepted: MoveSelection = {
      ...baseSelection(), target_template_id: 'bare', additional_mounts: null, resource_allocation: null, clear_resource_allocation: true,
    };
    mockFetch({
      '/api/v1/moves/prepare': () => jsonResponse({ ...preparation([]), selection: accepted, dropped_settings: answers.shift() }),
    });
    const row = liveRow('s1', {
      ...SESSION,
      resource_allocation: undefined,
      additional_mounts: [],
      compatible_resume_targets: ['t2', 'bare'],
      move_recovery: !retainedDestination ? undefined : {
        operation_id: 'op', phase: 'failed', queue: 'discard',
        source_profile_id: 'p1', source_target_template_id: 't1', destination_profile_id: 'p1', destination_target_template_id: 'bare',
        source_additional_mounts: [], destination_additional_mounts: [], clear_resource_allocation: true,
        source_resource_allocation: null, destination_resource_allocation: null,
        checkpoint_retained: true, environment_retained: true, destination_ready: false,
        queue_admission_started: false, queue_admission_finished: false,
        destination_locked: true, selection: accepted,
      },
    });
    useSessionStore.getState().applySnapshot(snapshot([row], { meta: {
      profiles: [viewerProfile('p1')],
      targets: [viewerTarget('t1'), viewerTarget('t2'), viewerTarget('bare', { kind: 'local-bare', resource_allocation_kind: 'fixed', offers_attached_directories: false, requires_project_directory: true })],
      bundles: [],
    } }));
    const { container } = render(<MoveView workspaceId="w1" sessionId="s1" />);
    if (!retainedDestination) fireEvent.change(screen.getByLabelText('Target'), { target: { value: 'bare' } });
    const ownWords = /container sizing; the|cannot attach directories|Destination defaults|Source sizing retained/;
    expect(container.textContent).not.toMatch(ownWords);

    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    expect(await screen.findByRole('heading', { name: 'Preparation' })).toBeInTheDocument();
    expect(screen.getByText('Resource sizing').nextElementSibling).toHaveTextContent('No container sizing recorded.');
    expect(container.textContent).not.toMatch(ownWords);
    expect(screen.queryByText(said)).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    expect(await screen.findByText(said)).toBeInTheDocument();
    expect(answers).toHaveLength(0);
  });

  it('leaves the size of a session without one to the daemon until one is typed', async () => {
    const prepareBodies: MoveSelection[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        prepareBodies.push(JSON.parse(String(init?.body)) as MoveSelection);
        return jsonResponse(preparation([]));
      },
    });
    const unsized = liveRow('s1', { ...SESSION, bundle_id: 'b1', resource_allocation: undefined, compatible_resume_targets: ['t1', 't2'] });
    useSessionStore.getState().applySnapshot(snapshot([unsized], { meta: {
      profiles: [viewerProfile('p1')],
      targets: [viewerTarget('t1'), viewerTarget('t2')],
      bundles: [{ id: 'b1', primary_repository: 'app', repositories: [], default_container_size: { cpus: 6, memory_bytes: 12 * GIB } }],
    } }));
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    // On its own target it may keep its container, whose size is unknown.
    expect(screen.getByLabelText('CPU cores')).toHaveValue(null);
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    await waitFor(() => expect(prepareBodies).toHaveLength(1));
    expect(prepareBodies[0]).toMatchObject({ target_template_id: 't1', clear_resource_allocation: false, resource_allocation: null });

    fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't2' } });
    expect(screen.getByLabelText('CPU cores')).toHaveValue(6);
    expect(screen.getByText("This is the project's default size.")).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '5' } });
    fireEvent.click(await screen.findByRole('button', { name: /Prepare/ }));
    await waitFor(() => expect(prepareBodies).toHaveLength(2));
    expect(prepareBodies[1].resource_allocation).toEqual({ kind: 'container', cpus: 5, memory_bytes: 12 * GIB });
  });

  it('clears a failed detail load once a later refresh of the stopped session succeeds', async () => {
    let calls = 0;
    mockFetch({
      '/api/v1/sessions/s2/row': () =>
        ++calls === 1
          ? new Response(JSON.stringify({ error: 'detail unavailable' }), { status: 503 })
          : jsonResponse({ row: liveRow('s2', { ...SESSION, id: 's2' }) }),
    });
    render(<MoveView workspaceId="w1" sessionId="s2" />);
    expect(await screen.findByRole('alert')).toHaveTextContent('detail unavailable');

    await act(async () => {
      await useSessionStore.getState().ensureSessionDetail('s2', { force: true });
    });
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('retries a session whose detail answered 404 from its own Retry button', async () => {
    let calls = 0;
    mockFetch({
      '/api/v1/sessions/s2/row': () =>
        ++calls === 1
          ? jsonResponse({ error: 'session not found' }, { status: 404 })
          : jsonResponse({ row: liveRow('s2', { ...SESSION, id: 's2' }) }),
    });
    render(<MoveView workspaceId="w1" sessionId="s2" />);
    expect(await screen.findByRole('alert')).toHaveTextContent('This session no longer exists.');
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
    expect(calls).toBe(2);
  });

  it('shows the recovery command without confirming a Move', async () => {
    mockFetch({
      '/api/v1/moves/prepare': () => jsonResponse({ ...preparation([]), source_recovery: { created_at: '2026-12-04T12:00:00Z', live_checkpoint: true }, recovery_hint: 'Source host is gone. Resume will restore from the live checkpoint taken at 2026-12-04T12:00:00Z; later work is not included. Run `mj resume --session s1 --target t2`.' }),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    expect(await screen.findByText(/live checkpoint taken at 2026-12-04T12:00:00Z/)).toHaveTextContent('mj resume --session s1 --target t2');
    expect(screen.queryByRole('button', { name: 'Confirm move' })).not.toBeInTheDocument();
  });

  it('prepares a move, renders destination checks and previews, and dispatches the confirmed move', async () => {
    const prepareBodies: MoveSelection[] = [];
    const actionBodies: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        const selection = JSON.parse(String(init?.body)) as MoveSelection;
        prepareBodies.push(selection);
        return jsonResponse(preparation(selection.skip_keep_paths ?? []));
      },
      '/api/v1/actions': (_url, init) => {
        actionBodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return new Response('', { status: 202 });
      },
    });

    render(<MoveView workspaceId="w1" sessionId="s1" />);
    expect(screen.getByText('Move me')).toBeInTheDocument();
    expect(screen.getByLabelText('Oracle')).not.toBeChecked();
    expect(screen.getByText(/2 CPUs · 8 GiB RAM/)).toBeInTheDocument();

    const prepare = screen.getByRole('button', { name: 'Prepare move' });
    expect(prepare).toBeEnabled();
    fireEvent.click(prepare);

    expect(await screen.findByRole('heading', { name: 'Preparation' })).toBeInTheDocument();
    expect(prepareBodies).toHaveLength(1);
    expect(prepareBodies[0]).not.toHaveProperty('oracle');
    expect(prepareBodies[0]).not.toHaveProperty('oracle_choice');
    expect(prepareBodies[0].subagents).toEqual({ mode: 'none' });
    expect(prepareBodies[0]).toMatchObject({
      session_id: 's1',
      profile_id: 'p1',
      target_template_id: 't2',
      clear_resource_allocation: false,
      additional_mounts: [{ source: '/host/x', destination: '/work/x', read_only: true }],
      // The size was not edited, so the session's own is left to the daemon.
      resource_allocation: null,
    });

    expect(screen.getByText('Direct push to the destination')).toBeInTheDocument();
    expect(screen.getByText(/different harness or model service/)).toBeInTheDocument();
    expect(screen.getByText(/interrupts the active turn/)).toBeInTheDocument();
    expect(screen.getByText(/1 queued command/)).toBeInTheDocument();
    expect(screen.getByText(/do the thing/)).toBeInTheDocument();

    const skip = screen.getByRole('checkbox', { name: /cache\/big\.bin/ });
    fireEvent.click(skip);
    await waitFor(() => expect(prepareBodies).toHaveLength(2));
    expect(prepareBodies[1].skip_keep_paths).toEqual(['cache/big.bin']);
    await waitFor(() =>
      expect(screen.getByRole('checkbox', { name: /cache\/big\.bin/ })).toBeChecked(),
    );

    const confirm = screen.getByRole('button', { name: 'Confirm move' });
    expect(confirm).toBeDisabled();

    fireEvent.click(
      screen.getByRole('checkbox', {
        name: /active turn is interrupted and the session is checkpointed/i,
      }),
    );
    fireEvent.click(
      screen.getByRole('radio', { name: /Run queued work after the destination is ready/ }),
    );
    await waitFor(() => expect(confirm).toBeEnabled());
    fireEvent.click(confirm);

    await waitFor(() => expect(actionBodies).toHaveLength(1));
    const body = actionBodies[0] as {
      action: string;
      request: {
        preparation: MovePreparation;
        queue: string;
        acknowledge_interruption: boolean;
      };
    };
    expect(body.action).toBe('move');
    expect(body.request.acknowledge_interruption).toBe(true);
    expect(body.request).not.toHaveProperty('expected_provider');
    expect(body.request.queue).toBe('start');
    expect(body.request.preparation.fingerprint).toBe('fingerprint-1');
    expect(body.request.preparation.selection.skip_keep_paths).toEqual(['cache/big.bin']);
    expect(body.request.preparation.selection).not.toHaveProperty('oracle');
    expect(body.request.preparation.selection).not.toHaveProperty('oracle_choice');
    expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 's1' });
  });
  it.each([
    { working: 0, stops: true, warning: null },
    { working: 1, stops: true, warning: '1 working sub-agent will be stopped; the session is told which when it resumes.' },
    { working: 3, stops: true, warning: '3 working sub-agents will be stopped; the session is told which when it resumes.' },
    { working: 2, stops: false, warning: null },
  ])('warns of the working sub-agents a Move stops ($working working, stops: $stops)', async ({ working, stops, warning }) => {
    const row = liveRow('s1', { ...SESSION, verdict: { ...SESSION.verdict, unfinished_children: working } });
    useSessionStore.getState().applySnapshot(snapshot([row], {
      meta: { profiles: [viewerProfile('p1')], targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [] },
    }));
    mockFetch({
      '/api/v1/moves/prepare': () => jsonResponse({ ...preparation([]), stops_subagents: stops }),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    expect(await screen.findByRole('heading', { name: 'Preparation' })).toBeInTheDocument();
    if (warning) expect(screen.getByText(warning)).toBeInTheDocument();
    else expect(screen.queryByText(/sub-agents? (are|will be) stopped/)).not.toBeInTheDocument();
  });
  it.each([
    { outcome: 'empty response', notice: undefined },
    { outcome: 'deferred', notice: 'Taille enregistrée pour le prochain conteneur.' },
    { outcome: 'interrupted', notice: 'Le redimensionnement a été accepté et se poursuivra au redémarrage du démon.' },
  ])('resizes a running container and shows one toast ($outcome)', async ({ notice }) => {
    const prepared = { ...settingsReplacement(), container_upgrade: undefined, container_resize: true, stops_subagents: false };
    const actions: unknown[] = [];
    mockFetch({
      '/api/v1/moves/prepare': () => jsonResponse(prepared),
      '/api/v1/actions': (_url, init) => {
        actions.push(JSON.parse(String(init?.body)));
        return notice ? jsonResponse({ notice }, { status: 202 }) : new Response('', { status: 202 });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't1' } });
    fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '3' } });
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    const resize = await screen.findByRole('button', { name: 'Resize container' });
    expect(screen.getByText(/Container: 3.*without interrupting work/)).toBeInTheDocument();
    expect(screen.queryByText(/Transfer route|Discard queued work|active turn is interrupted/)).not.toBeInTheDocument();
    fireEvent.click(resize);
    await waitFor(() => expect(useUiStore.getState().toasts.map(toast => toast.text)).toEqual([notice ?? 'Container size change accepted']));
    expect(actions).toEqual([{ action: 'move', request: { preparation: prepared, queue: null, acknowledge_interruption: false } }]);
  });

  it('confirms a container settings replacement with the upgrade action instead of a Move', async () => {
    // A working sub-agent, so the hidden Move warning below is hidden by the replacement, not by the count.
    const row = liveRow('s1', { ...SESSION, verdict: { ...SESSION.verdict, unfinished_children: 2 } });
    useSessionStore.getState().applySnapshot(snapshot([row], {
      meta: { profiles: [viewerProfile('p1')], targets: [viewerTarget('t1'), viewerTarget('t2')], bundles: [] },
    }));
    const prepareBodies: MoveSelection[] = [];
    const actionBodies: Record<string, unknown>[] = [];
    mockFetch({
      '/api/v1/moves/prepare': (_url, init) => {
        prepareBodies.push(JSON.parse(String(init?.body)) as MoveSelection);
        return jsonResponse(settingsReplacement());
      },
      '/api/v1/actions': (_url, init) => {
        actionBodies.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
        return actionBodies.length === 1
          ? new Response(JSON.stringify({ error: 'another Restart or upgrade already owns this environment' }), { status: 409 })
          : new Response('', { status: 202 });
      },
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't1' } });
    fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '3' } });
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    expect(await screen.findByText('State in the writable layer may be lost.')).toBeInTheDocument();
    expect(prepareBodies[0]).toMatchObject({ target_template_id: 't1', resource_allocation: { kind: 'container', cpus: 3 } });

    // The replacement waits for accepted work and keeps the workspace, so the Move's questions do not apply.
    expect(screen.queryByRole('button', { name: 'Confirm move' })).not.toBeInTheDocument();
    expect(screen.queryByRole('checkbox', { name: /active turn is interrupted/ })).not.toBeInTheDocument();
    expect(screen.queryByRole('radio')).not.toBeInTheDocument();
    expect(screen.queryByText('Keep-directory transfer')).not.toBeInTheDocument();
    expect(screen.queryByText(/working sub-agents will be stopped/)).not.toBeInTheDocument();

    const upgrade = screen.getByRole('button', { name: 'Upgrade container' });
    expect(upgrade).toBeDisabled();
    fireEvent.click(screen.getByRole('checkbox', { name: /writable layer/ }));
    expect(upgrade).toBeEnabled();
    fireEvent.click(upgrade);
    expect(await screen.findByText('another Restart or upgrade already owns this environment')).toBeInTheDocument();
    expect(useUiStore.getState().route).toEqual({ name: 'workspace' });

    fireEvent.click(upgrade);
    await waitFor(() => expect(useUiStore.getState().route).toEqual({ name: 'conversation', sessionId: 's1' }));
    expect(actionBodies).toEqual([1, 2].map(() => ({
      action: 'upgrade-container',
      request: { selection: SETTINGS_UPGRADE, acknowledge_writable_layer_loss: true },
    })));
    expect(useUiStore.getState().toasts.map(toast => toast.text)).toContain('Container replacement pending.');
  });

  it('keeps a container replacement the server reports unavailable from being confirmed', async () => {
    mockFetch({
      '/api/v1/moves/prepare': () => jsonResponse({ ...settingsReplacement(), container_upgrade: { ...SETTINGS_UPGRADE, available: false } }),
    });
    render(<MoveView workspaceId="w1" sessionId="s1" />);
    fireEvent.change(screen.getByLabelText('Target'), { target: { value: 't1' } });
    fireEvent.change(screen.getByLabelText('CPU cores'), { target: { value: '3' } });
    fireEvent.click(screen.getByRole('button', { name: 'Prepare move' }));
    expect(await screen.findByText('The server reports that this replacement is not currently available.')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('checkbox', { name: /writable layer/ }));
    expect(screen.getByRole('button', { name: 'Upgrade container' })).toBeDisabled();
  });
});
