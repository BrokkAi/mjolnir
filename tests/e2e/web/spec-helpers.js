// Shared flows for the deterministic specs: common API routes, signing in,
// and opening a conversation against the mock dist server.

const { test } = require('@playwright/test');
const { createDistServer, attachStrictGuards, installCspCollector } = require('./dist-server');
const { viewerDetailResponse } = require('./lab-env');

const PHONE = { width: 390, height: 844 };
const DESKTOP = { width: 1280, height: 800 };

/**
 * The routes nearly every spec needs. `transcripts` maps a session id to a
 * BrowserTranscript (or a function producing one from the query). Every call
 * to `GET /api/v1/conversations/{id}` is recorded in `server.log`, so the
 * cellular specs count requests there.
 */
function installCommonRoutes(server, { transcripts = {}, extra } = {}) {
  server.handle('GET', /^\/api\/v1\/sessions\/[^/]+\/row$/, ({ url }) => {
    const detail = viewerDetailResponse(server.snapshot || {}, decodeURIComponent(url.pathname.split('/')[4]));
    return detail ? { json: detail } : { status: 404, json: { error: 'session not found' } };
  });
  server.handle('GET', '/api/v1/viewer/sessions', ({ url }) => {
    const q = url.searchParams;
    const scope = q.get('scope');
    const parent = (server.snapshot?.sessions || []).find(row => row.id === q.get('parent_id'));
    const kind = q.get('child_kind');
    const limit = q.has('limit') ? Number(q.get('limit')) : 50;
    const invalid = [...q.keys()].some(key => !['scope', 'workspace_id', 'parent_id', 'child_kind', 'q', 'limit', 'cursor'].includes(key) || q.getAll(key).length !== 1)
      || !['suspended', 'stopped', 'search', 'children'].includes(scope)
      || (kind && !['subagent', 'reviewer'].includes(kind))
      || (scope === 'children' ? !q.get('parent_id') || q.get('workspace_id') || q.get('q') : q.get('parent_id') || kind)
      || (scope === 'search' && !q.get('q')?.trim()) || !Number.isInteger(limit) || limit <= 0;
    if (invalid) return { status: 400, json: { error: 'invalid viewer sessions query' } };
    if (scope === 'children' && !parent) return { status: 404, json: { error: 'session not found' } };
    const rows = server.snapshot?.sessions || [];
    const suspended = row => !row.subagent_parent_id && (row.lifecycle === 'suspended' || (row.capabilities || server.snapshot?.interned?.[row.capabilities_ref])?.resume);
    const stopped = row => ['suspended', 'lost', 'destroyed_with_data_loss'].includes(row.state) || (row.subagent_parent_id && row.state === 'parked');
    const excluded = row => stopped(row) && !row.transitioning && !row.operation && !row.move_recovery && !row.notification_card;
    const needle = (scope === 'search' ? (q.get('q') || '').trim() : q.get('q') || '').toLowerCase();
    const matches = row => [row.title, row.id, row.project_label, row.display_location, row.target_id,
      ...(scope === 'search' ? [] : [row.lifecycle, row.state, row.activity, row.question_message, row.launch_error, row.storage_problem, ...(row.preview || [])])]
      .some(value => typeof value === 'string' && value.toLowerCase().includes(needle));
    let selected = rows.filter(row => {
      if (scope === 'children') return (parent.subagent_session_ids || []).includes(row.id) && excluded(row) &&
        (!kind || ((parent.reviewer_session_ids || []).includes(row.id) === (kind === 'reviewer')));
      if (q.get('workspace_id') && row.workspace_id !== q.get('workspace_id')) return false;
      if (scope === 'search') return excluded(row) && matches(row);
      return (scope === 'suspended' ? suspended(row) : (!row.subagent_parent_id && (suspended(row) || stopped(row))) || (needle && row.subagent_parent_id && excluded(row))) && (!needle || matches(row));
    });
    const ranks = { needs_input: 0, important: 1, failed: 2, unreachable: 2, unread: 3, working: 4, idle: 5, inactive: 6 };
    const key = row => scope === 'suspended' || scope === 'stopped'
      ? { scope, updated_at_ms: Date.parse(row.updated_at) || 0, id: row.id }
      : { scope, rank: ranks[row.attention] ?? 7, stamp: row.last_message_at_ms ?? row.last_activity_at_ms ?? (Date.parse(row.updated_at) || 0), title: row.title || '', id: row.id };
    const cmp = (a, b) => scope === 'suspended' || scope === 'stopped'
      ? b.updated_at_ms - a.updated_at_ms || a.id.localeCompare(b.id)
      : a.rank - b.rank || b.stamp - a.stamp || a.title.localeCompare(b.title) || a.id.localeCompare(b.id);
    selected.sort((a, b) => cmp(key(a), key(b)));
    const total = selected.length;
    if (q.has('cursor')) {
      try {
        const cursor = JSON.parse(Buffer.from(q.get('cursor'), 'base64url').toString());
        if (cursor.scope !== scope || !cursor.id) throw new Error('invalid cursor');
        selected = selected.filter(row => cmp(key(row), cursor) > 0);
      } catch { return { status: 400, json: { error: 'invalid pagination' } }; }
    }
    const page = selected.slice(0, Math.min(limit, 200));
    const hasMore = selected.length > page.length;
    const emitted = [...page];
    if (scope === 'stopped' && needle) for (const row of page) {
      let id = row.subagent_parent_id;
      const visited = new Set([row.id]);
      while (id && !visited.has(id)) {
        visited.add(id);
        const ancestor = rows.find(item => item.id === id && excluded(item));
        if (!ancestor) break;
        if (!emitted.some(item => item.id === id)) emitted.push(ancestor);
        id = ancestor.subagent_parent_id;
      }
    }
    return { json: { sessions: emitted, interned: server.snapshot?.interned || {}, total, has_more: hasMore,
      ...(hasMore ? { next_cursor: Buffer.from(JSON.stringify(key(page[page.length - 1]))).toString('base64url') } : {}) } };
  });
  server.handle('GET', /^\/api\/v1\/conversations\/[^/]+$/, ({ entry, url }) => {
    const id = decodeURIComponent(url.pathname.split('/').pop());
    const source = transcripts[id];
    const value = typeof source === 'function' ? source(entry.query) : source;
    return {
      json: value || {
        latest_seq: 0,
        presentation_key: 'pk-empty',
        window_start_seq: 1,
        reset: true,
        entries: [],
      },
    };
  });
  server.handle('POST', /^\/api\/v1\/conversations\/[^/]+\/read$/, () => ({}));
  server.handle('GET', /^\/api\/v1\/sessions\/[^/]+\/history$/, () => ({
    json: { items: [], before: null, frontier: 0 },
  }));
  server.handle('GET', /^\/api\/v1\/sessions\/[^/]+\/client-state$/, () => ({
    json: { draft: '', through_event_ordinal: 0 },
  }));
  server.handle('PUT', /^\/api\/v1\/sessions\/[^/]+\/draft$/, () => ({}));
  server.handle('POST', '/api/v1/actions', () => ({}));
  server.handle('GET', '/api/v1/profiles/providers', () => ({ json: { providers: { p1: { Other: 'fake' } } } }));
  server.handle('POST', '/api/v1/profiles/select', () => ({ json: 'p1' }));
  server.handle('GET', /^\/api\/v1\/sessions\/[^/]+\/notification-message$/, ({ url }) => ({
    json: {
      session_id: decodeURIComponent(url.pathname.split('/')[4]),
      text: 'The full notification message.',
    },
  }));
  server.handle('GET', '/api/v1/push/key', () => ({ json: { public_key: 'BE2e' } }));
  server.handle('GET', '/api/v1/push/status', () => ({ json: { subscribed: false, error: null } }));
  server.handle('GET', '/api/v1/usage/report', () => ({
    json: { since_ms: 0, until_ms: 1, hours: [], profiles: [], sessions: [], cost_usd_ticks: { Ok: 0 } },
  }));
  if (extra) extra(server);
}

/** One mock server per test file worker; close it with the returned function. */
async function startServer(options = {}) {
  const server = await createDistServer(options);
  return server;
}

/**
 * Fresh page with strict guards and the CSP violation collector installed.
 * `guards.assertClean()` must run before the test ends.
 */
async function guardedPage(
  browser,
  { viewport = PHONE, allowSignedOut401 = false, allowLoginRefusals = false } = {},
) {
  const context = await browser.newContext({ viewport, ignoreHTTPSErrors: true });
  const page = await context.newPage();
  const guards = attachStrictGuards(page, { allowSignedOut401, allowLoginRefusals });
  await installCspCollector(page);
  return { context, page, guards };
}

/** Sign in through the real login form so the cookie flow is exercised. */
async function signIn(page, server, code = '123456') {
  await page.goto(`${server.url}/`);
  await page.getByLabel('Code', { exact: true }).fill(code);
  await page.getByRole('button', { name: 'Enter', exact: true }).click();
}

/** Assert no element spills past the viewport's right (or left) edge. */
async function expectNoHorizontalOverflow(page) {
  const overflow = await page.evaluate(() => {
    const tolerance = 1;
    const doc = document.documentElement;
    if (doc.scrollWidth - doc.clientWidth > tolerance) {
      return `document scrollWidth ${doc.scrollWidth} exceeds clientWidth ${doc.clientWidth}`;
    }
    const wide = [];
    for (const element of document.querySelectorAll('body *')) {
      // A closed drawer is hidden from users and assistive tech, not overflow.
      if (element.closest('[aria-hidden="true"], [inert]')) continue;
      const rect = element.getBoundingClientRect();
      if (rect.width === 0 || rect.height === 0) continue;
      if (rect.right > doc.clientWidth + tolerance || rect.left < -tolerance) {
        const tag = element.tagName.toLowerCase();
        const id = element.id ? `#${element.id}` : '';
        const cls = typeof element.className === 'string' && element.className.trim()
          ? `.${element.className.trim().split(/\s+/).slice(0, 3).join('.')}`
          : '';
        wide.push(`${tag}${id}${cls} right=${Math.round(rect.right)} left=${Math.round(rect.left)}`);
        if (wide.length >= 5) break;
      }
    }
    return wide.length ? `overflowing elements: ${wide.join(' | ')}` : null;
  });
  if (overflow) throw new Error(overflow);
}

/** The actions posted to /api/v1/actions, as parsed JSON bodies. */
function postedActions(server) {
  return server.requests('POST', '/api/v1/actions').map(entry => entry.body);
}

module.exports = {
  test,
  PHONE,
  DESKTOP,
  startServer,
  installCommonRoutes,
  guardedPage,
  signIn,
  expectNoHorizontalOverflow,
  postedActions,
};
