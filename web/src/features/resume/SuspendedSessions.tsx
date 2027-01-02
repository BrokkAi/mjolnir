import { ClippedSessionTitle } from '../../components/ClippedSessionTitle';
import { sessionTitle } from '../../api/types';
import { useViewerSessionsPage } from '../useViewerSessionsPage';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { ArrowLeft, LoaderCircle, RefreshCw } from 'lucide-react';
import { preflightResume } from '../../api/client';
import {
  isSuspendedCatalogRow,
  isSummaryRow,
  normalizeMountAccess,
  serializeAdditionalMount,
  type LaunchAvailability,
  type PreflightResume,
  type ResumeQueueDisposition,
  type ViewerProfile,
  type ViewerTarget,
} from '../../api/types';
import { selectDetailLoading, selectDetailError, selectSessionRowOr, useRetainedSessionDetail, useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { activeMounts, DirectoriesLeftOut, type MountDraft, mountDrafts, MountDraftEditor, omittedSources } from '../new-session/MountsEditor';
import { RecoveryHoldNotice, hasRecoveryHold } from '../lifecycle/ContainerUpgradeHold';
import { MissingDirectoryResume, type ReplacementDirectory } from './MissingDirectoryResume';
import { RawConversionPreview } from './RawConversionPreview';
import { containerSizeOf, readSizeEdit, sizeFields } from '../containerSize';
import { destinationOf, UnlistedDestination } from '../destinationTarget';
import { activeLocale, t, tc, tf, tn } from '../../l10n';
import { visiblePath } from '../../visibleText';

export interface SuspendedSessionsProps {
  workspaceId: string;
  sessionId?: string;
}


function describe(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function availabilityOfTarget(target: ViewerTarget | undefined): {
  status: LaunchAvailability;
  reason?: string;
} {
  if (!target) return { status: 'unknown' };
  switch (target.availability.status) {
    case 'available':
      return { status: 'ready' };
    case 'missing':
      return { status: 'unavailable', reason: target.availability.reason };
    default:
      return { status: 'unknown' };
  }
}

function availabilityOfProfile(profile: ViewerProfile | undefined): {
  status: LaunchAvailability;
  reason?: string;
} {
  if (!profile) return { status: 'unknown' };
  switch (profile.availability.status) {
    case 'available':
      return { status: 'ready' };
    case 'missing':
      return { status: 'unavailable', reason: profile.availability.reason };
    default:
      return { status: 'unknown' };
  }
}

const BADGE_LABEL: Record<LaunchAvailability, () => string> = {
  ready: () => tc('launch availability', 'ready'),
  stale: () => tc('launch availability', 'stale'),
  unavailable: () => tc('launch availability', 'unavailable'),
  unknown: () => tc('launch availability', 'unknown'),
};

const BADGE: Record<LaunchAvailability, string> = {
  ready: 'border-ok/40 bg-ok/10 text-ok',
  stale: 'border-warn/40 bg-warn/10 text-warn',
  unavailable: 'border-danger/40 bg-danger/10 text-danger',
  unknown: 'border-line bg-raised text-muted',
};

function Badge({ status, reason }: { status: LaunchAvailability; reason?: string }) {
  return (
    <span className="flex flex-col gap-0.5">
      <span className={`w-fit rounded-full border px-2 py-0.5 text-[11px] font-medium ${BADGE[status]}`}>
        {BADGE_LABEL[status]()}
      </span>
      {reason && <span className="text-xs text-warn">{reason}</span>}
    </span>
  );
}

function recency(iso: string | undefined): string {
  if (!iso) return t('unknown time');
  const timestamp = Date.parse(iso);
  if (!Number.isFinite(timestamp)) return iso;
  return new Date(timestamp).toLocaleString(activeLocale(), {
    month: 'short',
    day: 'numeric',
    hour: 'numeric',
    minute: '2-digit',
  });
}

/** Suspended and resumable sessions, with the resume preflight for the chosen destination. */
export function SuspendedSessions({ workspaceId, sessionId }: SuspendedSessionsProps) {
  const sessionsById = useSessionStore(state => state.sessionsById);
  const meta = useSessionStore(state => state.meta);
  const ensureSessionDetail = useSessionStore(state => state.ensureSessionDetail);
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const pushToast = useUiStore(state => state.pushToast);
  const navigate = useUiStore(state => state.navigate);

  const [allWorkspaces, setAllWorkspaces] = useState(false);
  const [selectedId, setSelectedId] = useState(sessionId ?? '');
  useRetainedSessionDetail(selectedId || null);
  const [selectedProfile, setSelectedProfile] = useState('');
  const [selectedTarget, setSelectedTarget] = useState('');
  const [selectedQueue, setQueue] = useState<ResumeQueueDisposition>('start');
  const [preflight, setPreflight] = useState<PreflightResume | null>(null);
  const [preflightLoading, setPreflightLoading] = useState(false);
  const [preflightError, setPreflightError] = useState('');
  const [conversionAcknowledged, setConversionAcknowledged] = useState(false);
  const [replacement, setReplacement] = useState<ReplacementDirectory | null>(null);
  const [overrideSize, setOverrideSize] = useState(false);
  const [overrideMounts, setOverrideMounts] = useState(false);
  const [size, setSize] = useState(() => sizeFields(''));
  const [drafts, setDrafts] = useState<MountDraft[]>([]);
  const [actionError, setActionError] = useState('');
  const [resuming, setResuming] = useState(false);

  const initialized = useRef('');
  const preflightController = useRef<AbortController | null>(null);

  useEffect(() => {
    if (sessionId) setSelectedId(sessionId);
  }, [sessionId]);

  useEffect(() => {
    initialized.current = '';
    setPreflight(null);
    setPreflightError('');
    setConversionAcknowledged(false);
    setReplacement(null);
    setOverrideSize(false);
    setOverrideMounts(false);
    setActionError('');
  }, [selectedId]);

  const page = useViewerSessionsPage({ scope: 'suspended', workspace_id: allWorkspaces ? undefined : workspaceId });
  const suspended = page.rows;
  const visibleSuspended = suspended.flatMap(row => {
    const live = sessionsById[row.id];
    if (live && !isSuspendedCatalogRow(live)) return [];
    return [live ?? row];
  });
  const visibleTotal = Math.max(0, page.total - (suspended.length - visibleSuspended.length));
  const catalogRow = suspended.find(row => row.id === selectedId);
  const selected = useSessionStore(state => (selectedId ? selectSessionRowOr(state, selectedId, catalogRow) : undefined));
  const detail = selected && !isSummaryRow(selected) ? selected : undefined;
  const detailLoading = useSessionStore(state =>
    selectedId ? selectDetailLoading(state, selectedId) : false,
  );
  const detailError = useSessionStore(state => (selectedId ? (selectDetailError(state, selectedId) ?? '') : ''));

  useEffect(() => {
    if (!detail || initialized.current === detail.id) return;
    initialized.current = detail.id;
    const compatible = detail.compatible_resume_targets ?? [];
    setSelectedTarget(
      compatible.includes(detail.target_id) ? detail.target_id : (compatible[0] ?? detail.target_id),
    );
    setSelectedProfile(
      meta?.profiles.some(profile => profile.id === detail.profile_id)
        ? detail.profile_id
        : (meta?.profiles[0]?.id ?? ''),
    );
    setQueue('start');
    setSize(sizeFields(detail.target_id, containerSizeOf(detail.resource_allocation)));
    setDrafts(mountDrafts((detail.additional_mounts ?? []).map(normalizeMountAccess)));
    setOverrideSize(false);
    setOverrideMounts(false);
  }, [detail, meta]);

  const retry = detail?.failed_launch_retry ? detail : undefined;
  const queue = retry ? 'start' : selectedQueue;
  const profileId = retry?.profile_id ?? selectedProfile;
  const targetId = retry?.target_id ?? selectedTarget;
  const profileOptions = retry ? [{ id: profileId, harness_kind: retry.harness_kind }] : meta?.profiles;
  const targetOptions = !retry && detail?.compatible_resume_targets?.length
    ? detail.compatible_resume_targets
    : [detail?.target_id];
  const formId = detail && !hasRecoveryHold(detail) ? detail.id : undefined;
  useEffect(() => {
    if (!formId || !targetId) {
      setPreflightLoading(false);
      setPreflightError('');
      setPreflight(null);
      return undefined;
    }
    preflightController.current?.abort();
    const controller = new AbortController();
    preflightController.current = controller;
    setPreflightLoading(true);
    setPreflightError('');
    setConversionAcknowledged(false);
    setReplacement(null);
    preflightResume(
      { session_id: formId, target_id: targetId, ...(profileId && { profile_id: profileId }) },
      controller.signal,
    )
      .then(result => {
        if (!controller.signal.aborted) setPreflight(result);
      })
      .catch(error => {
        if (controller.signal.aborted) return;
        setPreflight(null);
        setPreflightError(describe(error));
      })
      .finally(() => {
        if (preflightController.current === controller) {
          preflightController.current = null;
          setPreflightLoading(false);
        }
      });
    return () => controller.abort();
  }, [formId, targetId, profileId]);

  useEffect(() => () => preflightController.current?.abort(), []);

  const destination = destinationOf(meta?.targets, targetId);
  const target = destination.target;
  const profile = meta?.profiles.find(item => item.id === profileId);
  const bareTarget = destination.directories === 'none';
  const attachable = destination.directories === 'editable';
  const removeOnly = destination.directories === 'remove-only';
  const canOverrideResources = !retry && target?.resource_allocation_kind === 'container';
  const canOverrideMounts = canOverrideResources && (attachable || (removeOnly && !!detail?.additional_mounts?.length));
  const mounts = useMemo(() => activeMounts(drafts, removeOnly), [drafts, removeOnly]);
  const replacementMounts = canOverrideMounts && overrideMounts ? mounts : undefined;
  const targetBadge = availabilityOfTarget(target);
  const profileBadge = availabilityOfProfile(profile);
  const queuedCount = detail
    ? (detail.queued_prompts?.length ?? 0)
    : selected && isSummaryRow(selected)
      ? selected.queued_prompt_count
      : 0;
  const incompatible = detail?.incompatible_resume_targets ?? [];

  const typedSize = useMemo(
    () => (canOverrideResources && overrideSize
      ? readSizeEdit(size, target, 'any')
      : undefined),
    [canOverrideResources, target, overrideSize, size],
  );
  const allocationError = typedSize?.error ?? '';

  const conversionBlocked = preflight?.kind === 'converting-raw-checkout' && !conversionAcknowledged;
  const canResume = Boolean(
    detail &&
      detail.capabilities.resume === true &&
      profileId &&
      targetId &&
      preflight &&
      !preflightLoading &&
      !preflightError &&
      preflight.kind !== 'unavailable' &&
      (preflight.kind !== 'missing-directory' || replacement !== null) &&
      !conversionBlocked &&
      !allocationError,
  );

  const resume = useCallback(async () => {
    if (!detail || !canResume) return;
    setResuming(true);
    setActionError('');
    try {
      await dispatchAction({
        action: 'resume',
        session_id: detail.id,
        workspace_id: detail.workspace_id || workspaceId,
        profile_id: profileId,
        target_id: targetId,
        queue,
        ...(preflight?.kind === 'missing-directory' && replacement
          ? {
              project_directory: replacement.directory,
              ...(replacement.restoreUncommittedEdits && { restore_uncommitted_edits: true }),
            }
          : {}),
        ...(typedSize?.size ? { resource_allocation: { kind: 'container' as const, ...typedSize.size } } : {}),
        ...(replacementMounts ? { additional_mounts: replacementMounts.map(serializeAdditionalMount) } : {}),
      });
      page.refresh();
      pushToast('success', tf('Resuming %s.', sessionTitle(detail)));
      navigate({ name: 'conversation', sessionId: detail.id });
    } catch (error) {
      setActionError(describe(error));
    } finally {
      setResuming(false);
    }
  }, [
    detail,
    canResume,
    dispatchAction,
    workspaceId,
    profileId,
    targetId,
    queue,
    preflight,
    replacement,
    typedSize,
    replacementMounts,
    pushToast,
    navigate,
    page.refresh,
  ]);

  return (
    <div className="flex flex-col gap-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <label className="flex items-center gap-2 text-sm text-fg">
          <input
            type="checkbox"
            checked={allWorkspaces}
            onChange={event => setAllWorkspaces(event.target.checked)}
          />
          {t('All workspaces')}
        </label>
        {((!page.loading && !page.error) || visibleSuspended.length > 0) && (
          <span className="text-xs text-muted">
            {tn(visibleTotal, '%d suspended session', '%d suspended sessions', visibleTotal)}
          </span>
        )}
      </div>

      <ul className="flex flex-col gap-1.5" aria-label={t('Suspended sessions')}>
        {visibleSuspended.map(row => (
          <li key={row.id}>
            <button
              type="button"
              aria-current={row.id === selectedId}
              onClick={() => setSelectedId(row.id)}
              className={`flex w-full flex-col rounded-lg border px-3 py-2 text-left ${
                row.id === selectedId ? 'border-accent bg-accent/10' : 'border-line bg-raised hover:bg-surface'
              }`}
            >
              <span className="flex items-baseline justify-between gap-2">
                <span className="truncate text-sm font-medium text-fg"><ClippedSessionTitle row={row} /></span>
                <span className="shrink-0 text-xs text-muted">{recency(row.updated_at)}</span>
              </span>
              <span className="overflow-hidden text-ellipsis whitespace-pre text-xs text-muted">
                {row.display_location ? visiblePath(row.display_location) : row.target_id} · {row.profile_id}
                {row.state ? ` · ${row.state}` : ''}
              </span>
            </button>
          </li>
        ))}
      </ul>
      {page.error && <div role="alert"><p>{page.error}</p><button type="button" onClick={page.retry}>{t('Retry')}</button></div>}
      {page.hasMore && <button type="button" disabled={page.loading} onClick={page.loadMore}>{t('Load more')}</button>}
      {!visibleSuspended.length && page.loading && (
        <p className="rounded-lg border border-line bg-surface p-4 text-sm text-muted" role="status">
          {t('Loading…')}
        </p>
      )}
      {!visibleSuspended.length && !page.loading && !page.error && (
        <p className="rounded-lg border border-line bg-surface p-4 text-sm text-muted">
          {allWorkspaces ? t('No suspended sessions.') : t('No suspended sessions in this workspace.')}
        </p>
      )}

      {selectedId && (
        <article className="flex flex-col gap-3 rounded-xl border border-line bg-surface p-4">
          <div className="flex items-center justify-between gap-2">
            <button
              type="button"
              onClick={() => setSelectedId('')}
              className="inline-flex min-h-8 items-center gap-1.5 rounded-md border border-line px-2.5 text-xs text-fg hover:bg-raised"
            >
              <ArrowLeft className="size-3.5" aria-hidden />
              {t('All suspended sessions')}
            </button>
            {detail?.capabilities.open && (
              <button
                type="button"
                onClick={() => navigate({ name: 'conversation', sessionId: selectedId })}
                className="inline-flex min-h-8 items-center rounded-md border border-line px-2.5 text-xs text-fg hover:bg-raised"
              >
                {t('Open conversation')}
              </button>
            )}
          </div>

          {!selected && !detailLoading && !detailError && (
            <p className="flex items-center gap-2 text-sm text-muted" role="status">
              <LoaderCircle className="size-4 animate-spin" aria-hidden />
              {t('Loading session details…')}
            </p>
          )}
          {selected && isSummaryRow(selected) && !detailLoading && !detailError && (
            <p className="text-sm text-muted">{t('Loading session details…')}</p>
          )}
          {detailLoading && (
            <p className="flex items-center gap-2 text-sm text-muted" role="status">
              <LoaderCircle className="size-4 animate-spin" aria-hidden />
              {t('Loading session details…')}
            </p>
          )}
          {!detailLoading && detailError && (
            <div className="flex flex-col items-start gap-2" role="alert">
              <p className="text-sm text-danger">{detailError}</p>
              <button
                type="button"
                onClick={() => void ensureSessionDetail(selectedId, { force: true }).catch(() => {})}
                className="inline-flex min-h-8 items-center gap-1.5 rounded-md border border-line px-2.5 text-xs text-fg hover:bg-raised"
              >
                <RefreshCw className="size-3.5" aria-hidden />
                {t('Retry')}
              </button>
            </div>
          )}

          {detail && (
            <>
              <div>
                <h2 className="text-base font-semibold text-fg">{sessionTitle(detail)}</h2>
                <p className="mt-0.5 whitespace-pre-wrap break-words text-xs text-muted">
                  {detail.lifecycle} · {detail.display_location ? visiblePath(detail.display_location) : detail.target_id} · {detail.profile_id}
                </p>
                {detail.configuration_issue && (
                  <p className="mt-1 text-sm text-danger">{detail.configuration_issue}</p>
                )}
                {detail.launch_error && <p className="mt-1 text-sm text-danger">{detail.launch_error}</p>}
              </div>

              {hasRecoveryHold(detail) ? (
                <RecoveryHoldNotice session={detail} actions />
              ) : (
                detail.capabilities.resume !== true && (
                  <p className="rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-warn">
                    {t('This session cannot be resumed from the web viewer. Use the terminal to finish recovery.')}
                  </p>
                )
              )}

              {!hasRecoveryHold(detail) && (
                <>
                  <div className="grid gap-3 sm:grid-cols-2">
                    <div className="flex flex-col gap-1">
                      <label className="flex flex-col gap-1 text-xs text-muted">
                        <span>{t('Profile')}</span>
                        <select
                          disabled={!!retry}
                          value={profileId}
                          onChange={event => setSelectedProfile(event.target.value)}
                          className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                        >
                          {!profileOptions?.length && <option value="">{t('No profiles configured')}</option>}
                          {profileOptions?.map(item => (
                            <option key={item.id} value={item.id}>
                              {item.id} ({item.harness_kind})
                            </option>
                          ))}
                        </select>
                      </label>
                      <Badge status={profileBadge.status} reason={profileBadge.reason} />
                    </div>
                    <div className="flex flex-col gap-1">
                      <label className="flex flex-col gap-1 text-xs text-muted">
                        <span>{t('Resume target')}</span>
                        <select
                          disabled={!!retry}
                          value={targetId}
                          onChange={event => setSelectedTarget(event.target.value)}
                          className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                        >
                          {targetOptions.map(id => (
                            <option key={id} value={id}>
                              {id}
                            </option>
                          ))}
                        </select>
                      </label>
                      <Badge status={targetBadge.status} reason={targetBadge.reason} />
                    </div>
                  </div>
                  {!retry && incompatible.length > 0 && (
                    <p className="text-xs text-muted">
                      {tf('Not compatible with this session: %s.', incompatible.join(', '))}
                    </p>
                  )}

                  {!retry && queuedCount > 0 && (
                    <fieldset className="flex flex-col gap-1.5 rounded-lg border border-line bg-raised p-3">
                      <legend className="px-1 text-xs font-medium text-fg">
                        {tn(queuedCount, '%d queued prompt', '%d queued prompts', queuedCount)}
                      </legend>
                      <label className="flex items-center gap-2 text-sm text-fg">
                        <input
                          type="radio"
                          name="resume-queue"
                          checked={queue === 'start'}
                          onChange={() => setQueue('start')}
                        />
                        {t('Run them after resuming')}
                      </label>
                      <label className="flex items-center gap-2 text-sm text-fg">
                        <input
                          type="radio"
                          name="resume-queue"
                          checked={queue === 'discard'}
                          onChange={() => setQueue('discard')}
                        />
                        {t('Discard them')}
                      </label>
                    </fieldset>
                  )}

                  {preflightLoading && (
                    <p className="flex items-center gap-2 text-sm text-muted" role="status">
                      <LoaderCircle className="size-4 animate-spin" aria-hidden />
                      {t('Checking the destination…')}
                    </p>
                  )}
                  {preflightError && (
                    <p className="text-sm text-danger" role="alert">
                      {preflightError}
                    </p>
                  )}
                  {preflight?.kind === 'unavailable' && (
                    <div className="rounded-lg border border-danger/40 bg-danger/10 p-3 text-sm text-danger" role="alert">
                      <p className="font-medium">{t('This session cannot resume with these settings.')}</p>
                      <p>{preflight.detail}</p>
                    </div>
                  )}
                  {preflight?.kind === 'missing-directory' && !preflightLoading && (
                    <MissingDirectoryResume
                      key={`${detail.id}\u001f${targetId}\u001f${profileId}`}
                      preflight={preflight}
                      profileId={profileId}
                      targetId={targetId}
                      onChange={setReplacement}
                    />
                  )}
                  {preflight?.kind === 'converting-raw-checkout' && (
                    <div className="flex flex-col gap-2">
                      <RawConversionPreview preview={preflight.preview} />
                      <label className="flex items-start gap-2 rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-fg">
                        <input
                          type="checkbox"
                          checked={conversionAcknowledged}
                          onChange={event => setConversionAcknowledged(event.target.checked)}
                          className="mt-0.5"
                        />
                        {t('I understand this checkout will move into an isolated workspace.')}
                      </label>
                    </div>
                  )}
                  {preflight?.kind === 'ready' && (
                    <p className="text-sm text-ok">{t("This resume keeps the session's checkout where it is.")}</p>
                  )}

                  {canOverrideResources && (
                    <details className="rounded-lg border border-line bg-raised p-3">
                      <summary className="cursor-pointer text-xs font-semibold text-fg">{t('Resource overrides')}</summary>
                      <div className="mt-2 flex flex-col gap-2">
                        <label className="flex items-center gap-2 text-sm text-fg">
                          <input
                            type="checkbox"
                            checked={overrideSize}
                            onChange={event => setOverrideSize(event.target.checked)}
                          />
                          {t('Override container size')}
                        </label>
                        {overrideSize && (
                          <div className="grid gap-2 sm:grid-cols-2">
                            <label className="flex flex-col gap-1 text-xs text-muted">
                              <span>{t('CPU cores')}</span>
                              <input
                                type="number"
                                min={1}
                                step={1}
                                value={size.cpu}
                                onChange={event => setSize({ ...size, cpu: event.target.value })}
                                className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                              />
                            </label>
                            <label className="flex flex-col gap-1 text-xs text-muted">
                              <span>{t('Memory (GiB)')}</span>
                              <input
                                type="number"
                                min={0}
                                step="any"
                                value={size.memory}
                                onChange={event => setSize({ ...size, memory: event.target.value })}
                                className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                              />
                            </label>
                          </div>
                        )}
                        {allocationError && (
                          <p className="text-sm text-danger" role="alert">
                            {allocationError}
                          </p>
                        )}
                        {canOverrideMounts && (
                          <>
                            <label className="flex items-center gap-2 text-sm text-fg">
                              <input
                                type="checkbox"
                                checked={overrideMounts}
                                onChange={event => setOverrideMounts(event.target.checked)}
                              />
                              {t('Replace additional mounts')}
                            </label>
                            {overrideMounts && <MountDraftEditor drafts={drafts} removeOnly={removeOnly} mounts={mounts} onChange={setDrafts} />}
                          </>
                        )}
                      </div>
                    </details>
                  )}

                  <UnlistedDestination destination={destination} targetId={targetId} />
                  {removeOnly && (
                    <DirectoriesLeftOut sources={omittedSources(replacementMounts ?? detail.additional_mounts ?? [], !retry && overrideMounts ? drafts : [])} />
                  )}
                  {bareTarget && !!detail.additional_mounts?.length && (
                    <p className="whitespace-pre-wrap break-words text-xs text-muted">
                      {tf(
                        'A bare target cannot attach directories. The session starts without its saved directories: %s. They stay saved for a later resume in a container.',
                        detail.additional_mounts.map(mount => visiblePath(mount.source)).join(', '),
                      )}
                    </p>
                  )}
                  {bareTarget && detail.resource_allocation?.kind === 'container' && (
                    <p className="text-xs text-muted">
                      {t('A bare target does not use a container size. The saved size stays for a later resume in a container.')}
                    </p>
                  )}

                  {actionError && (
                    <p className="text-sm text-danger" role="alert">
                      {actionError}
                    </p>
                  )}
                  <button
                    type="button"
                    disabled={!canResume || resuming}
                    onClick={() => void resume()}
                    className="inline-flex min-h-10 w-full items-center justify-center gap-2 rounded-lg bg-accent px-4 text-sm font-semibold text-accent-fg disabled:opacity-50"
                  >
                    {resuming && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
                    {t('Resume session')}
                  </button>
                  {!canResume && !resuming && preflight?.kind !== 'unavailable' && (
                    <p className="text-center text-xs text-muted">
                      {preflightLoading
                        ? t('Waiting for the destination check.')
                        : conversionBlocked
                          ? t('Acknowledge the checkout conversion to resume.')
                          : preflight?.kind === 'missing-directory'
                            ? t('Enter a replacement directory that passes the check to resume.')
                            : t('Choose a profile and a compatible target.')}
                    </p>
                  )}
                </>
              )}
            </>
          )}
        </article>
      )}
    </div>
  );
}
