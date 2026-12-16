// Dashboard, notifications inbox and composer: workspace switching, the
// sub-agent virtual workspace, inbox sorting/expansion/AFK, and the
// composer's prompt, shell, plan mode, model config, attachments, queued
// prompts and session diff sheet.

const { test, expect } = require('@playwright/test');
const {
  PHONE,
  startServer,
  installCommonRoutes,
  guardedPage,
  signIn,
  postedActions,
} = require('./spec-helpers');
const { snapshot, liveSession, transcript, metadata, profile } = require('./fixtures');

let server;

const NOW = Date.parse('2026-11-25T12:00:00Z');

function attentionSession(id, badge, overrides = {}) {
  return liveSession(id, {
    attention: badge,
    notification_card: {
      since_ms: NOW - 60_000,
      badge,
      entries: [
        {
          completed_ordinal: 3,
          completed_at_ms: NOW - 60_000,
          kind: badge,
          message: { found: `msg-${id}` },
        },
      ],
      dismissal: { read_through: 3 },
      holder: null,
      form: null,
    },
    ...overrides,
  });
}

async function openConversation(page, title) {
  await page.getByTestId('session-card-s1').getByRole('button', { name: title, exact: true }).click();
  await expect(page.getByTestId('conversation-view')).toBeVisible();
}

test.beforeAll(async () => {
  server = await startServer();
  installCommonRoutes(server, {
    transcripts: {
      s1: transcript({ entries: [] }),
    },
  });
});

test.afterAll(async () => {
  await server.close();
});

test.beforeEach(() => {
  server.log.length = 0;
});

test('Activity orders notifications, expands the full message, offers Open and Mute and toggles AFK', async ({ browser }) => {
  server.setSnapshot(
    snapshot({
      sessions: [
        attentionSession('n1', 'needs_input', { title: 'Question session' }),
        attentionSession('n2', 'important', { title: 'Update session', notification_card: { since_ms: NOW - 120_000, badge: 'important', entries: [], dismissal: { read_through: 3 }, holder: null, form: null } }),
      ],
    }),
  );
  server.handle('GET', '/api/v1/sessions/n1/notification-message', () => ({
    json: { session_id: 'n1', text: '**Full** question body' },
  }));
  server.handle('PUT', '/api/v1/operator/away', ({ entry }) => {
    server.publishDelta({ metadata: { operator_away: entry.body?.away } });
    return { status: 204 };
  });
  const { context, page, guards } = await guardedPage(browser, {
    viewport: PHONE,
    allowSignedOut401: true,
  });
  try {
    await signIn(page, server);
    // With attention outstanding, the implicit route lands on the inbox.
    await expect(page.getByRole('heading', { name: 'Priority' }).first()).toBeVisible();
    await expect(page.getByRole('tab', { name: 'Activity (0)' })).toHaveAttribute('aria-selected', 'true');
    await expect(page.getByRole('tab', { name: 'Decisions (0)' })).toBeVisible();

    // Existing notifications appear in chronological order.
    const cards = page.locator('article[data-testid^="notification-"]');
    await expect(cards.nth(0)).toHaveAttribute('data-testid', 'notification-n2');
    await expect(cards.nth(1)).toHaveAttribute('data-testid', 'notification-n1');

    // The lazy preview and expanded message share the same rendered text.
    await expect(cards.nth(1).locator('strong', { hasText: 'Full' })).toBeVisible();
    await cards.nth(1).getByRole('button', { name: 'Show full message' }).click();
    await expect(cards.nth(1).locator('strong', { hasText: 'Full' })).toBeVisible();
    expect(server.requests('GET', '/api/v1/sessions/n1/notification-message')).toHaveLength(1);
    expect(server.requests('GET', '/api/v1/sessions/n1/notification-message')[0].query.message_id).toBe('msg-n1');

    // An Activity card is one session's notification: it offers a way into
    // the conversation, and Mute for the notification itself. None
    // of them acts until it is pressed.
    for (const card of [cards.nth(0), cards.nth(1)]) {
      await card.getByText('Actions', { exact: true }).click();
      await expect(card.getByRole('button', { name: 'Open conversation' })).toBeVisible();
      await expect(card.getByRole('button', { name: /^Dismiss/ })).toHaveCount(0);
      await expect(card.getByRole('button', { name: /^(Mute|Unmute)$/ })).toBeVisible();
    }
    expect(postedActions(server).filter(body => body.action === 'dismiss-notification')).toHaveLength(0);

    // AFK is a single toggle that puts the operator state.
    await page.getByRole('button', { name: 'Go AFK' }).click();
    await expect.poll(() =>
      server.requests('PUT', '/api/v1/operator/away').length,
    ).toBe(1);
    expect(
      server.requests('PUT', '/api/v1/operator/away')[0].body,
    ).toEqual({ away: true });
    await expect(page.getByText(/Operator away is on/)).toBeVisible();
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

function decisionCard(id, createdAtMs, overrides = {}) {
  return {
    decision_id: id,
    session_id: 's1',
    status: 'open',
    created_at_ms: createdAtMs,
    updated_at_ms: createdAtMs,
    headline: `Decide ${id}`,
    options: [{ id: 'a', label: 'Alpha' }],
    ...overrides,
  };
}

test('Priority interleaves decisions and notifications, groups decisions by session, and marks review check-ins', async ({ browser }) => {
  server.setSnapshot(
    snapshot({
      meta: {
        decision_cards: [
          decisionCard('newest', NOW - 10_000, { kind: 'review_checkin', review_round: 2, review_root: '/work/trees/feature-x' }),
          decisionCard('middle', NOW - 30_000, {
            summary: 'Try **both**.', recommendation: 'Pick `one`.',
            options: [{ id: 'a', label: '[**Alpha**](https://example.org)', consequence: 'Keeps *all* changes.' }],
          }),
          decisionCard('oldest', NOW - 120_000),
        ],
      },
      sessions: [
        liveSession('s1', { title: 'Decider' }),
        attentionSession('n1', 'needs_input', { title: 'Question session' }),
      ],
    }),
  );
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await expect(page.getByRole('heading', { name: 'Priority' }).first()).toBeVisible();

    // Existing entries are interleaved in chronological order.
    const items = page.locator('main ul[role="list"]').first().locator('> li');
    await expect(items).toHaveCount(4);
    const texts = await items.allTextContents();
    const at = needle => texts.findIndex(text => text.includes(needle));
    expect([at('Decide oldest'), at('Question session'), at('Decide middle'), at('Decide newest')]).toEqual([0, 1, 2, 3]);

    // A review check-in is badged and cannot be dismissed; other cards can.
    const checkin = items.nth(3);
    await checkin.locator('summary').click();
    await expect(checkin).toContainText('Review check-in · Round 2 · feature-x');
    await expect(checkin.getByRole('button', { name: 'Dismiss' })).toHaveCount(0);
    server.handle('POST', '/api/v1/actions', () => ({}));
    const draft = checkin.getByRole('textbox', { name: 'Quick Reply' });
    await draft.fill('Which files?');
    await checkin.getByRole('button', { name: 'Ask (keep paused)' }).click();
    await expect(draft).toHaveValue('');
    expect(postedActions(server).filter(body => body.action === 'ask-decision-question')).toEqual([
      { action: 'ask-decision-question', decision_id: 'newest', session_id: 's1', request_id: expect.any(String), question: 'Which files?' },
    ]);
    expect(postedActions(server).filter(body => body.action === 'respond-decision')).toHaveLength(0);
    await expect(checkin.getByRole('button', { name: 'Steer & resume' })).toBeVisible();
    await expect(items.nth(2).locator('summary strong')).toHaveText('both');
    await items.nth(2).locator('summary').click();
    await expect(items.nth(2).locator('section code')).toHaveText('one');
    await expect(items.nth(2).locator('button strong')).toHaveText('Alpha');
    await expect(items.nth(2).locator('button a')).toHaveCount(0);
    await expect(items.nth(2).locator('em')).toHaveText('all');
    await expect(items.nth(2).getByRole('button', { name: 'Dismiss' })).toBeVisible();

    // Decisions groups the cards by session and leaves inferred questions in Activity.
    // Previous and Next step through them in order.
    await page.getByRole('tab', { name: 'Decisions (3)' }).click();
    await expect(page.locator('[data-decision-session-group="n1"]')).toHaveCount(0);
    await expect(page.locator('[data-decision-session-group]')).toHaveCount(1);
    await expect(page.locator('[data-decision-session-group="s1"]')).toContainText('3 decisions');
    await expect(page.locator('[data-decision-id]')).toHaveCount(3);
    await expect(page.getByText('1 / 3')).toBeVisible();
    await expect(page.getByRole('button', { name: '‹ Previous' })).toBeDisabled();
    await page.getByRole('button', { name: 'Next ›' }).click();
    await expect(page.getByText('2 / 3')).toBeVisible();
    await expect(page.locator('[data-decision-id="middle"] article')).toBeFocused();

    // Activity brings the notification back.
    await page.getByRole('tab', { name: 'Activity (0)' }).click();
    await expect(page.locator('article[data-testid^="notification-"]')).toHaveCount(1);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('Priority keeps its scroll position across Open Session and Back', async ({ browser }) => {
  const noisy = Array.from({ length: 14 }, (_, i) =>
    attentionSession(`n${String(i).padStart(2, '0')}`, 'important', { title: `Update ${i}` }),
  );
  server.setSnapshot(
    snapshot({
      meta: { decision_cards: [decisionCard('old', NOW - 3_600_000)] },
      sessions: [liveSession('s1', { title: 'Decider' }), ...noisy],
    }),
  );
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await expect(page.getByRole('heading', { name: 'Priority' }).first()).toBeVisible();
    // Read a notification in the middle of the feed, away from either end.
    const main = page.locator('main');
    const target = page.getByTestId('notification-n07');
    await expect(target).toBeAttached();
    await main.evaluate(element => {
      const row = element.querySelector('[data-testid="notification-n07"]');
      element.scrollTop += row.getBoundingClientRect().top - element.getBoundingClientRect().top - 160;
    });
    const position = () => target.evaluate(element =>
      element.getBoundingClientRect().top - element.closest('main').getBoundingClientRect().top,
    );
    const before = await position();
    const scroll = await main.evaluate(element => ({ top: element.scrollTop, gap: element.scrollHeight - element.clientHeight - element.scrollTop }));
    expect(scroll.top).toBeGreaterThan(0);
    expect(scroll.gap).toBeGreaterThan(0);
    await target.getByRole('button', { name: 'Update 7', exact: true }).click();
    await expect(page.getByTestId('conversation-view')).toBeVisible();
    await page.getByRole('button', { name: 'Back', exact: true }).click();
    await expect(page).toHaveURL(/#priority$/);
    await expect(target).toBeVisible();
    await expect.poll(async () => Math.abs(await position() - before)).toBeLessThanOrEqual(3);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('dashboard switches workspaces and opens the sub-agent virtual workspace', async ({ browser }) => {
  server.setSnapshot(
    snapshot({
      meta: {
        workspaces: [
          { id: 'w1', name: 'First workspace', last_opened_at: '2026-11-25T10:00:00Z' },
          { id: 'w2', name: 'Second workspace', last_opened_at: '2026-11-25T11:00:00Z' },
        ],
      },
      sessions: [
        liveSession('a1', { title: 'Alpha', workspace_id: 'w1' }),
        liveSession('a2', { title: 'Beta', workspace_id: 'w2' }),
        liveSession('p1', { title: 'Parent', workspace_id: 'w1', subagent_session_ids: ['c1'], verdict: { working_children: 1 } }),
        liveSession('c1', { title: 'Child', workspace_id: 'w1', subagent_parent_id: 'p1' }),
      ],
    }),
  );
  const { context, page, guards } = await guardedPage(browser, {
    viewport: PHONE,
    allowSignedOut401: true,
  });
  try {
    await signIn(page, server);
    await expect(page.getByRole('heading', { name: 'Workspaces' })).toBeVisible();
    // The all-workspaces dashboard shows parents but hides children.
    await expect(page.getByTestId('session-card-a1')).toBeVisible();
    await expect(page.getByTestId('session-card-a2')).toBeVisible();
    await expect(page.getByTestId('session-card-p1')).toBeVisible();
    await expect(page.getByTestId('session-card-c1')).toHaveCount(0);

    const workspaceNav = page.getByRole('navigation', { name: 'Workspaces' });
    await workspaceNav.getByRole('button', { name: 'Second workspace' }).click();
    await expect(page).toHaveURL(/#workspace\/w2$/);
    await expect(page.getByTestId('session-card-a2')).toBeVisible();
    await expect(page.getByTestId('session-card-a1')).toHaveCount(0);

    await workspaceNav.getByRole('button', { name: 'All workspaces' }).click();
    await expect(page.getByTestId('session-card-a1')).toBeVisible();

    // The sub-agent pill opens the parent's virtual workspace of children.
    await page.getByTestId('session-card-p1').getByRole('button', { name: /1 sub-agent/ }).click();
    await expect(page).toHaveURL(/#subagents\/p1$/);
    await expect(page.getByRole('heading', { name: 'Sub-agents' })).toBeVisible();
    await expect(page.getByTestId('session-card-c1')).toBeVisible();
    await expect(page.getByRole('navigation', { name: 'Breadcrumb' })).toContainText('Parent');
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('composer sends prompts, shell commands, plan mode and model config', async ({ browser }) => {
  server.setSnapshot(
    snapshot({
      sessions: [
        liveSession('s1', {
          title: 'Compose session',
          available_commands: [{ name: 'help', description: 'Show available commands', source: 'mj' }],
          config_options: [
            {
              key: 'model',
              label: 'Model',
              current: 'sonnet',
              choices: [
                { value: 'sonnet', name: 'Sonnet' },
                { value: 'opus', name: 'Opus' },
              ],
            },
            { key: 'effort', label: 'Effort', current: 'low', choices: [{ value: 'low', name: 'Low' }, { value: 'high', name: 'High' }] },
          ],
        }),
      ],
    }),
  );
  const { context, page, guards } = await guardedPage(browser, {
    viewport: PHONE,
    allowSignedOut401: true,
  });
  try {
    await signIn(page, server);
    await openConversation(page, 'Compose session');
    const composer = page.getByTestId('composer');
    const message = composer.getByLabel('Message', { exact: true });

    // Slash completion from the session's published commands.
    await message.fill('/he');
    await expect(page.getByTestId('command-palette')).toContainText('/help');
    await page.keyboard.press('Enter');
    await expect(message).toHaveValue('/help ');

    // A plain prompt posts the prompt action and shows the optimistic row.
    await message.fill('hello agent');
    await composer.getByRole('button', { name: 'Send' }).click();
    await expect(page.getByTestId('pending-prompt')).toContainText('hello agent');
    await expect.poll(() =>
      postedActions(server).filter(body => body.action === 'prompt').length,
    ).toBe(1);
    const prompt = postedActions(server).find(body => body.action === 'prompt');
    expect(prompt.session_id).toBe('s1');
    expect(prompt.text).toBe('hello agent');
    expect(prompt.command_id).toBeTruthy();

    // A ! prefix switches to the shell action.
    await message.fill('!ls -la');
    await composer.getByRole('button', { name: 'Send' }).click();
    await expect.poll(() =>
      postedActions(server).filter(body => body.action === 'run-shell').length,
    ).toBe(1);
    const shell = postedActions(server).find(body => body.action === 'run-shell');
    expect(shell).toMatchObject({ action: 'run-shell', session_id: 's1', command: 'ls -la' });

    // Plan mode and the model picker post their config actions.
    await composer.getByRole('button', { name: 'Enable plan mode' }).click();
    await expect.poll(() =>
      postedActions(server).filter(body => body.action === 'set-plan-mode').length,
    ).toBe(1);
    expect(
      postedActions(server).find(body => body.action === 'set-plan-mode'),
    ).toEqual({ action: 'set-plan-mode', session_id: 's1', active: true });

    await composer.getByLabel('Model').selectOption('opus');
    await expect.poll(() =>
      postedActions(server).filter(body => body.action === 'set-config').length,
    ).toBe(1);
    expect(
      postedActions(server).find(body => body.action === 'set-config'),
    ).toEqual({ action: 'set-config', session_id: 's1', key: 'model', value: 'opus' });
    await composer.getByLabel('Effort').selectOption('high');
    await expect.poll(() => postedActions(server).filter(body => body.action === 'set-config').length).toBe(2);
    expect(postedActions(server).find(body => body.key === 'effort')).toEqual({ action: 'set-config', session_id: 's1', key: 'effort', value: 'high' });

    // The dock pads by the keyboard inset that the visual-viewport hook
    // publishes. Headless Chromium has no safe-area inset, so the padding must
    // equal the inset exactly; a second bottom padding on the dock hides it.
    await page.evaluate(() => document.documentElement.style.setProperty('--mj-keyboard-inset', '240px'));
    await expect.poll(() => composer.evaluate(element => getComputedStyle(element).paddingBottom)).toBe('240px');
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('attachments upload, queued prompts remove, and the session diff sheet lists files', async ({ browser }) => {
  server.setSnapshot(
    snapshot({
      sessions: [
        liveSession('s1', {
          title: 'Files session',
          queued_prompts: [
            { id: 'q1', text: 'remember this for later', created_at: '2026-11-25T11:00:00Z' },
          ],
        }),
      ],
    }),
  );
  server.handle('POST', '/api/v1/sessions/s1/attachments', () => ({
    json: { file: { sha256: 'abc123', filename: 'notes.txt', mime_type: 'text/plain', size: 5 } },
  }));
  server.handle('GET', '/api/v1/sessions/s1/diff', () => ({
    json: {
      diff: 'diff --git a/src/a.ts b/src/a.ts\n+added line',
      base: 'main',
      head: 'HEAD',
      head_descends_from_base: true,
      tracked_files: [{ path: 'src/a.ts', insertions: 3, deletions: 1, binary: false }],
      untracked_files: ['scratch.txt'],
      untracked_total: 1,
    },
  }));
  const { context, page, guards } = await guardedPage(browser, {
    viewport: PHONE,
    allowSignedOut401: true,
  });
  try {
    await signIn(page, server);
    await openConversation(page, 'Files session');

    // The file input is visually hidden but functional.
    await page.locator('input[type="file"]:not([accept])').setInputFiles({
      name: 'notes.txt',
      mimeType: 'text/plain',
      buffer: Buffer.from('hello'),
    });
    await expect(page.getByLabel('Attachments')).toContainText('notes.txt');
    // Hard-won: upload name renders before the request reaches the server.
    await expect.poll(() => server.requests('POST', '/api/v1/sessions/s1/attachments').length).toBe(1);

    // Queued prompts render above the composer and remove individually.
    await expect(page.getByTestId('live-activity-bars')).toContainText('remember this for later');
    await page.getByRole('button', { name: 'Remove queued prompt 1' }).click();
    await expect.poll(() =>
      postedActions(server).filter(body => body.action === 'remove-queued-prompt').length,
    ).toBe(1);
    expect(
      postedActions(server).find(body => body.action === 'remove-queued-prompt'),
    ).toEqual({ action: 'remove-queued-prompt', session_id: 's1', queue_id: 'q1' });

    // The session diff sheet lists tracked and untracked files.
    await page.getByRole('button', { name: 'Session diff' }).click();
    const sheet = page.getByTestId('session-diff-sheet');
    await expect(sheet).toBeVisible();
    await expect(sheet).toContainText('src/a.ts');
    await expect(sheet).toContainText('scratch.txt');
    await expect(sheet).toContainText('+3');
    await sheet.getByRole('button', { name: 'Close' }).click();
    await expect(sheet).toBeHidden();
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('Activity shows user choices and dismissals as read-only events on a phone', async ({ browser }) => {
  const entries = [
    { kind: 'response', session_id: 'inbox', decision_id: 'one', created_at_ms: NOW - 100, seq: 1,
      headline: 'Pick a **color**', response: { choice: '`Green`', note: 'Use the *lighter* shade' } },
    { kind: 'response', session_id: 'inbox', decision_id: 'two', created_at_ms: NOW, seq: 2,
      headline: 'Try again?', response: { dismissed: true } },
  ];
  server.setSnapshot(snapshot({
    sessions: [liveSession('inbox', { notification_card: null })],
    meta: { decision_cards: [], activity_feed: {
      incarnation: 'decisions', revision: 1, read_through_seq: 0, high_water_seq: 2, entries,
    } },
  }));
  server.handle('POST', '/api/v1/activity/read', () => ({ json: { read_through_seq: 2, high_water_seq: 2 } }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await page.evaluate(() => { location.hash = 'priority'; });
    const cards = page.locator('li[data-priority-entry]');
    await expect(cards).toHaveCount(2);
    await expect(cards.nth(0)).toContainText('Your decision');
    await expect(cards.nth(0)).toContainText('Pick a color');
    await expect(cards.nth(0).locator('strong')).toHaveText('color');
    await expect(cards.nth(0).locator('code')).toHaveText('Green');
    await expect(cards.nth(0).locator('em')).toHaveText('lighter');
    await expect(cards.nth(0)).toContainText('Use the lighter shade');
    await expect(cards.nth(1)).toContainText('Try again?');
    await expect(cards.nth(1)).toContainText('Dismissed');
    await expect(cards.getByRole('textbox')).toHaveCount(0);
    await expect.poll(() => server.requests('POST', '/api/v1/activity/read').map(r => r.body))
      .toEqual([{ through_seq: 2, incarnation: 'decisions' }]);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('Work Complete stays in Decisions until Open Session dismisses the chosen episode', async ({ browser }) => {
  const active = liveSession('s1', { title: 'Visible work' });
  const other = liveSession('s2', { title: 'Other work' });
  server.setSnapshot(snapshot({ sessions: [active, other] }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await openConversation(page, 'Visible work');
    await expect(page.getByTestId('composer')).toBeVisible();
    const complete = row => ({
      ...row,
      verdict: { ...row.verdict, work_complete: { episode_id: 'done-' + row.id, completed_ordinal: 1, completed_at_ms: NOW, idle_since_ms: NOW } },
    });
    server.publishDelta({ sessions: { s1: complete(active), s2: complete(other) } });
    await page.evaluate(() => { location.hash = 'priority'; });
    await page.getByRole('tab', { name: 'Decisions (2)' }).click();
    const cards = page.locator('article').filter({ hasText: 'Agent has finished its work' });
    await expect(cards).toHaveCount(2);
    expect(postedActions(server).filter(body => body.action === 'dismiss-notification')).toEqual([]);
    await cards.filter({ hasText: 'Visible work' }).getByRole('button', { name: /Open Session/ }).click();
    await expect.poll(() => postedActions(server).filter(body => body.action === 'dismiss-notification')).toEqual([
      { action: 'dismiss-notification', session_id: 's1', target: { work_complete: { episode_id: 'done-s1' } } },
    ]);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});
test('Activity renders every request in FIFO order and dismisses only the failure', async ({ browser }) => {
  const first = { kind: 'form', session_id: 'inbox', holder: 'inbox', request_id: 'a', form_message: 'First request', created_at_ms: NOW - 300, seq: 1 };
  const second = { ...first, request_id: 'b', form_message: 'Second request', created_at_ms: NOW - 100, seq: 3 };
  const failure = { generation: 7, state: 'error' };
  const completion = { completed_ordinal: 5, completed_at_ms: NOW - 200, kind: 'important', message: 'none' };
  const feed = {
    incarnation: 'test-feed', revision: 1, read_through_seq: 0, high_water_seq: 4,
    entries: [
      first,
      { kind: 'completion', session_id: 'other', created_at_ms: NOW - 200, seq: 2, completion },
      second,
      { kind: 'failure', session_id: 'inbox', created_at_ms: NOW, seq: 4, failure_gen: 7, failure_attention: 'failed' },
    ],
  };
  server.setSnapshot(snapshot({
    sessions: [
      attentionSession('inbox', 'needs_input', {
        attention: 'failed', activity: 'Worker failed', notification_dismissal: { failure },
        notification_card: { badge: 'needs_input', entries: [], holder: 'inbox', dismissal: { read_through: 1 },
          form: { source: 'elicitation', request_id: 'b', raised_at_ms: second.created_at_ms, message: second.form_message } },
      }),
      liveSession('other', { notification_card: null }),
    ],
    meta: { activity_feed: feed, decision_cards: [] },
  }));
  server.handle('POST', '/api/v1/activity/read', () => ({ json: { read_through_seq: 4, high_water_seq: 4 } }));
  server.handle('GET', '/api/v1/sessions/other/notification-message', () => ({ json: { session_id: 'other', text: 'Retained reply' } }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    const cards = page.locator('article[data-testid^="notification-"]');
    await expect(cards).toHaveCount(4);
    await expect(cards.nth(0)).toContainText(first.form_message);
    await expect(cards.nth(1)).toContainText('Retained reply');
    await expect(cards.nth(2)).toContainText(second.form_message);
    await expect(cards.nth(3)).toContainText('Worker failed');
    await expect.poll(() => server.requests('POST', '/api/v1/activity/read').map(r => r.body))
      .toEqual([{ through_seq: 4, incarnation: 'test-feed' }]);
    await cards.nth(3).getByText('Actions', { exact: true }).click();
    await cards.nth(3).getByRole('button', { name: 'Dismiss failure' }).click();
    await expect(cards).toHaveCount(3);
    expect(postedActions(server).filter(body => body.action === 'dismiss-notification'))
      .toEqual([{ action: 'dismiss-notification', session_id: 'inbox', target: { failure } }]);
    await expect(cards.nth(0)).toContainText(first.form_message);
    await expect(cards.nth(2)).toContainText(second.form_message);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});
