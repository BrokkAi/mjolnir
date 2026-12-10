// The elicitation entry point mounted above the composer.
//
// - No pending requests: render nothing.
// - A dock is always visible while something waits.
// - Phones auto-open the full-height sheet once for each unseen request, and
//   "Peek transcript" collapses it back to the dock without losing drafts.
// - Desktops show the spacious inline card by default and can expand it into
//   the same modal sheet.

import { useEffect, useMemo, useRef, useState } from 'react';
import type { ViewerSession } from '../../api/types';
import { useMediaQuery } from '../../components/shell/useMediaQuery';
import { useUiStore } from '../../stores/useUiStore';
import { ElicitationDock } from './ElicitationDock';
import { ElicitationSheet } from './ElicitationSheet';
import { pruneElicitationDrafts } from './elicitationDrafts';

export interface ElicitationHostProps {
  session: ViewerSession;
  /**
   * Whether a phone viewport auto-opens the modal sheet for an unseen
   * request. Defaults to true for a conversation above the composer;
   * Priority passes false so several cards never pop sheets over the feed.
   */
  autoOpenPhone?: boolean;
  /**
   * Whether passively mounted inline sheets autofocus their free-text input.
   * Defaults to true for a single conversation above the composer; Priority
   * passes false so newly arriving cards never steal focus from another draft.
   * Explicitly opened modal sheets always autofocus.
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
  autoOpenPhone = true,
  autoFocusInline = true,
  requestId,
}: ElicitationHostProps) {
  const isPhone = !useMediaQuery('(min-width: 640px)');
  // Tie modal expansion to the exact `${session.id}:${request.id}` the operator
  // opened so a newly published request never silently swaps into an already
  // open sheet under a follow-up click.
  const [expandedKey, setExpandedKey] = useState<string | null>(null);
  const [activeId, setActiveId] = useState<string | undefined>(
    requestId ?? session.pending_elicitations?.[0]?.id,
  );
  const [answeredIds, setAnsweredIds] = useState<ReadonlySet<string>>(() => new Set());
  const seenIds = useRef(new Set<string>());

  const pending = useMemo(() => session.pending_elicitations ?? [], [session.pending_elicitations]);
  const pendingIds = pending.map(request => request.id);
  const pendingSignature = pendingIds.join('\u001f');

  // Retire optimistic answers once the stream publishes them.
  useEffect(() => {
    setAnsweredIds(current => {
      if (current.size === 0) return current;
      const next = new Set([...current].filter(id => pendingIds.includes(id)));
      return next.size === current.size ? current : next;
    });
  }, [pendingSignature]); // eslint-disable-line react-hooks/exhaustive-deps

  const visible = useMemo(
    () =>
      pending.filter(
        request =>
          (!requestId || request.id === requestId) &&
          !answeredIds.has(request.id),
      ),
    [pending, requestId, answeredIds],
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
  const requestKey = active ? `${session.id}:${active.id}` : null;
  const expanded = requestKey !== null && expandedKey === requestKey;

  useEffect(() => {
    setExpandedKey(current => (current !== null && current !== requestKey ? null : current));
  }, [requestKey]);

  // Auto-open once per unseen active request on a phone viewport. Marking only
  // the active request as seen ensures a second request that was already queued
  // still auto-opens on phone once the first is answered, while Priority
  // (autoOpenPhone=false) keeps explicit-open behavior.
  useEffect(() => {
    if (!active || !requestKey) return;
    if (seenIds.current.has(active.id)) return;
    seenIds.current.add(active.id);
    if (isPhone && autoOpenPhone) setExpandedKey(requestKey);
  }, [active, autoOpenPhone, isPhone, requestKey]);

  // A request that left the stream also loses its draft. A summary row omits
  // `pending_elicitations`; it must not delete drafts the detail row still owns.
  useEffect(() => {
    if ((session as { detail?: boolean }).detail === false) return;
    pruneElicitationDrafts(session.id, pendingIds);
  }, [pendingSignature, session.id]); // eslint-disable-line react-hooks/exhaustive-deps

  // Back / Escape collapse the sheet before leaving the conversation.
  useEffect(() => {
    if (!expanded) return;
    return useUiStore.getState().registerBackLayer(() => setExpandedKey(null));
  }, [expanded]);

  if (!active || !requestKey || visible.length === 0) return null;

  const pendingIndex = visible.indexOf(active);
  const onSubmitted = () => {
    setAnsweredIds(current => new Set([...current, active.id]));
  };

  return (
    <div className="min-w-0">
      <ElicitationDock
        request={active}
        pendingIndex={pendingIndex}
        pendingTotal={visible.length}
        onAnswer={() => setExpandedKey(requestKey)}
      />
      {expanded ? (
        <ElicitationSheet
          key={requestKey}
          session={session}
          request={active}
          pendingIndex={pendingIndex}
          pendingTotal={visible.length}
          variant="modal"
          autoFocus
          onPeek={() => setExpandedKey(null)}
          onSubmitted={onSubmitted}
        />
      ) : !isPhone ? (
        <div className="mt-2 min-w-0">
          <ElicitationSheet
            key={requestKey}
            session={session}
            request={active}
            pendingIndex={pendingIndex}
            pendingTotal={visible.length}
            variant="inline"
            autoFocus={autoFocusInline}
            onPeek={() => setExpandedKey(null)}
            onExpand={() => setExpandedKey(requestKey)}
            onSubmitted={onSubmitted}
          />
        </div>
      ) : null}
    </div>
  );
}
