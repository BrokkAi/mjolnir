import type { PriorityTarget } from '../../electron/deeplink';
import type { SessionRow } from '@/api/types';
import { flushSync } from 'react-dom';
import { useSessionStore } from '@/stores/useSessionStore';
import { useUiStore } from '@/stores/useUiStore';
import { operatorAwayShown } from '@/features/notifications/operatorPresence';
import { t } from '@/l10n';
import { type ConversationTarget, useDesktop } from './store';
import { commandDisposition, type CommandContext } from './commandGate';
import { RecentSessions } from './sessionNavigationState';

const recent = new RecentSessions();

type Pane = 'main' | 'split';

export function currentCommandContext(): CommandContext {
  const session = useSessionStore.getState();
  const desktop = useDesktop.getState();
  return {
    signedIn: session.auth === 'signed_in',
    loaded: session.meta !== null,
    away: operatorAwayShown(),
    modal: desktop.modal,
    sessionMenuOpen: desktop.sessionMenu !== null,
    webLayersOpen: useUiStore.getState().layers.length > 0,
    domModalOpen: Boolean(document.querySelector('dialog[open], [role="dialog"], [role="menu"]')),
  };
}

/** Check at dispatch and again before moving focus after a render. */
export function canNavigate(): boolean {
  return commandDisposition('find', currentCommandContext()) === 'run';
}

export function focusedRoute() {
  const route = useUiStore.getState().route;
  const { focused, splitRoute } = useDesktop.getState();
  return route.name === 'conversation' && focused === 'split' && splitRoute ? splitRoute : route;
}

function currentSession(): string | null {
  const route = focusedRoute();
  return route.name === 'conversation' ? route.sessionId : null;
}

function available(id: string): boolean {
  // Absence from the current snapshot is not proof: archived and on-demand
  // conversations may not be listed. A successful 404 is authoritative.
  return !useSessionStore.getState().missingSessions[id];
}

function hasAttachments(pane: Pane): boolean {
  return Boolean(document.querySelector(`section[data-pane="${pane}"] [data-has-attachments="true"]`));
}

// A page replaces both composers. The accepted send has already consumed
// its attachments, even if React has not yet removed their previews.
export function canLeaveConversations(sentPane?: Pane): boolean {
  if ((sentPane !== 'main' && hasAttachments('main')) || (sentPane !== 'split' && hasAttachments('split'))) {
    useUiStore.getState().pushToast('info', t('Finish or remove attachments before switching sessions.'));
    return false;
  }
  return true;
}

export function sessionResumeAction(session: SessionRow): (() => void) | undefined {
  const workspaceId = session.workspace_id;
  if (!session.capabilities.resume || !workspaceId) return;
  return () => {
    if (canLeaveConversations()) useUiStore.getState().navigate({ name: 'resume', workspaceId, sessionId: session.id });
  };
}

export function openPriority(target?: Partial<PriorityTarget>, sentPane?: Pane): boolean {
  if (!canLeaveConversations(sentPane)) return false;
  const desktop = useDesktop.getState();
  if (desktop.modal?.kind === 'palette' || desktop.modal?.kind === 'shortcuts') desktop.closeModal();
  const ui = useUiStore.getState();
  const decisionId = target?.decisionId ?? null;
  if (decisionId) ui.setPriorityTab('notifications');
  else if (target?.tab) ui.setPriorityTab(target.tab);
  ui.setPendingDecisionId(decisionId);
  ui.navigate({ name: 'priority' });
  return true;
}

export function focusComposer(section: HTMLElement): void {
  const composer = section.querySelector<HTMLTextAreaElement>('[data-has-attachments] textarea:not(:disabled)');
  (composer ?? section).focus();
}

/** Select an already visible pane, or open the session in the focused pane. */
export function activateSession(target: ConversationTarget): void {
  const id = typeof target === 'string' ? target : target.sessionId;
  // Commit the destination before focusing it. A later frame could steal
  // focus from the next click or send the next keystroke to the old pane.
  flushSync(() => {
    const route = useUiStore.getState().route;
    const desktop = useDesktop.getState();
    if (route.name === 'conversation' && route.sessionId === id) {
      desktop.focus('main');
      if (typeof target !== 'string') useUiStore.getState().navigate(target);
    } else if (route.name === 'conversation' && desktop.splitRoute?.sessionId === id) {
      if (typeof target === 'string') desktop.focus('split');
      else desktop.open(target, true);
    } else desktop.open(target);
  });
  if (currentSession() !== id || !canNavigate()) return;
  const pane = useDesktop.getState().focused;
  const section = document.querySelector<HTMLElement>(`section[data-pane="${pane}"]`);
  if (section) focusComposer(section);
}

/** Focus the other visible conversation. */
export function focusOtherPane(): void {
  const route = useUiStore.getState().route;
  const desktop = useDesktop.getState();
  if (route.name !== 'conversation' || !desktop.splitRoute) return;
  activateSession(desktop.focused === 'main' ? desktop.splitRoute.sessionId : route.sessionId);
}

/** Call for each Ctrl+Tab, then finishRecentSessionCycle on Ctrl release. */
export function cycleRecentSession(reverse: boolean): void {
  const current = currentSession();
  const route = useUiStore.getState().route;
  const desktop = useDesktop.getState();
  const protectedPane = route.name === 'conversation' && hasAttachments(desktop.focused);
  let blocked = false;
  const id = recent.next(current, reverse, available, candidate => {
    const safe = !protectedPane || (route.name === 'conversation' && (candidate === route.sessionId || candidate === desktop.splitRoute?.sessionId));
    if (!safe) blocked = true;
    return safe;
  });
  if (!id && blocked) {
    useUiStore.getState().pushToast('info', t('Finish or remove attachments before switching sessions.'));
    return;
  }
  if (id) activateSession(id);
}

export function finishRecentSessionCycle(): void {
  recent.finish(currentSession());
}

/** Call when the focused conversation changes, including route history. */
export function recordFocusedSession(id: string | null): void {
  if (id && available(id)) recent.visit(id);
}

/** Forget visits when this window changes or loses its signed-in identity. */
export function clearRecentSessions(): void {
  recent.clear();
}
