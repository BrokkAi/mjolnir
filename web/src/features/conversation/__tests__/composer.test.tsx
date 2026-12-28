import { cleanup, createEvent, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ViewerSession } from '../../../api/types';
import { emptyTranscript, useTranscriptStore } from '../../../stores/useTranscriptStore';
import { useSessionStore } from '../../../stores/useSessionStore';
import { jsonResponse, liveRow, mockFetch } from '../../../test-utils';
import { Composer } from '../Composer';
import { clearAllDraftState } from '../draftQueue';

const flushPromises = () => new Promise<void>(resolve => setTimeout(resolve, 20));

type Handler = (url: string, init?: RequestInit) => Response | Promise<Response>;

function installRoutes(extra: Record<string, Handler> = {}) {
  return mockFetch({
    '/api/v1/sessions/s1/client-state': () =>
      jsonResponse({ draft: '', through_event_ordinal: 0 }),
    '/api/v1/sessions/s1/draft': () => new Response(null, { status: 202 }),
    '/api/v1/actions': () => new Response(null, { status: 202 }),
    ...extra,
  });
}

function actionBodies(calls: { url: string; init?: RequestInit }[]) {
  return calls
    .filter(call => call.url === '/api/v1/actions')
    .map(call => JSON.parse(String(call.init?.body)) as Record<string, unknown>);
}

function session(overrides: Partial<ViewerSession> = {}): ViewerSession {
  return liveRow('s1', overrides);
}

beforeEach(() => {
  clearAllDraftState();
  useSessionStore.getState().handleSignedOut();
  useTranscriptStore.getState().clearAll();
  useTranscriptStore.setState({
    entries: {
      s1: {
        ...emptyTranscript('s1'),
        hasLoaded: true,
        latestSeq: 4,
      },
    },
    order: ['s1'],
    activeId: 's1',
  });
});

afterEach(() => {
  cleanup();
  clearAllDraftState();
  useSessionStore.getState().handleSignedOut();
  useTranscriptStore.getState().clearAll();
  vi.unstubAllGlobals();
});

describe('Composer', () => {
  it('lists prompt history as drawn and puts the picked prompt back as written', async () => {
    const written = 'find the nee\x1b[31mdle\x1b[0m in \u202ecba\u202c';
    installRoutes({
      '/api/v1/sessions/s1/prompt-history': () =>
        jsonResponse({ entries: [written], drawn: ['find the needle in cba'], truncated: false }),
    });
    render(<Composer session={session()} />);
    fireEvent.click(screen.getByRole('button', { name: 'History' }));
    const entry = await screen.findByRole('button', { name: 'find the needle in cba' });
    expect(entry.textContent).toBe('find the needle in cba');
    fireEvent.click(entry);
    expect(screen.getByLabelText('Message')).toHaveValue(written);
  });

  it('offers desktop Send & Next only after an accepted send', async () => {
    let finish!: (response: Response) => void;
    installRoutes({ '/api/v1/actions': () => new Promise(resolve => { finish = resolve; }) });
    const next = vi.fn();
    render(<Composer session={session()} onSendAndNext={next} />);
    const message = screen.getByLabelText('Message');
    message.focus();
    fireEvent.change(message, { target: { value: 'Answer' } });
    fireEvent.keyDown(message, { key: 'Enter', ctrlKey: true, shiftKey: true });
    await waitFor(() => expect(finish).toBeDefined());
    expect(next).not.toHaveBeenCalled();
    finish(new Response(null, { status: 202 }));
    await waitFor(() => expect(next).toHaveBeenCalledOnce());
    await waitFor(() => expect(message).toHaveValue(''));
  });

  it('cancels only the deferred navigation when Escape is pressed before acceptance', async () => {
    let finish!: (response: Response) => void;
    installRoutes({ '/api/v1/actions': () => new Promise(resolve => { finish = resolve; }) });
    const next = vi.fn();
    render(<Composer session={session()} onSendAndNext={next} />);
    const message = screen.getByLabelText('Message');
    message.focus();
    fireEvent.change(message, { target: { value: 'Answer' } });
    fireEvent.keyDown(message, { key: 'Enter', ctrlKey: true, shiftKey: true });
    await waitFor(() => expect(finish).toBeDefined());
    const escape = createEvent.keyDown(message, { key: 'Escape' });
    fireEvent(message, escape);
    expect(escape.defaultPrevented).toBe(false);
    finish(new Response(null, { status: 202 }));
    await waitFor(() => expect(message).toHaveValue(''));
    expect(next).not.toHaveBeenCalled();
  });

  it('keeps the deferred navigation when Enter is held or only modifiers change', async () => {
    let finish!: (response: Response) => void;
    installRoutes({ '/api/v1/actions': () => new Promise(resolve => { finish = resolve; }) });
    const next = vi.fn();
    render(<Composer session={session()} onSendAndNext={next} />);
    const message = screen.getByLabelText('Message');
    message.focus();
    fireEvent.change(message, { target: { value: 'Answer' } });
    fireEvent.keyDown(message, { key: 'Enter', ctrlKey: true, shiftKey: true });
    await waitFor(() => expect(finish).toBeDefined());
    fireEvent.keyDown(message, { key: 'Control' });
    fireEvent.keyDown(message, { key: 'Shift' });
    fireEvent.keyDown(message, { key: 'Enter', ctrlKey: true, shiftKey: true, repeat: true });
    finish(new Response(null, { status: 202 }));
    await waitFor(() => expect(next).toHaveBeenCalledOnce());
    await waitFor(() => expect(message).toHaveValue(''));
  });

  it('keeps the clicked Send & Next button focused while the send is pending', async () => {
    let finish!: (response: Response) => void;
    installRoutes({ '/api/v1/actions': () => new Promise(resolve => { finish = resolve; }) });
    const next = vi.fn();
    render(<Composer session={session()} onSendAndNext={next} />);
    fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'Answer' } });
    const button = screen.getByRole('button', { name: 'Send & Next' });
    button.focus();
    fireEvent.click(button);
    await waitFor(() => expect(finish).toBeDefined());
    expect(button).toHaveFocus();
    expect(button).toHaveAttribute('aria-disabled', 'true');
    finish(new Response(null, { status: 202 }));
    await waitFor(() => expect(next).toHaveBeenCalledOnce());
  });

  it('returns focus to the message when Send & Next explicitly stays here', async () => {
    installRoutes();
    const next = vi.fn(() => false);
    render(<Composer session={session()} onSendAndNext={next} />);
    const message = screen.getByLabelText('Message');
    fireEvent.change(message, { target: { value: 'Answer' } });
    const button = screen.getByRole('button', { name: 'Send & Next' });
    button.focus();
    fireEvent.click(button);
    await waitFor(() => expect(next).toHaveBeenCalledOnce());
    expect(message).toHaveFocus();
  });

  it('does not move focus after the person has moved, even if Send & Next would stay', async () => {
    let finish!: (response: Response) => void;
    installRoutes({ '/api/v1/actions': () => new Promise(resolve => { finish = resolve; }) });
    const next = vi.fn(() => false);
    render(<><Composer session={session()} onSendAndNext={next} /><button>Elsewhere</button></>);
    const message = screen.getByLabelText('Message');
    fireEvent.change(message, { target: { value: 'Answer' } });
    const button = screen.getByRole('button', { name: 'Send & Next' });
    button.focus();
    fireEvent.click(button);
    await waitFor(() => expect(finish).toBeDefined());
    const elsewhere = screen.getByRole('button', { name: 'Elsewhere' });
    elsewhere.focus();
    finish(new Response(null, { status: 202 }));
    await waitFor(() => expect(message).toHaveValue(''));
    expect(elsewhere).toHaveFocus();
    expect(next).not.toHaveBeenCalled();
  });

  it('keeps the current composer when send fails or the person edits or moves', async () => {
    let finish!: (response: Response) => void;
    installRoutes({ '/api/v1/actions': () => new Promise(resolve => { finish = resolve; }) });
    const next = vi.fn();
    render(<><Composer session={session()} onSendAndNext={next} /><button>Elsewhere</button></>);
    const message = screen.getByLabelText('Message');
    message.focus();
    fireEvent.change(message, { target: { value: 'First' } });
    fireEvent.click(screen.getByRole('button', { name: 'Send & Next' }));
    await waitFor(() => expect(finish).toBeDefined());
    fireEvent.change(message, { target: { value: 'Next draft' } });
    screen.getByRole('button', { name: 'Elsewhere' }).focus();
    finish(new Response(null, { status: 202 }));
    await waitFor(() => expect(screen.getByRole('button', { name: 'Send & Next' })).toHaveAttribute('aria-disabled', 'false'));
    expect(message).toHaveValue('Next draft');
    expect(next).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: 'Elsewhere' })).toHaveFocus();

    message.focus();
    finish = undefined as never;
    fireEvent.keyDown(message, { key: 'Enter', metaKey: true, shiftKey: true });
    await waitFor(() => expect(finish).toBeDefined());
    finish(new Response('Failed', { status: 500 }));
    await screen.findByRole('alert');
    expect(message).toHaveValue('Next draft');
    expect(next).not.toHaveBeenCalled();
  });

  it('leaves composing Enter and modified Tab to the browser', () => {
    installRoutes();
    const next = vi.fn();
    render(<Composer session={session({ available_commands: [{ name: 'help', description: 'Help', source: 'agent' }] })} onSendAndNext={next} />);
    const message = screen.getByLabelText('Message');
    fireEvent.change(message, { target: { value: '/' } });
    const tab = createEvent.keyDown(message, { key: 'Tab', ctrlKey: true, shiftKey: true });
    fireEvent(message, tab);
    expect(tab.defaultPrevented).toBe(false);
    const enter = createEvent.keyDown(message, { key: 'Enter', ctrlKey: true, shiftKey: true, isComposing: true });
    fireEvent(message, enter);
    expect(enter.defaultPrevented).toBe(false);
    expect(next).not.toHaveBeenCalled();
  });

  it('does not send a waiting draft or accept a command when held Enter reaches another composer', async () => {
    const fetchMock = installRoutes();
    const next = vi.fn();
    render(<Composer session={session({ available_commands: [{ name: 'help', description: 'Help', source: 'agent' }] })} onSendAndNext={next} />);
    const message = screen.getByLabelText('Message');
    fireEvent.change(message, { target: { value: 'Waiting draft' } });
    for (const modifiers of [{ ctrlKey: true, shiftKey: true }, { metaKey: true, shiftKey: true }, {}]) {
      const event = createEvent.keyDown(message, { key: 'Enter', repeat: true, ...modifiers });
      fireEvent(message, event);
      expect(event.defaultPrevented).toBe(true);
    }
    expect(message).toHaveValue('Waiting draft');
    expect(actionBodies(fetchMock.calls)).toHaveLength(0);
    expect(next).not.toHaveBeenCalled();

    fireEvent.change(message, { target: { value: '/' } });
    const repeatedCompletion = createEvent.keyDown(message, { key: 'Enter', repeat: true });
    fireEvent(message, repeatedCompletion);
    expect(repeatedCompletion.defaultPrevented).toBe(true);
    expect(message).toHaveValue('/');
    const newline = createEvent.keyDown(message, { key: 'Enter', shiftKey: true, repeat: true });
    fireEvent(message, newline);
    expect(newline.defaultPrevented).toBe(false);
    const composing = createEvent.keyDown(message, { key: 'Enter', ctrlKey: true, shiftKey: true, repeat: true, isComposing: true });
    fireEvent(message, composing);
    expect(composing.defaultPrevented).toBe(false);

    const button = screen.getByRole('button', { name: 'Send & Next' });
    const repeatButton = createEvent.keyDown(button, { key: 'Enter', repeat: true });
    fireEvent(button, repeatButton);
    expect(repeatButton.defaultPrevented).toBe(true);
    const repeatSend = createEvent.keyDown(screen.getByRole('button', { name: 'Send' }), { key: 'Enter', repeat: true });
    fireEvent(screen.getByRole('button', { name: 'Send' }), repeatSend);
    expect(repeatSend.defaultPrevented).toBe(true);
  });

  it('leaves repeated plain Enter as a newline for touch keyboards', () => {
    installRoutes();
    vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: true })));
    const next = vi.fn();
    render(<Composer session={session()} onSendAndNext={next} />);
    const message = screen.getByLabelText('Message');
    fireEvent.change(message, { target: { value: 'Draft' } });
    const newline = createEvent.keyDown(message, { key: 'Enter', repeat: true });
    fireEvent(message, newline);
    expect(newline.defaultPrevented).toBe(false);
    const ctrlNewline = createEvent.keyDown(message, { key: 'Enter', ctrlKey: true, repeat: true });
    fireEvent(message, ctrlNewline);
    expect(ctrlNewline.defaultPrevented).toBe(true);
    expect(message).toHaveValue('Draft\n');
    const send = createEvent.keyDown(message, { key: 'Enter', metaKey: true, repeat: true });
    fireEvent(message, send);
    expect(send.defaultPrevented).toBe(true);
    expect(next).not.toHaveBeenCalled();
  });

  it('inserts newlines on Shift+Enter, Ctrl+Enter, and Alt+Enter without submitting', () => {
    const fetchMock = installRoutes();
    const next = vi.fn();
    render(<Composer session={session({ available_commands: [{ name: 'help', description: 'Help', source: 'agent' }] })} onSendAndNext={next} />);
    const message = screen.getByLabelText('Message') as HTMLTextAreaElement;

    fireEvent.change(message, { target: { value: 'ab' } });
    message.setSelectionRange(1, 1);
    const shiftEnter = createEvent.keyDown(message, { key: 'Enter', shiftKey: true });
    fireEvent(message, shiftEnter);
    expect(shiftEnter.defaultPrevented).toBe(false);

    const ctrlEnter = createEvent.keyDown(message, { key: 'Enter', ctrlKey: true });
    fireEvent(message, ctrlEnter);
    expect(ctrlEnter.defaultPrevented).toBe(true);
    expect(message).toHaveValue('a\nb');
    expect(message.selectionStart).toBe(2);
    expect(message.selectionEnd).toBe(2);

    // Repeating Ctrl+Enter keeps inserting at the updated caret rather than submitting.
    fireEvent.keyDown(message, { key: 'Enter', ctrlKey: true, repeat: true });
    expect(message).toHaveValue('a\n\nb');
    expect(message.selectionStart).toBe(3);

    // Replacing a selection and Alt+Enter also insert newlines.
    message.setSelectionRange(1, 3);
    fireEvent.keyDown(message, { key: 'Enter', altKey: true });
    expect(message).toHaveValue('a\nb');
    expect(message.selectionStart).toBe(2);

    // Slash-command palette does not intercept Ctrl+Enter or Alt+Enter.
    fireEvent.change(message, { target: { value: '/he' } });
    message.setSelectionRange(3, 3);
    fireEvent.keyDown(message, { key: 'Enter', ctrlKey: true });
    expect(message).toHaveValue('/he\n');
    fireEvent.change(message, { target: { value: '/he' } });
    message.setSelectionRange(3, 3);
    fireEvent.keyDown(message, { key: 'Enter', altKey: true });
    expect(message).toHaveValue('/he\n');

    expect(actionBodies(fetchMock.calls)).toHaveLength(0);
    expect(next).not.toHaveBeenCalled();
  });

  it.each(['picker', 'drop'] as const)('keeps a newly attached file from %s when Send & Next is in flight', async source => {
    let finish!: (response: Response) => void;
    let finishUpload!: (response: Response) => void;
    installRoutes({
      '/api/v1/actions': () => new Promise(resolve => { finish = resolve; }),
      '/api/v1/sessions/s1/attachments': () => new Promise(resolve => { finishUpload = resolve; }),
    });
    const next = vi.fn();
    const view = render(<Composer session={session()} onSendAndNext={next} />);
    const message = screen.getByLabelText('Message');
    message.focus();
    fireEvent.change(message, { target: { value: 'First' } });
    fireEvent.keyDown(message, { key: 'Enter', ctrlKey: true, shiftKey: true });
    await waitFor(() => expect(finish).toBeDefined());
    expect(message).toHaveFocus();
    const file = new File(['data'], 'new.txt');
    if (source === 'picker') {
      const fileInput = view.container.querySelector('input[type="file"]') as HTMLInputElement;
      fireEvent.change(fileInput, { target: { files: [file] } });
    } else {
      const target = message.parentElement as HTMLElement;
      const drop = createEvent.drop(target, { dataTransfer: { types: ['Files'], files: [file] } });
      fireEvent(target, drop);
      expect(drop.defaultPrevented).toBe(true);
    }
    await waitFor(() => expect(finishUpload).toBeDefined());
    await waitFor(() => expect(screen.getByTestId('composer')).toHaveAttribute('data-has-attachments', 'true'));
    expect(message).toHaveFocus();
    finish(new Response(null, { status: 202 }));
    await waitFor(() => expect(message).toHaveValue(''));
    expect(message).toHaveFocus();
    expect(next).not.toHaveBeenCalled();
    finishUpload(jsonResponse({ file: { filename: 'new.txt' } }));
    await waitFor(() => expect(screen.getByText('new.txt')).toBeInTheDocument());
    expect(screen.getByTestId('composer')).toHaveAttribute('data-has-attachments', 'true');
    view.unmount();
  });

  it('preserves a deliberately retyped draft even when it matches the sent text', async () => {
    let finish!: (response: Response) => void;
    installRoutes({ '/api/v1/actions': () => new Promise(resolve => { finish = resolve; }) });
    const next = vi.fn();
    render(<Composer session={session()} onSendAndNext={next} />);
    const message = screen.getByLabelText('Message');
    message.focus();
    fireEvent.change(message, { target: { value: 'Same' } });
    fireEvent.keyDown(message, { key: 'Enter', ctrlKey: true, shiftKey: true });
    await waitFor(() => expect(finish).toBeDefined());
    fireEvent.change(message, { target: { value: '' } });
    fireEvent.change(message, { target: { value: 'Same' } });
    finish(new Response(null, { status: 202 }));
    await waitFor(() => expect(screen.getByRole('button', { name: 'Send & Next' })).toHaveAttribute('aria-disabled', 'false'));
    expect(message).toHaveValue('Same');
    expect(next).not.toHaveBeenCalled();
  });

  it('does not render Send & Next in the web composer', () => {
    installRoutes();
    render(<Composer session={session()} />);
    expect(screen.queryByRole('button', { name: 'Send & Next', hidden: true })).not.toBeInTheDocument();
  });

  it('does not advance when focus leaves and returns while sending', async () => {
    let finish!: (response: Response) => void;
    installRoutes({ '/api/v1/actions': () => new Promise(resolve => { finish = resolve; }) });
    const next = vi.fn();
    render(<><Composer session={session()} onSendAndNext={next} /><button>Elsewhere</button></>);
    const message = screen.getByLabelText('Message');
    message.focus();
    fireEvent.change(message, { target: { value: 'Answer' } });
    fireEvent.keyDown(message, { key: 'Enter', ctrlKey: true, shiftKey: true });
    await waitFor(() => expect(finish).toBeDefined());
    screen.getByRole('button', { name: 'Elsewhere' }).focus();
    message.focus();
    finish(new Response(null, { status: 202 }));
    await waitFor(() => expect(message).toHaveValue(''));
    expect(next).not.toHaveBeenCalled();
  });

  it('shows model and effort inline and sends effort changes', async () => {
    const fetchMock = installRoutes();
    const options = [
      { key: 'model', label: 'Model', current: 'a', choices: [{ value: 'a', name: 'A' }, { value: 'b', name: 'B' }] },
      { key: 'effort', label: 'Effort', current: 'low', choices: [{ value: 'low', name: 'Low' }, { value: 'high', name: 'High' }] },
    ];
    const view = render(<Composer session={session({ config_options: options })} />);
    const model = screen.getByLabelText('Model');
    const effort = screen.getByLabelText('Effort');
    expect(model.nextElementSibling).toBe(effort);
    fireEvent.change(effort, { target: { value: 'high' } });
    await waitFor(() => expect(actionBodies(fetchMock.calls)).toContainEqual({ action: 'set-config', session_id: 's1', key: 'effort', value: 'high' }));
    expect(screen.queryByText(/Enter adds a line|Enter to send/)).not.toBeInTheDocument();
    view.rerender(<Composer session={session({ config_options: options, policy_config_keys: ['model'], capabilities: { ...session().capabilities, set_config: false } })} />);
    expect(screen.getByLabelText('Model')).toBeDisabled();
    expect(screen.getByLabelText('Effort')).toBeDisabled();
  });

  // Hard-won: c4cc5f0c3: an unadvertised current value made the select display the first choice.
  it('shows unset and unrecognized configuration values while allowing the first choice', async () => {
    const fetchMock = installRoutes();
    render(<Composer session={session({ config_options: [
      { key: 'model', label: 'Model', choices: [{ value: 'first', name: 'First' }, { value: 'second', name: 'Second' }] },
      { key: 'effort', label: 'Effort', current: 'legacy', choices: [{ value: 'low', name: 'Low' }] },
    ] })} />);
    const model = screen.getByLabelText('Model') as HTMLSelectElement;
    const effort = screen.getByLabelText('Effort') as HTMLSelectElement;
    expect(model.value).toBe('');
    expect(model.selectedOptions[0]).toHaveTextContent('Model…');
    expect(model.selectedOptions[0]).toBeDisabled();
    expect(effort.value).toBe('legacy');
    expect(effort.selectedOptions[0]).toHaveTextContent('legacy');
    expect(effort).toBeEnabled();
    fireEvent.change(model, { target: { value: 'first' } });
    await waitFor(() => expect(actionBodies(fetchMock.calls)).toContainEqual({ action: 'set-config', session_id: 's1', key: 'model', value: 'first' }));
    await waitFor(() => expect(effort).toBeEnabled());
    fireEvent.change(effort, { target: { value: 'low' } });
    await waitFor(() => expect(actionBodies(fetchMock.calls)).toContainEqual({ action: 'set-config', session_id: 's1', key: 'effort', value: 'low' }));
  });

  it('submits a prompt with a command_id, an optimistic row, and re-attaches follow', async () => {
    const fetchMock = installRoutes();
    const follow = vi.fn();
    render(<Composer session={session()} onFollowBottom={follow} />);
    const textarea = screen.getByLabelText('Message');

    fireEvent.change(textarea, { target: { value: 'Fix the failing test' } });
    fireEvent.keyDown(textarea, { key: 'Enter' });

    await waitFor(() => expect(actionBodies(fetchMock.calls)).toHaveLength(1));
    const body = actionBodies(fetchMock.calls)[0];
    expect(body.action).toBe('prompt');
    expect(body.session_id).toBe('s1');
    expect(body.text).toBe('Fix the failing test');
    expect(typeof body.command_id).toBe('string');
    expect((body.command_id as string).length).toBeGreaterThan(0);
    expect(follow).toHaveBeenCalledTimes(1);
    await waitFor(() => expect((textarea as HTMLTextAreaElement).value).toBe(''));

    // The local row is keyed by the same command id the server will echo.
    const pending = useTranscriptStore.getState().entries.s1.pendingLocalPrompts;
    expect(pending).toHaveLength(1);
    expect(pending[0].commandId).toBe(body.command_id);
    expect(pending[0].text).toBe('Fix the failing test');
  });

  it('keeps words typed while a send is in flight', async () => {
    let release: () => void = () => undefined;
    const gate = new Promise<void>(resolve => {
      release = resolve;
    });
    const fetchMock = installRoutes({
      '/api/v1/actions': async () => {
        await gate;
        return new Response(null, { status: 202 });
      },
    });
    render(<Composer session={session()} />);
    const textarea = screen.getByLabelText('Message') as HTMLTextAreaElement;

    fireEvent.change(textarea, { target: { value: 'first' } });
    fireEvent.keyDown(textarea, { key: 'Enter' });
    await waitFor(() => expect(actionBodies(fetchMock.calls)).toHaveLength(1));
    fireEvent.change(textarea, { target: { value: 'second' } });
    release();

    await waitFor(() => expect(screen.getByRole('button', { name: 'Send' })).toHaveAttribute('aria-disabled', 'false'));
    expect(textarea.value).toBe('second');
  });

  it('does not steal focus after ordinary send when the person uses F6', async () => {
    let accept!: (response: Response) => void;
    installRoutes({ '/api/v1/actions': () => new Promise(resolve => { accept = resolve; }) });
    render(<><Composer session={session()} /><button>Other pane</button></>);
    const message = screen.getByLabelText('Message');
    message.focus();
    fireEvent.change(message, { target: { value: 'Answer' } });
    fireEvent.keyDown(message, { key: 'Enter' });
    await waitFor(() => expect(accept).toBeDefined());
    fireEvent.keyDown(message, { key: 'F6' });
    const other = screen.getByRole('button', { name: 'Other pane' });
    other.focus();
    accept(new Response(null, { status: 202 }));
    await waitFor(() => expect(message).toHaveValue(''));
    expect(other).toHaveFocus();
  });

  it('refocuses the message after clicking Send when no later input occurs', async () => {
    let accept!: (response: Response) => void;
    installRoutes({ '/api/v1/actions': () => new Promise(resolve => { accept = resolve; }) });
    render(<Composer session={session()} />);
    const message = screen.getByLabelText('Message');
    fireEvent.change(message, { target: { value: 'Answer' } });
    const button = screen.getByRole('button', { name: 'Send' });
    button.focus();
    fireEvent.click(button);
    await waitFor(() => expect(accept).toBeDefined());
    expect(button).toHaveFocus();
    expect(button).toHaveAttribute('aria-disabled', 'true');
    accept(new Response(null, { status: 202 }));
    await waitFor(() => expect(message).toHaveFocus());
  });

  describe('draft persistence', () => {
    const draftBodies = (calls: { url: string; init?: RequestInit }[]) =>
      calls
        .filter(call => call.url === '/api/v1/sessions/s1/draft')
        .map(call => (JSON.parse(String(call.init?.body)) as { draft: string }).draft);

    /** A draft route whose PUTs finish only when the test says so; tracks overlap. */
    function gatedDrafts() {
      const gates: ((response: Response | Error) => void)[] = [];
      let active = 0;
      let maxActive = 0;
      const handler: Handler = () => {
        active += 1;
        maxActive = Math.max(maxActive, active);
        return new Promise<Response>((resolve, reject) => {
          gates.push(result => {
            active -= 1;
            if (result instanceof Error) reject(result);
            else resolve(result);
          });
        });
      };
      return { handler, gates, maxActive: () => maxActive };
    }
    const ok = () => new Response(null, { status: 202 });

    it.each(['before', 'after'] as const)('keeps the same saved draft when an attachment-only send is accepted %s its delayed read', async timing => {
      let accept!: (response: Response) => void;
      let finishRead!: (response: Response) => void;
      let reads = 0;
      const fetchMock = installRoutes({
        '/api/v1/actions': () => new Promise(resolve => { accept = resolve; }),
        '/api/v1/sessions/s1/client-state': () => ++reads === 1
          ? jsonResponse({ draft: '', through_event_ordinal: 0 })
          : new Promise(resolve => { finishRead = resolve; }),
        '/api/v1/sessions/s1/attachments': () => jsonResponse({ file: { filename: 'note.txt' } }),
      });
      const first = render(<Composer session={session()} />);
      fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'Saved draft' } });
      first.unmount();
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toEqual(['Saved draft']));
      await flushPromises();
      const second = render(<Composer session={session()} />);
      await waitFor(() => expect(finishRead).toBeDefined());
      const input = second.container.querySelector('input[type="file"]') as HTMLInputElement;
      fireEvent.change(input, { target: { files: [new File(['file'], 'note.txt')] } });
      await waitFor(() => expect(screen.getByText('note.txt')).toBeInTheDocument());
      await waitFor(() => expect(screen.getByRole('button', { name: 'Send' })).toBeEnabled());
      fireEvent.click(screen.getByRole('button', { name: 'Send' }));
      await waitFor(() => expect(accept).toBeDefined());
      if (timing === 'before') {
        finishRead(jsonResponse({ draft: 'Saved draft', through_event_ordinal: 0 }));
        await waitFor(() => expect(screen.getByLabelText('Message')).toHaveValue('Saved draft'));
        accept(ok());
      } else {
        accept(ok());
        await waitFor(() => expect(screen.queryByText('note.txt')).not.toBeInTheDocument());
        finishRead(jsonResponse({ draft: 'Saved draft', through_event_ordinal: 0 }));
      }
      await waitFor(() => expect(screen.getByLabelText('Message')).toHaveValue('Saved draft'));
      await waitFor(() => expect(screen.queryByText('note.txt')).not.toBeInTheDocument());
      expect(draftBodies(fetchMock.calls)).toEqual(['Saved draft']);
    });

    it('clears an untouched remount and ignores a stale draft read after acceptance', async () => {
      let accept!: (response: Response) => void;
      let oldRead!: (response: Response) => void;
      let reads = 0;
      const fetchMock = installRoutes({
        '/api/v1/actions': () => new Promise(resolve => { accept = resolve; }),
        '/api/v1/sessions/s1/client-state': () => ++reads === 1
          ? jsonResponse({ draft: '', through_event_ordinal: 0 })
          : new Promise(resolve => { oldRead = resolve; }),
      });
      const first = render(<Composer session={session()} onSendAndNext={() => {}} />);
      const original = screen.getByLabelText('Message');
      fireEvent.change(original, { target: { value: 'Sent' } });
      fireEvent.keyDown(original, { key: 'Enter', ctrlKey: true, shiftKey: true });
      await waitFor(() => expect(accept).toBeDefined());
      first.unmount();
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toContain('Sent'));
      render(<Composer session={session()} onSendAndNext={() => {}} />);
      const reopened = screen.getByLabelText('Message');
      await waitFor(() => expect(oldRead).toBeDefined());
      accept(ok());
      await waitFor(() => expect(reopened).toHaveValue(''));
      oldRead(jsonResponse({ draft: 'Sent', through_event_ordinal: 0 }));
      await flushPromises();
      expect(reopened).toHaveValue('');
      await waitFor(() => expect(draftBodies(fetchMock.calls).at(-1)).toBe(''));
    });

    it('clears an untouched remount displaying the saved sent draft', async () => {
      let accept!: (response: Response) => void;
      let reads = 0;
      const fetchMock = installRoutes({
        '/api/v1/actions': () => new Promise(resolve => { accept = resolve; }),
        '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: ++reads === 1 ? '' : 'Sent', through_event_ordinal: 0 }),
      });
      const first = render(<Composer session={session()} />);
      fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'Sent' } });
      fireEvent.keyDown(screen.getByLabelText('Message'), { key: 'Enter' });
      await waitFor(() => expect(accept).toBeDefined());
      first.unmount();
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toContain('Sent'));
      await flushPromises();
      render(<Composer session={session()} />);
      const reopened = screen.getByLabelText('Message');
      await waitFor(() => expect(reopened).toHaveValue('Sent'));
      accept(ok());
      await waitFor(() => expect(reopened).toHaveValue(''));
      await waitFor(() => expect(draftBodies(fetchMock.calls).at(-1)).toBe(''));
    });

    it('clears an untouched remount while the original draft write is in flight', async () => {
      let accept!: (response: Response) => void;
      const drafts = gatedDrafts();
      const fetchMock = installRoutes({
        '/api/v1/actions': () => new Promise(resolve => { accept = resolve; }),
        '/api/v1/sessions/s1/draft': drafts.handler,
      });
      const first = render(<Composer session={session()} />);
      fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'Sent' } });
      fireEvent.keyDown(screen.getByLabelText('Message'), { key: 'Enter' });
      await waitFor(() => expect(accept).toBeDefined());
      first.unmount();
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toEqual(['Sent']));
      render(<Composer session={session()} />);
      const reopened = screen.getByLabelText('Message');
      expect(reopened).toHaveValue('Sent');
      accept(ok());
      await waitFor(() => expect(reopened).toHaveValue(''));
      drafts.gates[0](ok());
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toEqual(['Sent', '']));
      drafts.gates[1](ok());
    });

    it('does not erase a different fresh server draft after remount', async () => {
      let accept!: (response: Response) => void;
      let reads = 0;
      const fetchMock = installRoutes({
        '/api/v1/actions': () => new Promise(resolve => { accept = resolve; }),
        '/api/v1/sessions/s1/client-state': () => jsonResponse({ draft: ++reads === 1 ? '' : 'Remote edit', through_event_ordinal: 0 }),
      });
      const first = render(<Composer session={session()} />);
      fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'Sent' } });
      fireEvent.keyDown(screen.getByLabelText('Message'), { key: 'Enter' });
      await waitFor(() => expect(accept).toBeDefined());
      first.unmount();
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toContain('Sent'));
      await flushPromises();
      render(<Composer session={session()} />);
      const reopened = screen.getByLabelText('Message');
      await waitFor(() => expect(reopened).toHaveValue('Remote edit'));
      accept(ok());
      await flushPromises();
      expect(reopened).toHaveValue('Remote edit');
      expect(draftBodies(fetchMock.calls)).not.toContain('');
    });

    it.each(['New draft', 'Sent'])('keeps a newer saved remount edit %s after the old send is accepted', async newer => {
      let accept!: (response: Response) => void;
      const fetchMock = installRoutes({ '/api/v1/actions': () => new Promise(resolve => { accept = resolve; }) });
      const first = render(<Composer session={session()} />);
      const original = screen.getByLabelText('Message');
      fireEvent.change(original, { target: { value: 'Sent' } });
      fireEvent.keyDown(original, { key: 'Enter' });
      await waitFor(() => expect(accept).toBeDefined());
      first.unmount();
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toContain('Sent'));
      const second = render(<Composer session={session()} />);
      const reopened = screen.getByLabelText('Message');
      // Force a new edit identity even when the intended text matches the send.
      fireEvent.change(reopened, { target: { value: '' } });
      fireEvent.change(reopened, { target: { value: newer } });
      second.unmount();
      await waitFor(() => expect(draftBodies(fetchMock.calls).at(-1)).toBe(newer));
      await flushPromises();
      accept(ok());
      await flushPromises();
      expect(draftBodies(fetchMock.calls).at(-1)).toBe(newer);
    });

    it('keeps a newer pending edit when the old send is accepted', async () => {
      let accept!: (response: Response) => void;
      const fetchMock = installRoutes({ '/api/v1/actions': () => new Promise(resolve => { accept = resolve; }) });
      const first = render(<Composer session={session()} />);
      fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'Sent' } });
      fireEvent.keyDown(screen.getByLabelText('Message'), { key: 'Enter' });
      await waitFor(() => expect(accept).toBeDefined());
      first.unmount();
      const second = render(<Composer session={session()} />);
      const reopened = screen.getByLabelText('Message');
      fireEvent.change(reopened, { target: { value: 'Follow-up' } });
      accept(ok());
      await flushPromises();
      expect(reopened).toHaveValue('Follow-up');
      second.unmount();
      await waitFor(() => expect(draftBodies(fetchMock.calls).at(-1)).toBe('Follow-up'));
      expect(draftBodies(fetchMock.calls)).not.toContain('');
    });

    it('flushes text typed within the debounce window when the composer unmounts', async () => {
      const fetchMock = installRoutes();
      const view = render(<Composer session={session()} />);
      fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'half-typed' } });
      view.unmount();
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toEqual(['half-typed']));
    });

    it('serializes overlapping saves and prompt-submit clears, ending with the final value', async () => {
      const drafts = gatedDrafts();
      const fetchMock = installRoutes({ '/api/v1/sessions/s1/draft': drafts.handler });
      const first = render(<Composer session={session()} />);
      fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'one' } });
      first.unmount(); // PUT "one" is now in flight and unresolved
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toEqual(['one']));

      // Re-entering before the PUT lands shows the newest local text, not the server's older draft.
      render(<Composer session={session()} />);
      const textarea = screen.getByLabelText('Message') as HTMLTextAreaElement;
      expect(textarea.value).toBe('one');
      await waitFor(() => expect(fetchMock.urls()).toContain('/api/v1/sessions/s1/client-state'));
      await waitFor(() => expect(textarea.value).toBe('one'));

      fireEvent.keyDown(textarea, { key: 'Enter' }); // sends "one" and clears the draft
      await waitFor(() => expect(actionBodies(fetchMock.calls)).toHaveLength(1));
      await waitFor(() => expect(textarea.value).toBe(''));
      expect(draftBodies(fetchMock.calls)).toEqual(['one']); // the clear waits for the PUT in flight

      drafts.gates[0](ok());
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toEqual(['one', '']));
      drafts.gates[1](ok());
      await flushPromises();
      expect(draftBodies(fetchMock.calls)).toEqual(['one', '']);
      expect(drafts.maxActive()).toBe(1);
    });

    it('does not record a failed save as saved, so the same text is written again', async () => {
      const drafts = gatedDrafts();
      const fetchMock = installRoutes({ '/api/v1/sessions/s1/draft': drafts.handler });
      const first = render(<Composer session={session()} />);
      fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'keep' } });
      first.unmount();
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toEqual(['keep']));
      drafts.gates[0](new TypeError('network down'));
      await flushPromises();

      const second = render(<Composer session={session()} />);
      expect((screen.getByLabelText('Message') as HTMLTextAreaElement).value).toBe('keep');
      second.unmount();
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toEqual(['keep', 'keep']));
      drafts.gates[1](ok());
    });

    it('tells the reader a draft was not saved, then retries and clears the notice when the browser is online', async () => {
      const drafts = gatedDrafts();
      const fetchMock = installRoutes({ '/api/v1/sessions/s1/draft': drafts.handler });
      render(<Composer session={session()} />);
      fireEvent.change(screen.getByLabelText('Message'), { target: { value: 'offline words' } });
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toEqual(['offline words']), { timeout: 3000 });
      drafts.gates[0](new TypeError('network down'));
      expect(await screen.findByText('Draft not saved — will retry when online')).toHaveAttribute('role', 'status');

      window.dispatchEvent(new Event('online'));
      await waitFor(() => expect(draftBodies(fetchMock.calls)).toEqual(['offline words', 'offline words']));
      drafts.gates[1](ok());
      await waitFor(() => expect(screen.queryByText('Draft not saved — will retry when online')).toBeNull());
    });
  });

  it('runs a !command through run-shell with its own command_id', async () => {
    const fetchMock = installRoutes();
    render(<Composer session={session()} />);
    const textarea = screen.getByLabelText('Message');

    fireEvent.change(textarea, { target: { value: '!echo hello' } });
    fireEvent.keyDown(textarea, { key: 'Enter' });

    await waitFor(() => expect(actionBodies(fetchMock.calls)).toHaveLength(1));
    const body = actionBodies(fetchMock.calls)[0];
    expect(body.action).toBe('run-shell');
    expect(body.session_id).toBe('s1');
    expect(body.command).toBe('echo hello');
    expect(typeof body.command_id).toBe('string');
    expect(body.text).toBeUndefined();
    await waitFor(() =>
      expect(useTranscriptStore.getState().entries.s1.pendingLocalPrompts[0]?.text).toBe('!echo hello'),
    );
  });

  it('toggles plan mode with set-plan-mode', async () => {
    const fetchMock = installRoutes();
    render(<Composer session={session({ plan_mode_active: false })} />);

    fireEvent.click(screen.getByRole('button', { name: 'Enable plan mode' }));

    await waitFor(() => expect(actionBodies(fetchMock.calls)).toHaveLength(1));
    expect(actionBodies(fetchMock.calls)[0]).toEqual({
      action: 'set-plan-mode',
      session_id: 's1',
      active: true,
    });
  });

  it('disables prompting, shell, plan mode and attachments when capabilities are absent', () => {
    const fetchMock = installRoutes();
    const base = liveRow('s1');
    render(
      <Composer
        session={session({
          capabilities: {
            ...base.capabilities,
            prompt: false,
            run_shell: false,
            set_plan_mode: false,
          },
        })}
      />,
    );

    expect(screen.getByLabelText('Message')).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Send' })).toBeDisabled();
    expect(screen.queryByRole('button', { name: 'Enable plan mode' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Attach file' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Attach image' })).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Send' }));
    expect(actionBodies(fetchMock.calls)).toHaveLength(0);
  });

  it('refuses a !command when run_shell is unavailable', async () => {
    const fetchMock = installRoutes();
    const base = liveRow('s1');
    render(
      <Composer
        session={session({ capabilities: { ...base.capabilities, run_shell: false } })}
      />,
    );
    const textarea = screen.getByLabelText('Message');

    fireEvent.change(textarea, { target: { value: '!ls' } });
    fireEvent.keyDown(textarea, { key: 'Enter' });

    expect(await screen.findByRole('alert')).toHaveTextContent('Shell commands are not available');
    expect(actionBodies(fetchMock.calls)).toHaveLength(0);
  });

  it('offers the image picker only when the harness supports prompt images', () => {
    installRoutes();
    const { rerender } = render(<Composer session={session()} />);
    expect(screen.queryByRole('button', { name: 'Attach image' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Attach file' })).toBeInTheDocument();

    rerender(<Composer session={session({ prompt_images_supported: true })} />);
    expect(screen.getByRole('button', { name: 'Attach image' })).toBeInTheDocument();
  });
  describe('pasted and dropped attachments', () => {
    const uploads = (calls: { url: string; init?: RequestInit }[]) =>
      calls.filter(call => call.url.startsWith('/api/v1/sessions/s1/attachments'));
    const uploadRoutes = () =>
      installRoutes({
        '/api/v1/sessions/s1/attachments': url =>
          jsonResponse(
            url.includes('mode=file')
              ? { file: { filename: 'shot.png' } }
              : { mime_type: 'image/png', width: 1, height: 1, attachment: 'a1' },
          ),
      });
    const png = () => new File(['x'], 'shot.png', { type: 'image/png' });
    const clipboard = (files: File[], text = '') => ({
      files,
      items: files.map(file => ({ kind: 'file', getAsFile: () => file })),
      getData: (type: string) => (type === 'text/plain' ? text : ''),
    });

    it('pastes an image as an image when the harness takes images, and as a file otherwise', async () => {
      const fetchMock = uploadRoutes();
      const { rerender } = render(<Composer session={session({ prompt_images_supported: true })} />);
      const textarea = screen.getByLabelText('Message');
      fireEvent.paste(textarea, { clipboardData: clipboard([png()]) });
      await waitFor(() => expect(uploads(fetchMock.calls)).toHaveLength(1));
      expect(uploads(fetchMock.calls)[0].url).toBe('/api/v1/sessions/s1/attachments');

      rerender(<Composer session={session({ prompt_images_supported: false })} />);
      fireEvent.paste(textarea, { clipboardData: clipboard([png()]) });
      await waitFor(() => expect(uploads(fetchMock.calls)).toHaveLength(2));
      expect(uploads(fetchMock.calls)[1].url).toBe('/api/v1/sessions/s1/attachments?mode=file');
    });

    it('uploads a dropped file as a file and takes over the drop', async () => {
      const fetchMock = uploadRoutes();
      render(<Composer session={session({ prompt_images_supported: true })} />);
      const target = screen.getByLabelText('Message').parentElement as HTMLElement;
      const file = new File(['data'], 'notes.txt', { type: 'text/plain' });

      const over = createEvent.dragOver(target, { dataTransfer: { types: ['Files'], files: [file] } });
      fireEvent(target, over);
      expect(over.defaultPrevented).toBe(true);
      expect(target.className).toContain('border-accent');

      const drop = createEvent.drop(target, { dataTransfer: { types: ['Files'], files: [file] } });
      fireEvent(target, drop);
      expect(drop.defaultPrevented).toBe(true);
      expect(target.className).not.toContain('border-accent');
      await waitFor(() => expect(uploads(fetchMock.calls)).toHaveLength(1));
      expect(uploads(fetchMock.calls)[0].url).toBe('/api/v1/sessions/s1/attachments?mode=file');
    });

    it('keeps the spaces of attachment names and shows every character', async () => {
      const exact = (text: string) => text;
      installRoutes({ '/api/v1/sessions/s1/attachments': () => jsonResponse({ file: {} }) });
      render(<Composer session={session()} />);
      const target = screen.getByLabelText('Message').parentElement as HTMLElement;
      const names = ['notes  draft.txt', ' lead ', 'tab\there', 'line\nbreak', 'esc\x1b[2J', 'abc\u202Efdp.exe'];
      const files = names.map(name => new File(['x'], name, { type: 'text/plain' }));
      fireEvent.drop(target, { dataTransfer: { types: ['Files'], files } });
      for (const shown of ['notes  draft.txt', '" lead "', '"tab\\there"', '"line\\nbreak"', '"esc\\x1b[2J"', '"abc\\u202efdp.exe"']) {
        const label = await screen.findByText(shown, { normalizer: exact });
        expect(label).toHaveClass('whitespace-pre', 'text-ellipsis');
        expect(label).not.toHaveClass('truncate');
        const remove = label.closest('li')!.querySelector('button')!;
        expect(remove).toHaveAttribute('aria-label', `Remove ${shown}`);
      }
    });

    it('leaves a plain-text paste to the browser', async () => {
      const fetchMock = uploadRoutes();
      render(<Composer session={session({ prompt_images_supported: true })} />);
      const paste = createEvent.paste(screen.getByLabelText('Message'), { clipboardData: clipboard([], 'hello') });
      fireEvent(screen.getByLabelText('Message'), paste);
      await flushPromises();
      expect(paste.defaultPrevented).toBe(false);
      expect(uploads(fetchMock.calls)).toHaveLength(0);
    });
  });

  describe('turn controls', () => {
    const interruptCommand = { type: 'cancel_turn_for', data: { active_prompt_id: 'p-active' } } as const;
    const steerCommand = {
      type: 'steer',
      data: { active_prompt_id: 'p-active', queued_prompt_id: 'p-queued' },
    } as const;

    it('interrupts the displayed turn with its published command, never the untargeted action', async () => {
      const fetchMock = installRoutes();
      render(
        <Composer
          session={session({
            turn_controls: { status: 'ready', primary: null, interrupt: interruptCommand, message: null },
            capabilities: { ...session().capabilities, interrupt_turn: true },
            verdict: { ...session().verdict, interrupt: true },
          })}
        />,
      );

      fireEvent.click(screen.getByRole('button', { name: 'Interrupt' }));

      await waitFor(() => expect(actionBodies(fetchMock.calls)).toHaveLength(1));
      expect(actionBodies(fetchMock.calls)[0]).toEqual({
        action: 'turn-control',
        session_id: 's1',
        command: interruptCommand,
      });
    });

    it('offers no untargeted interrupt when the worker published controls without one', () => {
      installRoutes();
      render(
        <Composer
          session={session({
            turn_controls: { status: 'unavailable', primary: null, interrupt: null, message: 'No turn to steer.' },
            capabilities: { ...session().capabilities, interrupt_turn: true },
            verdict: { ...session().verdict, interrupt: true },
          })}
        />,
      );
      expect(screen.queryByRole('button', { name: 'Interrupt' })).not.toBeInTheDocument();
    });

    it('still sends the untargeted interrupt for a session that publishes no controls', async () => {
      const fetchMock = installRoutes();
      render(
        <Composer
          session={session({
            capabilities: { ...session().capabilities, interrupt_turn: true },
            verdict: { ...session().verdict, interrupt: true },
          })}
        />,
      );
      fireEvent.click(screen.getByRole('button', { name: 'Interrupt' }));
      await waitFor(() => expect(actionBodies(fetchMock.calls)).toHaveLength(1));
      expect(actionBodies(fetchMock.calls)[0]).toEqual({ action: 'interrupt-turn', session_id: 's1' });
    });

    it('sends the published primary command for steering queued input', async () => {
      const fetchMock = installRoutes();
      render(
        <Composer
          session={session({
            turn_controls: {
              status: 'ready',
              primary: { kind: 'steer', command: steerCommand },
              interrupt: interruptCommand,
              message: null,
            },
          })}
        />,
      );

      fireEvent.click(screen.getByRole('button', { name: 'Steer' }));

      await waitFor(() => expect(actionBodies(fetchMock.calls)).toHaveLength(1));
      expect(actionBodies(fetchMock.calls)[0]).toEqual({
        action: 'turn-control',
        session_id: 's1',
        command: steerCommand,
      });
    });

    it('explains an unconfirmed steering delivery and recovers with resolve_steering or removal', async () => {
      const fetchMock = installRoutes();
      render(
        <Composer
          session={session({
            turn_controls: { status: 'unconfirmed', primary: null, interrupt: null, message: 'Waiting for the worker.' },
            steering: {
              command_id: 'steer-1',
              active_prompt_id: 'p-active',
              queued_prompt_id: 'p-queued',
              status: 'unconfirmed',
              message: 'The worker did not confirm delivery.',
            },
          })}
        />,
      );

      const notice = screen.getByTestId('steering-notice');
      expect(notice).toHaveTextContent('The worker did not confirm delivery.');
      expect(notice).toHaveTextContent('retrying can deliver it twice');
      expect(screen.queryByRole('button', { name: 'Steer' })).not.toBeInTheDocument();

      fireEvent.click(screen.getByRole('button', { name: 'Retry queued prompt' }));
      await waitFor(() => expect(actionBodies(fetchMock.calls)).toHaveLength(1));
      expect(actionBodies(fetchMock.calls)[0]).toEqual({
        action: 'turn-control',
        session_id: 's1',
        command: { type: 'resolve_steering', data: { steering_id: 'steer-1' } },
      });

      const remove = screen.getByRole('button', { name: 'Remove queued prompt' });
      await waitFor(() => expect(remove).toBeEnabled());
      fireEvent.click(remove);
      await waitFor(() => expect(actionBodies(fetchMock.calls)).toHaveLength(2));
      expect(actionBodies(fetchMock.calls)[1]).toEqual({
        action: 'remove-queued-prompt',
        session_id: 's1',
        queue_id: 'p-queued',
      });

      fireEvent.click(screen.getByRole('button', { name: 'Keep queued' }));
      expect(screen.queryByTestId('steering-notice')).not.toBeInTheDocument();
    });
  });
});
