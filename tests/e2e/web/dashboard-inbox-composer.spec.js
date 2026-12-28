// Priority projection rendering, Quick Reply continuity, session failure menus,
// workspace navigation and composer behavior.

const { test, expect } = require('@playwright/test');
const {
  PHONE,
  startServer,
  installCommonRoutes,
  guardedPage,
  signIn,
  postedActions,
} = require('./spec-helpers');
const {
  snapshot,
  liveSession,
  transcript,
  priorityItem,
  priorityNotifications,
  priorityActivity,
} = require('./fixtures');

let server;
const NOW = Date.parse('2026-11-25T12:00:00Z');

function followUp(overrides = {}) {
  return priorityItem({
    id: 'reply:s1:r1', session_id: 's1', kind: 'follow_up', created_at_ms: NOW - 100,
    reasons: ['answer', 'work_complete'], episode_id: 'episode-1',
    message: { message_id: 'r1', revision: 1 },
    actions: {
      quick_reply: true, suspend: true, dismiss: true, ignore_follow_ups: true,
      ack_work_on_open: true, skip: true, open_session: true,
    },
    ...overrides,
  });
}

function decision(id, sessionId = 's1', overrides = {}) {
  return priorityItem({
    id: `decision:${id}`, session_id: sessionId, kind: 'decision', decision_id: id,
    created_at_ms: NOW, actions: { dismiss: true, skip: true, open_session: true },
    ...overrides,
  });
}

function decisionCard(id, sessionId = 's1') {
  return {
    decision_id: id, session_id: sessionId, status: 'open', created_at_ms: NOW,
    updated_at_ms: NOW, headline: `Decide ${id}`, options: [{ id: 'a', label: 'Alpha' }],
  };
}

function installPriorityActions() {
  server.handle('POST', '/api/v1/actions', ({ entry }) => {
    if (entry.body?.action === 'priority-action') {
      return { json: { incarnation: 'e2e', notifications_revision: 2, activity_revision: 2 } };
    }
    return { status: 202 };
  });
}

function installActivityRead(highWater = 100) {
  server.handle('POST', '/api/v1/activity/read', ({ entry }) => ({
    json: { read_through_seq: entry.body?.through_seq ?? 0, high_water_seq: highWater },
  }));
}

async function openPriority(page, tab = 'Activity') {
  await page.evaluate(() => { location.hash = 'priority'; });
  await expect(page.getByRole('heading', { name: 'Priority' }).first()).toBeVisible();
  await page.getByRole('tab', { name: new RegExp(`^${tab}`) }).click();
}

async function openConversation(page, title) {
  await page.getByTestId('session-card-s1').getByRole('button', { name: title, exact: true }).click();
  await expect(page.getByTestId('conversation-view')).toBeVisible();
}

test.beforeAll(async () => {
  server = await startServer();
  installCommonRoutes(server, { transcripts: { s1: transcript({ entries: [] }) } });
});

test.afterAll(async () => {
  await server.close();
});

test.beforeEach(() => {
  server.log.length = 0;
  installPriorityActions();
  installActivityRead();
});

test('combined Answer and Work Complete is one card in both tabs with live Activity actions only', async ({ browser }) => {
  const item = followUp({ seq: 40, unread_seq: 42 });
  const activityItem = followUp({ seq: 40, unread_seq: 42, actions: { quick_reply: true, suspend: true, open_session: true } });
  server.setSnapshot(snapshot({
    sessions: [liveSession('s1', { title: 'Combined worker' })],
    meta: {
      priority_notifications: priorityNotifications([item]),
      priority_activity: priorityActivity([activityItem], { high_water_seq: 42, unread_count: 1 }),
    },
  }));
  server.handle('GET', '/api/v1/sessions/s1/notification-message', () => ({
    json: { session_id: 's1', text: 'Completed **implementation**' },
  }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await openPriority(page, 'Activity');
    const activity = page.getByRole('tabpanel', { name: 'Activity' });
    await expect(activity.locator('li[data-priority-entry="reply:s1:r1"]')).toHaveCount(1);
    await expect(activity.getByText('Answer', { exact: true })).toBeVisible();
    await expect(activity.getByRole('textbox', { name: 'Quick Reply' })).toBeVisible();
    await expect(activity.getByRole('button', { name: 'Suspend' })).toBeVisible();
    await expect(activity.getByRole('button', { name: /Dismiss|Ignore|Skip|Mute/ })).toHaveCount(0);
    await page.getByRole('tab', { name: 'Notifications (1)' }).click();
    const decisions = page.getByRole('tabpanel', { name: 'Notifications' });
    await expect(decisions.locator('li[data-priority-entry="reply:s1:r1"]')).toHaveCount(1);
    await expect(decisions.getByRole('textbox', { name: 'Quick Reply' })).toBeVisible();
    await expect(decisions.getByRole('button', { name: 'Dismiss' })).toBeVisible();
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

for (const example of [
  { name: 'named', id: 'reply:s1:r1', message: { message_id: 'r1', revision: 1 }, query: 'message_id', value: 'r1', absent: 'through', body: 'Evicted answer body' },
  { name: 'unnamed', id: 'answer:s1:5', message: { through_ordinal: 5, revision: 1 }, query: 'through', value: '5', absent: 'message_id', body: 'Evicted unnamed answer body' },
]) {
  test(`evicted ${example.name} Answer loads lazily in Notifications`, async ({ browser }) => {
    const item = followUp({
      id: example.id, reasons: ['answer'], message: example.message,
      actions: { quick_reply: true, dismiss: true, ignore_follow_ups: true, skip: true, open_session: true },
    });
    const frame = snapshot({
      sessions: [liveSession('s1')],
      meta: { priority_notifications: priorityNotifications([item]), priority_activity: priorityActivity([], { high_water_seq: 42 }) },
    });
    expect(frame).not.toHaveProperty(['activity', 'feed'].join('_'));
    server.setSnapshot(frame);
    const queries = [];
    server.handle('GET', '/api/v1/sessions/s1/notification-message', ({ url }) => {
      queries.push(url.searchParams);
      return { json: { session_id: 's1', text: example.body } };
    });
    const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
    try {
      await signIn(page, server);
      await openPriority(page, 'Activity');
      await expect(page.getByRole('tabpanel', { name: 'Activity' }).locator(`li[data-priority-entry="${example.id}"]`)).toHaveCount(0);
      await page.getByRole('tab', { name: 'Notifications (1)' }).click();
      const itemRow = page.getByRole('tabpanel', { name: 'Notifications' }).locator(`li[data-priority-entry="${example.id}"]`);
      await expect(itemRow).toContainText(example.body);
      expect(queries.length).toBeGreaterThan(0);
      for (const query of queries) {
        expect(query.get(example.query)).toBe(example.value);
        expect(query.has(example.absent)).toBe(false);
      }
      await guards.assertClean();
    } finally {
      await context.close();
    }
  });
}

test('late Answer and an intervening Activity entry preserve Quick Reply identity focus and selection', async ({ browser }) => {
  const initial = followUp({ seq: 40, unread_seq: 40 });
  server.setSnapshot(snapshot({
    sessions: [liveSession('s1'), liveSession('s2')],
    meta: {
      priority_notifications: priorityNotifications([initial]),
      priority_activity: priorityActivity([initial], { high_water_seq: 40, unread_count: 1 }),
    },
  }));
  server.handle('GET', '/api/v1/sessions/s1/notification-message', () => ({ json: { session_id: 's1', text: 'Answer body' } }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await openPriority(page, 'Activity');
    const input = page.getByRole('textbox', { name: 'Quick Reply' });
    const handle = await input.elementHandle();
    await input.fill('abcd');
    await input.evaluate(element => { element.focus(); element.setSelectionRange(1, 3); });
    const revised = followUp({ seq: 40, unread_seq: 42, message: { message_id: 'r1', revision: 2 } });
    const other = priorityItem({
      id: 'update:s2:41', session_id: 's2', kind: 'update', seq: 41, unread_seq: 41,
      created_at_ms: NOW, headline: 'Intervening update', historical: true, actions: { open_session: true },
    });
    server.publishDelta({ metadata: {
      priority_notifications: priorityNotifications([revised], { revision: 2 }),
      priority_activity: priorityActivity([revised, other], { revision: 2, high_water_seq: 42, unread_count: 2 }),
    } });
    await expect(page.getByText('Intervening update')).toBeVisible();
    expect(await handle.evaluate(node => document.querySelector('input[aria-label="Quick Reply"]') === node)).toBe(true);
    await expect(input).toBeFocused();
    expect(await input.evaluate(element => [element.selectionStart, element.selectionEnd])).toEqual([1, 3]);
    await page.keyboard.type('X');
    await expect(input).toHaveValue('aXd');
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('focused Activity Quick Reply survives historical transition until blur while Suspend disappears', async ({ browser }) => {
  const initial = followUp({ seq: 40, unread_seq: 40 });
  server.setSnapshot(snapshot({
    sessions: [liveSession('s1')],
    meta: { priority_activity: priorityActivity([initial], { high_water_seq: 40, unread_count: 1 }) },
  }));
  server.handle('GET', '/api/v1/sessions/s1/notification-message', () => ({ json: { session_id: 's1', text: 'Answer body' } }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await openPriority(page, 'Activity');
    const input = page.getByRole('textbox', { name: 'Quick Reply' });
    await input.fill('keep editing');
    await input.focus();
    const historical = followUp({ seq: 40, unread_seq: 40, historical: true, actions: { open_session: true } });
    server.publishDelta({ metadata: {
      priority_activity: priorityActivity([historical], { revision: 2, high_water_seq: 40, unread_count: 1 }),
    } });
    await expect(page.getByRole('button', { name: 'Suspend' })).toHaveCount(0);
    await expect(input).toBeVisible();
    await expect(input).toBeFocused();
    await expect(input).toHaveValue('keep editing');
    await page.getByRole('heading', { name: 'Priority' }).first().click();
    await expect(page.getByRole('textbox', { name: 'Quick Reply' })).toHaveCount(0);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

// Hard-won: #2202: a muted session's launch failure opened Priority, which does not list it.
test('a bare URL opens Workspaces when the only launch failure belongs to a muted session', async ({ browser }) => {
  server.setSnapshot(snapshot({
    sessions: [liveSession('s1', { notifications_ignored: true })],
    meta: { launch_failures: [{ id: 'launch-1', workspace_id: 'w1', session_id: 's1', error: 'No such image' }] },
  }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await expect(page.getByRole('region', { name: 'Launch failures' })).toContainText('No such image');
    await expect(page.getByRole('heading', { name: 'Workspaces' }).first()).toBeVisible();
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

// Hard-won: #2201: a bare URL re-chose its screen on every render, so one frame that cleared attention unmounted a focused reply.
test('a bare URL keeps the Priority it opened, and its focused Quick Reply, when attention clears', async ({ browser }) => {
  const initial = followUp({ seq: 40, unread_seq: 40 });
  server.setSnapshot(snapshot({
    sessions: [liveSession('s1')],
    meta: {
      priority_notifications: priorityNotifications([initial]),
      priority_activity: priorityActivity([initial], { high_water_seq: 40, unread_count: 1 }),
    },
  }));
  server.handle('GET', '/api/v1/sessions/s1/notification-message', () => ({ json: { session_id: 's1', text: 'Answer body' } }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    const input = page.getByRole('textbox', { name: 'Quick Reply' });
    await expect(input).toBeVisible();
    const handle = await input.elementHandle();
    await input.fill('abcd');
    await input.evaluate(element => { element.focus(); element.setSelectionRange(1, 3); });
    // Another client starts work on the session: the item turns historical and nothing waits any more.
    const historical = followUp({ seq: 40, unread_seq: 40, historical: true, actions: { open_session: true } });
    server.publishDelta({ metadata: {
      priority_notifications: priorityNotifications([], { revision: 2 }),
      priority_activity: priorityActivity([historical], { revision: 2, high_water_seq: 40, unread_count: 1 }),
    } });
    await expect(page.getByRole('tab', { name: 'Notifications (0)' })).toBeVisible();
    expect(await handle.evaluate(node => document.querySelector('input[aria-label="Quick Reply"]') === node)).toBe(true);
    await expect(input).toBeFocused();
    expect(await input.evaluate(element => [element.selectionStart, element.selectionEnd])).toEqual([1, 3]);
    await page.keyboard.type('X');
    await expect(input).toHaveValue('aXd');
    await expect(page).toHaveURL(/#priority$/);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('clicking Send on a sticky historical Activity editor dispatches the prompt', async ({ browser }) => {
  const initial = followUp({ seq: 40, unread_seq: 40 });
  server.setSnapshot(snapshot({
    sessions: [liveSession('s1')],
    meta: { priority_activity: priorityActivity([initial], { high_water_seq: 40, unread_count: 1 }) },
  }));
  server.handle('GET', '/api/v1/sessions/s1/notification-message', () => ({ json: { session_id: 's1', text: 'Answer body' } }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await openPriority(page, 'Activity');
    const input = page.getByRole('textbox', { name: 'Quick Reply' });
    await input.fill('send after historical');
    await input.focus();
    const historical = followUp({ seq: 40, unread_seq: 40, historical: true, actions: { open_session: true } });
    server.publishDelta({ metadata: {
      priority_activity: priorityActivity([historical], { revision: 2, high_water_seq: 40, unread_count: 1 }),
    } });
    await expect(input).toBeVisible();
    await page.getByRole('button', { name: 'Send', exact: true }).click();
    await expect.poll(() => postedActions(server).filter(body => body.action === 'prompt').length).toBe(1);
    expect(postedActions(server).find(body => body.action === 'prompt')).toMatchObject({
      action: 'prompt', session_id: 's1', text: 'send after historical',
    });
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('Skip FIFO stays deferred across Answer arrival and cycles when every item is skipped', async ({ browser }) => {
  const one = decision('one');
  const two = decision('two');
  const answer = followUp();
  server.setSnapshot(snapshot({
    sessions: [liveSession('s1')],
    meta: {
      decision_cards: [decisionCard('one'), decisionCard('two')],
      priority_notifications: priorityNotifications([one, two, answer]),
    },
  }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await openPriority(page, 'Notifications');
    const entries = page.locator('main [data-decision-id]');
    const order = () => entries.evaluateAll(nodes => nodes.map(node => node.getAttribute('data-priority-entry')));
    await expect(entries).toHaveCount(3);
    await entries.nth(0).getByRole('button', { name: 'Skip' }).click();
    expect(await order()).toEqual(['decision:two', 'reply:s1:r1', 'decision:one']);
    server.publishDelta({ metadata: {
      priority_notifications: priorityNotifications([one, two, followUp({ reasons: ['answer', 'work_complete'] })], { revision: 2 }),
    } });
    expect(await order()).toEqual(['decision:two', 'reply:s1:r1', 'decision:one']);
    await entries.nth(0).getByRole('button', { name: 'Skip' }).click();
    await entries.nth(0).getByRole('button', { name: 'Skip' }).click();
    expect(await order()).toEqual(['decision:one', 'decision:two', 'reply:s1:r1']);
    await entries.nth(0).getByRole('button', { name: 'Skip' }).click();
    expect(await order()).toEqual(['decision:two', 'reply:s1:r1', 'decision:one']);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('Dismiss failure works from SessionCard and ConversationHeader and never appears in Activity', async ({ browser }) => {
  const failure = { generation: 7, state: 'error' };
  const failed = liveSession('s1', {
    title: 'Failed worker', attention: 'failed', notification_dismissal: { failure },
  });
  const failureItem = priorityItem({
    id: 'failure:s1:4', session_id: 's1', kind: 'failure', seq: 4, unread_seq: 4,
    created_at_ms: NOW, failure_attention: 'failed', historical: true, actions: { open_session: true },
  });
  server.setSnapshot(snapshot({
    sessions: [failed],
    meta: { priority_activity: priorityActivity([failureItem], { high_water_seq: 4, unread_count: 1 }) },
  }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await page.getByRole('button', { name: 'Actions for Failed worker' }).click();
    await page.getByRole('menuitem', { name: 'Dismiss failure' }).click();
    await expect.poll(() => postedActions(server).filter(body => body.action === 'dismiss-notification').length).toBe(1);
    await openConversation(page, 'Failed worker');
    await page.getByRole('button', { name: 'More actions' }).click();
    await page.getByRole('menuitem', { name: 'Dismiss failure' }).click();
    await expect.poll(() => postedActions(server).filter(body => body.action === 'dismiss-notification').length).toBe(2);
    expect(postedActions(server).filter(body => body.action === 'dismiss-notification')).toEqual([
      { action: 'dismiss-notification', session_id: 's1', target: { failure } },
      { action: 'dismiss-notification', session_id: 's1', target: { failure } },
    ]);
    await openPriority(page, 'Activity');
    await expect(page.getByRole('tabpanel', { name: 'Activity' }).getByRole('button', { name: /Dismiss|Ignore|Skip|Mute/ })).toHaveCount(0);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('Open Session acknowledges only its work episode through priority-action', async ({ browser }) => {
  const item = followUp();
  server.setSnapshot(snapshot({
    sessions: [liveSession('s1', { title: 'Visible work' })],
    meta: { priority_notifications: priorityNotifications([item]) },
  }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await openPriority(page, 'Notifications');
    await page.getByRole('button', { name: 'Open Session ↗' }).first().click();
    await expect.poll(() => postedActions(server).filter(body => body.action === 'priority-action').length).toBe(1);
    expect(postedActions(server).find(body => body.action === 'priority-action')).toEqual({
      action: 'priority-action',
      priority_action: { session_id: 's1', item_id: 'reply:s1:r1', action: 'acknowledge_work', episode_id: 'episode-1' },
    });
    expect(postedActions(server).filter(body => body.action === 'dismiss-notification')).toHaveLength(0);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('dashboard switches workspaces and opens the sub-agent virtual workspace', async ({ browser }) => {
  server.setSnapshot(snapshot({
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
  }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await expect(page.getByRole('heading', { name: 'Workspaces' })).toBeVisible();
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
    await page.getByTestId('session-card-p1').getByRole('button', { name: /1 sub-agent/ }).click();
    await expect(page).toHaveURL(/#subagents\/p1$/);
    await expect(page.getByRole('heading', { name: 'Sub-agents' })).toBeVisible();
    await expect(page.getByTestId('session-card-c1')).toBeVisible();
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('composer sends prompts, shell commands, plan mode and model config', async ({ browser }) => {
  server.setSnapshot(snapshot({
    sessions: [liveSession('s1', {
      title: 'Compose session',
      available_commands: [{ name: 'help', description: 'Show available commands', source: 'mj' }],
      config_options: [
        { key: 'model', label: 'Model', current: 'sonnet', choices: [{ value: 'sonnet', name: 'Sonnet' }, { value: 'opus', name: 'Opus' }] },
        { key: 'effort', label: 'Effort', current: 'low', choices: [{ value: 'low', name: 'Low' }, { value: 'high', name: 'High' }] },
      ],
    })],
  }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await openConversation(page, 'Compose session');
    const composer = page.getByTestId('composer');
    const message = composer.getByLabel('Message', { exact: true });
    await message.fill('/he');
    await expect(page.getByTestId('command-palette')).toContainText('/help');
    await page.keyboard.press('Enter');
    await expect(message).toHaveValue('/help ');
    await message.fill('helloagent');
    await message.evaluate(element => element.setSelectionRange(5, 5));
    await page.keyboard.press('Shift+Enter');
    await page.keyboard.type('middle');
    await page.keyboard.press('Control+Enter');
    await expect(message).toHaveValue('hello\nmiddle\nagent');
    expect(postedActions(server).filter(body => body.action === 'prompt')).toHaveLength(0);
    await page.keyboard.press('Enter');
    await expect(page.getByTestId('pending-prompt')).toContainText('hello');
    await expect.poll(() => postedActions(server).filter(body => body.action === 'prompt').length).toBe(1);
    expect(postedActions(server).find(body => body.action === 'prompt').session_id).toBe('s1');
    expect(postedActions(server).find(body => body.action === 'prompt').text).toBe('hello\nmiddle\nagent');
    await message.fill('!ls -la');
    await composer.getByRole('button', { name: 'Send' }).click();
    await expect.poll(() => postedActions(server).filter(body => body.action === 'run-shell').length).toBe(1);
    await page.getByRole('button', { name: 'Enable plan mode' }).click();
    await expect.poll(() => postedActions(server).filter(body => body.action === 'set-plan-mode').length).toBe(1);
    await page.getByLabel('Model').selectOption('opus');
    await expect.poll(() => postedActions(server).filter(body => body.action === 'set-config').length).toBe(1);
    await page.getByLabel('Effort').selectOption('high');
    await expect.poll(() => postedActions(server).filter(body => body.action === 'set-config').length).toBe(2);
    await page.evaluate(() => document.documentElement.style.setProperty('--mj-keyboard-inset', '240px'));
    await expect.poll(() => composer.evaluate(element => getComputedStyle(element).paddingBottom)).toBe('240px');
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('attachments upload, queued prompts remove, and the session diff sheet lists files', async ({ browser }) => {
  server.setSnapshot(snapshot({
    sessions: [liveSession('s1', {
      title: 'Files session',
      queued_prompts: [{ id: 'q1', text: 'remember this for later', created_at: '2026-11-25T11:00:00Z' }],
    })],
  }));
  server.handle('POST', '/api/v1/sessions/s1/attachments', () => ({ json: { file: { sha256: 'abc123', filename: 'notes.txt', mime_type: 'text/plain', size: 5 } } }));
  server.handle('GET', '/api/v1/sessions/s1/diff', () => ({
    json: {
      diff: 'diff --git a/src/a.ts b/src/a.ts\n+added line', base: 'main', head: 'HEAD', head_descends_from_base: true,
      tracked_files: [{ path: 'src/a.ts', insertions: 3, deletions: 1, binary: false }],
      untracked_files: ['scratch.txt'], untracked_total: 1,
    },
  }));
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await signIn(page, server);
    await openConversation(page, 'Files session');
    await page.locator('input[type="file"]:not([accept])').setInputFiles({ name: 'notes.txt', mimeType: 'text/plain', buffer: Buffer.from('hello') });
    await expect(page.getByLabel('Attachments')).toContainText('notes.txt');
    await expect.poll(() => server.requests('POST', '/api/v1/sessions/s1/attachments').length).toBe(1);
    await expect(page.getByTestId('live-activity-bars')).toContainText('remember this for later');
    await page.getByRole('button', { name: 'Remove queued prompt 1' }).click();
    await expect.poll(() => postedActions(server).filter(body => body.action === 'remove-queued-prompt').length).toBe(1);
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
