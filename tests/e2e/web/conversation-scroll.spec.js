// Conversation scroll integrity on a phone viewport: streaming must not
// rebuild earlier rows or yank a detached reader, tool-card expansion and
// history prepends must keep the viewport anchored, and a reply taller than
// the viewport pauses auto-follow instead of dragging the reader down.

const { test, expect } = require('@playwright/test');
const {
  PHONE,
  startServer,
  installCommonRoutes,
  guardedPage,
  signIn,
} = require('./spec-helpers');
const { snapshot, liveSession, transcriptEntry, transcript, tallLines } = require('./fixtures');

const SCROLLER = '[data-testid="conversation-scroll"]';
const ROWS = '[data-testid="transcript-rows"]';
const PILL = '[data-testid="jump-to-bottom"]';

let server;

/** Mutable stream state: the mock conversation endpoint reads from this. */
let streamLines;
let streamSeq;
let mailboxReport;

function streamEntry() {
  return transcriptEntry(99, {
    role: 'agent',
    label: 'Assistant',
    stable_id: 'stream-row',
    updated_seq: streamSeq,
    lines: [...streamLines],
  });
}

function conversationBody(query) {
  if (mailboxReport) {
    return transcript({ entries: [transcriptEntry(1, {
      role: 'system', tone: 'system', label: 'Mjolnir', stable_id: 'mailbox-report',
      lines: ['Mailbox events:', '  - Sub-agent audit finished', '    State: completed',
        '    Message subagent-message-A got no response; the child may not have acted on it. Resend your message if needed.',
        '    Earlier report'],
      disclosures: [{ summary: ['Sub-agent audit finished'], body: ['State: completed',
        'Message subagent-message-A got no response; the child may not have acted on it. Resend your message if needed.',
        'Earlier report'] }],
    })] });
  }
  const after = Number(query.after_seq || 0);
  if (after > 0) {
    return {
      latest_seq: streamSeq,
      presentation_key: 'pk-1',
      window_start_seq: 1,
      reset: false,
      entries: [streamEntry()],
    };
  }
  return transcript({
    latestSeq: streamSeq,
    presentationKey: 'pk-1',
    entries: [
      ...Array.from({ length: 10 }, (_, index) =>
        // Live positions start above the stored history the load-earlier test pages in.
        transcriptEntry(index + 11, {
          role: index % 2 === 0 ? 'agent' : 'user',
          label: index % 2 === 0 ? 'Assistant' : 'You',
          stable_id: `row-${index + 1}`,
          lines: tallLines(6, `entry ${index + 1}`),
        }),
      ),
      streamEntry(),
    ],
  });
}

/** One streamed chunk: more lines on the same streaming row. */
function streamMore(count) {
  const start = streamLines.length;
  for (let index = 0; index < count; index += 1) {
    streamLines.push(`stream chunk ${start + index + 1}: text that keeps arriving while the agent works`);
  }
  streamSeq += 1;
  server.publishDelta({ conversationVersions: { s1: { latest_seq: streamSeq, presentation_key: 'pk-1' } } });
}

async function openConversation(page) {
  await signIn(page, server);
  await page.getByTestId('session-card-s1').getByRole('button', { name: 'Stream session', exact: true }).click();
  await expect(page.getByTestId('transcript-rows').locator('article').first()).toBeVisible();
  // The initial snap lands on the end of the transcript.
  await expect.poll(() => page.evaluate(() => {
    const el = document.querySelector('[data-testid="conversation-scroll"]');
    return el.scrollHeight - el.scrollTop - el.clientHeight;
  })).toBeLessThan(4);
}

test.beforeAll(async () => {
  server = await startServer();
});

test.afterAll(async () => {
  await server.close();
});

test.beforeEach(() => {
  // Reinstalled so a route one test replaces does not reach the next.
  installCommonRoutes(server, {
    transcripts: { s1: conversationBody },
  });
  server.log.length = 0;
  streamLines = tallLines(4, 'stream opening');
  streamSeq = 50;
  mailboxReport = false;
  server.setSnapshot(
    snapshot({
      sessions: [
        liveSession('s1', {
          title: 'Stream session',
          chat_phase: 'running',
          is_idle: false,
          verdict: { working: true, active_work: true, idle: false },
        }),
      ],
    }),
  );
});

test('mailbox finish report shows the retained answer and unanswered key', async ({ browser }) => {
  mailboxReport = true;
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await openConversation(page);
    await page.getByRole('button', { name: /Sub-agent audit finished/ }).click();
    await expect(page.getByText('Earlier report')).toBeVisible();
    await expect(page.getByText(/Message subagent-message-A got no response/)).toBeVisible();
    await expect(page.getByText(/Resend your message if needed/)).toBeVisible();
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('streaming deltas update the streaming row without rebuilding earlier rows', async ({ browser }) => {
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await openConversation(page);
    // Capture the live DOM nodes of every rendered row.
    await page.evaluate(selector => {
      window.__rowsBefore = [...document.querySelectorAll(`${selector} article`)];
    }, ROWS);

    streamMore(8);
    await expect(page.locator(ROWS)).toContainText('stream chunk 12');

    const identity = await page.evaluate(selector => {
      const now = [...document.querySelectorAll(`${selector} article`)];
      return {
        countBefore: window.__rowsBefore.length,
        countNow: now.length,
        identical: window.__rowsBefore.every((node, index) => now[index] === node),
      };
    }, ROWS);
    expect(identity.countBefore).toBeGreaterThan(5);
    expect(identity.countNow).toBe(identity.countBefore);
    expect(identity.identical).toBe(true);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('a detached reader keeps scrollTop steady while deltas arrive', async ({ browser }) => {
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await openConversation(page);
    // Scroll up hard: the reader detaches and the jump pill appears.
    await page.evaluate(selector => {
      const el = document.querySelector(selector);
      el.scrollTop = 0;
      el.dispatchEvent(new Event('scroll'));
    }, SCROLLER);
    await expect(page.locator(PILL)).toBeVisible();

    streamMore(6);
    await expect(page.locator(ROWS)).toContainText('stream chunk 10');

    const scrollTop = await page.evaluate(selector => document.querySelector(selector).scrollTop, SCROLLER);
    expect(scrollTop).toBe(0);
    // The pill offers the way back and reports the streaming state.
    await expect(page.locator(PILL)).toContainText('Jump to bottom');
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('expanding a tool card releases follow and keeps the card header anchored', async ({ browser }) => {
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    // Add a tool card into the transcript for this test only.
    server.handle('GET', '/api/v1/conversations/s1', ({ entry }) => {
      const body = conversationBody(entry.query);
      if (Number(entry.query.after_seq || 0) === 0) {
        body.entries.splice(5, 0, transcriptEntry(50, {
          role: 'tool',
          label: 'bash npm test',
          glyph: 'bash',
          stable_id: 'tool-card-1',
          tool_status: 'done',
          lines: ['summary line'],
          disclosures: [{ summary: ['exit 0'], body: tallLines(30, 'output') }],
        }));
      }
      return { json: body };
    });
    server.handle('GET', '/api/v1/sessions/s1/items/tool-card-1/detail', () => ({
      json: {
        status: 'full', stable_id: 'tool-card-1',
        entry: { tool_content: [], tool_input: { command: 'npm test' } },
        body: { kind: 'system', text: '' }, call: {}, diffs: [], terminal_outputs: [],
      },
    }));
    await openConversation(page);

    const card = page.getByTestId('tool-card');
    await card.evaluate(element => element.scrollIntoView({ block: 'center' }));
    const button = card.getByRole('button');
    const beforeTop = await button.evaluate(element => element.getBoundingClientRect().top);
    await button.click();
    await expect(page.getByTestId('tool-card-body')).toBeVisible();
    await expect(page.getByTestId('tool-card-body')).toContainText('output 30');
    const afterTop = await button.evaluate(element => element.getBoundingClientRect().top);
    expect(Math.abs(afterTop - beforeTop)).toBeLessThanOrEqual(2);
    // Expansion detached the reader: the pill is offering the end again.
    await expect(page.locator(PILL)).toBeVisible();
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

// Hard-won: 6b3a33337a: long inline tool output spread past the card's right edge.
test('long inline tool output stays inside its card, collapsed and expanded', async ({ browser }) => {
  const { context, page, guards } = await guardedPage(browser, { viewport: { width: 1280, height: 800 }, allowSignedOut401: true });
  try {
    const longLine = 'long output with spaces '.repeat(40);
    const longToken = 'unbroken/path/'.repeat(60);
    const title = `run ${longToken}`;
    server.setSnapshot(snapshot({
      sessions: [liveSession('s1', { title: 'Stream session' })],
      meta: { tool_output: 'inline', tool_output_lines: 5 },
    }));
    server.handle('GET', '/api/v1/conversations/s1', () => ({
      json: transcript({ entries: [transcriptEntry(50, {
        role: 'tool',
        label: title,
        tool_title: title,
        glyph: 'bash',
        stable_id: 'tool-card-wide',
        tool_status: 'failed',
        tool_preview: {
          head: [{ text: longLine }, { text: longToken }],
          omitted: 3,
          tail: [{ text: `    ${longLine}` }, { error: longToken }],
        },
        lines: [longLine],
        disclosures: [{ summary: [longToken], body: [longLine] }],
      })] }),
    }));
    server.handle('GET', '/api/v1/sessions/s1/items/tool-card-wide/detail', () => ({
      json: {
        status: 'unavailable', stable_id: 'tool-card-wide', unavailable_reason: longToken,
        summary: { kind: 'system', text: longLine },
      },
    }));
    await openConversation(page);

    // Content that leaves the card counts toward the card's scrollWidth;
    // content inside a block that scrolls or clips on its own does not.
    const card = page.getByTestId('tool-card');
    const overflow = () => card.evaluate(element => element.scrollWidth - element.clientWidth);
    await expect(page.getByTestId('tool-preview')).toBeVisible();
    expect(await overflow()).toBe(0);

    await card.getByRole('button').click();
    await expect(page.getByText('Full output is unavailable')).toBeVisible();
    expect(await overflow()).toBe(0);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('loading earlier messages prepends history without moving the anchor row', async ({ browser }) => {
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await page.clock.setFixedTime(new Date('2026-12-02T12:00:00Z'));
    const recordedAt = Date.parse('2026-11-25T09:00:00Z');
    server.handle('GET', '/api/v1/sessions/s1/history', () => ({
      json: {
        items: Array.from({ length: 5 }, (_, index) => ({
          stable_id: `hist-${index + 1}`,
          position: index + 1,
          role: 'Agent',
          text: tallLines(6, `history ${index + 1}`).join('\n'),
          recorded_at_ms: recordedAt + index * 1000,
        })),
        before: { position: 1, stable_id: 'hist-1' },
        frontier: 0,
      },
    }));
    await openConversation(page);
    await page.evaluate(selector => {
      const el = document.querySelector(selector);
      el.scrollTop = 0;
      el.dispatchEvent(new Event('scroll'));
    }, SCROLLER);

    // The first transcript row is the visible anchor just below the slot.
    const anchor = page.locator(`${ROWS} > *`).first();
    const beforeTop = await anchor.evaluate(element => element.getBoundingClientRect().top);
    await page.getByRole('button', { name: 'Load earlier messages' }).click();
    const history = page.getByLabel('Earlier messages');
    await expect(history).toContainText('history 5');
    const timestamp = await page.evaluate(ms => new Date(ms).toLocaleString([], {
      year: 'numeric', month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit',
    }), recordedAt);
    await expect(history.locator('time').first()).toHaveText(timestamp);
    const afterTop = await anchor.evaluate(element => element.getBoundingClientRect().top);
    expect(Math.abs(afterTop - beforeTop)).toBeLessThanOrEqual(4);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('a reply taller than the viewport pauses auto-follow and offers the jump pill', async ({ browser }) => {
  const { context, page, guards } = await guardedPage(browser, { viewport: PHONE, allowSignedOut401: true });
  try {
    await openConversation(page);
    // One large streamed chunk makes the active reply much taller than the viewport.
    streamMore(80);
    await expect(page.locator(ROWS)).toContainText('stream chunk 84');
    await expect(page.locator(PILL)).toBeVisible();
    await expect(page.locator(PILL)).toContainText('Streaming');

    const pausedTop = await page.evaluate(selector => document.querySelector(selector).scrollTop, SCROLLER);
    // More streaming: the reader stays where the reply started being readable.
    streamMore(20);
    await expect(page.locator(ROWS)).toContainText('stream chunk 104');
    const laterTop = await page.evaluate(selector => document.querySelector(selector).scrollTop, SCROLLER);
    expect(laterTop).toBe(pausedTop);

    // The pill re-attaches and jumps to the live end.
    await page.locator(PILL).click();
    await expect(page.locator(PILL)).toBeHidden();
    await expect.poll(() => page.evaluate(() => {
      const el = document.querySelector('[data-testid="conversation-scroll"]');
      return el.scrollHeight - el.scrollTop - el.clientHeight;
    })).toBeLessThan(4);
    await guards.assertClean();
  } finally {
    await context.close();
  }
});
