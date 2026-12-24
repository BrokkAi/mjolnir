import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { Bot, Eye, FileDiff, Info, LoaderCircle, RotateCw, ShieldAlert, ShieldCheck, X } from 'lucide-react';
import { getSessionDiff } from '@/api/client';
import type { NativeAgent, SessionDiff, SessionRow } from '@/api/types';
import { describeError } from '@/features/conversation/format';
import { selectSessionRow, serverNow, useSessionStore } from '@/stores/useSessionStore';
import { useUiStore } from '@/stores/useUiStore';
import { isIdleAttention } from '@/stores/selectors';
import { activeLocale, t, tc, tf, tn } from '@/l10n';
import { DiffView } from './DiffView';
import { displayAttention, snippet } from './model';
import { useDesktop, type PanelMode } from './store';
import { AttentionGlyph, Button, IconButton, withElements } from './ui';
import { useViewerSessionsPage } from '@/features/useViewerSessionsPage';
import { compareSessionCreation } from './sessionOrder';

function Empty({ children }: { children: ReactNode }) {
  return <div className="px-4 py-8 text-center text-muted">{children}</div>;
}

/** Above this many changed files the panel shows one file at a time. */
const WHOLE_DIFF_FILE_LIMIT = 40;

/**
 * The session's working-tree diff. The daemon answers an unfiltered request
 * with the file list and a summary, and a request that names paths with their
 * patch. So the list loads first; the patch then loads for the selected file,
 * or for every changed file when there are few enough to read as one diff.
 * Both load again when a turn ends or the person asks.
 */
function Changes({ session }: { session: SessionRow }) {
  // The diff is read from the session's target, which only a live session has.
  if (session.lifecycle !== 'live') {
    return (
      <Empty>
        {session.lifecycle === 'suspended'
          ? t('This session is suspended, so its working tree is not loaded. Resume it to see its changes.')
          : t('Changes appear once the session is live.')}
      </Empty>
    );
  }
  return <LiveChanges session={session} />;
}

function LiveChanges({ session }: { session: SessionRow }) {
  const id = session.id;
  const [index, setIndex] = useState<SessionDiff | null>(null);
  const [patch, setPatch] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [path, setPath] = useState<string | null>(null);
  const [reload, setReload] = useState(0);
  const working = session.verdict.working;
  const wasWorking = useRef(working);

  // A finished turn is when the tree most likely changed.
  useEffect(() => {
    if (wasWorking.current && !working) setReload(value => value + 1);
    wasWorking.current = working;
  }, [working]);

  useEffect(() => {
    const abort = new AbortController();
    setLoading(true);
    setError(null);
    getSessionDiff(id, {}, abort.signal)
      .then(result => {
        setIndex(result);
        // A file that is no longer changed cannot stay selected.
        setPath(current => (current && result.tracked_files?.some(file => file.path === current) ? current : null));
      })
      .catch(failure => {
        if (abort.signal.aborted) return;
        setIndex(null);
        setError(describeError(failure));
      })
      .finally(() => {
        if (!abort.signal.aborted) setLoading(false);
      });
    return () => abort.abort();
  }, [id, reload]);

  const tracked = useMemo(() => index?.tracked_files ?? [], [index]);
  const untracked = index?.untracked_files ?? [];
  const tooMany = tracked.length > WHOLE_DIFF_FILE_LIMIT;
  const wanted = useMemo(
    () => (path ? [path] : tooMany ? [] : tracked.filter(file => !file.binary).map(file => file.path)),
    [path, tooMany, tracked],
  );
  const wantedKey = wanted.join('\n');

  useEffect(() => {
    if (!index || wanted.length === 0) {
      setPatch(null);
      return;
    }
    const abort = new AbortController();
    setPatch(null);
    getSessionDiff(id, { paths: wanted }, abort.signal)
      .then(result => setPatch(result.diff))
      .catch(failure => {
        if (!abort.signal.aborted) setError(describeError(failure));
      });
    return () => abort.abort();
    // `wanted` is fully described by its joined key.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [id, index, wantedKey]);

  const totals = tracked.reduce((sum, file) => ({ add: sum.add + (file.insertions ?? 0), del: sum.del + (file.deletions ?? 0) }), { add: 0, del: 0 });
  const empty = index && tracked.length === 0 && untracked.length === 0;

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex shrink-0 items-center gap-2 border-b border-line px-3 py-1.5 text-[12px] text-muted">
        {index ? (
          <span className="truncate">
            {tn(tracked.length, '%d changed', '%d changed', tracked.length)}
            {untracked.length > 0 && `, ${tn(index.untracked_total ?? untracked.length, '%d untracked', '%d untracked', index.untracked_total ?? untracked.length)}`} ·{' '}
            <span className="text-ok">+{totals.add}</span> <span className="text-danger">−{totals.del}</span>
            {index.base && <> · {withElements(t('since %s'), <span className="font-mono">{index.base.slice(0, 9)}</span>)}</>}
          </span>
        ) : (
          <span>{t('Working tree changes')}</span>
        )}
        <span className="ml-auto">
          <IconButton title={t('Refresh changes')} disabled={loading} onClick={() => setReload(value => value + 1)}>
            <RotateCw size={13} className={loading ? 'animate-spin' : ''} />
          </IconButton>
        </span>
      </div>
      {error && <p role="alert" className="border-b border-danger/40 bg-danger/10 px-3 py-2 text-[12px] text-danger">{error}</p>}
      {loading && !index && <Empty><LoaderCircle className="mx-auto size-5 animate-spin" aria-hidden /></Empty>}
      {empty && !error && <Empty>{t('This session has not changed any files.')}</Empty>}
      {index && !empty && (
        <>
          <ul className="max-h-[32%] shrink-0 overflow-y-auto border-b border-line py-1 font-mono text-[12px]" aria-label={t('Changed files')}>
            {tracked.map(file => (
              <li key={file.path}>
                <button
                  type="button"
                  aria-pressed={path === file.path}
                  onClick={() => setPath(path === file.path ? null : file.path)}
                  className={`flex w-full items-center gap-2 px-3 py-0.5 text-left hover:bg-raised ${path === file.path ? 'bg-raised text-fg' : ''}`}
                >
                  <span className="min-w-0 flex-1 truncate" title={file.path}>{file.path}</span>
                  {file.binary ? <span className="text-muted">{t('binary')}</span> : (
                    <span className="shrink-0"><span className="text-ok">+{file.insertions ?? 0}</span> <span className="text-danger">−{file.deletions ?? 0}</span></span>
                  )}
                </button>
              </li>
            ))}
            {untracked.map(file => (
              <li key={file} className="flex items-center gap-2 px-3 py-0.5 text-muted">
                <span className="min-w-0 flex-1 truncate" title={file}>{file}</span>
                <span className="shrink-0 font-sans">{t('untracked')}</span>
              </li>
            ))}
          </ul>
          <div className="min-h-0 flex-1 overflow-auto">
            {path && (
              <button type="button" onClick={() => setPath(null)} className="block w-full border-b border-line px-3 py-1 text-left text-[12px] text-accent hover:bg-raised">
                {tf('Showing %s. Show all files', path)}
              </button>
            )}
            {wanted.length === 0 ? (
              <Empty>
                {tooMany
                  ? tn(tracked.length, '%d file changed. Pick one above to read its diff.', '%d files changed. Pick one above to read its diff.', tracked.length)
                  : t('Only untracked or binary files changed; there is no diff to show.')}
              </Empty>
            ) : patch === null ? (
              !error && <Empty><LoaderCircle className="mx-auto size-5 animate-spin" aria-hidden /></Empty>
            ) : patch ? (
              <DiffView text={patch} />
            ) : (
              <Empty>{path ? tf('No differences in %s.', path) : t('No differences in the changed files.')}</Empty>
            )}
          </div>
        </>
      )}
    </div>
  );
}

function SessionLine({ row, label, active }: { row: SessionRow; label: string; active: boolean }) {
  const open = useDesktop(state => state.open);
  return (
    <button
      type="button"
      onClick={event => open(row.id, event.altKey)}
      className={`flex w-full items-start gap-2 border-b border-line px-3 py-2 text-left hover:bg-raised ${active ? 'bg-raised' : ''}`}
    >
      <span className="mt-0.5"><AttentionGlyph {...displayAttention(row)} /></span>
      <span className="min-w-0 flex-1">
        <span className="block truncate font-medium">{row.title || row.id}</span>
        <span className="block truncate text-[12px] text-muted">{snippet(row, serverNow())}</span>
        <span className="block truncate text-[11px] text-muted">{label} · {row.profile_id} · {row.target_id}</span>
      </span>
    </button>
  );
}

function Review({ session }: { session: SessionRow }) {
  const rows = useSessionStore(state => state.sessionsById);
  const page = useViewerSessionsPage({ scope: 'children', parent_id: session.id, child_kind: 'reviewer' });
  const children = { ...Object.fromEntries(page.rows.map(row => [row.id, row])), ...rows };
  const config = useSessionStore(state => state.meta?.review_config);
  const detail = session.detail === false ? undefined : session;
  const review = detail?.turn_review;
  const reviewers = (session.reviewer_session_ids ?? []).map(id => children[id]).filter((row): row is SessionRow => Boolean(row));
  const start = () =>
    void useSessionStore
      .getState()
      .dispatchAction({ action: 'start-review', session_id: session.id })
      .catch(error => useUiStore.getState().pushToast('error', tf('Could not start a review: %s', describeError(error))));
  const canStart = session.capabilities.open && !session.transitioning && !session.verdict.review_working;
  const trigger = detail?.review_trigger ?? config?.trigger;
  const bad = review?.verdict && !/clean|pass|approve|ok/i.test(review.verdict.kind);

  return (
    <div className="min-h-0 flex-1 overflow-y-auto">
      <div className="space-y-2 p-3">
        {detail?.review_unavailable && (
          <p role="alert" className="rounded border border-danger/50 bg-danger/10 p-2.5 text-[12px] text-danger">{detail.review_unavailable}</p>
        )}
        {review ? (
          <div className={`rounded border bg-surface p-2.5 ${bad ? 'border-danger/50' : 'border-line'}`}>
            <div className="flex items-center gap-2 font-semibold">
              {session.verdict.review_working ? <LoaderCircle size={14} className="animate-spin text-accent" aria-hidden /> : bad ? <ShieldAlert size={14} className="text-danger" aria-hidden /> : <ShieldCheck size={14} className="text-ok" aria-hidden />}
              <span>{tf('Review: %s', review.status)}</span>
              {review.verdict && <span className={`rounded px-1.5 text-[11px] ${bad ? 'bg-danger text-accent-fg' : 'bg-raised text-muted'}`}>{review.verdict.kind}</span>}
            </div>
            {review.verdict?.text && <p className="mt-2 whitespace-pre-wrap text-[12px] leading-relaxed text-fg/90">{review.verdict.text}</p>}
            {review.roles && review.roles.length > 0 && (
              <ul className="mt-2 space-y-0.5 text-[12px] text-muted">
                {review.roles.map(role => <li key={role.label}>{role.label}: <span className="text-fg">{role.state}</span></li>)}
              </ul>
            )}
          </div>
        ) : (
          <p className="text-muted">
            {detail && detail.review_count > 0
              ? tn(detail.review_count, '%d review has run on this session.', '%d reviews have run on this session.', detail.review_count)
              : t('No review has run on this session.')}
          </p>
        )}
        <div className="flex items-center gap-2">
          <Button primary={!review} onClick={start} disabled={!canStart}><Eye size={13} aria-hidden /> {review ? t('Review again') : t('Start review')}</Button>
          {trigger && <span className="text-[11px] text-muted">{trigger === 'push' ? t('Automatic review: before every push') : t('Automatic review: off')}</span>}
        </div>
      </div>
      {reviewers.length > 0 && (
        <>
          <h3 className="border-y border-line bg-surface px-3 py-1 text-[11px] font-semibold uppercase tracking-wide text-muted">{t('Reviewers')}</h3>
          {reviewers.map(row => <SessionLine key={row.id} row={row} label={t('reviewer')} active={false} />)}
        </>
      )}
      {page.error && <button type="button" onClick={page.retry} role="alert" className="px-3 text-danger">{page.error}</button>}
      {page.hasMore && <Button onClick={page.loadMore} disabled={page.loading}>{t('Load more')}</Button>}
    </div>
  );
}

/** A native sub-agent's state, which the agent's harness reports. */
const NATIVE_STATE: Record<NativeAgent['state'], () => string> = {
  running: () => tc('sub-agent state', 'running'),
  completed: () => tc('sub-agent state', 'completed'),
  failed: () => tc('sub-agent state', 'failed'),
  cancelled: () => tc('sub-agent state', 'cancelled'),
  disconnected: () => tc('sub-agent state', 'disconnected'),
};

const NATIVE_TONE: Record<NativeAgent['state'], string> = {
  running: 'text-ok',
  completed: 'text-muted',
  failed: 'text-danger',
  cancelled: 'text-muted',
  disconnected: 'text-warn',
};

function Agents({ session }: { session: SessionRow }) {
  const rows = useSessionStore(state => state.sessionsById);
  const root = useSessionStore(state => (session.subagent_parent_id && selectSessionRow(state, session.subagent_parent_id)) || session);
  const page = useViewerSessionsPage({ scope: 'children', parent_id: root.id });
  const children = useMemo(
    () => {
      const ids = new Set(root.subagent_session_ids ?? []);
      return Object.values({ ...Object.fromEntries(page.rows.map(row => [row.id, row])), ...rows })
        .filter(row => row.subagent_parent_id === root.id && (Boolean(rows[row.id]) || ids.has(row.id)))
        .sort(compareSessionCreation);
    },
    [rows, page.rows, root.id, root.subagent_session_ids],
  );
  const reviewerIds = new Set(root.reviewer_session_ids ?? []);
  const native = root.detail === false ? [] : root.native_subagents ?? [];
  const nativeAttention = (root.detail === false ? undefined : root.native_subagent_attention) ?? {};
  // Like the terminal's Sub-agents list, the panel opens without idle
  // sub-agents. Reviewers and the open session stay listed.
  const [showIdle, setShowIdle] = useState(false);
  if (children.length === 0 && native.length === 0 && !page.loading && !page.error && !page.hasMore) return <Empty>{t('This session has not started any sub-agents.')}</Empty>;
  const shownChildren = showIdle
    ? children
    : children.filter(row => reviewerIds.has(row.id) || row.id === session.id || !isIdleAttention(row.attention));
  const shownNative = showIdle ? native : native.filter(agent => !isIdleAttention(nativeAttention[agent.session_id]));
  const idleCount = children.length - shownChildren.length + native.length - shownNative.length;
  return (
    <div className="min-h-0 flex-1 overflow-y-auto">
      <SessionLine row={root} label={t('parent')} active={root.id === session.id} />
      <div className="pl-4">
        {shownChildren.map(row => <SessionLine key={row.id} row={row} label={reviewerIds.has(row.id) ? t('reviewer') : t('sub-agent')} active={row.id === session.id} />)}
        {shownNative.map(agent => (
          <div key={agent.stable_id ?? agent.session_id} className="flex items-center gap-2 border-b border-line px-3 py-2">
            <Bot size={14} className="shrink-0 text-muted" aria-hidden />
            <span className="min-w-0 flex-1 truncate">{agent.name}</span>
            <span className={`shrink-0 text-[11px] ${NATIVE_TONE[agent.state]}`}>{NATIVE_STATE[agent.state]?.() ?? agent.state}</span>
          </div>
        ))}
      </div>
      {showIdle ? (
        <Button onClick={() => setShowIdle(false)}>{t('Hide idle sub-agents')}</Button>
      ) : idleCount > 0 ? (
        <Button onClick={() => setShowIdle(true)}>{tn(idleCount, 'Show %d idle sub-agent', 'Show %d idle sub-agents', idleCount)}</Button>
      ) : null}
      {page.error && <button type="button" onClick={page.retry} role="alert" className="px-3 text-danger">{page.error}</button>}
      {page.hasMore && <Button onClick={page.loadMore} disabled={page.loading}>{t('Load more')}</Button>}
      {children.length > 0 && <p className="px-3 py-2 text-[11px] text-muted">{t('Click to open. Alt-click opens beside the current session.')}</p>}
    </div>
  );
}

function InfoTab({ session }: { session: SessionRow }) {
  const meta = useSessionStore(state => state.meta);
  const full = session.detail === false ? undefined : session;
  const workspace = meta?.workspaces?.find(item => item.id === session.workspace_id);
  const bundle = meta?.bundles.find(item => item.id === session.bundle_id);
  const facts: [string, ReactNode][] = [
    [t('Session'), <span className="font-mono">{session.id}</span>],
    [t('State'), `${session.lifecycle} · ${session.state}`],
    [t('Target'), session.target_id],
    [t('Profile'), session.profile_id],
    [t('Workspace'), workspace?.name ?? session.workspace_id ?? '—'],
    [t('Repository'), bundle?.primary_repository ?? session.bundle_id],
    [t('Location'), session.display_location || '—'],
    [t('Branch'), full?.branch ?? '—'],
    [t('Base'), full?.base ? <span className="font-mono">{full.base}</span> : '—'],
    [t('Publication'), full?.publication_state ?? '—'],
    [t('Checkpoint'), full ? (full.has_checkpoint ? tc('checkpoint', 'present') : tc('checkpoint', 'none')) : '—'],
    [t('Created'), new Date(session.created_at).toLocaleString(activeLocale())],
    [t('Updated'), new Date(session.updated_at).toLocaleString(activeLocale())],
  ];
  return (
    <dl className="min-h-0 flex-1 overflow-y-auto p-3 text-[12px]">
      {facts.map(([label, value]) => (
        <div key={label} className="flex gap-3 border-b border-line/60 py-1.5">
          <dt className="w-24 shrink-0 text-muted">{label}</dt>
          <dd className="min-w-0 flex-1 select-text break-words">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

export function SidePanel({ sessionId }: { sessionId: string }) {
  const session = useSessionStore(state => selectSessionRow(state, sessionId));
  const mode = useDesktop(state => state.panel);
  const width = useDesktop(state => state.panelWidth);
  const set = useDesktop(state => state.set);
  if (!mode) return null;
  const tabs: { mode: PanelMode; label: string; icon: ReactNode }[] = [
    { mode: 'changes', label: t('Changes'), icon: <FileDiff size={12} aria-hidden /> },
    { mode: 'review', label: t('Review'), icon: <Eye size={12} aria-hidden /> },
    { mode: 'agents', label: t('Agents'), icon: <Bot size={12} aria-hidden /> },
    { mode: 'info', label: t('Info'), icon: <Info size={12} aria-hidden /> },
  ];
  return (
    <aside style={{ width }} className="flex shrink-0 flex-col bg-bg" aria-label={t('Session details')}>
      <div className="flex h-9 shrink-0 items-center gap-0.5 border-b border-line bg-surface px-1.5" role="tablist">
        {tabs.map(tab => (
          <button
            key={tab.mode}
            type="button"
            role="tab"
            aria-selected={mode === tab.mode}
            onClick={() => set({ panel: tab.mode })}
            className={`inline-flex items-center gap-1.5 rounded px-2 py-1 text-[12px] ${mode === tab.mode ? 'bg-raised text-fg' : 'text-muted hover:text-fg'}`}
          >
            {tab.icon}
            {tab.label}
          </button>
        ))}
        <span className="ml-auto"><IconButton title={t('Close panel')} onClick={() => set({ panel: null })}><X size={14} /></IconButton></span>
      </div>
      {!session ? (
        <Empty>{t('Select a session.')}</Empty>
      ) : mode === 'changes' ? (
        <Changes session={session} />
      ) : mode === 'review' ? (
        <Review session={session} />
      ) : mode === 'agents' ? (
        <Agents session={session} />
      ) : (
        <InfoTab session={session} />
      )}
    </aside>
  );
}
