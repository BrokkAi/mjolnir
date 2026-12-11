import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  ElicitationField,
  ElicitationRequest,
  ViewerSession,
} from '../../../api/types';
import { ALONGSIDE_OPTION } from '../../../api/types';
import { useSessionStore } from '../../../stores/useSessionStore';
import { useUiStore } from '../../../stores/useUiStore';
import { liveRow, mockFetch } from '../../../test-utils';
import { ElicitationHost } from '../ElicitationHost';
import { clearAllElicitationDrafts, elicitationDraftKey } from '../elicitationDrafts';

const originalMatchMedia = window.matchMedia;

function setViewport(desktop: boolean) {
  window.matchMedia = ((query: string) => ({
    matches: query.includes('min-width: 640px') ? desktop : false,
    media: query,
    onchange: null,
    addEventListener: () => {},
    removeEventListener: () => {},
    addListener: () => {},
    removeListener: () => {},
    dispatchEvent: () => false,
  })) as unknown as typeof window.matchMedia;
}

function request(fields: ElicitationField[], overrides: Partial<ElicitationRequest> = {}): ElicitationRequest {
  return {
    id: 'e1',
    message: 'Choose how to continue.',
    fields,
    ...overrides,
  };
}

function sessionFor(elicitation: ElicitationRequest, overrides: Partial<ViewerSession> = {}): ViewerSession {
  return liveRow('s1', {
    pending_elicitations: [elicitation],
    ...overrides,
  });
}

function actionCalls(calls: { url: string; init?: RequestInit }[]) {
  return calls
    .filter(call => call.url === '/api/v1/actions')
    .map(call => JSON.parse(String(call.init?.body)) as Record<string, unknown>);
}

beforeEach(() => {
  sessionStorage.clear();
  setViewport(true);
  useSessionStore.getState().handleSignedOut();
  useUiStore.setState({ layers: [], elicitationSubmissions: {} });
});

afterEach(() => {
  cleanup();
  window.matchMedia = originalMatchMedia;
  vi.unstubAllGlobals();
});

describe('elicitation rendering', () => {
  it('renders the prompt and option descriptions as Markdown and a full preview with one scrollport', () => {
    const preview = Array.from({ length: 9 }, (_, index) => `preview line ${index + 1}`).join('\n');
    const elicitation = request(
      [
        {
          id: 'choice',
          title: 'Pick one',
          kind: 'single_select',
          required: false,
          options: [
            {
              value: 'a',
              title: 'Alpha (Recommended)',
              description: '**Descriptive** option',
              preview,
            },
          ],
        },
      ],
      {
        message: '**Bold prompt** with [a link](https://example.com).',
        description: '## Details heading',
      },
    );
    mockFetch({});
    render(<ElicitationHost session={sessionFor(elicitation)} />);

    expect(screen.getByText('Bold prompt')).toBeInTheDocument();
    expect(screen.getByRole('link', { name: 'a link' })).toHaveAttribute(
      'href',
      'https://example.com',
    );
    expect(screen.getByText('Descriptive')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Details heading' })).toBeInTheDocument();
    expect(screen.getByRole('radio', { name: /Alpha/ })).toHaveAccessibleDescription('Descriptive option');
    expect(screen.getByText('Recommended')).toBeInTheDocument();
    expect(screen.getByText(/preview line 1/)).toBeInTheDocument();

    const expand = screen.getByRole('button', { name: 'Expand preview' });
    fireEvent.click(expand);
    expect(screen.getByRole('button', { name: 'Collapse preview' })).toBeInTheDocument();
    // Toggling the preview must not select the option it lives inside.
    expect(screen.getByRole('radio', { name: /Alpha/ })).not.toBeChecked();

    const bodies = screen.getAllByTestId('elicitation-sheet-body');
    expect(bodies).toHaveLength(1);
    expect(bodies[0].className).toContain('overflow-y-auto');
    expect(bodies[0].className).toContain('overscroll-contain');
    let ancestor = bodies[0].parentElement;
    while (ancestor && ancestor !== document.body) {
      expect(ancestor.className).not.toContain('overflow-y-auto');
      ancestor = ancestor.parentElement;
    }
  });

  it('bounds the inline desktop card so its body scrolls inside one scrollport', () => {
    const options = Array.from({ length: 40 }, (_, index) => ({
      value: `o${index}`,
      title: `Option ${index}`,
    }));
    const elicitation = request([
      { id: 'choice', title: 'Pick one', kind: 'single_select', required: false, options },
    ]);
    mockFetch({});
    render(<ElicitationHost session={sessionFor(elicitation)} />);

    const card = screen.getByTestId('elicitation-inline-card');
    expect(card.className).toMatch(/max-h-\[min\(70dvh,calc\(100dvh-13rem\)\)\]/);
    expect(card.className).toContain('overflow-hidden');
    expect(card.className).not.toContain('overflow-y-auto');
    expect(card).toContainElement(screen.getByTestId('elicitation-sheet-body'));
  });

  it('opens the full-height sheet once on a phone and collapses to the dock without losing the draft', async () => {
    setViewport(false);
    const elicitation = request([
      { id: 'name', title: 'Name', kind: 'text', required: true },
    ]);
    mockFetch({});
    const view = render(<ElicitationHost session={sessionFor(elicitation)} />);

    expect(screen.getByTestId('elicitation-dock')).toBeInTheDocument();
    expect(await screen.findByRole('dialog')).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText(/Name/), { target: { value: 'Grace' } });

    fireEvent.click(screen.getByRole('button', { name: 'Peek transcript' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(screen.getByTestId('elicitation-dock')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Answer' }));
    expect(await screen.findByRole('dialog')).toBeInTheDocument();
    expect(screen.getByLabelText(/Name/)).toHaveValue('Grace');
    expect(sessionStorage.getItem('mj-elicit:s1:e1')).toBeTruthy();

    view.unmount();
    render(<ElicitationHost session={sessionFor(elicitation)} />);
    expect(await screen.findByRole('dialog')).toBeInTheDocument();
    expect(screen.getByLabelText(/Name/)).toHaveValue('Grace');
    expect(document.body.className).toBe('');
  });

  it('does not auto-open on a phone when autoOpenPhone is false, until Answer is tapped', async () => {
    setViewport(false);
    const elicitation = request([
      { id: 'name', title: 'Name', kind: 'text', required: true },
    ]);
    mockFetch({});
    render(<ElicitationHost session={sessionFor(elicitation)} autoOpenPhone={false} />);

    expect(screen.getByTestId('elicitation-dock')).toBeInTheDocument();
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Answer' }));
    expect(await screen.findByRole('dialog')).toBeInTheDocument();
    expect(screen.getByLabelText(/Name/)).toBeInTheDocument();
  });

  it('closes an open modal sheet when the published requestId changes to a newer request', async () => {
    setViewport(false);
    const first = request(
      [{ id: 'choice', title: 'Approve', kind: 'single_select', required: true, options: [{ value: 'yes', title: 'Allow' }] }],
      { id: 'perm-1', message: 'Run git status?' },
    );
    const second = request(
      [{ id: 'choice', title: 'Approve', kind: 'single_select', required: true, options: [{ value: 'yes', title: 'Allow' }] }],
      { id: 'perm-2', message: 'Run rm -rf /tmp/demo?' },
    );
    mockFetch({});
    const view = render(
      <ElicitationHost
        session={liveRow('s1', { pending_elicitations: [first] })}
        autoOpenPhone={false}
        requestId="perm-1"
      />,
    );

    fireEvent.click(screen.getByRole('button', { name: 'Answer' }));
    expect(await screen.findByRole('dialog')).toHaveTextContent('Run git status?');

    // A second request arrives and becomes the published request while perm-1 is still pending.
    view.rerender(
      <ElicitationHost
        session={liveRow('s1', { pending_elicitations: [first, second] })}
        autoOpenPhone={false}
        requestId="perm-2"
      />,
    );

    // The sheet closes instead of swapping perm-2 under the operator's open modal.
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expect(screen.getByTestId('elicitation-dock')).toHaveTextContent('Run rm -rf /tmp/demo?');
  });

  it('auto-opens the second already-queued request on a phone after submitting the first', async () => {
    setViewport(false);
    const first = request(
      [{ id: 'choice', title: 'Approve', kind: 'single_select', required: false, options: [{ value: 'yes', title: 'Allow' }] }],
      { id: 'q1', message: 'First question?' },
    );
    const second = request(
      [{ id: 'choice', title: 'Approve', kind: 'single_select', required: false, options: [{ value: 'yes', title: 'Allow' }] }],
      { id: 'q2', message: 'Second question?' },
    );
    mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<ElicitationHost session={liveRow('s1', { pending_elicitations: [first, second] })} />);

    expect(await screen.findByRole('dialog')).toHaveTextContent('First question?');
    fireEvent.click(screen.getByRole('radio', { name: /Allow/ }));
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));

    await waitFor(() => expect(screen.getByRole('dialog')).toHaveTextContent('Second question?'));
  });
});

describe('elicitation companion roles', () => {
  function renderOne(fields: ElicitationField[]) {
    const fetchMock = mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(<ElicitationHost session={sessionFor(request(fields))} />);
    return fetchMock;
  }

  it('treats an absent custom_answer_option as an Alternative that replaces the pick', async () => {
    const fetchMock = renderOne([
      {
        id: 'q',
        title: 'Question',
        kind: 'single_select',
        required: false,
        options: [
          { value: 'a', title: 'Option A' },
          { value: 'b', title: 'Option B' },
        ],
      },
      {
        id: 'q_other',
        title: 'Other answer',
        kind: 'text',
        required: false,
        custom_answer_for: 'q',
      },
    ]);

    expect(screen.queryByRole('textbox', { name: 'Other answer' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('radio', { name: /Other answer/ }));
    const textarea = await screen.findByRole('textbox', { name: 'Other answer' });
    fireEvent.change(textarea, { target: { value: 'my own answer' } });
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));

    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toEqual({
      action: 'respond-elicitation',
      session_id: 's1',
      elicitation_id: 'e1',
      response: { action: 'accept', content: { q_other: 'my own answer' } },
    });
  });

  it('renders an Alongside companion beside any pick and sends both values', async () => {
    const fetchMock = renderOne([
      {
        id: 'q',
        title: 'Question',
        kind: 'single_select',
        required: false,
        options: [
          { value: 'a', title: 'Option A' },
          { value: 'b', title: 'Option B' },
        ],
      },
      {
        id: 'q_note',
        title: 'Add a note',
        kind: 'text',
        required: false,
        custom_answer_for: 'q',
        custom_answer_option: ALONGSIDE_OPTION,
      },
    ]);

    const note = screen.getByRole('textbox', { name: 'Add a note' });
    fireEvent.change(note, { target: { value: 'extra detail' } });
    fireEvent.click(screen.getByRole('radio', { name: /Option A/ }));
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));

    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toMatchObject({
      response: {
        action: 'accept',
        content: { q: 'a', q_note: 'extra detail' },
      },
    });
  });

  it('reveals a Detail companion only for its option and sends it with that option', async () => {
    const fetchMock = renderOne([
      {
        id: 'q',
        title: 'Question',
        kind: 'single_select',
        required: false,
        options: [
          { value: 'a', title: 'Option A' },
          { value: 'b', title: 'Option B' },
        ],
      },
      {
        id: 'q_detail',
        title: 'Why B?',
        kind: 'text',
        required: false,
        custom_answer_for: 'q',
        custom_answer_option: 'b',
      },
    ]);

    expect(screen.queryByRole('textbox', { name: 'Why B?' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('radio', { name: /Option B/ }));
    fireEvent.change(await screen.findByRole('textbox', { name: 'Why B?' }), {
      target: { value: 'because B' },
    });
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));

    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toMatchObject({
      response: {
        action: 'accept',
        content: { q: 'b', q_detail: 'because B' },
      },
    });
  });
});

describe('elicitation validation and payloads', () => {
  it('validates required, numeric, and multi-select limits before dispatching', async () => {
    const fetchMock = mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    const elicitation = request([
      { id: 'name', title: 'Name', kind: 'text', required: true },
      { id: 'age', title: 'Age', kind: 'integer', required: true, minimum: 5 },
      {
        id: 'tags',
        title: 'Tags',
        kind: 'multi_select',
        required: false,
        min_items: 2,
        options: [
          { value: 'x', title: 'X tag' },
          { value: 'y', title: 'Y tag' },
        ],
      },
      { id: 'ratio', title: 'Ratio', kind: 'number', required: false, maximum: 10 },
    ]);
    render(<ElicitationHost session={sessionFor(elicitation)} />);

    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    expect(await screen.findByText('Name is required.')).toBeInTheDocument();
    expect(actionCalls(fetchMock.calls)).toHaveLength(0);

    fireEvent.change(screen.getByLabelText(/Name/), { target: { value: 'Ada' } });
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    fireEvent.change(screen.getByLabelText(/Age/), { target: { value: '2' } });
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    expect(await screen.findByText('Age must be at least 5.')).toBeInTheDocument();

    fireEvent.change(screen.getByLabelText(/Age/), { target: { value: '7' } });
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: /X tag/ }));
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    expect(await screen.findByText('Tags needs at least 2 selections.')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('checkbox', { name: /Y tag/ }));
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    fireEvent.change(screen.getByLabelText(/Ratio/), { target: { value: '11' } });
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    expect(await screen.findByText('Ratio must be at most 10.')).toBeInTheDocument();
    expect(actionCalls(fetchMock.calls)).toHaveLength(0);

    fireEvent.change(screen.getByLabelText(/Ratio/), { target: { value: '2.5' } });
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
  });

  it('sends the exact accept payload, then clears its draft', async () => {
    const fetchMock = mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    const elicitation = request([
      { id: 'name', title: 'Name', kind: 'text', required: true },
      {
        id: 'choice',
        title: 'Choice',
        kind: 'single_select',
        required: true,
        default: 'a',
        options: [
          { value: 'a', title: 'A' },
          { value: 'b', title: 'B' },
        ],
      },
      {
        id: 'tags',
        title: 'Tags',
        kind: 'multi_select',
        required: false,
        options: [
          { value: 'x', title: 'X' },
          { value: 'y', title: 'Y' },
        ],
      },
      { id: 'flag', title: 'Flag', kind: 'boolean', required: false, default: false },
      { id: 'count', title: 'Count', kind: 'integer', required: false, minimum: 1, maximum: 10 },
      { id: 'ratio', title: 'Ratio', kind: 'number', required: false },
    ]);
    render(<ElicitationHost session={sessionFor(elicitation)} />);

    fireEvent.change(screen.getByLabelText(/Name/), { target: { value: 'Grace' } });
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    fireEvent.click(screen.getByRole('radio', { name: /A/ }));
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: /X/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: /Y/ }));
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'No' })); // Flag -> true
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    fireEvent.change(screen.getByLabelText(/Count/), { target: { value: '7' } });
    fireEvent.click(screen.getByRole('button', { name: /Next/ }));
    fireEvent.change(screen.getByLabelText(/Ratio/), { target: { value: '2.5' } });
    fireEvent.click(screen.getByRole('button', { name: /Confirm selection/ }));

    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toEqual({
      action: 'respond-elicitation',
      session_id: 's1',
      elicitation_id: 'e1',
      response: {
        action: 'accept',
        content: {
          name: 'Grace',
          choice: 'a',
          tags: ['x', 'y'],
          flag: true,
          count: 7,
          ratio: 2.5,
        },
      },
    });
    expect(sessionStorage.getItem('mj-elicit:s1:e1')).toBeNull();
  });

  it('submits decline and cancel exactly', async () => {
    let fetchMock = mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    const first = render(
      <ElicitationHost session={sessionFor(request([{ id: 'name', title: 'Name', kind: 'text', required: false }]))} />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Decline' }));
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toMatchObject({
      action: 'respond-elicitation',
      response: { action: 'decline' },
    });
    first.unmount();
    vi.unstubAllGlobals();

    fetchMock = mockFetch({
      '/api/v1/actions': () => new Response(null, { status: 202 }),
    });
    render(
      <ElicitationHost session={sessionFor(request([{ id: 'name', title: 'Name', kind: 'text', required: false }], { id: 'e2' }))} />,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toMatchObject({
      action: 'respond-elicitation',
      response: { action: 'cancel' },
    });
  });
});

describe('unified card selection', () => {
  it('uses one native radio group including custom and options beyond nine', () => {
    const options = Array.from({ length: 11 }, (_, i) => ({ value: `v${i}`, title: `Option ${i + 1}` }));
    const elicitation = request([
      { id: 'choice', title: 'Choice', kind: 'single_select', required: false, options },
      { id: 'other', title: 'Write another answer', kind: 'text', required: false, custom_answer_for: 'choice' },
    ]);
    mockFetch({});
    render(<ElicitationHost session={sessionFor(elicitation)} />);
    const radios = screen.getAllByRole('radio') as HTMLInputElement[];
    expect(radios).toHaveLength(12);
    expect(radios.every(radio => radio.name === radios[0].name && radio.name !== '')).toBe(true);
    expect(screen.getByRole('radio', { name: /Option 11/ })).not.toBeChecked();
    expect(screen.getByRole('radio', { name: /Write another answer/ })).not.toBeChecked();
  });

  it('preserves and submits an explicit optional question default', async () => {
    const fetchMock = mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    const elicitation = request([{ id: 'choice', title: 'Choice', kind: 'single_select', required: false, default: 'b', options: [{ value: 'a', title: 'Alpha' }, { value: 'b', title: 'Beta' }] }]);
    render(<ElicitationHost session={sessionFor(elicitation)} />);
    expect(screen.getByRole('radio', { name: /Beta/ })).toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: 'Confirm selection' }));
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toMatchObject({ response: { action: 'accept', content: { choice: 'b' } } });
  });

  it('requires an explicit permission selection and keeps preview controls separate', async () => {
    const fetchMock = mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    const permission = request([{ id: 'choice', title: 'Permission', kind: 'single_select', required: true,
      default: 'yes', options: [{ value: 'yes', title: 'Allow (Recommended)', preview: 'line\n'.repeat(10) }] }],
      { tool_permission: { skip: true } });
    render(<ElicitationHost session={sessionFor(permission)} />);
    const option = screen.getByRole('radio', { name: /Allow/ });
    const confirm = screen.getByRole('button', { name: 'Confirm selection' });
    expect(option).not.toBeChecked();
    expect(confirm).toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: 'Expand preview' }));
    expect(option).not.toBeChecked();
    fireEvent.keyDown(option, { key: '1', ctrlKey: true });
    expect(option).toBeChecked();
    expect(actionCalls(fetchMock.calls)).toHaveLength(0);
    fireEvent.click(confirm);
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toMatchObject({ response: { action: 'accept', content: { choice: 'yes' } } });
  });
});

describe('request queue', () => {
  it('shows the queue count and advances sequentially when the first request is answered', async () => {
    const first = request([{ id: 'c', title: 'Choice', kind: 'single_select', required: true, options: [{ value: 'a', title: 'Alpha' }] }], { id: 'first', message: 'First request' });
    const second = request([{ id: 'c', title: 'Choice', kind: 'single_select', required: true, options: [{ value: 'b', title: 'Beta' }] }], { id: 'second', message: 'Second request' });
    const fetchMock = mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    render(<ElicitationHost session={liveRow('s1', { pending_elicitations: [first, second] })} />);
    expect(screen.getByText('1 of 2')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Next request' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Previous request' })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Expand' }));
    expect(screen.getByRole('dialog')).toHaveTextContent('First request');
    expect(screen.getByRole('dialog')).toHaveTextContent('1 of 2');
    fireEvent.keyDown(screen.getByRole('radio', { name: /Alpha/ }), { key: '1', metaKey: true });
    expect(screen.getByRole('radio', { name: /Alpha/ })).toBeChecked();
    fireEvent.keyDown(screen.getByRole('radio', { name: /Alpha/ }), { key: 'Enter', ctrlKey: true });
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    await waitFor(() => expect(screen.getByText('Second request')).toBeInTheDocument());
  });
});

describe('permission draft safety and modal focus', () => {
  const field: ElicitationField = { id: 'choice', title: 'Permission', kind: 'single_select', required: true, default: 'allow_once', options: [{ value: 'allow_once', title: 'Allow once' }, { value: 'deny', title: 'Deny' }] };
  const permission = request([field], { id: 'perm', tool_permission: { skip: true } });
  const reloadDraft = () => {
    const key = elicitationDraftKey('s1', 'perm');
    const saved = sessionStorage.getItem(key) as string;
    clearAllElicitationDrafts();
    sessionStorage.setItem(key, saved);
  };

  it('ignores legacy permission selections but retains deliberate choices after reopening and reload', () => {
    mockFetch({});
    sessionStorage.setItem(elicitationDraftKey('s1', 'perm'), JSON.stringify({ values: { choice: 'allow_once' }, step: 0 }));
    const view = render(<ElicitationHost session={sessionFor(permission)} />);
    expect(screen.getByRole('radio', { name: /Allow once/ })).not.toBeChecked();
    expect(screen.getByRole('button', { name: 'Confirm selection' })).toBeDisabled();
    fireEvent.click(screen.getByRole('radio', { name: /Allow once/ }));
    expect(JSON.parse(sessionStorage.getItem(elicitationDraftKey('s1', 'perm')) as string)).toMatchObject({ explicit: true, values: { choice: 'allow_once' } });
    fireEvent.click(screen.getByRole('button', { name: 'Expand' }));
    expect(screen.getByRole('radio', { name: /Allow once/ })).toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: 'Peek transcript' }));
    expect(screen.getByRole('radio', { name: /Allow once/ })).toBeChecked();
    view.unmount();
    reloadDraft();
    render(<ElicitationHost session={sessionFor(permission)} />);
    expect(screen.getByRole('radio', { name: /Allow once/ })).toBeChecked();
  });

  it('ignores a legacy question draft and keeps the schema default', () => {
    mockFetch({});
    sessionStorage.setItem(elicitationDraftKey('s1', 'question'), JSON.stringify({ values: { choice: 'deny' }, step: 0 }));
    render(<ElicitationHost session={sessionFor(request([field], { id: 'question' }))} />);
    expect(screen.getByRole('radio', { name: /Deny/ })).not.toBeChecked();
    expect(screen.getByRole('radio', { name: /Allow once/ })).toBeChecked();
  });

  it('focuses the selected radio in a modal and immediately accepts keyboard input', async () => {
    const fetchMock = mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    render(<ElicitationHost session={sessionFor(request([field]))} />);
    fireEvent.click(screen.getByRole('button', { name: 'Expand' }));
    const first = screen.getByRole('radio', { name: /Allow once/ });
    expect(first).toHaveFocus();
    fireEvent.keyDown(first, { key: '2', metaKey: true });
    expect(screen.getByRole('radio', { name: /Deny/ })).toBeChecked();
    fireEvent.keyDown(first, { key: 'Enter', ctrlKey: true });
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
    expect(actionCalls(fetchMock.calls)[0]).toMatchObject({ response: { action: 'accept', content: { choice: 'deny' } } });
  });

  it('focuses an unchecked permission option and accepts keyboard selection and confirmation', async () => {
    const fetchMock = mockFetch({ '/api/v1/actions': () => new Response(null, { status: 202 }) });
    render(<ElicitationHost session={sessionFor(permission)} />);
    fireEvent.click(screen.getByRole('button', { name: 'Expand' }));
    const first = screen.getByRole('radio', { name: /Allow once/ });
    expect(first).toHaveFocus();
    expect(first).not.toBeChecked();
    fireEvent.keyDown(first, { key: '1', ctrlKey: true });
    expect(first).toBeChecked();
    fireEvent.keyDown(first, { key: 'Enter', ctrlKey: true });
    await waitFor(() => expect(actionCalls(fetchMock.calls)).toHaveLength(1));
  });

  it('focuses the dialog when there are no fields', () => {
    mockFetch({});
    render(<ElicitationHost session={sessionFor(request([]))} />);
    fireEvent.click(screen.getByRole('button', { name: 'Expand' }));
    expect(screen.getByRole('dialog')).toHaveFocus();
  });
});
