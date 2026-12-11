// Elicitation card on a phone viewport: one scroll container, rendered
// Markdown and previews, full-width options,
// and exact respond-elicitation payloads for the three companion roles.

const { test, expect } = require('@playwright/test');
const {
  PHONE,
  startServer,
  installCommonRoutes,
  guardedPage,
  signIn,
  expectNoHorizontalOverflow,
  postedActions,
} = require('./spec-helpers');
const { snapshot, liveSession } = require('./fixtures');

const ALONGSIDE = '\u001falongside';

let server;

function markdownSelectRequest(overrides = {}) {
  return {
    id: 'el-1',
    title: 'Choose an approach',
    message: '**Which approach** should the agent take?\n\n- fast\n- safe\n\nSee `plan.md` first.',
    description: 'Pick *exactly one* option.',
    fields: [
      {
        id: 'choice',
        kind: 'single_select',
        title: 'Approach',
        description: 'This decides **everything** downstream.',
        required: true,
        options: [
          { value: 'fast', title: 'Fast path via verify_every_step_twice_before_merging_into_release', description: 'Uses the `cache` aggressively' },
          {
            value: 'safe',
            title: 'Safe path (Recommended)',
            description: 'Checks *every* step twice',
            preview: 'diff --git a/plan.md b/plan.md\n+verify each step',
          },
        ],
      },
      {
        id: 'custom',
        kind: 'text',
        title: 'Custom approach',
        required: false,
        custom_answer_for: 'choice',
      },
    ],
    ...overrides,
  };
}

function snapshotWith(request) {
  return snapshot({
    sessions: [liveSession('s1', { title: 'Asking session', pending_elicitations: [request] })],
  });
}

async function openAskingConversation(page) {
  await signIn(page, server);
  await page.getByTestId('session-card-s1').getByRole('button', { name: 'Asking session', exact: true }).click();
  // The pending request appears above the composer.
  await expect(page.getByTestId('elicitation-inline-card')).toBeVisible();
}

function elicitationResponses() {
  return postedActions(server).filter(body => body && body.action === 'respond-elicitation');
}

test.beforeAll(async () => {
  server = await startServer();
  installCommonRoutes(server);
});

test.afterAll(async () => {
  await server.close();
});

test.beforeEach(() => {
  server.log.length = 0;
});

test('the card is one scroll container with rendered Markdown, previews and wide options', async ({ browser }) => {
  server.setSnapshot(snapshotWith(markdownSelectRequest()));
  const { context, page, guards } = await guardedPage(browser, {
    viewport: PHONE,
    allowSignedOut401: true,
  });
  try {
    await openAskingConversation(page);
    const dialog = page.getByTestId('elicitation-inline-card');

    await expect(dialog.getByRole('heading', { name: 'Choose an approach' })).toBeVisible();
    // The prompt renders as Markdown: bold, a list and inline code.
    await expect(dialog.locator('strong', { hasText: 'Which approach' })).toBeVisible();
    await expect(dialog.locator('ul li', { hasText: 'fast' }).first()).toBeVisible();
    await expect(dialog.locator('code', { hasText: 'plan.md' }).first()).toBeVisible();
    // Option descriptions render Markdown too, and the preview block is present.
    await expect(dialog.locator('em', { hasText: 'every' })).toBeVisible();
    await expect(dialog.locator('pre code', { hasText: 'diff --git' })).toBeVisible();
    await expect(dialog.getByText('Recommended')).toBeVisible();

    // The card itself is the one vertical scrollport; code previews may
    // scroll horizontally.
    const scrollables = await dialog.evaluate(root =>
      [root, ...root.querySelectorAll('*')]
        .filter(element => element.tagName !== 'PRE' && /(auto|scroll)/.test(getComputedStyle(element).overflowY))
        .map(element => element.getAttribute('data-testid') || element.tagName),
    );
    expect(scrollables).toEqual(['elicitation-inline-card']);

    // Full-width tappable options on a 390px phone.
    for (const name of ['Fast path', 'Safe path']) {
      const box = await dialog.locator('label', { hasText: name }).first().boundingBox();
      expect(box).toBeTruthy();
      expect(box.width).toBeGreaterThan(280);
    }
    await expectNoHorizontalOverflow(page);

    // A zoomed-in browser or a short pane leaves the card little height; it
    // takes what the conversation has left, and scrolling it reaches the actions.
    await page.setViewportSize({ width: 844, height: 200 });
    const confirm = dialog.getByRole('button', { name: 'Confirm selection' });
    await confirm.scrollIntoViewIfNeeded();
    await expect(confirm).toBeInViewport({ ratio: 1 });
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('submitting an Alternative answer sends only the companion text', async ({ browser }) => {
  server.setSnapshot(snapshotWith(markdownSelectRequest()));
  const { context, page, guards } = await guardedPage(browser, {
    viewport: PHONE,
    allowSignedOut401: true,
  });
  try {
    await openAskingConversation(page);
    const dialog = page.getByTestId('elicitation-inline-card');
    await dialog.locator('label', { hasText: 'Custom approach' }).click();
    await dialog.locator('textarea').fill('a third way');
    await dialog.getByRole('button', { name: 'Confirm selection' }).click();

    await expect.poll(() => elicitationResponses().length).toBe(1);
    expect(elicitationResponses()[0]).toEqual({
      action: 'respond-elicitation',
      session_id: 's1',
      elicitation_id: 'el-1',
      response: { action: 'accept', content: { custom: 'a third way' } },
    });
    // The answered request leaves the conversation.
    await expect(page.getByTestId('elicitation-inline-card')).toBeHidden();
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('submitting an Alongside answer sends the pick and the companion text', async ({ browser }) => {
  server.setSnapshot(
    snapshotWith(
      markdownSelectRequest({
        id: 'el-2',
        fields: [
          {
            id: 'mode',
            kind: 'single_select',
            title: 'Mode',
            required: true,
            options: [
              { value: 'x', title: 'Mode X' },
              { value: 'y', title: 'Mode Y' },
            ],
          },
          {
            id: 'extra',
            kind: 'text',
            title: 'Extra detail',
            required: false,
            custom_answer_for: 'mode',
            custom_answer_option: ALONGSIDE,
          },
        ],
      }),
    ),
  );
  const { context, page, guards } = await guardedPage(browser, {
    viewport: PHONE,
    allowSignedOut401: true,
  });
  try {
    await openAskingConversation(page);
    const dialog = page.getByTestId('elicitation-inline-card');
    // The Alongside textarea rides beside the pick without choosing "Other".
    await dialog.locator('textarea').fill('ride along note');
    await dialog.locator('label', { hasText: 'Mode Y' }).click();
    await dialog.getByRole('button', { name: 'Confirm selection' }).click();

    await expect.poll(() => elicitationResponses().length).toBe(1);
    expect(elicitationResponses()[0]).toEqual({
      action: 'respond-elicitation',
      session_id: 's1',
      elicitation_id: 'el-2',
      response: { action: 'accept', content: { mode: 'y', extra: 'ride along note' } },
    });
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('submitting a Detail companion answer sends the option and its detail', async ({ browser }) => {
  server.setSnapshot(
    snapshotWith(
      markdownSelectRequest({
        id: 'el-3',
        fields: [
          {
            id: 'target',
            kind: 'single_select',
            title: 'Target',
            required: true,
            options: [
              { value: 'opt-a', title: 'Option A' },
              { value: 'opt-b', title: 'Option B' },
            ],
          },
          {
            id: 'note',
            kind: 'text',
            title: 'Detail for option B',
            required: false,
            custom_answer_for: 'target',
            custom_answer_option: 'opt-b',
          },
        ],
      }),
    ),
  );
  const { context, page, guards } = await guardedPage(browser, {
    viewport: PHONE,
    allowSignedOut401: true,
  });
  try {
    await openAskingConversation(page);
    const dialog = page.getByTestId('elicitation-inline-card');
    // The detail textarea only appears once its option is picked.
    await expect(dialog.locator('textarea')).toHaveCount(0);
    await dialog.locator('label', { hasText: 'Option B' }).click();
    await dialog.locator('textarea').fill('why option b');
    await dialog.getByRole('button', { name: 'Confirm selection' }).click();

    await expect.poll(() => elicitationResponses().length).toBe(1);
    expect(elicitationResponses()[0]).toEqual({
      action: 'respond-elicitation',
      session_id: 's1',
      elicitation_id: 'el-3',
      response: { action: 'accept', content: { target: 'opt-b', note: 'why option b' } },
    });
    await guards.assertClean();
  } finally {
    await context.close();
  }
});

test('a failed shortcut and a step change bring what they show into view', async ({ browser }) => {
  const longSelect = (id, title) => ({
    id,
    kind: 'single_select',
    title,
    required: true,
    options: Array.from({ length: 12 }, (_, index) => ({
      value: `${id}${index + 1}`,
      title: `${title} choice ${index + 1}`,
      description: 'A description long enough to give every option a second line on a phone.',
    })),
  });
  server.setSnapshot(snapshotWith(markdownSelectRequest({
    fields: [longSelect('first', 'First'), longSelect('second', 'Second')],
  })));
  const { context, page, guards } = await guardedPage(browser, {
    viewport: PHONE,
    allowSignedOut401: true,
  });
  try {
    await openAskingConversation(page);
    const dialog = page.getByTestId('elicitation-inline-card');
    // Ctrl+Enter at the top of the card with nothing picked fails; its message
    // sits with the actions below the twelve choices.
    await dialog.focus();
    await page.keyboard.press('Control+Enter');
    const failure = dialog.getByText('Answer the highlighted field before continuing.');
    await expect(failure).toBeInViewport({ ratio: 1 });
    await expect(failure).toBeFocused();

    await dialog.locator('label', { hasText: 'First choice 1' }).first().click();
    // Next sits at the end of the card, below the twelve choices.
    await dialog.getByRole('button', { name: 'Next' }).click();

    const stepLine = dialog.getByText('Step 2 of 2');
    await expect(stepLine).toBeInViewport({ ratio: 1 });
    await expect(dialog.locator('label', { hasText: 'Second choice 1' }).first()).toBeInViewport();
    expect(await page.evaluate(() => document.activeElement?.textContent ?? '')).toContain('Step 2 of 2');
    await guards.assertClean();
  } finally {
    await context.close();
  }
});
