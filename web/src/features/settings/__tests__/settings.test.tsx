import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { JsonValue, SettingsDocument, SettingsPage } from '../../../api/types';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { jsonResponse, mockFetch } from '../../../test-utils';
import SettingsView from '../SettingsView';

const initialDraft: JsonValue = {
  review: { enabled: true },
  theme: 'dark',
  model: 'claude',
};

function rootPage(): SettingsPage {
  return {
    path: [],
    breadcrumb: ['Settings'],
    help: 'Change how Mjolnir behaves.',
    groups: [
      {
        heading: 'General',
        rows: [
          {
            path: ['machines'],
            label: 'Machines',
            help: 'Manage the machines Mjolnir may launch on.',
            control: 'page',
            summary: '2 machines',
          },
          {
            path: ['review', 'enabled'],
            label: 'Reviews',
            control: 'checkbox',
            checked: true,
          },
          {
            path: ['theme'],
            label: 'Theme',
            control: 'choice',
            value: 'dark',
            choices: [
              { value: 'dark', label: 'Dark' },
              { value: 'light', label: 'Light' },
            ],
          },
          {
            path: ['model'],
            label: 'Default model',
            control: 'text',
            value: 'claude',
            placeholder: 'model name',
            number: false,
          },
          {
            path: ['version'],
            label: 'Version',
            control: 'read_only',
            text: '1.2.3',
          },
          {
            path: ['secret'],
            label: 'Hidden secret',
            control: 'hidden',
          },
        ],
      },
    ],
    removable: false,
  };
}

function childPage(): SettingsPage {
  return {
    path: ['machines'],
    breadcrumb: ['Settings', 'Machines'],
    help: 'Machines available to this daemon.',
    groups: [
      {
        rows: [
          {
            path: ['machines', 'local', 'kind'],
            label: 'Machine kind',
            control: 'read_only',
            text: 'Local',
          },
        ],
      },
    ],
    removable: false,
  };
}

function settingsDocument(page: SettingsPage = rootPage(), draft: JsonValue = initialDraft): SettingsDocument {
  return { original: initialDraft, draft, page };
}

function defaultGitIdentity() {
  return {
    name: 'Ada Lovelace',
    email: 'ada@example.com',
    per_directory: true,
  };
}

beforeEach(() => {
  useUiStore.setState({ route: { name: 'settings', path: [] }, implicitRoute: false, layers: [] });
  location.hash = '#settings';
});

afterEach(() => {
  cleanup();
  useSessionStore.setState({ meta: null });
  useUiStore.setState({ route: { name: 'workspace' }, implicitRoute: false, layers: [], toasts: [] });
  vi.unstubAllGlobals();
});

describe('SettingsView', () => {
  it('keeps push controls available after the inbox prompt was dismissed', async () => {
    localStorage.setItem('mj.web.push_banner_dismissed', 'true');
    vi.stubGlobal('isSecureContext', true);
    vi.stubGlobal('Notification', { permission: 'granted' });
    vi.stubGlobal('PushManager', class {});
    vi.stubGlobal('MjPush', { state: async () => ({ enabled: true, endpoints: [], dismissed: true }) });
    Object.defineProperty(navigator, 'serviceWorker', {
      configurable: true,
      value: { getRegistration: async () => ({ active: {}, pushManager: { getSubscription: async () => ({ endpoint: 'https://push.test/endpoint' }) } }) },
    });
    mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument()),
      '/api/v1/git-identity': () => jsonResponse(defaultGitIdentity()),
      '/api/v1/push/status': () => jsonResponse({ subscribed: true, error: null }),
    });
    render(<SettingsView path={[]} />);
    const card = await screen.findByRole('region', { name: 'Push notifications' });
    expect(await within(card).findByText('Enabled on this device')).toBeInTheDocument();
    expect(within(card).getByRole('button', { name: 'Disable' })).toBeEnabled();
    expect(within(card).getByRole('button', { name: 'Send test' })).toBeEnabled();
    expect(within(card).queryByRole('button', { name: 'Dismiss notification prompt' })).not.toBeInTheDocument();
    Reflect.deleteProperty(navigator, 'serviceWorker');
    localStorage.clear();
  });

  it('offers Enable in settings when the dismissed device is disabled', async () => {
    localStorage.setItem('mj.web.push_banner_dismissed', 'true');
    vi.stubGlobal('isSecureContext', true);
    vi.stubGlobal('Notification', { permission: 'default' });
    vi.stubGlobal('PushManager', class {});
    vi.stubGlobal('MjPush', { state: async () => ({ enabled: false, endpoints: [], dismissed: true }) });
    Object.defineProperty(navigator, 'serviceWorker', {
      configurable: true,
      value: { getRegistration: async () => undefined },
    });
    mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument()),
      '/api/v1/git-identity': () => jsonResponse(defaultGitIdentity()),
    });
    render(<SettingsView path={[]} />);
    const card = await screen.findByRole('region', { name: 'Push notifications' });
    expect(await within(card).findByText('Not enabled (permission: default)')).toBeInTheDocument();
    expect(within(card).getByRole('button', { name: 'Enable' })).toBeEnabled();
    Reflect.deleteProperty(navigator, 'serviceWorker');
    localStorage.clear();
  });

  it('applies server-driven edits, shows hidden rows, and saves the draft', async () => {
    let draft = structuredClone(initialDraft) as {
      review: { enabled: boolean };
      theme: JsonValue;
      model: JsonValue;
    };
    const edits: { page: string[]; edit: { kind: string; path?: string[]; choice?: JsonValue; text?: string } }[] = [];
    const saves: unknown[] = [];
    const fetchMock = mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument(rootPage(), draft)),
      '/api/v1/settings/edit': (_url, init) => {
        const body = JSON.parse(String(init?.body)) as {
          page: string[];
          edit: { kind: string; path?: string[]; choice?: JsonValue; text?: string };
        };
        edits.push(body);
        if (body.edit.kind === 'toggle') draft.review.enabled = !draft.review.enabled;
        if (body.edit.kind === 'set' && body.edit.path?.join('.') === 'theme') {
          draft.theme = body.edit.choice ?? null;
        }
        if (body.edit.kind === 'set' && body.edit.path?.join('.') === 'model') {
          draft.model = body.edit.text ?? '';
        }
        return jsonResponse({ draft, page: rootPage() });
      },
      '/api/v1/settings/save': (_url, init) => {
        const body = JSON.parse(String(init?.body)) as { draft: JsonValue; page: string[] };
        saves.push(body);
        return jsonResponse({ original: body.draft, draft: body.draft, page: rootPage() });
      },
      '/api/v1/git-identity': () => jsonResponse(defaultGitIdentity()),
    });

    render(<SettingsView path={[]} />);

    expect(await screen.findByRole('button', { name: /Machines/ })).toBeInTheDocument();
    expect(screen.getByText('1.2.3')).toBeInTheDocument();
    expect(screen.getByLabelText('Hidden secret')).toHaveAttribute('type', 'password');

    // Checkbox: exactly a toggle edit.
    fireEvent.click(screen.getByRole('switch', { name: 'Reviews' }));
    await waitFor(() => expect(edits).toHaveLength(1));
    await waitFor(() => expect(screen.getByRole('switch', { name: 'Reviews' })).not.toBeDisabled());
    expect(edits[0]).toMatchObject({
      page: [],
      edit: { kind: 'toggle', path: ['review', 'enabled'] },
    });

    // Choice: a `set` edit carrying the choice's JSON value.
    fireEvent.click(
      within(screen.getByRole('radiogroup', { name: 'Theme' })).getByRole('radio', {
        name: 'Light',
      }),
    );
    await waitFor(() => expect(edits).toHaveLength(2));
    await waitFor(() =>
      expect(
        within(screen.getByRole('radiogroup', { name: 'Theme' })).getByRole('radio', {
          name: 'Light',
        }),
      ).not.toBeDisabled(),
    );
    expect(edits[1]).toMatchObject({
      page: [],
      edit: { kind: 'set', path: ['theme'], choice: 'light' },
    });

    // Text: apply on blur.
    const model = screen.getByRole('textbox', { name: 'Default model' });
    fireEvent.change(model, { target: { value: 'gpt-4' } });
    fireEvent.blur(model);
    await waitFor(() => expect(edits).toHaveLength(3));
    await waitFor(() => expect(screen.getByRole('textbox', { name: 'Default model' })).not.toBeDisabled());
    expect(edits[2]).toMatchObject({
      page: [],
      edit: { kind: 'set', path: ['model'], text: 'gpt-4' },
    });

    // Dirty state and save use the whole original and draft.
    expect(await screen.findByText('Unsaved changes')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(saves).toHaveLength(1));
    expect(saves[0]).toEqual({
      original: initialDraft,
      draft,
      page: [],
      language: 'en',
    });
    await waitFor(() => expect(screen.queryByText('Unsaved changes')).not.toBeInTheDocument());
    expect(fetchMock.calls.some(call => call.url.includes('/api/v1/settings/save'))).toBe(true);
  });

  it('shows an edit refusal beside the page instead of throwing it away', async () => {
    mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument()),
      '/api/v1/settings/edit': () =>
        jsonResponse({
          draft: initialDraft,
          page: rootPage(),
          error: 'Reviews are locked by policy.',
        }),
      '/api/v1/git-identity': () => jsonResponse(defaultGitIdentity()),
    });

    render(<SettingsView path={[]} />);
    await screen.findByRole('button', { name: /Machines/ });

    fireEvent.click(screen.getByRole('switch', { name: 'Reviews' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Reviews are locked by policy.');
    expect(screen.queryByText('Unsaved changes')).not.toBeInTheDocument();
  });

  it('shows the per-directory notice and saves the Git identity', async () => {
    const saved: { name: string; email: string }[] = [];
    mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument()),
      '/api/v1/git-identity': (_url, init) => {
        if (init?.method === 'POST') {
          const body = JSON.parse(String(init.body)) as { name: string; email: string };
          saved.push(body);
          return jsonResponse({ name: body.name, email: body.email, per_directory: false });
        }
        return jsonResponse(defaultGitIdentity());
      },
    });

    render(<SettingsView path={[]} />);
    expect(await screen.findByText(/sets the Git author per repository directory/)).toBeInTheDocument();

    const name = screen.getByLabelText('Name');
    const email = screen.getByLabelText('Email');
    fireEvent.change(name, { target: { value: 'Grace Hopper' } });
    fireEvent.change(email, { target: { value: 'grace@example.com' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save Git identity' }));

    await waitFor(() => expect(saved).toHaveLength(1));
    expect(saved[0]).toEqual({ name: 'Grace Hopper', email: 'grace@example.com' });
    expect(await screen.findByText('Git identity saved.')).toBeInTheDocument();
  });

  it('shows the 422 validation sentence inline for Git identity', async () => {
    mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument()),
      '/api/v1/git-identity': (_url, init) => {
        if (init?.method === 'POST') {
          return jsonResponse({ error: 'Git name and email must not be empty.' }, { status: 422 });
        }
        return jsonResponse({ name: null, email: null, per_directory: false });
      },
    });

    render(<SettingsView path={[]} />);
    await screen.findByRole('heading', { name: 'Git identity' });
    const saveButton = await screen.findByRole('button', { name: 'Save Git identity' });
    fireEvent.click(saveButton);
    expect(await screen.findByRole('alert')).toHaveTextContent(
      'Git name and email must not be empty.',
    );
  });

  it('follows the route path and loads sub-pages with getSettingsPage', async () => {
    const pageRequests: unknown[] = [];
    mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument()),
      '/api/v1/settings/page': (_url, init) => {
        pageRequests.push(JSON.parse(String(init?.body)));
        return jsonResponse({
          page: childPage(),
          subagent_options: null,
          reviewer_options: null,
        });
      },
      '/api/v1/git-identity': () => jsonResponse(defaultGitIdentity()),
    });

    function Harness() {
      const route = useUiStore(state => state.route);
      return route.name === 'settings' ? <SettingsView path={route.path} /> : null;
    }

    render(<Harness />);
    fireEvent.click(await screen.findByRole('button', { name: /Machines/ }));

    expect(await screen.findByText('Machine kind')).toBeInTheDocument();
    expect(screen.getByText('Local')).toBeInTheDocument();
    expect(pageRequests).toEqual([{ draft: initialDraft, path: ['machines'], language: 'en' }]);
    expect(useUiStore.getState().route).toEqual({ name: 'settings', path: ['machines'] });
  });

  // A machine added from a surface that lists where sessions run is asked at
  // once what it can run, the way the terminal asks it. The add answers with
  // the new machine's page and the route moves there; the question goes out
  // only once that page is the one showing, so the answer is applied to it
  // and not to the Machines list it came from. Saving then offers the way
  // back to where Add machine was chosen.
  it('asks a newly added machine what it can run, then offers the way back', async () => {
    const machinesPage = (): SettingsPage => ({
      ...childPage(),
      add: { label: 'Add machine', named: true, prompt: 'SSH destination: user@host, or a Host from your SSH config' },
    });
    const builderPage = (): SettingsPage => ({
      path: ['machines', 'builder'],
      breadcrumb: ['Settings', 'Machines', 'builder'],
      help: 'Enter opens or edits a setting.',
      groups: [{ rows: [{ path: ['machines', 'builder', 'host'], label: 'SSH host', control: 'text', value: 'builder.example.test', placeholder: '', number: false }] }],
      actions: [{ id: 'machine.test', label: 'Test' }],
      removable: true,
    });
    const withBuilder = { ...(initialDraft as object), machines: { builder: { kind: 'ssh', host: 'builder.example.test' } } } as JsonValue;
    const withRuntimes = { ...(withBuilder as object), targets: { builder: { kind: 'bare', machine: 'builder' } } } as JsonValue;
    const edits: { page: string[]; edit: { kind: string; id?: string; name?: string } }[] = [];
    let answerTest: () => void = () => {};
    mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument(machinesPage())),
      '/api/v1/settings/page': (_url, init) => {
        const { path } = JSON.parse(String(init?.body)) as { path: string[] };
        return jsonResponse({ page: path.length === 2 ? builderPage() : machinesPage(), subagent_options: null, reviewer_options: null });
      },
      '/api/v1/settings/edit': (_url, init) => {
        const body = JSON.parse(String(init?.body)) as { page: string[]; edit: { kind: string; id?: string; name?: string } };
        edits.push(body);
        if (body.edit.kind === 'add') return jsonResponse({ draft: withBuilder, page: builderPage() });
        // The machine takes as long as SSH does to answer.
        return new Promise<Response>(resolve => {
          answerTest = () => resolve(jsonResponse({
            draft: withRuntimes,
            page: builderPage(),
            notice: 'builder.example.test answered. Added its runtimes: builder. Save to use them.',
          }));
        });
      },
      '/api/v1/settings/save': (_url, init) => {
        const body = JSON.parse(String(init?.body)) as { draft: JsonValue };
        return jsonResponse({ original: body.draft, draft: body.draft, page: builderPage() });
      },
      '/api/v1/git-identity': () => jsonResponse(defaultGitIdentity()),
    });
    useUiStore.getState().addMachine({ name: 'new', workspaceId: 'w1' });

    function Harness() {
      const route = useUiStore(state => state.route);
      return route.name === 'settings' ? <SettingsView path={route.path} /> : null;
    }
    render(<Harness />);
    const destination = await screen.findByRole('textbox', { name: 'SSH destination: user@host, or a Host from your SSH config' });
    expect(destination).toHaveFocus();
    fireEvent.change(destination, { target: { value: 'builder.example.test' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add machine' }));

    expect(await screen.findByText('Asking builder what it can run…')).toBeInTheDocument();
    expect(edits.map(edit => [edit.page, edit.edit.kind, edit.edit.id ?? edit.edit.name])).toEqual([
      [['machines'], 'add', 'builder.example.test'],
      [['machines', 'builder'], 'action', 'machine.test'],
    ]);
    // Nothing to go back to while the machine is unsaved.
    expect(screen.queryByRole('button', { name: 'Back to New session' })).not.toBeInTheDocument();
    answerTest();
    expect(await screen.findByText(/Added its runtimes: builder/)).toBeInTheDocument();
    expect(screen.queryByText('Asking builder what it can run…')).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Back to New session' }));
    expect(useUiStore.getState().route).toEqual({ name: 'new', workspaceId: 'w1' });
    expect(useUiStore.getState().settingsReturn).toBeNull();
  });

  // Detect runtimes chosen on Targets opens Runtimes and runs there, once
  // that page is the one showing and only once. Its answer keeps a line for
  // each runtime left out, warns instead of confirming (something was left
  // out), and saving offers the way back to Targets.
  it('runs Detect runtimes asked for from Targets once Runtimes shows, then offers the way back', async () => {
    const runtimesPage = (): SettingsPage => ({
      ...childPage(),
      path: ['targets'],
      breadcrumb: ['Settings', 'Runtimes'],
      actions: [{ id: 'targets.detect', label: 'Detect runtimes' }],
    });
    const withPodman = { ...(initialDraft as object), targets: { podman: { kind: 'podman' } } } as JsonValue;
    const edits: { page: string[]; edit: { kind: string; id?: string } }[] = [];
    let answerDetect: () => void = () => {};
    mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument(runtimesPage())),
      '/api/v1/settings/page': () => jsonResponse({ page: runtimesPage(), subagent_options: null, reviewer_options: null }),
      '/api/v1/settings/edit': (_url, init) => {
        edits.push(JSON.parse(String(init?.body)) as { page: string[]; edit: { kind: string; id?: string } });
        return new Promise<Response>(resolve => {
          answerDetect = () => resolve(jsonResponse({
            draft: withPodman,
            page: runtimesPage(),
            warning: 'Added runtimes: podman. Review them, then Save.\n\nLeft out:\ndocker: Docker is not installed on this host.',
          }));
        });
      },
      '/api/v1/settings/save': (_url, init) => {
        const body = JSON.parse(String(init?.body)) as { draft: JsonValue };
        return jsonResponse({ original: body.draft, draft: body.draft, page: runtimesPage() });
      },
      '/api/v1/git-identity': () => jsonResponse(defaultGitIdentity()),
    });
    useUiStore.getState().detectRuntimes({ name: 'targets' });

    function Harness() {
      const route = useUiStore(state => state.route);
      return route.name === 'settings' ? <SettingsView path={route.path} /> : null;
    }
    render(<Harness />);
    expect(await screen.findByText('Asking this computer and every machine what they can run…')).toBeInTheDocument();
    expect(edits.map(edit => [edit.page, edit.edit.kind, edit.edit.id])).toEqual([[['targets'], 'action', 'targets.detect']]);
    expect(useUiStore.getState().pendingSettingsAction).toBeNull();
    answerDetect();
    const notice = await screen.findByText(/Added runtimes: podman/);
    expect(notice.textContent).toBe('Added runtimes: podman. Review them, then Save.\n\nLeft out:\ndocker: Docker is not installed on this host.');
    expect(notice).toHaveClass('whitespace-pre-line');
    expect(notice.parentElement).toHaveClass('bg-warn/10');
    expect(edits).toHaveLength(1);

    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Back to Targets' }));
    expect(useUiStore.getState().route).toEqual({ name: 'targets' });
    expect(useUiStore.getState().settingsReturn).toBeNull();
  });

  const managedChoices = [
    { kind: 'codex', name: 'Codex', description: 'ChatGPT subscription or an OpenAI-compatible provider', login: true },
    { kind: 'dsh', name: 'DSH', description: 'DeepSeek API key', key_variable: 'DEEPSEEK_API_KEY', login: false },
  ];
  function profilesPage(): SettingsPage {
    return {
      ...childPage(),
      path: ['profiles'],
      breadcrumb: ['Settings', 'Agent Profiles'],
      actions: [
        { id: 'profiles.detect', label: 'Detect profiles' },
        { id: 'profiles.managed', label: 'Set up managed' },
      ],
      managed_setup: managedChoices,
      groups: [{
        rows: [{ path: ['profiles', 'claude'], label: 'claude', control: 'page', summary: 'Claude Code' }],
      }],
    };
  }
  function profileDetail(id: string): SettingsPage {
    return {
      ...childPage(),
      path: ['profiles', id],
      breadcrumb: ['Settings', 'Agent Profiles', id],
      actions: [{ id: 'profiles.login', label: 'Sign in' }],
      groups: [{ rows: [{ path: ['profiles', id, 'kind'], label: 'Kind', control: 'read_only', text: 'claude' }] }],
    };
  }

  it('shows profile sign-in status and runs Detect profiles from Agent Profiles', async () => {
    const edits: { page: string[]; edit: { kind: string; id?: string } }[] = [];
    let answerDetect: () => void = () => {};
    mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument(profilesPage())),
      '/api/v1/settings/profiles/login-statuses': () => jsonResponse({ claude: 'SignedOut' }),
      '/api/v1/settings/edit': (_url, init) => {
        edits.push(JSON.parse(String(init?.body)) as { page: string[]; edit: { kind: string; id?: string } });
        return new Promise<Response>(resolve => {
          answerDetect = () => resolve(jsonResponse({
            draft: initialDraft,
            page: profilesPage(),
            notice: 'Added agent profiles: codex-found. Review them, then Save.',
          }));
        });
      },
      '/api/v1/git-identity': () => jsonResponse(defaultGitIdentity()),
    });
    render(<SettingsView path={['profiles']} />);
    expect(await screen.findByText(/Claude Code · signed out/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Detect profiles' }));
    expect(await screen.findByText('Looking for installed agents…')).toBeInTheDocument();
    expect(edits.map(edit => [edit.page, edit.edit.kind, edit.edit.id])).toEqual([[['profiles'], 'action', 'profiles.detect']]);
    answerDetect();
    expect(await screen.findByText(/Added agent profiles: codex-found/)).toBeInTheDocument();
  });

  it('sets up a managed agent, opens its sign-in terminal, and refreshes status', async () => {
    const managedBodies: { harness: string; key?: string }[] = [];
    let statusCalls = 0;
    const detail = profileDetail('claude-2');
    mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument(profilesPage())),
      '/api/v1/settings/profiles/login-statuses': () => {
        statusCalls += 1;
        return jsonResponse({ claude: 'SignedOut' });
      },
      '/api/v1/settings/profiles/managed': (_url, init) => {
        const body = JSON.parse(String(init?.body)) as { harness: string; key?: string; draft: JsonValue; original: JsonValue };
        managedBodies.push({ harness: body.harness, ...(body.key ? { key: body.key } : {}) });
        return jsonResponse({ original: body.draft, draft: body.draft, page: detail, profile_id: 'claude-2', sign_in: true });
      },
      '/api/v1/git-identity': () => jsonResponse(defaultGitIdentity()),
    });
    render(<SettingsView path={['profiles']} />);
    expect(await screen.findByText(/Claude Code · signed out/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Set up managed' }));
    const dialog = await screen.findByRole('dialog', { name: 'Set up a managed agent' });
    fireEvent.click(within(dialog).getByRole('radio', { name: /Codex/ }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Set up and sign in' }));
    await waitFor(() => expect(managedBodies).toEqual([{ harness: 'codex' }]));
    expect(useUiStore.getState().route).toEqual({ name: 'settings', path: ['profiles', 'claude-2'] });
    const login = await screen.findByRole('dialog', { name: 'Sign in · claude-2' });
    const frame = within(login).getByTitle('Sign in for claude-2') as HTMLIFrameElement;
    await waitFor(() => expect(frame.getAttribute('src')).toBe('/login-terminal.html?profile=claude-2'));
    act(() => {
      window.dispatchEvent(new MessageEvent('message', {
        data: { source: 'mj-login-terminal', event: 'ready' },
        origin: window.location.origin,
        source: frame.contentWindow,
      }));
    });
    expect(await within(login).findByText('Sign in on the daemon. Browser localhost callbacks may need that computer.')).toBeInTheDocument();
    const beforeExit = statusCalls;
    act(() => {
      window.dispatchEvent(new MessageEvent('message', {
        data: { source: 'mj-login-terminal', event: 'exited', code: 0 },
        origin: window.location.origin,
        source: frame.contentWindow,
      }));
    });
    expect(await within(login).findByText('Signed in. Close this window to return to Settings.')).toBeInTheDocument();
    await waitFor(() => expect(statusCalls).toBeGreaterThan(beforeExit));
    fireEvent.click(within(login).getByRole('button', { name: 'Close' }));
    expect(screen.queryByRole('dialog', { name: 'Sign in · claude-2' })).not.toBeInTheDocument();
  });

  it('asks a key-only managed agent for its API key before saving', async () => {
    const managedBodies: { harness: string; key?: string }[] = [];
    const detail = profileDetail('dsh');
    mockFetch({
      '/api/v1/settings': () => jsonResponse(settingsDocument(profilesPage())),
      '/api/v1/settings/profiles/login-statuses': () => jsonResponse({ claude: 'SignedOut' }),
      '/api/v1/settings/profiles/managed': (_url, init) => {
        const body = JSON.parse(String(init?.body)) as { harness: string; key?: string; draft: JsonValue };
        managedBodies.push({ harness: body.harness, ...(body.key ? { key: body.key } : {}) });
        return jsonResponse({ original: body.draft, draft: body.draft, page: detail, profile_id: 'dsh', sign_in: false });
      },
      '/api/v1/git-identity': () => jsonResponse(defaultGitIdentity()),
    });
    render(<SettingsView path={['profiles']} />);
    expect(await screen.findByText(/Claude Code · signed out/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Set up managed' }));
    const dialog = await screen.findByRole('dialog', { name: 'Set up a managed agent' });
    fireEvent.click(within(dialog).getByRole('radio', { name: /DSH/ }));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save key' }));
    expect(await within(dialog).findByText('Enter DEEPSEEK_API_KEY to save it.')).toBeInTheDocument();
    fireEvent.change(within(dialog).getByLabelText('DEEPSEEK_API_KEY'), { target: { value: 'sk-test-key' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Save key' }));
    await waitFor(() => expect(managedBodies).toEqual([{ harness: 'dsh', key: 'sk-test-key' }]));
    await waitFor(() => expect(screen.queryByRole('dialog', { name: 'Set up a managed agent' })).not.toBeInTheDocument());
    expect(screen.queryByRole('dialog', { name: /Sign in/ })).not.toBeInTheDocument();
  });
});

