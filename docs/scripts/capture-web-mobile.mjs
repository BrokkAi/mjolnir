#!/usr/bin/env node

/**
 * Build the real Web UI into a temporary directory and capture synthetic,
 * mobile-sized documentation screenshots. No daemon or user data is used.
 *
 * Playwright resolution order: PLAYWRIGHT_MODULE, local node_modules, then
 * the newest package cached by `npx`. Install web dependencies with `npm ci`
 * from web/ first. The matching Chromium browser must already be installed.
 */

import { spawn } from 'node:child_process';
import { createRequire } from 'node:module';
import { readdirSync } from 'node:fs';
import { copyFile, mkdir, mkdtemp, rename, rm } from 'node:fs/promises';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(scriptDir, '../..');
const webDir = path.join(repoRoot, 'web');
const viteBin = path.join(webDir, 'node_modules/vite/bin/vite.js');
const screenshotsDir = path.join(repoRoot, 'docs/src/assets/screenshots');
const fixedNow = Date.parse('2026-11-25T12:00:00.000Z');

const profiles = [
  { id: 'codex-work', harness: 'codex' },
  { id: 'claude-main', harness: 'claude' },
];

function session(id, title, overrides = {}) {
  const base = {
    id,
    attention: 'idle',
    notification_dismissal: null,
    notification_card: null,
    oracle: false,
    review_trigger: 'off',
    review_count: 0,
    subagents: { mode: 'native' },
    targeted_turn_control_supported: false,
    retry_assessment_pending: false,
    workspace_id: 'w1',
    title,
    harness_kind: 'codex',
    profile_id: 'codex-work',
    bundle_id: 'acme-api',
    target_id: 'local-containers',
    state: 'running',
    active: true,
    created_at: '2026-11-25T08:00:00.000Z',
    updated_at: '2026-11-25T11:58:00.000Z',
    has_error: false,
    has_checkpoint: false,
    conversation_available: true,
    prompt_images_supported: false,
    display_location: 'local',
    lifecycle: 'live',
    transitioning: false,
    verdict: {
      live_dashboard: true,
      needs_person: false,
      move_queue_held: false,
      idle: true,
      working: false,
      active_work: false,
      unfinished: false,
      interrupt: false,
      interrupt_member: false,
      interrupt_all: false,
      interrupt_count: 0,
      stop: 'ready',
      restart: 'ready',
      move_session: 'ready',
      change_workspace: 'hidden',
      container_settings: 'hidden',
      resume: 'hidden',
      working_children: 0,
      unfinished_children: 0,
    },
    latest_event_ordinal: 12,
    last_activity_at_ms: fixedNow - 90_000,
    last_message_at_ms: fixedNow - 4 * 60_000,
    chat_phase: 'idle',
    is_idle: true,
    capabilities: {
      open: true,
      prompt: true,
      run_shell: true,
      interrupt_turn: false,
      cancel_operation: false,
      suspend: true,
      destroy: true,
      rename: true,
      resume: false,
      set_config: true,
      set_plan_mode: true,
      read_history: true,
    },
    config_options: [
      { key: 'model', label: 'Model', current: 'gpt-5-codex', choices: [
        { value: 'gpt-5-codex', name: 'GPT-5 Codex' },
        { value: 'gpt-5-codex-mini', name: 'GPT-5 Codex Mini' },
      ] },
      { key: 'effort', label: 'Effort', current: 'high', choices: [
        { value: 'medium', name: 'Medium' }, { value: 'high', name: 'High' },
      ] },
    ],
    policy_config_keys: [],
  };
  return { ...base, title, ...overrides };
}

const questionCard = {
  since_ms: fixedNow - 4 * 60_000,
  badge: 'needs_input',
  entries: [{
    completed_ordinal: 12,
    completed_at_ms: fixedNow - 4 * 60_000,
    kind: 'needs_input',
    message: { found: 'msg-demo-question' },
  }],
  dismissal: { question: { turn_id: 'turn-demo', completed_ordinal: 12 } },
  holder: null,
  form: { source: 'elicitation', raised_at_ms: fixedNow - 4 * 60_000, request_id: 'request-demo', message: 'Choose the API compatibility level.' },
};

const rows = [
  session('demo-session', 'Add request tracing', {
    profile_id: 'codex-work',
    bundle_id: 'acme-api',
    attention: 'needs_input',
    question_message: 'Should the new endpoint include the legacy response field?',
    activity: 'Waiting for your decision',
    notification_card: questionCard,
    last_message_at_ms: fixedNow - 4 * 60_000,
    verdict: {
      ...session('demo-session', 'unused').verdict,
      live_dashboard: true,
      needs_person: true,
      idle: false,
      unfinished: true,
      stop: 'ready',
    },
  }),
  session('billing-session', 'Refresh invoice totals', {
    profile_id: 'claude-main',
    harness_kind: 'claude',
    bundle_id: 'billing-web',
    attention: 'working',
    activity: 'Updating invoice summary tests',
    chat_phase: 'running',
    is_idle: false,
    activity_details: { kind: 'step', description: 'Running focused tests' },
    verdict: {
      ...session('billing-session', 'unused').verdict,
      idle: false,
      working: true,
      active_work: true,
      unfinished: true,
      interrupt: true,
      stop: 'active',
    },
    updated_at: '2026-11-25T11:59:00.000Z',
    last_activity_at_ms: fixedNow - 45_000,
  }),
  session('idle-session', 'Document webhook retries', {
    profile_id: 'codex-work',
    bundle_id: 'acme-api',
    updated_at: '2026-11-25T11:52:00.000Z',
    last_activity_at_ms: fixedNow - 8 * 60_000,
  }),
];

const inboxRows = [
  rows[1],
  session('demo-session', 'Add request tracing', {
    attention: 'needs_input',
    notification_card: { since_ms: fixedNow - 2 * 60_000, badge: 'needs_input', entries: [{ completed_ordinal: 12, completed_at_ms: fixedNow - 2 * 60_000, kind: 'needs_input', message: { found: 'msg-demo-question' } }], dismissal: { question: { turn_id: 'turn-demo', completed_ordinal: 12 } }, holder: null, form: null },
    notification_dismissal: { question: { turn_id: 'turn-demo', completed_ordinal: 12 } },
    question_message: 'Keep the legacy response field this release?',
    activity: 'Waiting for your decision',
    last_message_at_ms: fixedNow - 2 * 60_000,
  }),
  session('review-session', 'Review API migration', {
    attention: 'idle',
    notification_card: null,
    notification_dismissal: { read_through: 9 },
    activity: 'Review findings are ready.',
    bundle_id: 'billing-web',
    last_message_at_ms: fixedNow - 5 * 60_000,
  }),

];

const decisionCards = [
  { decision_id: 'cache', session_id: 'billing-session', status: 'open', created_at_ms: fixedNow - 60000, updated_at_ms: fixedNow - 60000, headline: 'Choose the cache migration strategy', recommendation: '**Recommendation:** migrate incrementally to preserve rollback.', options: [
    { id: 'dual', label: 'Incremental migration', consequence: 'Safe rollback; one extra release', recommended: true },
    { id: 'cutover', label: 'Immediate cutover', consequence: 'Faster launch; higher rollback risk' },
    { id: 'defer', label: 'Defer migration', consequence: 'No churn now; storage costs remain' },
  ], evidence: [{ type: 'markdown', text: 'The load test favors a staged rollout.' }, { type: 'table', headers: ['Strategy', 'p95 latency', 'Rollback'], rows: [['Incremental', '42 ms', 'Immediate'], ['Cutover', '39 ms', 'Restore backup']] }], context_qa: [
    { id: 'q1', question: 'Why retain the old cache?', answer: 'It provides a verified rollback path while traffic moves.', citation: 'Load test report · cache-migration.md' },
    { id: 'q2', question: 'What is the storage cost?', answer: 'Dual storage lasts one release.', citation: 'Capacity plan' },
  ] },
  { decision_id: 'review', session_id: 'review-session', status: 'open', kind: 'review_checkin', review_round: 3, review_root: '/work/acme-api', created_at_ms: fixedNow - 300000, updated_at_ms: fixedNow - 300000, headline: 'Three review rounds found recurring API risks', summary: 'The migration needs a simpler ownership boundary.', options: [
    { id: 'continue', label: 'Continue', consequence: 'Address the remaining findings' }, { id: 'redesign', label: 'Redesign', consequence: 'Simplify the migration boundary' }, { id: 'subset', label: 'Push a clean subset', consequence: 'Ship the independent changes first' },
  ], evidence: [], context_qa: [] },
];

const workspaceList = [
  { id: 'w1', name: 'Product engineering', last_opened_at: '2026-11-25T10:00:00.000Z' },
  { id: 'w2', name: 'Design systems', last_opened_at: '2026-11-24T15:00:00.000Z' },
];

function snapshot(sessions = rows) {
  return {
    operator_away: false,
    auto_afk_minutes: 0,
    profile_capabilities: { profiles: {} },
    last_subagent_policies: {},
    last_oracle_choices: {},
    oracle_configured: false,
    orchestrators_configured: false,
    subagents_configured: false,
    revision: 1,
    generated_at: '2026-11-25T12:00:00.000Z',
    server_time_ms: fixedNow,
    server_version: 'docs-demo',
    workspaces: workspaceList,
    profiles: profiles.map(profile => ({
      id: profile.id,
      availability: { status: 'available' },
      capabilities_key: `${profile.id}-demo-capabilities`,
      harness_kind: profile.harness,
      quota: {
        summary: 'Available',
        windows: [{ label: 'Session', percent_used: 38, reset_countdown_style: 'five_hour', projects_exhaustion_before_reset: false }],
        stale: false,
        refreshed_at_epoch_seconds: fixedNow / 1000,
        has_error: false,
      },
    })),
    targets: [{
      id: 'local-containers',
      kind: 'local-docker',
      yolo: false,
      subagents_configured: false,
      oracle_configured: false,
      resource_allocation_kind: 'container',
      requires_project_directory: false,
      remembered_container_size: { cpus: 4, memory_bytes: 12 * 1024 ** 3 },
      container_host_limits: { cpus: 8, memory_bytes: 32 * 1024 ** 3 },
      default_resource_allocation: { kind: 'container', cpus: 4, memory_bytes: 12 * 1024 ** 3 },
      availability: { status: 'available' },
      recent_project_directories: [],
    }],
    bundles: [
      { id: 'acme-api', primary_repository: 'api', repositories: [{ id: 'api', github: 'acme/api', destination: '.' }] },
      { id: 'billing-web', primary_repository: 'web', repositories: [{ id: 'web', github: 'acme/billing-web', destination: '.' }] },
    ],
    review_config: { trigger: 'off' },
    capacity: [{
      id: 'local-containers', label: 'Local containers', target_ids: ['local-containers'],
      cpu_percent: 32, memory_used_bytes: 10 * 1024 ** 3, memory_total_bytes: 32 * 1024 ** 3,
      logical_cores: 8, sampled_at_epoch_seconds: fixedNow / 1000,
      refreshing: false, stale: false, has_error: false,
    }],
    sessions,
    decision_cards: sessions === inboxRows ? [{ ...decisionCards[0], created_at_ms: fixedNow - 180000, evidence: [], context_qa: [], options: decisionCards[0].options.slice(0, 2) }] : [],
    cursor: { incarnation: 'docs-synthetic', sequence: 1 },
    interned: {},
  };
}

const transcript = {
  latest_seq: 4,
  presentation_key: 'docs-conversation-v1',
  window_start_seq: 1,
  reset: true,
  entries: [
    { id: 1, updated_seq: 1, role: 'user', label: 'You', recorded_at_ms: fixedNow - 7 * 60_000, lines: ['Add request tracing to the public API and cover the response headers.'], glyph: '›', tone: 'user' },
    { id: 2, updated_seq: 2, role: 'agent', label: 'Assistant', recorded_at_ms: fixedNow - 6 * 60_000, lines: ['I’ll add a small request identifier and verify it stays consistent across the handler and response.'], glyph: '✦', tone: 'agent' },
    { id: 3, updated_seq: 3, role: 'tool', label: 'Run focused tests', stable_id: 'tool-tracing-tests', recorded_at_ms: fixedNow - 5 * 60_000, tool_ended_at_ms: fixedNow - 4 * 60_000, lines: ['cargo test -p api request_id'], glyph: '⌘', tone: 'tool', tool_status: 'done', diffstats: [{ path: 'src/request_id.rs', insertions: 18, deletions: 2 }] },
    { id: 4, updated_seq: 4, role: 'agent', label: 'Assistant', recorded_at_ms: fixedNow - 4 * 60_000, lines: ['The change is in place. One compatibility choice is ready for you below.'], glyph: '✦', tone: 'agent' },
  ],
};

const toolDetail = {
  status: 'full',
  stable_id: 'tool-tracing-tests',
  entry: {
    start_seq: 3, seq: 3, role: 'Tool', text: '', recorded_at_ms: fixedNow - 5 * 60_000,
    revision: 1, message_id: null, tool_call_id: 'call-test-run', tool_status: 'Completed',
    tool_content: ['2 tests passed; no failures'],
    tool_input: { command: 'cargo test -p api request_id' }, tool_diffstats: [], tool_locations: [], plan: [],
  },
  body: { kind: 'system', text: '' }, call: {}, diffs: [],
  terminal_outputs: [],
};

const launchOptions = {
  revision: 1,
  primary_configured: false,
  profiles: profiles.map(profile => ({ id: profile.id, harness: profile.harness })),
  targets: [{ id: 'local-containers', kind: 'local-docker', requires_project_directory: false, availability: 'ready' }],
  bundles: [
    { id: 'acme-api', primary_repository: 'api', repositories: [{ id: 'api', github: 'acme/api', destination: '.' }] },
    { id: 'billing-web', primary_repository: 'web', repositories: [{ id: 'web', github: 'acme/billing-web', destination: '.' }] },
  ],
  default: { profile_id: 'codex-work', target_id: 'local-containers', bundle_id: 'acme-api' },
};

const projects = {
  projects: [
    { bundle_id: 'acme-api', name: 'acme-api', project: { bundle: { primary_repo: 'api', repositories: [{ id: 'api', github: 'acme/api', destination: '.' }] }, identities: {} } },
    { bundle_id: 'billing-web', name: 'billing-web', project: { bundle: { primary_repo: 'web', repositories: [{ id: 'web', github: 'acme/billing-web', destination: '.' }] }, identities: {} } },
  ],
  locations: [],
  status: { state: 'ready' },
};

function json(body, status = 200) {
  return { status, contentType: 'application/json', body: JSON.stringify(body) };
}

const apiResponses = new Map([
  ['GET /api/v1/snapshot', () => json(snapshot())],
  ['GET /api/v1/conversations/demo-session', () => json(transcript)],
  ['POST /api/v1/conversations/demo-session/read', () => ({ status: 204, body: '' })],
  ['GET /api/v1/sessions/demo-session/client-state', () => json({ draft: 'Please keep the legacy field for one release.', through_event_ordinal: 4 })],
  ['GET /api/v1/sessions/demo-session/items/tool-tracing-tests/detail', () => json(toolDetail)],
  ['GET /api/v1/options', () => json(launchOptions)],
  ['GET /api/v1/projects', () => json(projects)],
  ['GET /api/v1/profiles/providers', () => json({ providers: { 'codex-work': 'OpenAI', 'claude-main': 'Anthropic' } })],
  ['POST /api/v1/preflight/new', () => json({ managed_worktree: { available: false, default_create: false }, remote_repairs: [], dirty_repositories: [], remote_repositories: [], local_changes_excluded: false })],
]);

async function launchChromium() {
  const require = createRequire(import.meta.url);
  const candidates = [];
  if (process.env.PLAYWRIGHT_MODULE) candidates.push(process.env.PLAYWRIGHT_MODULE);
  candidates.push(
    path.join(repoRoot, 'node_modules/playwright'),
    path.join(repoRoot, 'web/node_modules/playwright'),
    path.join(repoRoot, 'docs/node_modules/playwright'),
  );
  const npxRoot = path.join(os.homedir(), '.npm/_npx');
  try {
    const entries = readdirSync(npxRoot).sort((a, b) => b.localeCompare(a));
    for (const entry of entries) candidates.push(path.join(npxRoot, entry, 'node_modules/playwright'));
  } catch { /* no npm npx cache */ }
  const errors = [];
  for (const candidate of candidates) {
    let playwright;
    try {
      playwright = require(require.resolve(candidate));
    } catch {
      continue;
    }
    // Try Playwright's default headless launch (chromium-headless-shell) first,
    // then the full chromium channel if only full Chromium is installed.
    for (const launchOptions of [{ headless: true }, { headless: true, channel: 'chromium' }]) {
      try {
        return await playwright.chromium.launch(launchOptions);
      } catch (error) {
        errors.push(`${candidate} (${launchOptions.channel ?? 'default'}): ${error instanceof Error ? error.message.split('\n')[0] : String(error)}`);
      }
    }
  }
  const detail = errors.length ? `\n${errors.join('\n')}` : '';
  throw new Error(`Could not launch Playwright Chromium. Set PLAYWRIGHT_MODULE or install Playwright and its browser.${detail}`);
}

async function run(command, args, cwd) {
  await new Promise((resolve, reject) => {
    const child = spawn(command, args, { cwd, stdio: 'inherit' });
    child.once('error', reject);
    child.once('exit', code => code === 0 ? resolve() : reject(new Error(`${path.basename(command)} ${args[0]} exited ${code}`)));
  });
}

async function availablePort() {
  return new Promise((resolve, reject) => {
    const server = net.createServer();
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      const address = server.address();
      if (!address || typeof address === 'string') return reject(new Error('Could not reserve a preview port'));
      server.close(error => error ? reject(error) : resolve(address.port));
    });
  });
}

function childExited(child) {
  return !child || child.exitCode !== null || child.signalCode !== null;
}

async function waitForPreview(url, child) {
  for (let attempt = 0; attempt < 100; attempt += 1) {
    if (childExited(child)) {
      throw new Error(`Vite preview exited early (code=${child.exitCode}, signal=${child.signalCode})`);
    }
    try {
      const response = await fetch(url);
      if (response.ok) return;
    } catch { /* the server is still starting */ }
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  throw new Error('Vite preview did not become ready on its loopback address');
}

async function stopPreview(child) {
  if (childExited(child)) return;
  const exited = new Promise(resolve => {
    if (childExited(child)) resolve();
    else child.once('exit', resolve);
  });
  child.kill('SIGTERM');
  let timer;
  try {
    await Promise.race([
      exited,
      new Promise(resolve => {
        timer = setTimeout(resolve, 3000);
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
  if (!childExited(child)) {
    child.kill('SIGKILL');
    await exited;
  }
}

async function main() {
  const tempDir = await mkdtemp(path.join(os.tmpdir(), 'mj-web-mobile-'));
  const distDir = path.join(tempDir, 'dist');
  let preview;
  let browser;
  const apiFailures = [];
  const consoleErrors = [];
  try {
    browser = await launchChromium();
    await run(process.execPath, [viteBin, 'build', '--outDir', distDir, '--emptyOutDir'], webDir);
    const port = await availablePort();
    preview = spawn(process.execPath, [viteBin, 'preview', '--outDir', distDir, '--host', '127.0.0.1', '--port', String(port), '--strictPort'], {
      cwd: webDir,
      stdio: 'ignore',
    });
    const baseUrl = `http://127.0.0.1:${port}`;
    await waitForPreview(baseUrl, preview);
    const context = await browser.newContext({
      viewport: { width: 390, height: 844 },
      deviceScaleFactor: 2,
      isMobile: true,
      hasTouch: true,
      locale: 'en-US',
      timezoneId: 'UTC',
      colorScheme: 'dark',
      reducedMotion: 'reduce',
      serviceWorkers: 'block',
    });
    await context.addInitScript(() => {
      class StaticEventSource {
        static CONNECTING = 0;
        static OPEN = 1;
        static CLOSED = 2;
        CONNECTING = 0;
        OPEN = 1;
        CLOSED = 2;
        readyState = this.CONNECTING;
        url;
        withCredentials = true;
        listeners = new Map();
        constructor(url) {
          this.url = String(url);
          window.__mjEventSourceUrls ??= [];
          window.__mjEventSourceUrls.push(this.url);
          setTimeout(() => {
            if (this.readyState !== this.CLOSED) {
              this.readyState = this.OPEN;
              this.dispatch('open', {});
            }
          }, 0);
        }
        addEventListener(type, listener) {
          this.listeners.set(type, [...(this.listeners.get(type) ?? []), listener]);
        }
        removeEventListener(type, listener) {
          this.listeners.set(type, (this.listeners.get(type) ?? []).filter(item => item !== listener));
        }
        dispatch(type, event) {
          for (const listener of this.listeners.get(type) ?? []) listener(event);
        }
        close() { this.readyState = this.CLOSED; }
      }
      window.EventSource = StaticEventSource;
      try {
        Object.defineProperty(window.Notification, 'permission', { configurable: true, get: () => 'default' });
      } catch { /* Some browser builds expose the permission as non-configurable. */ }
    });

    const imageSpecs = [
      // The implicit empty hash redirects to Inbox while attention exists;
      // pin the dashboard's workspace to keep this screenshot on Sessions.
      { name: 'web-mobile-sessions.png', route: '#workspace/w1', heading: 'Product engineering' },
      { name: 'web-mobile-conversation.png', route: '#conversation/demo-session', heading: 'Add request tracing' },
      { name: 'web-mobile-notifications.png', route: '#priority', heading: 'Priority' },
      { name: 'web-mobile-new-session.png', route: '#workspace/w1/new', heading: 'New session' },
    ];
    const stagingDir = path.join(tempDir, 'staged');
    await mkdir(stagingDir, { recursive: true });
    for (const spec of imageSpecs) {
      const page = await context.newPage();
      if (spec.name === 'web-mobile-notifications.png') await page.setViewportSize({ width: 390, height: 1200 });
      page.on('console', message => {
        if (message.type() === 'error') consoleErrors.push(`${spec.name}: ${message.text()}`);
      });
      page.on('pageerror', error => consoleErrors.push(`${spec.name}: ${error.message}`));
      page.on('request', request => {
        const url = new URL(request.url());
        if (url.origin !== baseUrl && !['data:', 'blob:'].includes(url.protocol)) {
          apiFailures.push(`${spec.name}: blocked non-loopback request ${request.url()}`);
        }
      });
      page.on('response', response => {
        const url = new URL(response.url());
        if (url.origin === baseUrl && response.status() >= 400) {
          apiFailures.push(`${spec.name}: ${response.status()} ${response.request().method()} ${url.pathname}`);
        }
      });
      await page.route('**/*', async route => {
        const request = route.request();
        const url = new URL(request.url());
        if (url.origin !== baseUrl) {
          await route.abort('blockedbyclient');
          return;
        }
        if (url.pathname.startsWith('/api/')) {
          const method = request.method();
          const responseKey = `${method} ${url.pathname}`;
          const handler = responseKey === 'GET /api/v1/snapshot'
            ? () => json(snapshot(spec.name === 'web-mobile-notifications.png' ? inboxRows : rows))
            : apiResponses.get(responseKey);
          if (!handler) {
            apiFailures.push(`${spec.name}: unexpected ${method} ${url.pathname}`);
            await route.fulfill(json({ error: `Unexpected synthetic API request: ${method} ${url.pathname}` }, 404));
            return;
          }
          await route.fulfill(handler());
          return;
        }
        if (url.pathname.startsWith('/auth/')) {
          apiFailures.push(`${spec.name}: unexpected ${request.method()} ${url.pathname}`);
          await route.fulfill(json({ error: 'Authentication is not used by synthetic captures.' }, 404));
          return;
        }
        await route.continue();
      });
      await page.goto(`${baseUrl}/${spec.route}`, { waitUntil: 'networkidle' });
      await page.getByRole('heading', { name: spec.heading, exact: true }).first().waitFor({ state: 'visible' });
      if (spec.name === 'web-mobile-conversation.png') {
        await page.getByRole('button', { name: /Run focused tests, expand/ }).click();
        await page.getByText('2 tests passed; no failures', { exact: true }).waitFor({ state: 'visible' });
        await page.getByLabel('Message').waitFor({ state: 'visible' });
      }
      if (spec.name === 'web-mobile-notifications.png') {
        await page.getByLabel('Push notifications').waitFor({ state: 'visible' });
      }
      if (spec.name === 'web-mobile-new-session.png') {
        await page.getByRole('heading', { name: 'New session', exact: true }).first().waitFor({ state: 'visible' });
        await page.getByRole('listbox', { name: 'Project bundles' }).waitFor({ state: 'visible' });
      }
      await page.evaluate(async () => { await document.fonts.ready; await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))); });
      const layout = await page.evaluate(() => ({
        width: window.innerWidth,
        height: window.innerHeight,
        documentWidth: document.documentElement.scrollWidth,
        heading: document.querySelector('main h1, main h2')?.textContent?.trim() ?? '',
      }));
      if (layout.width !== 390 || layout.height !== (spec.name === 'web-mobile-notifications.png' ? 1200 : 844) || layout.documentWidth > layout.width + 1) {
        throw new Error(`${spec.name}: unexpected or horizontally overflowing layout ${JSON.stringify(layout)}`);
      }
      await page.screenshot({ path: path.join(stagingDir, spec.name), type: 'png' });
      await page.close();
      console.log(`Captured ${spec.name} (${layout.width}x${layout.height} CSS px, DPR 2)`);
    }
    await context.close();
    if (apiFailures.length || consoleErrors.length) {
      throw new Error([
        ...apiFailures.map(message => `API/network: ${message}`),
        ...consoleErrors.map(message => `Console: ${message}`),
      ].join('\n'));
    }
    await mkdir(screenshotsDir, { recursive: true });
    for (const spec of imageSpecs) {
      const stagedPath = path.join(stagingDir, spec.name);
      const targetPath = path.join(screenshotsDir, spec.name);
      const tempTargetPath = path.join(screenshotsDir, `.${spec.name}.${process.pid}.tmp`);
      try {
        await copyFile(stagedPath, tempTargetPath);
        await rename(tempTargetPath, targetPath);
      } catch (error) {
        await rm(tempTargetPath, { force: true }).catch(() => {});
        throw error;
      }
    }
    console.log('Capture checks passed: no console errors, unexpected API requests, API 4xx/5xx, or non-loopback requests.');
  } finally {
    await browser?.close().catch(() => {});
    await stopPreview(preview);
    await rm(tempDir, { recursive: true, force: true });
  }
}

main().catch(error => {
  console.error(error instanceof Error ? error.stack : error);
  process.exitCode = 1;
});
