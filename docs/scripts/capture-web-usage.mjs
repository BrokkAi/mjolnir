#!/usr/bin/env node

/**
 * Build the real Web UI into a temporary directory and capture a synthetic,
 * desktop-sized screenshot of the Usage Dashboard (`#usage`). No daemon or
 * user data is used: every API response below is a fixture.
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
const HOUR = 3600000;
const DAY = 86400;
const hourStart = Math.floor(fixedNow / HOUR) * HOUR;
const sinceMs = hourStart - 23 * HOUR;
// Quota projections are simulated against the wall clock in usageMath, so the
// weekly reset offsets are anchored to the capture time, not the fixture day.
const nowSeconds = Math.floor(Date.now() / 1000);

const tick = usd => Math.round(usd * 1e10);
const counter = (tokens, turns) => ({ tokens, reported_turns: turns });

function model(name, costUsd, turns, totals, extra = {}) {
  return {
    model: name,
    cost_usd_ticks: { Ok: tick(costUsd) },
    totals: Object.fromEntries(Object.entries(totals).map(([key, tokens]) => [key, counter(tokens, turns)])),
    ...extra,
  };
}

const coverage = (recorded, full, extra = {}) => ({
  recorded_turns: recorded,
  full_turn_reports: full,
  last_request_reports: full,
  unspecified_reports: 0,
  missing_reports: recorded - full,
  ...extra,
});

/* -------------------------------------------------------------------------- */
/* Usage report fixture: a multi-subscription power user                      */
/* -------------------------------------------------------------------------- */

const hourCostsUsd = [
  6.20, 8.10, 9.40, 7.30, 5.10, 2.40, 1.20, 0.60, 0.20, 0.00, 0.00, 0.00,
  0.10, 0.00, 0.00, 0.30, 1.10, 2.80, 5.40, 8.90, 12.40, 14.80, 11.60, 3.60,
];

const usageReport = {
  since_ms: sinceMs,
  until_ms: fixedNow,
  hours: hourCostsUsd.map((cost, index) => ({
    start_ms: sinceMs + index * HOUR,
    known_cost_usd_ticks: tick(cost),
    // The still-open current hour has cost the providers have not reported yet.
    has_unknown_cost: index === hourCostsUsd.length - 1,
  })),
  profiles: ['codex-main', 'codex-alt', 'claude-main', 'claude-team', 'agy-personal'],
  sessions: [
    {
      session_id: 'demo-acme-api',
      title: 'Add request tracing to public API',
      profile: 'codex-main',
      suspended: false,
      subagent_count: 3,
      coverage: coverage(18, 18),
      cost_usd_ticks: { Ok: tick(38.20) },
      models: [
        model('gpt-5-codex', 31.40, 18, {
          total_tokens: 5214000, input_tokens: 4602000, output_tokens: 612000,
          cached_read_tokens: 3980000, cached_write_tokens: 214000, thought_tokens: 402000,
        }),
        model('gpt-5-codex-mini', 6.80, 18, {
          total_tokens: 1874000, input_tokens: 1590000, output_tokens: 284000,
          cached_read_tokens: 1204000, cached_write_tokens: 96000,
        }),
      ],
    },
    {
      session_id: 'demo-checkout-worker',
      title: 'Retry dead-letter webhooks',
      profile: 'codex-alt',
      suspended: false,
      subagent_count: 1,
      coverage: coverage(10, 9, { unfinished_turns: 1 }),
      cost_usd_ticks: { Ok: tick(14.60) },
      models: [
        model('gpt-5-codex-mini', 14.60, 9, {
          total_tokens: 2346000, input_tokens: 2012000, output_tokens: 334000,
          cached_read_tokens: 1588000,
        }, { unreported_turns: 1 }),
      ],
    },
    {
      session_id: 'demo-billing-web',
      title: 'Refresh invoice totals',
      profile: 'claude-main',
      suspended: false,
      subagent_count: 2,
      coverage: coverage(12, 12),
      cost_usd_ticks: { Ok: tick(27.40) },
      models: [
        model('claude-opus-4-5', 24.90, 12, {
          total_tokens: 2140000, input_tokens: 68000, output_tokens: 402000,
          cached_read_tokens: 1640000, cached_write_tokens: 118000,
        }),
        model('claude-sonnet-4-5', 2.50, 12, {
          total_tokens: 390000, input_tokens: 24000, output_tokens: 96000,
          cached_read_tokens: 268000,
        }),
      ],
    },
    {
      session_id: 'demo-docs-portal',
      title: 'Document webhook retries',
      profile: 'claude-team',
      suspended: false,
      subagent_count: 0,
      coverage: coverage(7, 7),
      cost_usd_ticks: { Ok: tick(9.10) },
      models: [
        model('claude-sonnet-4-5', 9.10, 7, {
          total_tokens: 1120000, input_tokens: 38000, output_tokens: 214000,
          cached_read_tokens: 862000, cached_write_tokens: 34000,
        }),
      ],
    },
    {
      session_id: 'demo-search-indexer',
      title: 'Rebuild ranking pipeline',
      profile: 'agy-personal',
      suspended: false,
      subagent_count: 0,
      coverage: coverage(5, 5),
      cost_usd_ticks: { Ok: tick(12.20) },
      models: [
        model('gemini-3-pro', 12.20, 5, {
          total_tokens: 3420000, input_tokens: 2980000, output_tokens: 440000,
          cached_read_tokens: 1120000, thought_tokens: 388000,
        }),
      ],
    },
  ],
  profile_usage: [
    { profile: 'codex-main', coverage: coverage(27, 27), cost_usd_ticks: { Ok: tick(38.20) } },
    { profile: 'codex-alt', coverage: coverage(10, 9, { unfinished_turns: 1 }), cost_usd_ticks: { Ok: tick(14.60) } },
    { profile: 'claude-main', coverage: coverage(12, 12), cost_usd_ticks: { Ok: tick(27.40) } },
    { profile: 'claude-team', coverage: coverage(7, 7), cost_usd_ticks: { Ok: tick(9.10) } },
    { profile: 'agy-personal', coverage: coverage(5, 5), cost_usd_ticks: { Ok: tick(12.20) } },
  ],
  profile_role_usage: [
    { profile: 'codex-main', role: 'primary', cost_usd_ticks: { Ok: tick(26.40) }, models: [model('gpt-5-codex', 26.40, 14, { total_tokens: 3842000 })] },
    { profile: 'codex-alt', role: 'primary', cost_usd_ticks: { Ok: tick(8.20) }, models: [model('gpt-5-codex', 8.20, 6, { total_tokens: 1024000 })] },
    { profile: 'codex-main', role: 'straightforward', cost_usd_ticks: { Ok: tick(6.10) }, models: [model('gpt-5-codex-mini', 6.10, 9, { total_tokens: 1218000 })] },
    { profile: 'codex-alt', role: 'straightforward', cost_usd_ticks: { Ok: tick(4.10) }, models: [model('gpt-5-codex-mini', 4.10, 6, { total_tokens: 812000 })] },
    { profile: 'codex-main', role: 'subtle', cost_usd_ticks: { Ok: tick(3.80) }, models: [model('gpt-5-codex-mini', 3.80, 5, { total_tokens: 764000 })] },
    { profile: 'codex-alt', role: 'subtle', cost_usd_ticks: { Ok: tick(1.60) }, models: [model('gpt-5-codex-mini', 1.60, 3, { total_tokens: 402000 })] },
    { profile: 'codex-main', role: 'reviewer', cost_usd_ticks: { Ok: tick(1.90) }, models: [model('gpt-5-codex', 1.90, 4, { total_tokens: 428000 })] },
    { profile: 'codex-alt', role: 'reviewer', cost_usd_ticks: { Ok: tick(0.70) }, models: [model('gpt-5-codex', 0.70, 2, { total_tokens: 186000 })] },
    { profile: 'claude-main', role: 'primary', cost_usd_ticks: { Ok: tick(21.30) }, models: [model('claude-opus-4-5', 21.30, 9, { total_tokens: 1680000 })] },
    { profile: 'claude-team', role: 'primary', cost_usd_ticks: { Ok: tick(7.60) }, models: [model('claude-sonnet-4-5', 7.60, 6, { total_tokens: 912000 })] },
    { profile: 'claude-main', role: 'reviewer', cost_usd_ticks: { Ok: tick(6.10) }, models: [model('claude-opus-4-5', 6.10, 3, { total_tokens: 362000 })] },
    { profile: 'claude-team', role: 'reviewer', cost_usd_ticks: { Ok: tick(1.50) }, models: [model('claude-sonnet-4-5', 1.50, 2, { total_tokens: 148000 })] },
    { profile: 'agy-personal', role: 'primary', cost_usd_ticks: { Ok: tick(12.20) }, models: [model('gemini-3-pro', 12.20, 5, { total_tokens: 3420000 })] },
  ],
  role_changes: [
    {
      id: 1,
      changed_at_ms: hourStart - 3 * HOUR + 30 * 60_000,
      summary: 'Straightforward: claude-sonnet-4-5 → gpt-5-codex-mini',
    },
  ],
  // consumed_basis_points are the share of the weekly window burned during the
  // covered 24h: pace = bp / 10000 * 604800 / 86400 * 100 = bp * 0.07.
  quota_usage: [
    { profile: 'codex-main', consumed_basis_points: 1700, covered_seconds: DAY, monthly_price_usd: 200, partial: false },
    { profile: 'codex-alt', consumed_basis_points: 1500, covered_seconds: DAY, monthly_price_usd: 200, partial: true },
    { profile: 'claude-main', consumed_basis_points: 1300, covered_seconds: DAY, monthly_price_usd: 100, partial: false },
    { profile: 'claude-team', consumed_basis_points: 928, covered_seconds: DAY, monthly_price_usd: 100, partial: false },
    { profile: 'agy-personal', consumed_basis_points: 629, covered_seconds: DAY, monthly_price_usd: 250, partial: false },
  ],
  quota_projections: [
    { profile_id: 'codex-main', window_label: 'Weekly', is_weekly_window: true, remaining_percent: 34, resets_at_epoch_seconds: nowSeconds + 2.2 * DAY, observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null },
    { profile_id: 'codex-alt', window_label: 'Weekly', is_weekly_window: true, remaining_percent: 46, resets_at_epoch_seconds: nowSeconds + 3.6 * DAY, observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null },
    { profile_id: 'claude-main', window_label: 'Weekly', is_weekly_window: true, remaining_percent: 55, resets_at_epoch_seconds: nowSeconds + 1.4 * DAY, observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null },
    { profile_id: 'claude-team', window_label: 'Weekly', is_weekly_window: true, remaining_percent: 68, resets_at_epoch_seconds: nowSeconds + 4.1 * DAY, observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null },
    { profile_id: 'agy-personal', window_label: 'Weekly', is_weekly_window: true, remaining_percent: 79, resets_at_epoch_seconds: nowSeconds + 5.3 * DAY, observed_pct_per_hour: null, sustainable_pct_per_hour: null, pace_ratio: null, projected_exhaustion_epoch_seconds: null },
  ],
  cost_usd_ticks: { Ok: tick(101.50) },
};

/* -------------------------------------------------------------------------- */
/* Shell snapshot fixture (sidebar, profile filter, provider names)           */
/* -------------------------------------------------------------------------- */

const profiles = [
  { id: 'codex-main', harness: 'codex', percent_used: 62 },
  { id: 'codex-alt', harness: 'codex', percent_used: 48 },
  { id: 'claude-main', harness: 'claude', percent_used: 41 },
  { id: 'claude-team', harness: 'claude', percent_used: 30 },
  { id: 'agy-personal', harness: 'antigravity', percent_used: 18 },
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
    profile_id: 'codex-main',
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
    policy_config_keys: [],
  };
  return { ...base, title, ...overrides };
}

const workingVerdict = {
  ...session('unused', 'unused').verdict,
  idle: false,
  working: true,
  active_work: true,
  unfinished: true,
  interrupt: true,
  stop: 'active',
};

const snapshotSessions = [
  session('demo-acme-api', 'Add request tracing to public API', {
    profile_id: 'codex-main',
    bundle_id: 'acme-api',
    attention: 'working',
    activity: 'Running focused tests',
    chat_phase: 'running',
    is_idle: false,
    activity_details: { kind: 'step', description: 'Running focused tests' },
    verdict: workingVerdict,
  }),
  session('demo-checkout-worker', 'Retry dead-letter webhooks', {
    profile_id: 'codex-alt',
    bundle_id: 'checkout-worker',
    attention: 'working',
    activity: 'Replaying failed deliveries',
    chat_phase: 'running',
    is_idle: false,
    activity_details: { kind: 'step', description: 'Replaying failed deliveries' },
    verdict: workingVerdict,
    last_activity_at_ms: fixedNow - 45_000,
  }),
  session('demo-billing-web', 'Refresh invoice totals', {
    profile_id: 'claude-main',
    harness_kind: 'claude',
    bundle_id: 'billing-web',
    attention: 'idle',
    activity: 'Invoice totals and focused tests are done.',
    updated_at: '2026-11-25T11:41:00.000Z',
    last_activity_at_ms: fixedNow - 19 * 60_000,
  }),
  session('demo-docs-portal', 'Document webhook retries', {
    profile_id: 'claude-team',
    harness_kind: 'claude',
    bundle_id: 'docs-portal',
    updated_at: '2026-11-25T10:52:00.000Z',
    last_activity_at_ms: fixedNow - 68 * 60_000,
  }),
  session('demo-search-indexer', 'Rebuild ranking pipeline', {
    profile_id: 'agy-personal',
    harness_kind: 'antigravity',
    bundle_id: 'search-indexer',
    updated_at: '2026-11-25T09:20:00.000Z',
    last_activity_at_ms: fixedNow - 160 * 60_000,
  }),
];

const bundles = [
  { id: 'acme-api', primary_repository: 'api', repositories: [{ id: 'api', github: 'acme/api', destination: '.' }] },
  { id: 'billing-web', primary_repository: 'web', repositories: [{ id: 'web', github: 'acme/billing-web', destination: '.' }] },
  { id: 'checkout-worker', primary_repository: 'worker', repositories: [{ id: 'worker', github: 'acme/checkout-worker', destination: '.' }] },
  { id: 'docs-portal', primary_repository: 'docs', repositories: [{ id: 'docs', github: 'acme/docs-portal', destination: '.' }] },
  { id: 'search-indexer', primary_repository: 'indexer', repositories: [{ id: 'indexer', github: 'acme/search-indexer', destination: '.' }] },
];

function snapshot() {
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
    server_version: '2.78.0',
    workspaces: [
      { id: 'w1', name: 'Product engineering', last_opened_at: '2026-11-25T10:00:00.000Z' },
      { id: 'w2', name: 'Design systems', last_opened_at: '2026-11-24T15:00:00.000Z' },
    ],
    profiles: profiles.map(profile => ({
      id: profile.id,
      availability: { status: 'available' },
      capabilities_key: `${profile.id}-demo-capabilities`,
      harness_kind: profile.harness,
      quota: {
        summary: 'Available',
        windows: [{ label: 'Session', percent_used: profile.percent_used, reset_countdown_style: 'five_hour', projects_exhaustion_before_reset: false }],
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
    bundles,
    review_config: { trigger: 'off' },
    capacity: [{
      id: 'local-containers', label: 'Local containers', target_ids: ['local-containers'],
      cpu_percent: 32, memory_used_bytes: 10 * 1024 ** 3, memory_total_bytes: 32 * 1024 ** 3,
      logical_cores: 8, sampled_at_epoch_seconds: fixedNow / 1000,
      refreshing: false, stale: false, has_error: false,
    }],
    sessions: snapshotSessions,
    cursor: { incarnation: 'docs-synthetic', sequence: 1 },
    interned: {},
  };
}

function json(body, status = 200) {
  return { status, contentType: 'application/json', body: JSON.stringify(body) };
}

const apiResponses = new Map([
  ['GET /api/v1/snapshot', () => json(snapshot())],
  ['GET /api/v1/usage/report', () => json(usageReport)],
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
  const tempDir = await mkdtemp(path.join(os.tmpdir(), 'mj-web-usage-'));
  const distDir = path.join(tempDir, 'dist');
  let preview;
  let browser;
  const apiFailures = [];
  const consoleErrors = [];
  const imageName = 'web-usage-dashboard.png';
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
      viewport: { width: 1200, height: 820 },
      deviceScaleFactor: 2,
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

    const stagingDir = path.join(tempDir, 'staged');
    await mkdir(stagingDir, { recursive: true });
    const page = await context.newPage();
    page.on('console', message => {
      if (message.type() === 'error') consoleErrors.push(`${imageName}: ${message.text()}`);
    });
    page.on('pageerror', error => consoleErrors.push(`${imageName}: ${error.message}`));
    page.on('request', request => {
      const url = new URL(request.url());
      if (url.origin !== baseUrl && !['data:', 'blob:'].includes(url.protocol)) {
        apiFailures.push(`${imageName}: blocked non-loopback request ${request.url()}`);
      }
    });
    page.on('response', response => {
      const url = new URL(response.url());
      if (url.origin === baseUrl && response.status() >= 400) {
        apiFailures.push(`${imageName}: ${response.status()} ${response.request().method()} ${url.pathname}`);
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
        const handler = apiResponses.get(`${method} ${url.pathname}`);
        if (!handler) {
          apiFailures.push(`${imageName}: unexpected ${method} ${url.pathname}`);
          await route.fulfill(json({ error: `Unexpected synthetic API request: ${method} ${url.pathname}` }, 404));
          return;
        }
        await route.fulfill(handler());
        return;
      }
      if (url.pathname.startsWith('/auth/')) {
        apiFailures.push(`${imageName}: unexpected ${request.method()} ${url.pathname}`);
        await route.fulfill(json({ error: 'Authentication is not used by synthetic captures.' }, 404));
        return;
      }
      await route.continue();
    });
    await page.goto(`${baseUrl}/#usage`, { waitUntil: 'networkidle' });
    await page.getByRole('heading', { name: 'Usage Dashboard', exact: true }).waitFor({ state: 'visible' });
    await page.getByText(/Total \$101\.50\+ · Last 24h · estimated API USD/).waitFor({ state: 'visible' });

    // Expand the top provider so the primary vs sub-agent role rows show.
    await page.getByRole('button', { name: /▸ OpenAI ×2/ }).click();
    for (const role of ['Primary agents', 'Straightforward', 'Subtle subagents', 'Reviewers']) {
      await page.getByText(role, { exact: true }).first().waitFor({ state: 'visible' });
    }
    // Expand the largest session so its per-model rows show.
    await page.getByRole('button', { name: 'Expand Add request tracing to public API' }).click();
    await page.getByText('├─ gpt-5-codex', { exact: true }).waitFor({ state: 'visible' });

    await page.evaluate(async () => {
      for (const main of document.querySelectorAll('main')) main.scrollTop = 0;
      window.scrollTo(0, 0);
      await document.fonts.ready;
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    });
    const layout = await page.evaluate(() => {
      const mains = [...document.querySelectorAll('main')];
      const scroller = mains[mains.length - 1] ?? document.documentElement;
      const topOffset = Math.ceil(scroller.getBoundingClientRect().top);
      const horizontalBleed = [...document.querySelectorAll('.overflow-x-auto, main')]
        .filter(element => element.scrollWidth > element.clientWidth + 1)
        .map(element => `${element.tagName.toLowerCase()}.${String(element.className).split(' ')[0]} ${element.scrollWidth}>${element.clientWidth}`);
      return {
        width: window.innerWidth,
        height: window.innerHeight,
        documentWidth: document.documentElement.scrollWidth,
        contentHeight: topOffset + scroller.scrollHeight,
        heading: document.querySelector('main h1')?.textContent?.trim() ?? '',
        horizontalBleed,
      };
    });
    if (layout.width !== 1200 || layout.height !== 820 || layout.documentWidth > layout.width + 1 || layout.horizontalBleed.length) {
      throw new Error(`${imageName}: unexpected or horizontally overflowing layout ${JSON.stringify(layout)}`);
    }
    // The dashboard is taller than one desktop viewport; grow the viewport so
    // the single screenshot holds the heading, 24h timeline, pace table, and sessions cleanly.
    const captureHeight = Math.max(820, Math.ceil(layout.contentHeight));
    if (captureHeight > 2200) {
      throw new Error(`${imageName}: content is unexpectedly tall (${captureHeight}px)`);
    }
    await page.setViewportSize({ width: 1200, height: captureHeight });
    const afterResize = await page.evaluate(async () => {
      for (const main of document.querySelectorAll('main')) main.scrollTop = 0;
      window.scrollTo(0, 0);
      await document.fonts.ready;
      await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      const mains = [...document.querySelectorAll('main')];
      const scroller = mains[mains.length - 1] ?? document.documentElement;
      const headingRect = document.querySelector('main h1')?.getBoundingClientRect();
      return {
        scrollTop: scroller.scrollTop,
        scrollHeight: scroller.scrollHeight,
        clientHeight: scroller.clientHeight,
        headingTop: headingRect ? Math.round(headingRect.top) : -1,
      };
    });
    if (afterResize.scrollTop !== 0 || afterResize.scrollHeight > afterResize.clientHeight + 2 || afterResize.headingTop < 0) {
      throw new Error(`${imageName}: usage view is still scrolled or clipped ${JSON.stringify(afterResize)}`);
    }
    await page.screenshot({ path: path.join(stagingDir, imageName), type: 'png' });
    await page.close();
    console.log(`Captured ${imageName} (1200x${captureHeight} CSS px, DPR 2)`);
    await context.close();
    if (apiFailures.length || consoleErrors.length) {
      throw new Error([
        ...apiFailures.map(message => `API/network: ${message}`),
        ...consoleErrors.map(message => `Console: ${message}`),
      ].join('\n'));
    }
    await mkdir(screenshotsDir, { recursive: true });
    const stagedPath = path.join(stagingDir, imageName);
    const targetPath = path.join(screenshotsDir, imageName);
    const tempTargetPath = path.join(screenshotsDir, `.${imageName}.${process.pid}.tmp`);
    try {
      await copyFile(stagedPath, tempTargetPath);
      await rename(tempTargetPath, targetPath);
    } catch (error) {
      await rm(tempTargetPath, { force: true }).catch(() => {});
      throw error;
    }
    console.log('Capture checks passed: no console errors, unexpected API requests, API 4xx/5xx, non-loopback requests, or horizontal overflow.');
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
