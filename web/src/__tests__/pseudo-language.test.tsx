import { cleanup, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from '../App';
import { activeLanguage, configureLanguage, registerCatalog } from '../l10n';
import { PSEUDO_LANGUAGE, pseudoCatalog, pseudoText } from '../l10n/__tests__/pseudo';
import { useSessionStore } from '../stores/useSessionStore';
import { useTranscriptStore } from '../stores/useTranscriptStore';
import { useUiStore } from '../stores/useUiStore';
import { FakeEventSource, flush, jsonResponse, liveRow, loadScreens, mockFetch, snapshot } from '../test-utils';

// The viewer drawn in the pseudo-language (src/l10n/__tests__/pseudo.ts): every
// message of the catalogs is marked, so a word left outside the marks is text
// that bypassed the catalogs. The names and numbers the fixtures supply are
// data, not messages, and are listed here.
// The row liveRow supplies names its profile, target and place (p1, t1, local).
const DATA = ['Fix the build', 'Mjolnir', 'Session one', 'alpha-profile', 'p1', 't1', 'local'];
// The usage chart labels its hours with the clock, in the browser's format ("10 PM").
const CLOCK = /\b\d{1,2}(?::\d{2})? ?(?:AM|PM)\b/g;

const HOUR = 3_600_000;
const start = Math.floor(Date.now() / HOUR) * HOUR - 23 * HOUR;
const usage = {
  since_ms: start,
  until_ms: Date.now(),
  hours: Array.from({ length: 24 }, (_, i) => ({ start_ms: start + i * HOUR, known_cost_usd_ticks: 100, has_unknown_cost: false })),
  profiles: ['alpha-profile'],
  sessions: [
    {
      session_id: 's1',
      title: 'Session one',
      profile: 'alpha-profile',
      suspended: false,
      subagent_count: 0,
      models: [],
      coverage: { recorded_turns: 1, full_turn_reports: 1 },
      cost_usd_ticks: { Ok: 0 },
    },
  ],
  cost_usd_ticks: { Ok: 0 },
  role_changes: [],
  quota_usage: [{ profile: 'alpha-profile', consumed_basis_points: 100, covered_seconds: 6048, monthly_price_usd: 100, partial: false }],
};

beforeAll(loadScreens, 60_000);

beforeEach(() => {
  FakeEventSource.reset();
  vi.stubGlobal('EventSource', FakeEventSource);
  location.hash = '';
  registerCatalog(pseudoCatalog());
});

afterEach(async () => {
  cleanup();
  useSessionStore.getState().handleSignedOut();
  useTranscriptStore.getState().clearAll();
  useUiStore.setState({ layers: [], toasts: [], drawerOpen: false });
  vi.unstubAllGlobals();
  await configureLanguage('en');
});

/** The text a person reads outside the marks of a message: what is left once every `[…]` group, innermost first, and every known fixture value is removed. */
function outsideTheMarks(text: string): string {
  let rest = text.replace(CLOCK, '');
  for (const value of DATA) rest = rest.split(value).join('');
  for (let previous = ''; previous !== rest; ) {
    previous = rest;
    rest = rest.replace(/\[[^[\]]*\]/g, '');
  }
  return /\p{L}/u.test(rest) ? rest.trim() : '';
}

/** Every piece of text on screen that is not a marked message: text nodes, and the attributes read aloud or shown on hover. */
function unmarkedText(root: HTMLElement): string[] {
  const found: string[] = [];
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  for (let node = walker.nextNode(); node; node = walker.nextNode()) {
    const text = outsideTheMarks(node.textContent ?? '');
    if (text) found.push(`text ${JSON.stringify(text)}`);
  }
  for (const element of root.querySelectorAll('[aria-label], [title], [placeholder], [alt]')) {
    for (const name of ['aria-label', 'title', 'placeholder', 'alt']) {
      const text = outsideTheMarks(element.getAttribute(name) ?? '');
      if (text) found.push(`${name} ${JSON.stringify(text)} on <${element.tagName.toLowerCase()}>`);
    }
  }
  return found;
}

describe('the viewer in the pseudo-language', () => {
  for (const [name, hash, heading] of [
    ['Sessions', '', 'Workspaces'],
    ['Priority', '#priority', 'Priority'],
    ['Targets', '#targets', 'Targets'],
    ['Usage Dashboard', '#usage', 'Usage Dashboard'],
    ['Quota', '#quota', 'Quota'],
  ] as const) {
    it(`draws ${name} with every message marked`, async () => {
      mockFetch({
        '/api/v1/usage/report': () => jsonResponse(usage),
        '/api/v1/snapshot': () =>
          jsonResponse(snapshot([liveRow('s1', { title: 'Fix the build' })], { meta: { language: PSEUDO_LANGUAGE } })),
      });
      location.hash = hash;
      render(<App />);
      // The snapshot names the language, as a daemon's does.
      await waitFor(() => expect(activeLanguage()).toBe(PSEUDO_LANGUAGE));
      await screen.findAllByRole('navigation');
      // Each screen loads on its own; scan it once its heading is drawn, besides the phone header's.
      await waitFor(() => expect(screen.getAllByRole('heading', { name: pseudoText(heading) }).length).toBeGreaterThan(1));
      await flush();
      expect(unmarkedText(document.body)).toEqual([]);
    });
  }
});
