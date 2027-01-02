import { sessionTitle } from '../../api/types';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { LoaderCircle } from 'lucide-react';
import { ApiError, prepareMove, selectProviderProfile } from '../../api/client';
import {
  checkoutPath,
  isSummaryRow,
  type AdditionalMount,
  type AdditionalMountWire,
  normalizeMountAccess,
  serializeAdditionalMount,
  type ExistingCheckpointSummary,
  type MovePreparation,
  type MoveContainerSettings,
  type MoveSelection,
  type ResumeQueueDisposition,
  type RoutePreview,
  type SessionResourceAllocation,
  type SuspendConsent,
  type ViewerMoveRecovery,
} from '../../api/types';
import { t, tc, tf, tfc, tn } from '../../l10n';
import { selectDetailLoading, selectDetailError, selectSessionRow, useRetainedSessionDetail, useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { DelegationCheckboxes, delegation, delegationPolicy, type Delegation } from '../Delegation';
import { ContainerUpgradeReview, upgradeContainerAction } from '../lifecycle/ContainerUpgradeReview';
import { BlockerList, UntrackedLists, countUntracked, operationsLeftBehind } from '../lifecycle/UntrackedLists';
import { visiblePath } from '../../visibleText';
import { activeMounts, DirectoriesLeftOut, type MountDraft, mountDrafts, MountDraftEditor, omittedSources } from '../new-session/MountsEditor';
import { ProfilePicker, useProfilePicker } from '../profile-picker/ProfilePicker';
import { RawConversionPreview, formatBytes } from '../resume/RawConversionPreview';
import {
  containerSizeOf,
  defaultContainerSize,
  defaultSizeNote,
  readSizeEdit,
  sizeFields,
  type SizeEdit,
} from '../containerSize';
import { displayGiB, displayGiBLimit } from '../gib';
import { destinationOf, UnlistedDestination } from '../destinationTarget';

/** Props the shell passes. Keep this shape when replacing the placeholder. */
export type MoveViewProps = { workspaceId: string; sessionId: string };

/** An incomplete size leaves out files that could not be read. */
function keepSizeLabel(bytes: number, incomplete = false): string {
  if (!incomplete) return formatBytes(bytes);
  return bytes === 0 ? t('size unknown') : tf('at least %s', formatBytes(bytes, true));
}

function describe(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function movePhaseLabel(phase: string): string {
  switch (phase) {
    case 'capturing':
      return tc('move phase', 'capturing the source snapshot');
    case 'transferring':
      return tc('move phase', 'transferring the snapshot');
    case 'restoring':
      return tc('move phase', 'restoring the destination');
    case 'destination_starting':
      return tc('move phase', 'starting the destination worker');
    case 'destination_owns':
      return tc('move phase', 'retiring the source');
    case 'source_retired':
      return tc('move phase', 'admitting the destination queue');
    case 'queue_admitted':
      return tc('move phase', 'settling the move');
    case 'dispatch_released':
      return tc('move phase', 'releasing in-place dispatch');
    case 'completed':
      return tc('move phase', 'completed');
    case 'failed':
      return tc('move phase', 'failed');
    case 'cancelled':
      return tc('move phase', 'cancelled');
    default:
      return tc('move phase', 'unknown phase');
  }
}

function previousMoveText(recovery: ViewerMoveRecovery): string {
  const label = movePhaseLabel(recovery.phase);
  return recovery.failure_notice
    ? tf('Previous move: %s. %s', label, recovery.failure_notice)
    : tf('Previous move: %s.', label);
}

function routeLabel(route: RoutePreview | string | undefined): string {
  switch (route) {
    case 'same_host':
      return t('Same host — no network transfer');
    case 'direct_or_daemon_stream':
      return t('Direct transfer, or the daemon stream when the hosts cannot reach each other');
    case 'direct_push':
      return t('Direct push to the destination');
    case 'direct_pull':
      return t('Direct pull from the source');
    case 'daemon_stream':
      return t('Relayed through the daemon stream');
    default:
      return route || t('The daemon decides the route when the move starts');
  }
}

function queueText(item: MovePreparation['queued_commands'][number]): string {
  if (item.kind === 'restore_execution_mode') return '/plan off';
  if (item.kind && typeof item.kind === 'object' && 'set_session_mode' in item.kind) {
    return item.kind.set_session_mode.mode_id === 'plan' ? '/plan on' : '/plan off';
  }
  if (item.kind && typeof item.kind === 'object' && 'set_config' in item.kind) {
    return `/${item.kind.set_config.key} ${item.kind.set_config.value}`.trim();
  }
  const parts = (item.content ?? []).flatMap(block => {
    const text = block.text;
    if (block.type === 'text' && typeof text === 'string') return [text];
    if (block.type === 'image') return [t('[image attachment]')];
    if (block.type === 'resource_link') return [t('[file attachment]')];
    return [];
  });
  return parts.length ? parts.join(' ') : JSON.stringify(item.content ?? item);
}

function QueueRows({ items }: { items: MovePreparation['queued_commands'] }) {
  return items.map((item, index) => (
    <p key={item.command_id || index} className="truncate text-xs text-fg">
      {index + 1}. {queueText(item)}
    </p>
  ));
}

function checkpointSummary(checkpoint: ExistingCheckpointSummary): string {
  if (checkpoint.age_seconds === undefined) {
    return checkpoint.verified ? t('Existing checkpoint verified') : t('Existing checkpoint unverified');
  }
  const minutes = Math.round(checkpoint.age_seconds / 60);
  return checkpoint.verified
    ? tn(minutes, 'Existing checkpoint verified · %d minute old', 'Existing checkpoint verified · %d minutes old', minutes)
    : tn(
        minutes,
        'Existing checkpoint unverified · %d minute old',
        'Existing checkpoint unverified · %d minutes old',
        minutes,
      );
}

function allocationSummary(sourceAllocation?: SessionResourceAllocation | null) {
  return sourceAllocation?.kind === 'container'
    ? tn(
        sourceAllocation.cpus,
        'Container: %d CPU · %s GiB RAM',
        'Container: %d CPUs · %s GiB RAM',
        sourceAllocation.cpus,
        displayGiB(sourceAllocation.memory_bytes),
      )
    : sourceAllocation?.kind === 'aws-ec2'
      ? tn(
          sourceAllocation.vcpus,
          'EC2: %s (%d vCPU · %s GiB RAM)',
          'EC2: %s (%d vCPUs · %s GiB RAM)',
          sourceAllocation.instance_type,
          sourceAllocation.vcpus,
          displayGiB(sourceAllocation.memory_bytes),
        )
      : t('No container sizing recorded.');
}

/** Directories a Move sends as they are: a retained selection's, or those of the environment a sub-agent keeps. */
function FixedMounts({ mounts, leftOut }: { mounts: (AdditionalMount | AdditionalMountWire)[]; leftOut: boolean }) {
  return <>
    {leftOut && <DirectoriesLeftOut sources={mounts.map(mount => mount.source)} />}
    {mounts.map((mount, index) => (
      <p key={index} className="whitespace-pre-wrap break-all">{visiblePath(mount.source)} → {visiblePath(mount.destination)} ({normalizeMountAccess(mount).access})</p>
    ))}
  </>;
}

export default function MoveView({ workspaceId, sessionId }: MoveViewProps) {
  const row = useSessionStore(state => selectSessionRow(state, sessionId));
  const meta = useSessionStore(state => state.meta);
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const pushToast = useUiStore(state => state.pushToast);
  const navigate = useUiStore(state => state.navigate);

  const detail = row && !isSummaryRow(row) ? row : undefined;
  const loading = useSessionStore(state => selectDetailLoading(state, sessionId));
  const detailError = useSessionStore(state => selectDetailError(state, sessionId) ?? '');
  // The store owns the detail error: a failed fetch records it and a later
  // successful refresh clears it.
  useRetainedSessionDetail(sessionId);

  const retry = detail?.move_recovery;
  const retained = retry?.destination_locked ? retry : undefined;
  // A sub-agent in another session's environment moves only in place, with the size and directories it runs with.
  const kept = detail?.move_keeps_target;
  const [chosenProfile, setProfileId] = useState('');
  const [chosenTarget, setTargetId] = useState('');
  const profileId = retained?.destination_profile_id ?? chosenProfile;
  const targetId = retained?.destination_target_template_id ?? (kept && detail ? detail.target_id : chosenTarget);
  const eligibleProfiles = useMemo(() => {
    const excluded = new Set(detail?.move_excluded_harnesses ?? []);
    return (meta?.profiles ?? []).filter(profile => !excluded.has(profile.harness_kind));
  }, [meta?.profiles, detail?.move_excluded_harnesses]);
  const profiles = useMemo(
    () => eligibleProfiles.map(profile => ({ id: profile.id, harness: profile.harness_kind })),
    [eligibleProfiles],
  );
  const catalogRevision = useMemo(() => JSON.stringify(eligibleProfiles
    .map(profile => [profile.id, profile.harness_kind, profile.capabilities_key])
    .sort((a, b) => a[0].localeCompare(b[0]))), [eligibleProfiles]);
  const [drafts, setDrafts] = useState<MountDraft[]>([]);
  const destination = useMemo(() => destinationOf(meta?.targets, targetId), [meta, targetId]);
  const destinationTarget = destination.target;
  const unresolved = destination.directories === 'unresolved';
  const bareDestination = destination.directories === 'none';
  const removeOnly = destination.directories === 'remove-only';
  const mounts = useMemo(
    () => kept ? (kept.additional_mounts ?? []).map(normalizeMountAccess) : activeMounts(drafts, removeOnly),
    [kept, drafts, removeOnly],
  );
  const omitted = removeOnly ? omittedSources(mounts, drafts) : [];
  const [clearAllocation, setClearAllocation] = useState(false);
  // A size typed for this Move; without one the daemon keeps the session's size or resolves a default.
  const [sizeEdit, setSizeEdit] = useState<SizeEdit>();
  const destinationKind = destinationTarget?.resource_allocation_kind ?? 'fixed';

  const typedSize = useMemo(
    () => (sizeEdit?.targetId === targetId && destinationKind === 'container' && !clearAllocation
      ? readSizeEdit(sizeEdit, destinationTarget, 'any')
      : undefined),
    [sizeEdit, targetId, destinationKind, clearAllocation, destinationTarget],
  );
  const containerSettings = useMemo<MoveContainerSettings>(() => (kept || unresolved
    // A sub-agent names nothing: the daemon keeps the environment it runs in and leaves the settings saved for a later container.
    // Nor does a Move to a target the snapshot does not list, which the form knows nothing about.
    ? { clear_resource_allocation: false, additional_mounts: null, resource_allocation: null }
    : {
      clear_resource_allocation: destinationKind !== 'container' || clearAllocation,
      // Null keeps the session's saved directories, so an emptied list is sent as one.
      additional_mounts: bareDestination ? null : mounts.map(serializeAdditionalMount),
      resource_allocation: typedSize?.size ? { kind: 'container', ...typedSize.size } : null,
    }), [kept, unresolved, bareDestination, destinationKind, clearAllocation, mounts, typedSize]);
  // A Move that names no directories to an unlisted target keeps the saved ones.
  const hasMounts = unresolved && !kept ? !!detail?.additional_mounts?.length : !bareDestination && mounts.length > 0;
  const picker = useProfilePicker(profiles, profileId, setProfileId, targetId, { sessionId, catalogRevision, containerSettings }, { hasMounts });
  const { profileOffered } = picker;
  const profileValid = retained ? !!profileId : picker.actionReady;
  const autoProvider = retained ? undefined : picker.autoProvider;
  const [delegationEdit, setDelegationEdit] = useState<Delegation>();

  const [preview, setPreview] = useState<{ preparation: MovePreparation; key: string; superseded?: boolean } | null>(null);
  const preparation = preview?.preparation;
  // The daemon decides whether the existing container can keep running.
  const resize = preparation?.container_resize;
  const upgrade = preparation?.container_upgrade;
  const [preparing, setPreparing] = useState(false);
  // The person's answer. The daemon binds consent into the preparation, so an answer prepares again.
  const [answer, setAnswer] = useState<SuspendConsent>();
  const [prepareError, setPrepareError] = useState('');
  const [skipKeepPaths, setSkipKeepPaths] = useState<string[]>([]);
  const [skipInput, setSkipInput] = useState('');
  const [queueChoice, setQueueChoice] = useState<ResumeQueueDisposition>('discard');
  const [acknowledge, setAcknowledge] = useState(false);
  const [acknowledgeUpgrade, setAcknowledgeUpgrade] = useState(false);
  const [moving, setMoving] = useState(false);
  const [moveError, setMoveError] = useState('');
  const [invalidated, setReviewStale] = useState(false);

  const destinationKey = JSON.stringify([sessionId, retry?.operation_id, retry?.destination_locked]);
  const initialized = useRef('');
  const allocationTarget = useRef('');
  const prepareController = useRef<AbortController | null>(null);
  const submitting = useRef(false);

  useEffect(() => {
    initialized.current = '';
    allocationTarget.current = '';
    setPreview(null);
    setAnswer(undefined);
    setPrepareError('');
    setMoveError('');
    setReviewStale(false);
    setAcknowledge(false);
    setSkipKeepPaths([]);
  }, [destinationKey]);

  useEffect(() => {
    if (!detail || !meta || initialized.current === destinationKey) return;
    initialized.current = destinationKey;
    const retry = detail.move_recovery;
    const compatible = detail.compatible_resume_targets ?? [];
    const target = retry?.destination_target_template_id || detail.target_id;
    setTargetId(compatible.includes(target) ? target : (compatible[0] ?? detail.target_id));
    const profile = retry?.destination_profile_id || detail.profile_id;
    picker.chooseProfile(profiles.some(item => item.id === profile) ? profile : (profiles[0]?.id ?? ''));
    setDrafts(mountDrafts((detail.additional_mounts ?? []).map(normalizeMountAccess)));
    setDelegationEdit(undefined);
    setQueueChoice(retry?.queue === 'start' ? 'start' : 'discard');
  }, [detail, meta, profiles, destinationKey]);

  // A retained profile ID can outlive its entry in the enabled list.
  const canDelegate = !!meta?.profiles.some(profile => profile.id === profileId && !profile.delegation_unavailable);
  const oracleConfigured = !detail?.borrowed_workspace && !!(retry?.selection.oracle_choice || detail?.oracle_choice ||
    (destinationTarget?.oracle_configured ?? meta?.oracle_configured));
  const policy = retry?.selection.subagents ?? detail?.subagents ?? { mode: 'none' as const };
  const saved = delegation(policy);
  const desired = retry?.delegation_locked ? saved : (delegationEdit ?? saved);
  const draft = { ...desired, oracle: desired.oracle && oracleConfigured };
  const showDelegation = !detail?.subagent_parent_id || detail.subagent_orchestrator;
  const editableDelegation = showDelegation && !retry?.delegation_locked;
  const workersConfigured = !!(draft.straightforward || (destinationTarget?.subagents_configured ?? meta?.subagents_configured));
  const delegationError = !editableDelegation ? ''
    : !canDelegate && (draft.workers || draft.oracle) ? t('This profile does not support Mjolnir delegation.')
    : draft.workers && !workersConfigured ? t('Set up workers in Settings → Sub-agents.')
    : '';
  const changed = draft.workers !== saved.workers || draft.orchestrators !== saved.orchestrators ||
    draft.oracle !== saved.oracle || policy.mode === 'native';
  const subagents = editableDelegation && (changed || (!retained && retry?.selection.subagents))
    ? delegationPolicy(draft) : undefined;
  // Metadata can change the displayed grants even without a user edit.
  const choiceKey = JSON.stringify([
    sessionId, targetId, profileId, catalogRevision, autoProvider, profileValid, retry, policy, draft, subagents, delegationError, kept,
  ]);
  const currentChoice = useRef(choiceKey);
  currentChoice.current = choiceKey;
  const reviewStale = invalidated || (!!preview && preview.key !== choiceKey);
  const consent = reviewStale ? undefined : answer;
  useEffect(() => {
    if (!targetId || !meta || allocationTarget.current === targetId) return;
    allocationTarget.current = targetId;
    const previous = retry?.destination_target_template_id === targetId ? retry : undefined;
    setClearAllocation(previous?.clear_resource_allocation ?? false);
    const size = containerSizeOf(previous?.destination_resource_allocation);
    setSizeEdit(size && sizeFields(targetId, size));
  }, [targetId, meta, retry]);

  useEffect(() => () => prepareController.current?.abort(), []);

  const allocationError = retained || kept ? '' : (typedSize?.error ?? '');
  const ownSize = containerSizeOf(detail?.resource_allocation);
  // On its own target a session of unknown size may keep its container, so no default is shown for it.
  const defaultSize = ownSize || targetId === detail?.target_id
    ? undefined
    : defaultContainerSize(
        destinationTarget,
        meta?.bundles.find(bundle => bundle.id === detail?.bundle_id)?.default_container_size,
      );
  const shownSize = sizeEdit?.targetId === targetId ? sizeEdit : sizeFields(targetId, ownSize ?? defaultSize?.size);
  const editSize = (change: Partial<SizeEdit>) => {
    setSizeEdit({ ...shownSize, ...change });
    invalidate();
  };

  const mountsIncomplete = !retained && !kept && destination.directories === 'editable' && mounts.some(mount => !mount.source.trim() || !mount.destination.trim());

  const invalidate = useCallback(() => {
    prepareController.current?.abort();
    setAnswer(undefined);
    if (submitting.current) {
      setReviewStale(true);
      return;
    }
    setReviewStale(false);
    setPreview(null);
    setPrepareError('');
    setSkipKeepPaths([]);
    setAcknowledge(false);
  }, []);

  useEffect(() => {
    if (!profileValid) invalidate();
  }, [profileValid, invalidate]);

  const validateAutoSelection = useCallback(async (controller: AbortController, expectedChoice: string) => {
    if (!autoProvider) return;
    try {
      const selected = await selectProviderProfile({
        provider: autoProvider,
        profile_id: profileId,
        target_template_id: targetId,
        move_session_id: sessionId,
        has_additional_mounts: hasMounts,
        ...containerSettings,
      }, controller.signal);
      if (selected !== profileId) throw new Error(t('The selected account is no longer available.'));
    } catch (error) {
      if (!controller.signal.aborted && currentChoice.current === expectedChoice) {
        picker.rejectSelection(describe(error));
      }
      throw error;
    }
  }, [autoProvider, picker.rejectSelection, profileId, targetId, sessionId, hasMounts, containerSettings]);

  const buildSelection = useCallback(
    (skip: string[], consent?: SuspendConsent): MoveSelection => {
      // The display summary includes inherited values. Replay the original
      // request, changing only an editable delegation choice.
      if (retained) {
        return { ...retained.selection, ...(subagents ? { subagents } : {}), ...(consent ? { consent } : {}) };
      }
      return {
        session_id: sessionId,
        profile_id: profileId || null,
        target_template_id: targetId || null,
        ...(subagents ? { subagents } : {}),
        ...containerSettings,
        skip_keep_paths: skip,
        ...(consent ? { consent } : {}),
      };
    },
    [
      sessionId,
      profileId,
      targetId,
      containerSettings,
      subagents,
      retained,
    ],
  );

  const runPrepare = useCallback(
    async (skip: string[], consent?: SuspendConsent, refusal = '') => {
      if (submitting.current) return;
      // Until this attempt succeeds, the card shows choices the last preparation does not carry.
      setPreview(previous => previous && { ...previous, superseded: true });
      setAnswer(consent);
      if (!detail || delegationError) return;
      if (!targetId || !profileValid) {
        setPrepareError(t('Choose a destination profile and target.'));
        return;
      }
      if (allocationError) {
        setPrepareError(allocationError);
        return;
      }
      if (mountsIncomplete) {
        setPrepareError(t('Every attached directory needs a host path and a destination.'));
        return;
      }
      prepareController.current?.abort();
      const controller = new AbortController();
      prepareController.current = controller;
      setPreparing(true);
      setPrepareError('');
      // A late file may already be gone by the time the refreshed review arrives.
      setMoveError(refusal);
      const expectedChoice = choiceKey;
      const sameChoice = !reviewStale;
      try {
        await validateAutoSelection(controller, expectedChoice);
        if (controller.signal.aborted || currentChoice.current !== expectedChoice) return;
        const next = await prepareMove(buildSelection(skip, consent), controller.signal);
        if (controller.signal.aborted || currentChoice.current !== expectedChoice) return;
        setPreview({ preparation: next, key: expectedChoice });
        // A retry starts from the consent its Move was accepted with.
        setAnswer(next.selection.consent);
        setReviewStale(false);
        setSkipKeepPaths(next.selection.skip_keep_paths ?? skip);
        // Answering another question prepares again; it does not take back this answer.
        setAcknowledge(acknowledged => sameChoice && acknowledged && next.active);
        setAcknowledgeUpgrade(false);
      } catch (error) {
        if (!controller.signal.aborted && currentChoice.current === expectedChoice) setPrepareError(describe(error));
      } finally {
        // Invalidation also cancels a refresh of this review after a refused submission.
        if (prepareController.current === controller) setPreparing(false);
      }
    },
    [detail, targetId, profileValid, delegationError, allocationError, mountsIncomplete, buildSelection, choiceKey, reviewStale, validateAutoSelection],
  );

  const toggleSkip = useCallback(
    (path: string, skipped: boolean) => {
      if (submitting.current) return;
      const next = skipped
        ? [...new Set([...skipKeepPaths, path])]
        : skipKeepPaths.filter(item => item !== path);
      setSkipKeepPaths(next);
      void runPrepare(next, consent);
    },
    [skipKeepPaths, runPrepare, consent],
  );

  const addSkip = useCallback(() => {
    if (submitting.current) return;
    const path = skipInput.trim();
    if (!path) return;
    const next = [...new Set([...skipKeepPaths, path])];
    setSkipInput('');
    setSkipKeepPaths(next);
    void runPrepare(next, consent);
  }, [skipInput, skipKeepPaths, runPrepare, consent]);

  const confirm = useCallback(async () => {
    if (!preparation || submitting.current || preparing || reviewStale || !profileValid) return;
    if (upgrade ? !upgrade.available || !acknowledgeUpgrade : !resize && preparation.active && !acknowledge) return;
    submitting.current = true;
    setMoving(true);
    setMoveError('');
    if (upgrade) {
      try {
        await dispatchAction(upgradeContainerAction(upgrade));
        pushToast('success', t('Container replacement pending.'));
        navigate({ name: 'conversation', sessionId });
      } catch (error) {
        setMoveError(describe(error));
      } finally {
        submitting.current = false;
        setMoving(false);
      }
      return;
    }
    const queue: ResumeQueueDisposition | null = resize ? null :
      preparation.locked_queue ??
      (preparation.queued_commands.length ? queueChoice : null);
    const reviewed = prepareController.current?.signal;
    let refusal: string | undefined;
    try {
      const { notice } = await dispatchAction({
        action: 'move',
        request: {
          preparation,
          queue,
          acknowledge_interruption: !resize && preparation.active ? acknowledge : false,
          ...(autoProvider ? { expected_provider: autoProvider } : {}),
        },
      });
      pushToast('success', notice ?? (resize ? t('Container size change accepted') : tf('Moving %s.', sessionTitle(detail, sessionId))));
      navigate({ name: 'conversation', sessionId });
    } catch (error) {
      if (error instanceof ApiError && error.status === 409 && error.code === 'move_consent_required' &&
          currentChoice.current === choiceKey && reviewed?.aborted === false) {
        refusal = error.message;
      }
      if (error instanceof ApiError && error.code === 'move_provider_changed') {
        setPreview(null);
        setReviewStale(false);
        setAcknowledge(false);
        picker.rejectSelection(describe(error));
      }
      setMoveError(describe(error));
    } finally {
      submitting.current = false;
      setMoving(false);
    }
    if (refusal !== undefined) void runPrepare(skipKeepPaths, consent, refusal);
  }, [
    choiceKey, runPrepare, skipKeepPaths, consent,
    preparation, resize, upgrade, preparing, profileValid, reviewStale, acknowledge, acknowledgeUpgrade, queueChoice, autoProvider,
    picker.rejectSelection, dispatchAction, pushToast, detail, sessionId, navigate,
  ]);

  const canPrepare =
    Boolean(detail) &&
    Boolean(targetId) &&
    profileValid &&
    !preparing &&
    !moving &&
    !delegationError &&
    !allocationError &&
    !mountsIncomplete;
  const suspend = preparation?.suspend_preflight;
  // A retry of a sealed Move keeps the consent it was accepted with; the daemon refuses any other.
  const sealedRetry = !!retained && preparation?.operation_id === retained.operation_id;
  const discardAgreed = consent?.discard_untracked === 'Any';
  const abortAgreed = consent?.abort_operations === 'Any';
  // An answer that will be sent stays on screen, even once nothing is listed, so it can be withdrawn.
  const lost = suspend && !suspend.raw ? countUntracked(suspend) : 0;
  const asksDiscard = !sealedRetry && (lost > 0 || discardAgreed);
  const aborts = !!suspend && !suspend.raw && suspend.operations.length > 0;
  const leftBehind = suspend && operationsLeftBehind(suspend);
  const asksAbort = !sealedRetry && (aborts || abortAgreed);
  // An unavailable source is recovered from its saved data, so its checkout blocks nothing.
  const failure = preparation?.suspend_preflight_failure;
  const blocked = (!!failure || !!suspend?.blockers.length) && !preparation?.source_unavailable;
  const canConfirm = !!preview && !preview.superseded && profileValid && !reviewStale && !preparing && !moving &&
    (upgrade ? upgrade.available && acknowledgeUpgrade : resize || !preparation?.active || acknowledge) && !blocked &&
    (!asksDiscard || discardAgreed) && (!asksAbort || abortAgreed);

  const compatibleTargets = useMemo(() => {
    const ids = [
      ...(detail?.compatible_resume_targets ?? []),
      ...(detail?.target_id ? [detail.target_id] : []),
    ];
    return [...new Set(ids)];
  }, [detail]);

  return (
    <section className="mx-auto flex w-full max-w-3xl flex-col gap-3 p-4">
      <div>
        <h1 className="text-lg font-semibold tracking-tight text-fg">{resize ? t('Resize container') : t('Move session')}</h1>
        {!resize && <p className="mt-0.5 text-xs text-muted">
          {t('Preparing is read-only. Nothing is stopped or provisioned until you confirm.')}
        </p>}
      </div>

      {(loading || (!detail && !detailError)) && (
        <p className="flex items-center gap-2 text-sm text-muted" role="status">
          <LoaderCircle className="size-4 animate-spin" aria-hidden />
          {t('Loading session details…')}
        </p>
      )}
      {detailError && (
        <p className="flex items-center gap-2 text-sm text-danger" role="alert">
          {detailError}
          <button
            type="button"
            onClick={() => void useSessionStore.getState().ensureSessionDetail(sessionId, { force: true }).catch(() => {})}
            className="rounded-md border border-danger/40 px-2.5 py-1 text-xs font-medium text-danger hover:bg-danger/10"
          >
            {t('Retry')}
          </button>
        </p>
      )}

      {detail && (
        <>
          <article className="flex flex-col gap-1 rounded-xl border border-line bg-surface p-4">
            <h2 className="text-base font-semibold text-fg">{sessionTitle(detail)}</h2>
            <p className="whitespace-pre-wrap break-words text-xs text-muted">
              {detail.profile_id} · {detail.target_id} · {detail.display_location ? visiblePath(detail.display_location) : detail.lifecycle}
            </p>
            <p className="text-xs text-muted">
              {allocationSummary(detail.resource_allocation)}
              {(detail.additional_mounts?.length ?? 0) > 0
                ? tn(
                    detail.additional_mounts?.length ?? 0,
                    ' · %d attached directory',
                    ' · %d attached directories',
                    detail.additional_mounts?.length ?? 0,
                  )
                : ''}
            </p>
            {retry && <p className="text-xs text-warn">{previousMoveText(retry)}</p>}
          </article>

          <fieldset disabled={moving} className="flex min-w-0 flex-col gap-3 rounded-xl border border-line bg-surface p-4">
            <h2 className="text-sm font-semibold text-fg">{t('Destination')}</h2>
            {retained ? (
              <div className="text-xs text-muted">
                <p>{t('Profile')} · {profileId}</p>
                <p>{t('Target')} · {targetId}</p>
                <p>{allocationSummary(retained.destination_resource_allocation)}</p>
                {retained.selection.skip_keep_paths?.map(path => (
                  <p key={path}>{t('Skip')} {path}</p>
                ))}
                <FixedMounts mounts={retained.destination_additional_mounts} leftOut={removeOnly} />
              </div>
            ) : <>
              <div className="grid gap-3 sm:grid-cols-2">
                <div className="flex flex-col gap-1 text-xs text-muted">
                  <span>{t('Profile')}</span>
                  {profiles.length === 0 && (
                    <p>{meta?.profiles.length ? t('No eligible profiles available.') : t('No profiles configured')}</p>
                  )}
                  {!autoProvider && profileId && picker.choiceInvalid && (
                    <p role="alert" className="text-danger">
                      {profileId}: {profileOffered ? t('Select this account again to continue.') : t('The selected account is no longer available.')}
                    </p>
                  )}
                  <ProfilePicker picker={picker} profileId={profileId} onChange={invalidate} />
                </div>
                {kept ? (
                  <div className="flex flex-col gap-1 text-xs text-muted">
                    <span>{t('Target')}</span>
                    <p className="whitespace-pre-wrap break-words py-2 text-sm text-fg">{tfc('target', '%s (current)', targetId)}</p>
                  </div>
                ) : <label className="flex flex-col gap-1 text-xs text-muted">
                  <span>{t('Target')}</span>
                  <select
                    value={targetId}
                    onChange={event => {
                      picker.targetChanging();
                      setTargetId(event.target.value);
                      invalidate();
                    }}
                    className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                  >
                    {!compatibleTargets.length && <option value="">{t('No compatible targets')}</option>}
                    {compatibleTargets.map(id => (
                      <option key={id} value={id}>
                        {id === detail.target_id ? tfc('target', '%s (current)', id) : id}
                      </option>
                    ))}
                  </select>
                </label>}
              </div>

              {kept ? (
                <p className="border-t border-line pt-3 text-xs text-muted">{allocationSummary(kept.resource_allocation)}</p>
              ) : destinationKind === 'container' && (
                <div className="flex flex-col gap-2 border-t border-line pt-3">
                  <label className="flex items-center gap-2 text-sm text-fg">
                    <input
                      type="checkbox"
                      checked={clearAllocation}
                      onChange={event => {
                        setClearAllocation(event.target.checked);
                        invalidate();
                      }}
                    />
                    {t("Use the destination's default resource sizing")}
                  </label>
                  {!clearAllocation && (
                    <>
                      <div className="grid gap-2 sm:grid-cols-2">
                        <label className="flex flex-col gap-1 text-xs text-muted">
                          <span>{t('CPU cores')}</span>
                          <input
                            type="number"
                            min={1}
                            step={1}
                            value={shownSize.cpu}
                            onChange={event => editSize({ cpu: event.target.value })}
                            className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                          />
                        </label>
                        <label className="flex flex-col gap-1 text-xs text-muted">
                          <span>{t('Memory (GiB)')}</span>
                          <input
                            type="number"
                            min={0}
                            step="any"
                            value={shownSize.memory}
                            onChange={event => editSize({ memory: event.target.value })}
                            className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                          />
                        </label>
                      </div>
                      {defaultSize && shownSize !== sizeEdit && (
                        <p className="text-xs text-muted">{defaultSizeNote(defaultSize.source)}</p>
                      )}
                      {destinationTarget?.container_capacity?.complete && (
                        <p className="text-xs text-muted">
                          {tf(
                            'Host: %s · left: %s.',
                            tn(
                              destinationTarget.container_capacity.total.cpus,
                              '%d CPU and %s GiB RAM',
                              '%d CPUs and %s GiB RAM',
                              destinationTarget.container_capacity.total.cpus,
                              displayGiBLimit(destinationTarget.container_capacity.total.memory_bytes),
                            ),
                            tn(
                              destinationTarget.container_capacity.remaining.cpus,
                              '%d CPU and %s GiB RAM',
                              '%d CPUs and %s GiB RAM',
                              destinationTarget.container_capacity.remaining.cpus,
                              displayGiBLimit(destinationTarget.container_capacity.remaining.memory_bytes),
                            ),
                          )}
                        </p>
                      )}
                      {allocationError && (
                        <p className="text-sm text-danger" role="alert">
                          {allocationError}
                        </p>
                      )}
                    </>
                  )}
                </div>
              )}

              {!kept && <UnlistedDestination destination={destination} targetId={targetId} />}

              {!bareDestination && (kept ? mounts.length > 0 : !unresolved && (!removeOnly || mounts.length > 0 || omitted.length > 0)) && (
                <details className="border-t border-line pt-3" open>
                  <summary className="cursor-pointer text-xs font-semibold text-fg">{t('Attached directories')}</summary>
                  {kept ? (
                    <div className="mt-2 text-xs text-muted"><FixedMounts mounts={mounts} leftOut={removeOnly} /></div>
                  ) : <div className="mt-2">
                    {removeOnly && <DirectoriesLeftOut sources={omitted} />}
                    {(!removeOnly || mounts.length > 0) && (
                      <MountDraftEditor
                        drafts={drafts}
                        removeOnly={removeOnly}
                        mounts={mounts}
                        onChange={next => {
                          setDrafts(next);
                          invalidate();
                        }}
                      />
                    )}
                  </div>}
                </details>
              )}
            </>}

            {showDelegation && (
              <div className="border-t border-line pt-3">
                <DelegationCheckboxes
                  locked={retry?.delegation_locked}
                  value={draft}
                  onChange={next => {
                    setDelegationEdit(next);
                    invalidate();
                  }}
                  workers={canDelegate && workersConfigured}
                  orchestrators={!detail.subagent_parent_id && !!meta?.orchestrators_configured}
                  oracle={canDelegate && oracleConfigured}
                />
                {delegationError && (
                  <p role="alert" className="text-sm text-danger">{delegationError}</p>
                )}
              </div>
            )}

            {prepareError && (
              <p className="text-sm text-danger" role="alert">
                {prepareError}
              </p>
            )}
            <button
              type="button"
              disabled={!canPrepare}
              onClick={() => void runPrepare(skipKeepPaths, consent)}
              className="inline-flex min-h-10 w-full items-center justify-center gap-2 rounded-lg bg-accent px-4 text-sm font-semibold text-accent-fg disabled:opacity-50"
            >
              {preparing && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
              {resize ? t('Refresh') : t('Prepare move')}
            </button>
          </fieldset>

          {moveError && (
            <p className="whitespace-pre-wrap break-words text-sm text-danger" role="alert">{moveError}</p>
          )}
          {reviewStale && (
            <p className="text-sm text-warn">{t('The destination changed. Prepare the move again.')}</p>
          )}
          {preparation && (
            <fieldset disabled={moving || reviewStale} className="flex min-w-0 flex-col gap-3 rounded-xl border border-line bg-surface p-4">
              <h2 className="text-sm font-semibold text-fg">{t('Preparation')}</h2>
              {preparation.source_recovery ? (
                <p className="rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-warn">
                  {preparation.recovery_hint}
                </p>
              ) : <>
              {resize ? (
                <p className="text-sm text-fg">
                  {allocationSummary(preparation.selection.resource_allocation)}<br />
                  {t('Resize without interrupting work or stopping sub-agents.')}
                </p>
              ) : <>
              <p className="text-sm text-fg">
                {tf(
                  'From %s / %s to %s / %s.',
                  preparation.source_profile_id,
                  preparation.source_target_template_id,
                  preparation.selection.profile_id || detail.profile_id,
                  preparation.selection.target_template_id || detail.target_id,
                )}
              </p>
              <dl className="grid grid-cols-2 gap-x-3 gap-y-1 text-xs">
                <dt className="text-muted">{t('Destination checks')}</dt>
                <dd className="text-fg">
                  {preparation.destination_checks === 'after_provisioning'
                    ? t('After the destination is provisioned')
                    : t('Checked before the move')}
                </dd>
                <dt className="text-muted">{t('Transfer route')}</dt>
                <dd className="text-fg">
                  {routeLabel(suspend?.dry_run?.transfer_route ?? preparation.route_preview)}
                </dd>
                <dt className="text-muted">{t('Resource sizing')}</dt>
                <dd className="text-fg">{allocationSummary(preparation.selection.resource_allocation)}</dd>
              </dl>

              {/* The daemon owns what a bare destination drops from the saved session (moveDroppedSettings). */}
              {preparation.dropped_settings && (
                <p className="rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-warn">
                  {preparation.dropped_settings}
                </p>
              )}

              {preparation.in_place && (
                <p className="rounded-lg border border-line bg-raised p-3 text-sm text-fg">
                  {t('In place: only the harness and profile are replaced. The environment and workspace stay.')}
                </p>
              )}
              {preparation.cross_harness && (
                <p className="rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-warn">
                  {t(
                    'The destination uses a different harness or model service. Harness-private state is rebuilt from the canonical transcript.',
                  )}
                </p>
              )}
              {/* Idle sub-agents are stopped without a word, as a suspend stops them; the count is the verdict's,
                  as in the terminal and `mj move` (core.MovePreparation.StoppedSubagentsWarning). */}
              {preparation.stops_subagents && !upgrade && detail.verdict.unfinished_children > 0 && (
                <p className="rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-warn">
                  {tn(
                    detail.verdict.unfinished_children,
                    '%d working sub-agent will be stopped; the session is told which when it resumes.',
                    '%d working sub-agents will be stopped; the session is told which when it resumes.',
                    detail.verdict.unfinished_children,
                  )}
                </p>
              )}
              {preparation.source_unavailable && (
                <p className="rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-warn">
                  {t('The source is unavailable. The move recovers its saved data without starting the old harness.')}
                </p>
              )}
              {preparation.sized_by_destination_default && (
                <p className="text-xs text-muted">
                  {t("The destination's default sizing was applied because no size was chosen.")}
                </p>
              )}

              {upgrade && (
                <ContainerUpgradeReview
                  preview={upgrade}
                  acknowledged={acknowledgeUpgrade}
                  onAcknowledge={setAcknowledgeUpgrade}
                />
              )}

              {preparation.conversion && <RawConversionPreview preview={preparation.conversion} />}

              {failure && (
                <div className="flex flex-col gap-2 rounded-lg border border-line bg-raised p-3 text-sm">
                  <p role="alert" className={blocked ? 'break-words text-danger' : 'break-words text-warn'}>
                    {failure.detail
                      ? tf('Could not check what this Move would discard: %s', failure.detail)
                      : t('Could not check what this Move would discard. The daemon log has the reason.')}
                  </p>
                  <button
                    type="button"
                    disabled={!canPrepare}
                    onClick={() => void runPrepare(skipKeepPaths, consent)}
                    className="self-start text-accent underline disabled:opacity-50"
                  >
                    {t('Check again')}
                  </button>
                </div>
              )}

              {suspend && (
                <div className="flex flex-col gap-2 rounded-lg border border-line bg-raised p-3">
                  <h3 className="text-xs font-semibold uppercase tracking-wide text-muted">
                    {t('Checkout check')}
                  </h3>
                  <p className="text-xs text-muted">
                    {[
                      tn(suspend.untracked.length, '%d untracked file', '%d untracked files', suspend.untracked.length),
                      tn(
                        suspend.nested_repositories.length,
                        '%d nested repository',
                        '%d nested repositories',
                        suspend.nested_repositories.length,
                      ),
                    ].join(' · ')}
                  </p>
                  {suspend.interrupting && (
                    <p className="text-sm text-warn">
                      {t('Confirming interrupts the active turn and checkpoints the session.')}
                    </p>
                  )}
                  {suspend.children_not_handed_back.length > 0 && (
                    <p className="text-sm text-warn">
                      {tn(
                        suspend.children_not_handed_back.length,
                        '%d sub-agent will not be handed back.',
                        '%d sub-agents will not be handed back.',
                        suspend.children_not_handed_back.length,
                      )}
                    </p>
                  )}
                  {leftBehind && <p className="whitespace-pre-wrap break-words text-sm text-warn">{leftBehind}</p>}
                  {!suspend.raw && suspend.operations.map((operation, index) => (
                    <p key={`${operation.kind}:${index}`} className="whitespace-pre-wrap break-words text-sm text-warn">
                      {tf('In-flight %s in %s.', operation.kind, visiblePath(checkoutPath(operation.checkout)))}
                    </p>
                  ))}
                  {suspend.blockers.length > 0 && <BlockerList blockers={suspend.blockers} />}
                  {suspend.existing_checkpoint && (
                    <p className="text-xs text-muted">
                      {checkpointSummary(suspend.existing_checkpoint)}
                    </p>
                  )}
                </div>
              )}

              {(asksAbort || asksDiscard) && (
                <div className="flex flex-col gap-2 rounded-lg border border-line bg-raised p-3">
                  {asksAbort && (
                    <label className="flex items-start gap-2 text-sm text-fg">
                      <input
                        type="checkbox"
                        checked={abortAgreed}
                        onChange={event => void runPrepare(skipKeepPaths, {
                          ...consent,
                          abort_operations: event.target.checked ? 'Any' : 'None',
                        })}
                        className="mt-0.5"
                      />
                      {t('I understand that Git operations in progress across this session will not be kept.')}
                    </label>
                  )}
                  {asksDiscard && (
                    <div className="flex flex-col gap-1.5">
                      {suspend && lost > 0 && (
                        <>
                          <p className="text-sm text-danger">
                            {tn(lost, '%d untracked item will not be kept', '%d untracked items will not be kept', lost)}
                          </p>
                          <UntrackedLists preflight={suspend} />
                          {suspend.keep_dirs.length > 0 && (
                            <div className="text-xs text-warn">
                              <p>{tf('Keep directory contents to discard (%s):', keepSizeLabel(suspend.keep_dir_bytes ?? 0, suspend.keep_dir_bytes_incomplete))}</p>
                              <ul className="ml-4 list-disc whitespace-pre-wrap break-all">
                                {suspend.keep_dirs.map(dir => <li key={dir.path}>{dir.title}</li>)}
                              </ul>
                            </div>
                          )}
                        </>
                      )}
                      <label className="flex items-start gap-2 text-sm text-fg">
                        <input
                          type="checkbox"
                          checked={discardAgreed}
                          onChange={event => void runPrepare(skipKeepPaths, {
                            ...consent,
                            discard_untracked: event.target.checked ? 'Any' : 'None',
                          })}
                          className="mt-0.5"
                        />
                        {t(
                          'I understand all untracked files, nested repositories and stashes across this session (all repositories and linked worktrees), and any keep files this Move does not carry, including unreadable or newly changed files, will be discarded.',
                        )}
                      </label>
                    </div>
                  )}
                </div>
              )}

              {!retained && !upgrade && (
                <div className="flex flex-col gap-2 rounded-lg border border-line bg-raised p-3">
                  <h3 className="text-xs font-semibold uppercase tracking-wide text-muted">
                    {t('Keep-directory transfer')}
                  </h3>
                  <p className="text-xs text-muted">
                    {t(
                      'Skip large .mj/keep paths that the destination should not copy. Changing this list prepares the move again.',
                    )}
                  </p>
                  {(preparation.skip_keep_sizes ?? []).map(([path, bytes]) => (
                    <label key={path} className="flex items-center gap-2 text-sm text-fg">
                      <input
                        type="checkbox"
                        checked={skipKeepPaths.includes(path)}
                        onChange={event => toggleSkip(path, event.target.checked)}
                      />
                      {t('Skip')} <span className="whitespace-pre-wrap break-all font-mono text-xs">{visiblePath(path)}</span>
                      <span className="text-xs text-muted">({keepSizeLabel(bytes, suspend?.incomplete_skip_keep_paths?.includes(path))})</span>
                    </label>
                  ))}
                  <div className="flex flex-wrap items-center gap-2">
                    <input
                      value={skipInput}
                      onChange={event => setSkipInput(event.target.value)}
                      placeholder={t('relative keep path to skip')}
                      spellCheck={false}
                      className="min-w-0 flex-1 rounded-md border border-line bg-bg px-2.5 py-2 font-mono text-xs text-fg"
                    />
                    <button
                      type="button"
                      disabled={!skipInput.trim() || preparing}
                      onClick={addSkip}
                      className="inline-flex min-h-9 items-center rounded-md border border-line px-3 text-sm text-fg hover:bg-surface disabled:opacity-50"
                    >
                      {t('Skip path')}
                    </button>
                  </div>
                </div>
              )}

              {(preparation.carried_commands?.length ?? 0) > 0 && !upgrade && (
                <div className="flex flex-col gap-2 rounded-lg border border-line bg-raised p-3">
                  <h3 className="text-xs font-semibold uppercase tracking-wide text-muted">
                    {tn(
                      preparation.carried_commands?.length ?? 0,
                      'Always sent after the move (%d command):',
                      'Always sent after the move (%d commands):',
                      preparation.carried_commands?.length ?? 0,
                    )}
                  </h3>
                  <QueueRows items={preparation.carried_commands ?? []} />
                </div>
              )}

              {preparation.queued_commands.length > 0 && !upgrade && (
                <div className="flex flex-col gap-2 rounded-lg border border-line bg-raised p-3">
                  <h3 className="text-xs font-semibold uppercase tracking-wide text-muted">
                    {tn(
                      preparation.queued_commands.length,
                      '%d queued command',
                      '%d queued commands',
                      preparation.queued_commands.length,
                    )}
                  </h3>
                  <QueueRows items={preparation.queued_commands} />
                  {preparation.locked_queue ? (
                    <p className="text-xs text-warn">
                      {tf(
                        'Queue choice locked to %s: the previous destination already admitted it.',
                        preparation.locked_queue,
                      )}
                    </p>
                  ) : (
                    <div className="flex flex-col gap-1">
                      <label className="flex items-center gap-2 text-sm text-fg">
                        <input
                          type="radio"
                          name="move-queue"
                          checked={queueChoice === 'discard'}
                          onChange={() => setQueueChoice('discard')}
                        />
                        {t('Discard queued work')}
                      </label>
                      <label className="flex items-center gap-2 text-sm text-fg">
                        <input
                          type="radio"
                          name="move-queue"
                          checked={queueChoice === 'start'}
                          onChange={() => setQueueChoice('start')}
                        />
                        {t('Run queued work after the destination is ready')}
                      </label>
                    </div>
                  )}
                </div>
              )}

              {preparation.active && !upgrade && (
                <label className="flex items-start gap-2 rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-fg">
                  <input
                    type="checkbox"
                    checked={acknowledge}
                    onChange={event => setAcknowledge(event.target.checked)}
                    className="mt-0.5"
                  />
                  {t('I understand the active turn is interrupted and the session is checkpointed before it moves.')}
                </label>
              )}
              </>}

              <button
                type="button"
                disabled={!canConfirm}
                onClick={() => void confirm()}
                className="inline-flex min-h-10 w-full items-center justify-center gap-2 rounded-lg bg-accent px-4 text-sm font-semibold text-accent-fg disabled:opacity-50"
              >
                {moving && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
                {resize ? t('Resize container') : upgrade ? t('Upgrade container') : t('Confirm move')}
              </button>
              </>}
            </fieldset>
          )}

          {!resize && <p className="text-xs text-muted">
            {workspaceId === detail.workspace_id
              ? t(
                  'Moving to another target keeps the session id and transcript. Installed packages and files outside the declared workspace are not migrated when the environment is rebuilt.',
                )
              : t(
                  'Moving to another workspace keeps the session id and transcript. Installed packages and files outside the declared workspace are not migrated when the environment is rebuilt.',
                )}
          </p>}
        </>
      )}
    </section>
  );
}
