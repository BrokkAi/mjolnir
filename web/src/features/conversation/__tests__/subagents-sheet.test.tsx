import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import type { NativeAgent } from '../../../api/types';
import { jsonResponse, liveRow, mockFetch } from '../../../test-utils';
import { useSessionStore } from '../../../stores/useSessionStore';
import { configureLanguage } from '../../../l10n';
import { NativeAgentRow, SubagentsSheet } from '../SubagentsSheet';

afterEach(async () => {
  await configureLanguage('en');
  cleanup();
  useSessionStore.getState().handleSignedOut();
  vi.unstubAllGlobals();
});

it('loads child rows on demand and fetches another page', async () => {
  const { urls } = mockFetch({
    '/api/v1/viewer/sessions': url => {
      const cursor = new URL(url, 'http://localhost').searchParams.get('cursor');
      return jsonResponse(cursor === 'page-2'
        ? { sessions: [liveRow('child2', { attention: 'working', title: 'Second child' })], total: 2, has_more: false }
        : { sessions: [liveRow('child1', { attention: 'working', title: 'First child' })], total: 2, has_more: true, next_cursor: 'page-2' });
    },
  });
  render(<SubagentsSheet sessionId="parent" subagentSessionIds={['child1', 'child2']} onClose={() => {}} />);
  expect(await screen.findByText('First child')).toBeInTheDocument();
  expect(screen.queryByText('child2')).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'Load more' }));
  expect(await screen.findByText('Second child')).toBeInTheDocument();
  expect(urls().some(url => url.includes('cursor=page-2'))).toBe(true);
});

it('drops removed children even if the page remains cached', async () => {
  mockFetch({ '/api/v1/viewer/sessions': () => jsonResponse({ sessions: [liveRow('child1', { attention: 'working', title: 'Old child' })], total: 1, has_more: false }) });
  const view = render(<SubagentsSheet sessionId="parent" subagentSessionIds={['child1']} onClose={() => {}} />);
  expect(await screen.findByText('Old child')).toBeInTheDocument();
  view.rerender(<SubagentsSheet sessionId="parent" subagentSessionIds={[]} onClose={() => {}} />);
  expect(screen.queryByText('Old child')).not.toBeInTheDocument();
});

it('refreshes both loaded pages when a live child parks', async () => {
  useSessionStore.setState({ sessionsById: { child1: liveRow('child1', { attention: 'working', title: 'Live child' }) } });
  let calls = 0;
  mockFetch({ '/api/v1/viewer/sessions': url => {
    calls++;
    const second = new URL(url, 'http://localhost').searchParams.has('cursor');
    const row = second ? liveRow('child2', { attention: 'working', title: calls <= 2 ? 'Old page two' : 'Refreshed page two' }) : liveRow('child1', { attention: 'working', title: calls <= 2 ? 'Stale child' : 'Parked child' });
    return jsonResponse({ sessions: !second && calls > 2 ? [row, liveRow('child3', { attention: 'working', title: 'New parked child' })] : [row], total: 3, has_more: !second, ...(second ? {} : { next_cursor: 'page-2' }) });
  } });
  const view = render(<SubagentsSheet sessionId="parent" subagentSessionIds={['child1', 'child2']} onClose={() => {}} />);
  fireEvent.click(await screen.findByRole('button', { name: 'Load more' }));
  expect(await screen.findByText('Old page two')).toBeInTheDocument();
  act(() => useSessionStore.setState(state => ({ sessionsById: {}, childCatalogEpochs: { ...state.childCatalogEpochs, parent: (state.childCatalogEpochs.parent ?? 0) + 1 } })));
  view.rerender(<SubagentsSheet sessionId="parent" subagentSessionIds={['child1', 'child2', 'child3']} onClose={() => {}} />);
  expect(await screen.findByText('Parked child')).toBeInTheDocument();
  expect(screen.getByText('Refreshed page two')).toBeInTheDocument();
  expect(screen.getByText('New parked child')).toBeInTheDocument();
  expect(calls).toBe(4);
});

it.each([
  ['fr', ['Vous', 'Assistant', 'Message', 'Réflexion', 'Outil', 'Terminal', 'Plan', 'Proposition de plan', 'Système']],
  ['es', ['Tú', 'Asistente', 'Mensaje', 'Razonamiento', 'Herramienta', 'Terminal', 'Plan', 'Propuesta de plan', 'Sistema']],
  ['pt-BR', ['Você', 'Assistente', 'Mensagem', 'Raciocínio', 'Ferramenta', 'Terminal', 'Plano', 'Proposta de plano', 'Sistema']],
])('names every role of a native sub-agent\u2019s history in %s', async (language, labels) => {
  await configureLanguage(language);
  // Every core.TranscriptRole.
  const roles = ['user', 'agent', 'message', 'thought', 'tool', 'terminal', 'plan', 'plan_proposal', 'system'];
  mockFetch({
    '/api/v1/sessions/parent/native-agents/native-1/history': () => jsonResponse({
      generation: 1,
      items: roles.map((role, position) => ({ stable_id: `row-${position}`, tool_detail_trimmed: false, position, role, text: `body ${position}` })),
      has_more: false,
    }),
  });
  const agent: NativeAgent = { session_id: 'native-1', name: 'Scout', state: 'completed', availability: 'available' } as NativeAgent;
  render(<NativeAgentRow agent={agent} ownerSessionId="parent" />);
  fireEvent.click(screen.getByRole('button', { name: /Scout/ }));
  for (const [position, label] of labels.entries()) {
    const text = await screen.findByText(`body ${position}`);
    expect(text.previousElementSibling).toHaveTextContent(new RegExp(`^${label}$`));
  }
});
