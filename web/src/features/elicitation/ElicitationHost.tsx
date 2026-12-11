// The elicitation entry point mounted above the composer.
//
// - No pending requests: render nothing.
// - Pending requests appear in a card above the composer on every viewport.

import { useEffect, useMemo, useState } from 'react';
import type { ViewerSession } from '../../api/types';
import { pruneElicitationSubmissionsForSessions, useSessionStore } from '../../stores/useSessionStore';
import { elicitationSubmissionKey, useUiStore } from '../../stores/useUiStore';
import { ElicitationCard } from './ElicitationCard';

export interface ElicitationHostProps {
  session: ViewerSession;
  /**
   * Whether passively mounted inline sheets autofocus their free-text input.
   * Defaults to true for a single conversation above the composer; Priority
   * passes false so newly arriving cards never steal focus from another draft.
   */
  autoFocusInline?: boolean;
  /**
   * When set, restrict the rendered and answerable requests to this exact
   * published request id (e.g. a person-owned elicitation on a subagent that
   * also has a parent-routed request). Draft pruning still observes the full
   * `session.pending_elicitations` list.
   */
  requestId?: string;
}

export function ElicitationHost({
  session,
  autoFocusInline = true,
  requestId,
}: ElicitationHostProps) {
  const [activeId, setActiveId] = useState<string | undefined>(
    requestId ?? session.pending_elicitations?.[0]?.id,
  );
  const elicitationSubmissions = useUiStore(state => state.elicitationSubmissions);

  const pending = useMemo(() => session.pending_elicitations ?? [], [session.pending_elicitations]);
  const pendingIds = pending.map(request => request.id);
  const pendingSignature = pendingIds.join('\u001f');

  const visible = useMemo(
    () =>
      pending.filter(
        request =>
          (!requestId || request.id === requestId) &&
          elicitationSubmissions[elicitationSubmissionKey(session.id, request.id)]?.status !== 'answered',
      ),
    [pending, requestId, elicitationSubmissions, session.id],
  );

  // Keep the active request pointing at something still pending.
  useEffect(() => {
    if (visible.length === 0) {
      if (activeId !== undefined) setActiveId(undefined);
      return;
    }
    if (!activeId || !visible.some(request => request.id === activeId)) {
      setActiveId(visible[0].id);
    }
  }, [activeId, visible]);

  const active = visible.find(request => request.id === activeId) ?? visible[0];
  // Canonicalize the card key so switching between a reviewed parent's
  // `review.<child>.<inner>` projection and the reviewer child's raw `<inner>`
  // keeps the card and its in-progress draft mounted without reset.
  const requestKey = active ? elicitationSubmissionKey(session.id, active.id) : null;

  // A request that left the stream also loses its draft and answered marker.
  // A summary row omits `pending_elicitations`; it must not delete state the
  // detail row still owns.
  useEffect(() => {
    if ((session as { detail?: boolean }).detail === false) return;
    pruneElicitationSubmissionsForSessions(useSessionStore.getState().sessionsById, session);
  }, [pendingSignature, session.id]); // eslint-disable-line react-hooks/exhaustive-deps

  if (!active || !requestKey || visible.length === 0) return null;

  const pendingIndex = visible.indexOf(active);
  const onSubmitted = () => {};

  return <ElicitationCard
    key={requestKey} session={session} request={active} pendingIndex={pendingIndex} pendingTotal={visible.length}
    variant="conversation" autoFocus={autoFocusInline} onSubmitted={onSubmitted} />;
}
