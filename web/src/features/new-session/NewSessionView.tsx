import { useCallback, useEffect, useId, useMemo, useRef, useState, type ReactNode } from 'react';
import { FolderSearch, LoaderCircle, RefreshCw, Trash2 } from 'lucide-react';
import {
  ApiError,
  createBundle,
  createProject,
  deleteBundle,
  discoverProjects,
  getLaunchOptions,
  getProjects,
  getSubagentOptions,
  preflightNew,
  refreshProjects,
  sleep,
} from '../../api/client';
import {
  GITHUB_REPOSITORY_EXISTS,
  serializeAdditionalMount,
  type AdditionalMount,
  type CreateBundleRequest,
  type CreateProjectRequest,
  type LaunchAvailability,
  type LaunchOptions,
  type LaunchTarget,
  type LocalRemoteRepair,
  type NewSessionAction,
  type NewSessionPreflightRequest,
  type PreflightNew,
  type ProjectCatalogView,
  type ProjectDiscovery,
  type ProjectEntry,
  type SavedProject,
  type SessionReview,
  type SessionRow,
  type SubagentChoice,
  type SubagentOptions,
  type SessionConfigChoice,
  type ViewerProfile,
  type ViewerTarget,
} from '../../api/types';
import { t, tc, tf, tn } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { NoContainerEngine } from '../../components/NoContainerEngine';
import { ProfilePicker, providerForProfile, useProfilePicker } from '../profile-picker/ProfilePicker';
import { DelegationCheckboxes, delegation, delegationPolicy, type Delegation } from '../Delegation';
import { DirectoriesLeftOut, MountsEditor } from './MountsEditor';
import { NewRepositoryForm, type FailedCreation } from './NewRepositoryForm';
import { PathInput } from './PathInput';
import {
  MIN_CPUS,
  MIN_MEMORY_GIB,
  defaultContainerSize,
  defaultSizeNote,
  hostTotals,
  newContainerRefusal,
  readSizeEdit,
  sizeFields,
  type SizeEdit,
} from '../containerSize';
import { displayGiBLimit } from '../gib';

/** Props the shell passes. Keep this shape when replacing the placeholder. */
export type NewSessionViewProps = { workspaceId: string };

const EMPTY_PROFILES: { id: string; harness: string }[] = [];

type ReviewMode = 'inherit' | 'push' | 'off';

interface BundleChoice {
  id: string;
  label: string;
  repositories: string[];
  search?: string;
}

// The daemon's `core.IsObjectID`: a full, nonzero SHA-1 or SHA-256 commit ID.
function isObjectId(value: string): boolean {
  return /^(?:[0-9a-f]{40}|[0-9a-f]{64})$/i.test(value) && /[1-9a-f]/i.test(value);
}

function sessionActivityMs(row: SessionRow): number {
  return row.last_activity_at_ms ?? (Date.parse(row.updated_at) || 0);
}

function ownEntry<T>(values: Record<string, T> | undefined, key: string): T | undefined {
  return values && Object.hasOwn(values, key) ? values[key] : undefined;
}

function describe(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

/**
 * The targets a session can be started on. A target whose runtime this
 * host does not have is left out, whether Mjolnir supplied it by default
 * or the user configured it: it cannot run a session here, and offering
 * it in a launch picker only invites a refusal. The Targets page still
 * lists a configured one as unavailable, with why and the fix.
 */
function listedTargets(options: LaunchOptions | null): LaunchTarget[] {
  return (options?.targets ?? []).filter(target => !target.runtime_missing);
}

/**
 * The target New session starts on: the saved default, else this computer,
 * while it can run a session; else the first listed target that can.
 */
function initialTarget(listed: LaunchTarget[], preferred: string | undefined): string {
  const offered = (id: string | undefined) =>
    listed.some(target => target.id === id && target.availability !== 'unavailable');
  return [preferred, 'localhost'].find(offered)
    ?? listed.find(target => target.availability !== 'unavailable')?.id
    ?? listed[0]?.id
    ?? '';
}

function targetAvailability(target: LaunchTarget | undefined): {
  status: LaunchAvailability;
  reason?: string;
} {
  if (!target) return { status: 'unknown' };
  return { status: target.availability, reason: target.unavailable_reason };
}

function profileAvailability(profile: ViewerProfile | undefined): {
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

const BADGE_CLASS: Record<LaunchAvailability, string> = {
  ready: 'border-ok/40 bg-ok/10 text-ok',
  stale: 'border-warn/40 bg-warn/10 text-warn',
  unavailable: 'border-danger/40 bg-danger/10 text-danger',
  unknown: 'border-line bg-raised text-muted',
};

function AvailabilityBadge({
  status,
  reason,
}: {
  status: LaunchAvailability;
  reason?: string;
}) {
  return (
    <span className="flex flex-col gap-0.5">
      <span className={`inline-flex w-fit items-center rounded-full border px-2 py-0.5 text-[11px] font-medium ${BADGE_CLASS[status]}`}>
        {BADGE_LABEL[status]()}
      </span>
      {reason && <span className="text-xs text-warn">{reason}</span>}
    </span>
  );
}

function Section({
  title,
  description,
  locked = false,
  children,
}: {
  title: string;
  description?: string;
  /** Disables every control inside. */
  locked?: boolean;
  children: ReactNode;
}) {
  return (
    <section className="flex flex-col gap-3 rounded-xl border border-line bg-surface p-4">
      <div>
        <h2 className="text-sm font-semibold text-fg">{title}</h2>
        {description && <p className="mt-0.5 text-xs text-muted">{description}</p>}
      </div>
      <fieldset disabled={locked} className="contents">
        {children}
      </fieldset>
    </section>
  );
}

function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <label className="flex min-w-0 flex-col gap-1 text-xs text-muted">
      <span>{label}</span>
      {children}
    </label>
  );
}

export default function NewSessionView({ workspaceId }: NewSessionViewProps) {
  const meta = useSessionStore(state => state.meta);
  const sessions = useSessionStore(state => state.sessionsById);
  const dispatchAction = useSessionStore(state => state.dispatchAction);
  const pushToast = useUiStore(state => state.pushToast);
  const navigate = useUiStore(state => state.navigate);
  const addMachine = useUiStore(state => state.addMachine);
  const detectRuntimes = useUiStore(state => state.detectRuntimes);

  const [options, setOptions] = useState<LaunchOptions | null>(null);
  const [projects, setProjects] = useState<ProjectCatalogView | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');

  const [profileId, setProfileId] = useState('');
  const [bundleSearch, setBundleSearch] = useState('');
  const [focusedBundleId, setFocusedBundleId] = useState<string | null>(null);
  const [createOpen, setCreateOpen] = useState<boolean | null>(null);
  const [targetId, setTargetId] = useState('');
  const [bundleId, setBundleId] = useState('');
  const [projectDirectory, setProjectDirectory] = useState('');

  // A size typed for this session, and the target whose size to save; both belong to one target.
  const [sizeEdit, setSizeEdit] = useState<SizeEdit>();
  const [rememberFor, setRememberFor] = useState('');
  const [mounts, setMounts] = useState<AdditionalMount[]>([]);

  const viewerTarget = useMemo<ViewerTarget | undefined>(
    () => meta?.targets.find(target => target.id === targetId),
    [meta, targetId],
  );
  const launchTarget = useMemo<LaunchTarget | undefined>(
    () => options?.targets.find(target => target.id === targetId),
    [options, targetId],
  );
  const requiresProjectDirectory =
    launchTarget?.requires_project_directory ?? viewerTarget?.requires_project_directory ?? false;
  const attachable = launchTarget?.offers_attached_directories ?? viewerTarget?.offers_attached_directories ?? false;
  const completeMounts = useMemo(
    () => attachable ? mounts.filter(mount => mount.source.trim() && mount.destination.trim()) : [],
    [attachable, mounts],
  );

  // Latest session activity per bundle. The launch options cover stopped
  // sessions the live feed omits; the live feed keeps it current while the form
  // stays open, and `seenActivity` keeps what a session contributed after it
  // leaves the feed (for example when it is suspended).
  const [seenActivity, setSeenActivity] = useState<ReadonlyMap<string, number>>(() => new Map());
  useEffect(() => {
    setSeenActivity(previous => {
      let next: Map<string, number> | undefined;
      for (const row of Object.values(sessions)) {
        const stamp = sessionActivityMs(row);
        if (row.bundle_id && stamp > ((next ?? previous).get(row.bundle_id) ?? -Infinity)) {
          next ??= new Map(previous);
          next.set(row.bundle_id, stamp);
        }
      }
      return next ?? previous;
    });
  }, [sessions]);
  const bundleActivity = useMemo(() => {
    const latest = new Map<string, number>();
    const note = (id: string | undefined, stamp: number) => {
      if (id && stamp > (latest.get(id) ?? -Infinity)) latest.set(id, stamp);
    };
    for (const bundle of options?.recent_bundles ?? []) note(bundle.bundle_id, bundle.last_activity_at_ms);
    for (const [id, stamp] of seenActivity) note(id, stamp);
    for (const row of Object.values(sessions)) note(row.bundle_id, sessionActivityMs(row));
    return latest;
  }, [options, seenActivity, sessions]);

  // Projects this form created, as the daemon saved them. A catalog read
  // that started before a create answers without it, so they are kept apart.
  const [createdProjects, setCreatedProjects] = useState<SavedProject[]>([]);

  const bundleChoices = useMemo<BundleChoice[]>(() => {
    const choices = new Map<string, BundleChoice>();
    for (const bundle of options?.bundles ?? []) {
      choices.set(bundle.id, {
        id: bundle.id,
        label: bundle.id,
        repositories: bundle.repositories.map(repository => repository.github || repository.id),
        search: [bundle.primary_repository, ...bundle.repositories.flatMap(repository => [repository.id, repository.github ?? '', repository.destination])].join(' '),
      });
    }
    for (const project of [...createdProjects, ...(projects?.projects ?? [])]) {
      const existing = choices.get(project.bundle_id);
      choices.set(project.bundle_id, {
        id: project.bundle_id,
        label: project.name || existing?.label || project.bundle_id,
        repositories: project.project.bundle.repositories.map(
          repository => repository.github || repository.id,
        ),
        search: [existing?.search ?? '', project.project.bundle.primary_repo, ...project.project.bundle.repositories.flatMap(repository => [repository.id, repository.github ?? '', repository.destination])].join(' '),
      });
    }
    const defaultId = options?.default?.bundle_id;
    const rank = (id: string) => (bundleActivity.has(id) ? 0 : id === defaultId ? 1 : 2);
    return [...choices.values()].sort((a, b) =>
      rank(a.id) - rank(b.id) ||
      (bundleActivity.get(b.id) ?? 0) - (bundleActivity.get(a.id) ?? 0) ||
      a.label.localeCompare(b.label));
  }, [options, projects, createdProjects, bundleActivity]);
  const selectedBundle = bundleChoices.find(bundle => bundle.id === bundleId);

  const picker = useProfilePicker(options?.profiles ?? EMPTY_PROFILES, profileId, setProfileId, targetId,
    undefined, requiresProjectDirectory ? null : {
      bundleId,
      hasMounts: attachable && mounts.length > 0,
      // The project's repositories as this form knows them: a reload that
      // changes them under the same ID draws again.
      repositories: JSON.stringify(selectedBundle?.repositories ?? []),
    });
  const { providers, loaded: providersLoaded, autoProvider, pending: providerPending } = picker;

  const [preflight, setPreflight] = useState<PreflightNew | null>(null);
  const [preflightLoading, setPreflightLoading] = useState(false);
  const [preflightError, setPreflightError] = useState('');
  const [appliedKey, setAppliedKey] = useState('');
  const [acknowledgement, setAcknowledgement] = useState<Record<string, boolean>>({});

  const [createManagedWorktree, setCreateManagedWorktree] = useState(false);
  const [at, setAt] = useState('');
  const [branch, setBranch] = useState('');
  const [base, setBase] = useState('');
  const startPointHintId = useId();
  const exactCheckoutHintId = useId();
  const historyLimitHintId = useId();
  const atErrorId = useId();
  const baseErrorId = useId();
  const [noLaterHistory, setNoLaterHistory] = useState(false);
  const [title, setTitle] = useState('');

  const [delegationEdit, setDelegationEdit] = useState<{ profileId: string; value: Delegation }>();
  const [showModels, setShowModels] = useState(false);
  const [subagentOptions, setSubagentOptions] = useState<SubagentOptions | null>(null);
  const [subagentOptionsLoading, setSubagentOptionsLoading] = useState(false);
  const [subagentOptionsError, setSubagentOptionsError] = useState('');

  const [reviewMode, setReviewMode] = useState<ReviewMode>('inherit');

  const [noProjectMemory, setNoProjectMemory] = useState(false);
  const [noGithubEvents, setNoGithubEvents] = useState(false);
  const [noGithubCredentials, setNoGithubCredentials] = useState(false);
  const [notificationsIgnored, setNotificationsIgnored] = useState(false);

  const [newSource, setNewSource] = useState('');
  const [creatingBundle, setCreatingBundle] = useState(false);
  const [projectError, setProjectError] = useState('');
  const [newRepositoryOpen, setNewRepositoryOpen] = useState(false);
  const [creatingProject, setCreatingProject] = useState(false);
  const [failedCreation, setFailedCreation] = useState<FailedCreation | null>(null);

  const [discoveryOpen, setDiscoveryOpen] = useState(false);
  const [discoveryPath, setDiscoveryPath] = useState('');
  const [discovery, setDiscovery] = useState<ProjectDiscovery | null>(null);
  const [discoveryLoading, setDiscoveryLoading] = useState(false);
  const [discoveryError, setDiscoveryError] = useState('');

  const [launching, setLaunching] = useState(false);
  const [launchError, setLaunchError] = useState('');

  const initialized = useRef(false);
  const worktreeKey = useRef('');
  const lastTarget = useRef('');
  const projectDirectories = useRef<Record<string, string>>({});
  const preflightController = useRef<AbortController | null>(null);
  const preflightRequestRef = useRef<NewSessionPreflightRequest | null>(null);
  const selectionRef = useRef({ targetId: '', projectDirectory: '' });

  /* ---------------------------------------------------------------------- */
  /* Lazy catalog load                                                       */
  /* ---------------------------------------------------------------------- */

  useEffect(() => {
    const controller = new AbortController();
    let alive = true;
    void (async () => {
      try {
        const [launch, catalog] = await Promise.all([
          getLaunchOptions(controller.signal),
          getProjects(controller.signal),
        ]);
        if (!alive) return;
        setOptions(launch);
        setProjects(catalog);
      } catch (error) {
        if (alive) setLoadError(describe(error));
      } finally {
        if (alive) setLoading(false);
      }
    })();
    return () => {
      alive = false;
      controller.abort();
    };
  }, []);

  useEffect(() => {
    if (!options || !providersLoaded || initialized.current) return;
    initialized.current = true;
    const preferredProfile = options.default?.profile_id;
    const preferredTarget = options.default?.target_id;
    if (!picker.picked.current) {
      setProfileId(
        preferredProfile && options.profiles.some(profile => profile.id === preferredProfile)
          ? preferredProfile
          : options.primary_configured
            ? ''
            : (options.profiles[0]?.id ?? ''),
      );
    }
    const preferred = options.profiles.find(profile => profile.id === preferredProfile) ?? (!options.primary_configured ? options.profiles[0] : undefined);
    const preferredProvider = preferred && providerForProfile(providers, preferred.id);
    if (preferredProvider && (!picker.picked.current || !profileId)) {
      picker.setExpanded([JSON.stringify(preferredProvider)]);
    }
    setTargetId(initialTarget(listedTargets(options), preferredTarget));
  }, [options, providers, providersLoaded]);

  useEffect(() => {
    if (!initialized.current || bundleId) return;
    const first = options?.default?.bundle_id ?? options?.bundles[0]?.id ?? projects?.projects[0]?.bundle_id ?? '';
    if (first) setBundleId(first);
  }, [options, projects, bundleId, providersLoaded]);

  const viewerProfile = useMemo<ViewerProfile | undefined>(
    () => meta?.profiles.find(profile => profile.id === profileId),
    [meta, profileId],
  );
  // An empty profile asks the daemon to pick among the configured primary models.
  const autoPrimary = !autoProvider && options?.primary_configured === true && profileId === '';
  const launchProfile = useMemo(
    () => options?.profiles.find(profile => profile.id === profileId),
    [options, profileId],
  );

  const resourceKind = viewerTarget?.resource_allocation_kind ?? 'fixed';

  const recentBundleIds = useMemo(
    () => new Set([...bundleActivity.keys(), options?.default?.bundle_id].filter(Boolean)),
    [bundleActivity, options],
  );
  const filteredBundles = bundleChoices.filter(bundle => `${bundle.id} ${bundle.label} ${bundle.repositories.join(' ')} ${bundle.search ?? ''}`.toLowerCase().includes(bundleSearch.toLowerCase()));
  const tabBundleId = filteredBundles.find(bundle => bundle.id === focusedBundleId)?.id ??
    filteredBundles.find(bundle => bundle.id === bundleId)?.id ?? filteredBundles[0]?.id;

  /* ---------------------------------------------------------------------- */
  /* Sizing                                                                  */
  /* ---------------------------------------------------------------------- */

  const typedSize = useMemo(
    () => (sizeEdit?.targetId === targetId ? readSizeEdit(sizeEdit, viewerTarget) : undefined),
    [sizeEdit, targetId, viewerTarget],
  );
  // Without a typed size the daemon resolves the default at launch; this only shows it.
  const defaultSize = defaultContainerSize(
    viewerTarget,
    meta?.bundles.find(bundle => bundle.id === bundleId)?.default_container_size,
  );
  const shownSize = sizeEdit?.targetId === targetId ? sizeEdit : sizeFields(targetId, defaultSize?.size);
  const size = typedSize ? typedSize.size : defaultSize?.size;
  const sizeRefusal = size ? newContainerRefusal(size, viewerTarget) : '';
  const allocationError = resourceKind === 'container' && typedSize ? typedSize.error || sizeRefusal : '';
  const rememberSize = rememberFor === targetId;

  useEffect(() => {
    if (!targetId || !meta || lastTarget.current === targetId) return;
    lastTarget.current = targetId;
    setSizeEdit(undefined);
    setRememberFor('');
    const target = meta.targets.find(item => item.id === targetId);
    if (!target?.requires_project_directory) {
      setProjectDirectory('');
      return;
    }
    setProjectDirectory(
      projectDirectories.current[targetId] ?? target.recent_project_directories?.[0] ?? '',
    );
  }, [targetId, meta]);

  const setDirectory = useCallback(
    (value: string) => {
      setProjectDirectory(value);
      if (targetId) projectDirectories.current[targetId] = value;
    },
    [targetId],
  );

  /* ---------------------------------------------------------------------- */
  /* Preflight                                                               */
  /* ---------------------------------------------------------------------- */

  const preflightRequest = useMemo<NewSessionPreflightRequest | null>(() => {
    if (providerPending || (!profileId && !autoPrimary) || !targetId) return null;
    if (requiresProjectDirectory && !projectDirectory.trim()) return null;
    if (!requiresProjectDirectory && !bundleId) return null;
    const request: NewSessionPreflightRequest = {
      workspace_id: workspaceId,
      profile_id: profileId,
      bundle_id: bundleId,
      target_id: targetId,
    };
    if (requiresProjectDirectory) request.project_directory = projectDirectory.trim();
    else if (completeMounts.length) {
      request.additional_mounts = completeMounts.map(serializeAdditionalMount);
    }
    return request;
  }, [
    workspaceId,
    profileId,
    autoPrimary,
    providerPending,
    targetId,
    bundleId,
    projectDirectory,
    requiresProjectDirectory,
    completeMounts,
  ]);

  const requestKey = preflightRequest ? JSON.stringify(preflightRequest) : '';
  preflightRequestRef.current = preflightRequest;
  selectionRef.current = { targetId, projectDirectory };

  const runPreflight = useCallback(async (repairs: LocalRemoteRepair[] = []) => {
    const base = preflightRequestRef.current;
    if (!base) return;
    const request: NewSessionPreflightRequest = repairs.length
      ? { ...base, remote_repairs: repairs }
      : base;
    preflightController.current?.abort();
    const controller = new AbortController();
    preflightController.current = controller;
    setPreflightLoading(true);
    setPreflightError('');
    try {
      const result = await preflightNew(request, controller.signal);
      if (controller.signal.aborted) return;
      setPreflight(result);
      setAppliedKey(JSON.stringify(base));
      setAcknowledgement(previous => {
        const next: Record<string, boolean> = {};
        for (const repository of result.dirty_repositories) next[repository] = previous[repository] === true;
        return next;
      });
      const selectionKey = `${selectionRef.current.targetId}\u001f${selectionRef.current.projectDirectory}`;
      if (worktreeKey.current !== selectionKey) {
        worktreeKey.current = selectionKey;
        setCreateManagedWorktree(
          result.managed_worktree.available && result.managed_worktree.default_create,
        );
      }
    } catch (error) {
      if (controller.signal.aborted) return;
      setPreflight(null);
      setAppliedKey('');
      setPreflightError(describe(error));
    } finally {
      if (preflightController.current === controller) {
        preflightController.current = null;
        setPreflightLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    if (!requestKey) {
      preflightController.current?.abort();
      setPreflight(null);
      setAppliedKey('');
      setPreflightLoading(false);
      return undefined;
    }
    const timer = window.setTimeout(() => void runPreflight([]), 250);
    return () => window.clearTimeout(timer);
  }, [requestKey, runPreflight]);

  useEffect(() => () => preflightController.current?.abort(), []);

  /* ---------------------------------------------------------------------- */
  /* Delegation options                                                      */
  /* ---------------------------------------------------------------------- */

  const provider = autoProvider ?? ownEntry(providers, profileId);
  // The preference maps share a namespace with legacy profile IDs.
  const providerKey = provider ? `provider:${JSON.stringify(provider)}` : '';
  const rememberedDelegation =
    (providerKey ? ownEntry(meta?.last_subagent_policies, providerKey) : undefined) ??
    ownEntry(meta?.last_subagent_policies, profileId) ??
    meta?.last_subagent_policies?.[''];

  const canDelegate = !viewerProfile?.delegation_unavailable;
  const workersConfigured = viewerTarget?.subagents_configured ?? meta?.subagents_configured ?? false;
  const oracleConfigured = viewerTarget?.oracle_configured ?? meta?.oracle_configured ?? false;
  const saved = rememberedDelegation ?? { mode: 'mjolnir' as const };
  const initial = delegation(saved);
  const edited = delegationEdit?.profileId === profileId ? delegationEdit.value : undefined;
  const desired = edited ?? initial;
  const workers = canDelegate && desired.workers && (!!edited || workersConfigured || !!desired.straightforward);
  const draft = {
    ...desired,
    workers,
    orchestrators: workers && desired.orchestrators && !!meta?.orchestrators_configured,
    oracle: canDelegate && oracleConfigured && desired.oracle,
  };
  const needsModel = workers && !workersConfigured && !draft.straightforward;
  const editDelegation = (value: Delegation) => setDelegationEdit({ profileId, value });
  const loadModels = draft.workers && (showModels || needsModel);
  const straightforwardModel = modelValue(draft.straightforward);
  const subtleModel = modelValue(draft.subtle);

  useEffect(() => {
    setSubagentOptions(null);
    setSubagentOptionsError('');
    setSubagentOptionsLoading(false);
    if (!loadModels) return undefined;
    const controller = new AbortController();
    setSubagentOptionsLoading(true);
    getSubagentOptions(profileId, {}, controller.signal)
      .then(result => {
        if (!controller.signal.aborted) setSubagentOptions(result);
      })
      .catch(error => {
        if (!controller.signal.aborted) setSubagentOptionsError(describe(error));
      })
      .finally(() => {
        if (!controller.signal.aborted) setSubagentOptionsLoading(false);
      });
    return () => controller.abort();
  }, [loadModels, profileId]);

  const straightforwardEfforts = useSubagentEfforts(profileId, loadModels, straightforwardModel);
  const subtleEfforts = useSubagentEfforts(profileId, loadModels, subtleModel);

  /* ---------------------------------------------------------------------- */
  /* Project actions                                                         */
  /* ---------------------------------------------------------------------- */

  const [catalogError, setCatalogError] = useState('');
  const catalogEpoch = useRef(0);
  const activeRefresh = useRef<AbortController | null>(null);
  useEffect(() => () => activeRefresh.current?.abort(), []);

  const [catalogRetrying, setCatalogRetrying] = useState(false);

  const refreshCatalogs = useCallback(async () => {
    // One retry at a time: another POST would queue a second scan.
    if (activeRefresh.current) return;
    const controller = new AbortController();
    activeRefresh.current = controller;
    const { signal } = controller;
    catalogEpoch.current++;
    setCatalogError('');
    setCatalogRetrying(true);

    // Request discovery once. If a bundle changed during either read,
    // fetch a fresh pair without restarting discovery.
    let start = true;
    try {
      while (!signal.aborted) {
        const epoch = catalogEpoch.current;
        try {
          const catalog = await (start ? refreshProjects(true, signal) : getProjects(signal));
          // Discovery has started only once the daemon accepted the request.
          start = false;
          if (signal.aborted || epoch !== catalogEpoch.current) continue;
          if (catalog.status.state === 'refreshing') {
            // Match the terminal dashboard in go/internal/cli/dashboard_actions.go.
            await sleep(250, signal);
            continue;
          }
          const launch = await getLaunchOptions(signal);
          if (signal.aborted || epoch !== catalogEpoch.current) continue;
          setOptions(launch);
          setProjects(catalog);
        } catch (error) {
          if (signal.aborted || epoch !== catalogEpoch.current) continue;
          setCatalogError(describe(error));
        }
        return;
      }
    } finally {
      // Only the retry that is still current clears the busy state.
      if (activeRefresh.current === controller) {
        activeRefresh.current = null;
        setCatalogRetrying(false);
      }
    }
  }, []);

  const handleDeleteBundle = useCallback(
    async (id: string) => {
      setProjectError('');
      try {
        await deleteBundle(id);
        catalogEpoch.current++;
        setOptions(current =>
          current ? { ...current, bundles: current.bundles.filter(bundle => bundle.id !== id) } : current,
        );
        setProjects(current =>
          current
            ? { ...current, projects: current.projects.filter(project => project.bundle_id !== id) }
            : current,
        );
        setCreatedProjects(current => current.filter(project => project.bundle_id !== id));
        if (bundleId === id) setBundleId('');
      } catch (error) {
        setProjectError(describe(error));
      }
    },
    [bundleId],
  );

  // A create can save over a project the catalog already holds, under the
  // same ID, so the answer also replaces that catalog entry.
  const addCreatedProject = useCallback((created: SavedProject) => {
    catalogEpoch.current++;
    setCreatedProjects(current => [...current.filter(project => project.bundle_id !== created.bundle_id), created]);
    setProjects(current =>
      current
        ? {
            ...current,
            projects: [created, ...current.projects.filter(project => project.bundle_id !== created.bundle_id)],
          }
        : current,
    );
  }, []);

  // The choices that decide where the repository goes are locked until GitHub
  // answers, so the answer always fits them.
  const handleCreateProject = useCallback(async (request: CreateProjectRequest) => {
    setCreatingProject(true);
    setFailedCreation(null);
    try {
      const created = await createProject(request);
      setNewRepositoryOpen(false);
      if (created.project) {
        addCreatedProject(created.project);
        setBundleId(created.project.bundle_id);
      } else if (created.directory) {
        // What was found out about the folder was about an empty one.
        worktreeKey.current = '';
        if (created.directory === request.directory) void runPreflight([]);
        else setDirectory(created.directory);
      }
      pushToast('success', tf('Created project %s.', created.repository));
    } catch (error) {
      const message = describe(error);
      setFailedCreation({
        request,
        message,
        exists: error instanceof ApiError && error.code === GITHUB_REPOSITORY_EXISTS,
      });
      // The person may have left this screen; the toast still reaches them.
      pushToast('error', tf('Could not create project: %s', message));
    } finally {
      setCreatingProject(false);
    }
  }, [addCreatedProject, pushToast, runPreflight, setDirectory]);

  const handleCreateBundle = useCallback(async () => {
    const sources = newSource
      .split('\n')
      .map(source => source.trim())
      .filter(Boolean);
    if (!sources.length) {
      setProjectError(t('Enter a Git URL, GitHub owner/repository, or a checkout path.'));
      return;
    }
    setCreatingBundle(true);
    setProjectError('');
    try {
      // The picker shows the project as the daemon saved it. The typed
      // sources can hold credentials, which the daemon removes.
      const request: CreateBundleRequest = sources.length === 1 ? { source: sources[0] } : { sources };
      const result = await createBundle(request);
      if (result.notice) pushToast('info', result.notice);
      addCreatedProject(result.project);
      setBundleId(result.bundle_id);
      setNewSource('');
    } catch (error) {
      setProjectError(describe(error));
    } finally {
      setCreatingBundle(false);
    }
  }, [newSource, addCreatedProject, pushToast]);

  const runDiscovery = useCallback(async (path: string) => {
    const directory = path.trim();
    if (!directory) {
      setDiscoveryError(t('Enter a folder to browse.'));
      return;
    }
    setDiscoveryLoading(true);
    setDiscoveryError('');
    try {
      const result = await discoverProjects({ kind: 'directory', path: directory });
      setDiscovery(result);
      if (result.directory) setDiscoveryPath(result.directory);
    } catch (error) {
      setDiscoveryError(describe(error));
    } finally {
      setDiscoveryLoading(false);
    }
  }, []);

  const chooseDiscoveryEntry = useCallback((entry: ProjectEntry) => {
    if (entry.kind === 'directory') {
      setDiscoveryPath(entry.source);
      void runDiscovery(entry.source);
      return;
    }
    setNewSource(entry.source);
    setDiscoveryOpen(false);
  }, [runDiscovery]);

  /* ---------------------------------------------------------------------- */
  /* Submission                                                              */
  /* ---------------------------------------------------------------------- */

  const dirtyRepositories = preflight?.dirty_repositories ?? [];
  const dirtyAcknowledged = dirtyRepositories.every(repository => acknowledgement[repository] === true);
  const preflightFresh = preflight !== null && appliedKey === requestKey && !preflightLoading;
  const worktreeAvailable = requiresProjectDirectory && preflight?.managed_worktree.available === true;
  // A bare target without a managed checkout runs in the directory as it
  // stands, so the daemon refuses Branch and Diff base there. A container
  // checks them out in its own workspace either way.
  const startPointUnavailable = requiresProjectDirectory && !(worktreeAvailable && createManagedWorktree);
  // At checks out a commit of the project bundle's primary repository, and a
  // bare target opens a directory instead of a bundle, so the daemon refuses
  // At and the history limit that depends on it there.
  const exactCheckoutUnavailable = requiresProjectDirectory;
  // How many repositories registration finds in the bundle. It gives only a
  // single-repository bundle the history limit (the other repositories would
  // start with their whole history), and refuses Muse Code over ACP more than
  // one. The preflight read is live, but it lists none while it runs or while
  // Git tracking needs repairs; the bundle choice answers then, so a person
  // learns of a restriction before repairing checkouts. A bare target opens
  // a directory, not a bundle.
  const repositoryCount = requiresProjectDirectory
    ? 0
    : preflight !== null && appliedKey === requestKey && preflight.remote_repositories.length > 0
      ? preflight.remote_repositories.length
      : (selectedBundle?.repositories.length ?? 0);
  const multiRepository = repositoryCount > 1;
  const historyLimitUnavailable = exactCheckoutUnavailable || multiRepository;
  const sendsAt = !exactCheckoutUnavailable && Boolean(at.trim());
  const sendsHistoryLimit = sendsAt && noLaterHistory && !historyLimitUnavailable;
  const atInvalid = sendsAt && !isObjectId(at.trim());
  // The history limit leaves the workspace no remote branches or tags, so the
  // daemon takes only a full commit ID as Diff base then.
  const baseInvalid = sendsHistoryLimit && !startPointUnavailable && Boolean(base.trim()) && !isObjectId(base.trim());
  // Hidden mount rows stay in the draft and cannot block launch.
  const mountsIncomplete = attachable && mounts.some(mount => !mount.source.trim() || !mount.destination.trim());
  // Registration refuses Muse Code over ACP a second workspace root: a
  // multi-repository project or an attached directory. A bare target opens
  // one directory and sends no mounts. Any mount row warns, so an unfinished
  // row is not first asked to be finished. Auto (Primary) picks the account
  // at launch, so its harness is unknown here.
  const museProfile = !providerPending && launchProfile?.harness === 'muse';
  const museMultiRepository = museProfile && multiRepository;
  const museMounts = museProfile && attachable && mounts.length > 0;

  const canLaunch =
    !loading &&
    !launching &&
    !creatingProject &&
    preflightFresh &&
    !preflightError &&
    dirtyAcknowledged &&
    !needsModel &&
    !mountsIncomplete &&
    !museMultiRepository &&
    !museMounts &&
    !atInvalid &&
    !baseInvalid &&
    !allocationError &&
    (preflight?.remote_repairs?.length ?? 0) === 0 &&
    (!requiresProjectDirectory || Boolean(projectDirectory.trim()));

  const launch = useCallback(async () => {
    if (!canLaunch) return;
    setLaunching(true);
    setLaunchError('');
    const action: NewSessionAction = {
      action: 'new',
      workspace_id: workspaceId,
      profile_id: profileId,
      bundle_id: bundleId,
      target_id: targetId,
    };
    if (requiresProjectDirectory) action.project_directory = projectDirectory.trim();
    else if (completeMounts.length) {
      action.additional_mounts = completeMounts.map(serializeAdditionalMount);
    }
    if (dirtyRepositories.length) {
      action.dirty_ack = dirtyRepositories.filter(repository => acknowledgement[repository] === true);
    }
    if (resourceKind === 'container') {
      if (typedSize?.size) action.resource_allocation = { kind: 'container', ...typedSize.size };
      action.remember_container_size = rememberSize;
    }
    if (requiresProjectDirectory) {
      action.create_managed_worktree = worktreeAvailable ? createManagedWorktree : false;
    }
    if (sendsAt) {
      action.at = at.trim();
      if (sendsHistoryLimit) action.no_later_history = true;
    }
    if (!startPointUnavailable) {
      if (branch.trim()) action.branch = branch.trim();
      if (base.trim()) action.base = base.trim();
    }
    action.subagents = delegationPolicy(draft);
    if (reviewMode !== 'inherit') {
      action.review = { mode: reviewMode } satisfies SessionReview;
    }
    if (noProjectMemory) action.no_project_memory = true;
    if (noGithubEvents) action.no_github_events = true;
    if (noGithubCredentials) action.no_github_credentials = true;
    if (notificationsIgnored) action.notifications_ignored = true;
    if (title.trim()) action.title = title.trim();
    try {
      const { notice } = await dispatchAction(action);
      const message = t('Session launch requested.');
      if (notice) pushToast('info', `${message} ${notice}`);
      else pushToast('success', message);
      navigate({ name: 'workspace', workspaceId });
    } catch (error) {
      setLaunchError(describe(error));
    } finally {
      setLaunching(false);
    }
  }, [
    canLaunch,
    workspaceId,
    profileId,
    bundleId,
    targetId,
    requiresProjectDirectory,
    projectDirectory,
    completeMounts,
    dirtyRepositories,
    acknowledgement,
    resourceKind,
    typedSize,
    rememberSize,
    worktreeAvailable,
    createManagedWorktree,
    startPointUnavailable,
    sendsAt,
    sendsHistoryLimit,
    at,
    branch,
    base,
    draft,
    reviewMode,
    noProjectMemory,
    noGithubEvents,
    noGithubCredentials,
    notificationsIgnored,
    title,
    dispatchAction,
    pushToast,
    navigate,
  ]);

  /* ---------------------------------------------------------------------- */
  /* Render                                                                  */
  /* ---------------------------------------------------------------------- */

  if (loading) {
    return (
      <div className="grid h-full place-items-center text-muted" role="status" aria-label={t('Loading launch options')}>
        <LoaderCircle className="size-6 animate-spin" aria-hidden />
      </div>
    );
  }

  if (loadError) {
    return (
      <section className="mx-auto flex max-w-2xl flex-col gap-3 p-4">
        <h1 className="text-lg font-semibold text-fg">{t('New session')}</h1>
        <p className="text-sm text-danger" role="alert">
          {loadError}
        </p>
        <button
          type="button"
          onClick={() => {
            setLoading(true);
            setLoadError('');
            void (async () => {
              try {
                const [launch, catalog] = await Promise.all([getLaunchOptions(), getProjects()]);
                setOptions(launch);
                setProjects(catalog);
              } catch (error) {
                setLoadError(describe(error));
              } finally {
                setLoading(false);
              }
            })();
          }}
          className="inline-flex min-h-9 w-fit items-center gap-1.5 rounded-md border border-line px-3 text-sm text-fg hover:bg-raised"
        >
          <RefreshCw className="size-4" aria-hidden />
          {t('Retry')}
        </button>
      </section>
    );
  }

  const targetBadge = targetAvailability(launchTarget);
  const profileBadge = profileAvailability(viewerProfile);
  const managedWorktree = preflight?.managed_worktree;
  const pendingRepairs = preflight?.remote_repairs ?? [];
  const capacity = viewerTarget?.container_capacity;
  const limits = hostTotals(viewerTarget);
  const projectStatus = projects?.status;

  return (
    <section className="mx-auto flex w-full max-w-3xl flex-col gap-3 p-4 pb-[max(1rem,env(safe-area-inset-bottom))]">
      <div>
        <h1 className="text-lg font-semibold tracking-tight text-fg">{t('New session')}</h1>
        <p className="mt-0.5 text-xs text-muted">
          {t('Pick where the work runs and what it starts from. Nothing launches until you confirm.')}
        </p>
      </div>

      {projectStatus?.state === 'failed' && (
        <div className="rounded-lg border border-danger/40 bg-danger/10 p-3 text-sm text-danger" role="alert">
          <p>{projectStatus.errors.join('; ')}</p>
          {catalogError && <p>{catalogError}</p>}
          <button
            type="button"
            onClick={() => void refreshCatalogs()}
            disabled={catalogRetrying}
            aria-busy={catalogRetrying}
            className="mt-2 inline-flex min-h-8 items-center gap-1.5 rounded-md border border-danger/40 px-2.5 text-xs disabled:opacity-60"
          >
            {catalogRetrying
              ? <LoaderCircle className="size-3.5 animate-spin" aria-hidden />
              : <RefreshCw className="size-3.5" aria-hidden />}
            {t('Retry project catalog')}
          </button>
        </div>
      )}

      <Section title={t('1 · Target')} description={t('Choose where the session runs.')} locked={creatingProject}>
          <div className="flex flex-col gap-1">
            <Field label={t('Target')}>
              <select
                value={targetId}
                onChange={event => { picker.targetChanging(); setTargetId(event.target.value); }}
                className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
              >
                {!listedTargets(options).length && <option value="">{t('No targets configured')}</option>}
                {listedTargets(options).map(target => (
                  <option key={target.id} value={target.id} disabled={target.availability === 'unavailable'}>
                    {target.id} — {target.kind}
                  </option>
                ))}
              </select>
            </Field>
            <AvailabilityBadge status={targetBadge.status} reason={targetBadge.reason} />
            {meta?.no_container_engine && <NoContainerEngine />}
            {/* The select lists only where a session can run today. */}
            <div className="flex flex-wrap gap-x-4 gap-y-1">
              <button
                type="button"
                onClick={() => addMachine({ name: 'new', workspaceId })}
                className="text-xs font-medium text-accent hover:underline"
              >
                {t('Add machine…')}
              </button>
              <button
                type="button"
                onClick={() => detectRuntimes({ name: 'new', workspaceId })}
                className="text-xs font-medium text-accent hover:underline"
              >
                {t('Detect runtimes…')}
              </button>
            </div>
          </div>
      </Section>

      {(resourceKind === 'container' || attachable) && (
        <Section
          title={t('Resources')}
          description={
            resourceKind === 'container'
              ? t('Container size is committed on the host before the session starts.')
              : t('Attached host directories are available for this target.')
          }
        >
          {resourceKind === 'container' && (
            <div className="flex flex-col gap-2">
              <div className="grid gap-3 sm:grid-cols-2">
                <Field label={t('CPU cores')}>
                  <input
                    type="number"
                    min={MIN_CPUS}
                    step={1}
                    inputMode="numeric"
                    value={shownSize.cpu}
                    onChange={event => setSizeEdit({ ...shownSize, cpu: event.target.value })}
                    className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                  />
                </Field>
                <Field label={t('Memory (GiB)')}>
                  <input
                    type="number"
                    min={MIN_MEMORY_GIB}
                    step="any"
                    inputMode="decimal"
                    value={shownSize.memory}
                    onChange={event => setSizeEdit({ ...shownSize, memory: event.target.value })}
                    className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                  />
                </Field>
              </div>
              {!typedSize && defaultSize && (
                <p className="text-xs text-muted">{defaultSizeNote(defaultSize.source)}</p>
              )}
              <p className="text-xs text-muted">
                {capacity?.complete
                  ? tf(
                      'Host: %s · left: %s.',
                      tn(
                        capacity.total.cpus,
                        '%d CPU and %s GiB RAM',
                        '%d CPUs and %s GiB RAM',
                        capacity.total.cpus,
                        displayGiBLimit(capacity.total.memory_bytes),
                      ),
                      tn(
                        capacity.remaining.cpus,
                        '%d CPU and %s GiB RAM',
                        '%d CPUs and %s GiB RAM',
                        capacity.remaining.cpus,
                        displayGiBLimit(capacity.remaining.memory_bytes),
                      ),
                    )
                  : limits
                    ? tf(
                        'Host: %s. RAM left is unavailable until the capacity probe answers.',
                        tn(
                          limits.cpus,
                          '%d CPU and %s GiB RAM',
                          '%d CPUs and %s GiB RAM',
                          limits.cpus,
                          displayGiBLimit(limits.memory_bytes),
                        ),
                      )
                    : t('Host capacity is not available; the daemon still enforces its provisioning limits.')}
              </p>
              {!typedSize && sizeRefusal && (
                <p className="text-xs text-warn">{tf('This launch would be refused: %s', sizeRefusal)}</p>
              )}
              {capacity?.complete && size && size.memory_bytes > capacity.remaining.memory_bytes && !sizeRefusal && (
                <p className="text-xs text-warn">
                  {tf(
                    'This asks for more RAM than the %s GiB left on the host; it can still start.',
                    displayGiBLimit(capacity.remaining.memory_bytes),
                  )}
                </p>
              )}
              {allocationError && (
                <p className="text-sm text-danger" role="alert">
                  {allocationError}
                </p>
              )}
              <label className="flex items-center gap-2 text-sm text-fg">
                <input
                  type="checkbox"
                  checked={rememberSize}
                  onChange={event => setRememberFor(event.target.checked ? targetId : '')}
                />
                {t('Remember this size for this host')}
              </label>
            </div>
          )}
          {attachable && (
            <div className="flex flex-col gap-2 border-t border-line pt-3">
              <h3 className="text-xs font-semibold uppercase tracking-wide text-muted">{t('Additional mounts')}</h3>
              <MountsEditor mounts={mounts} onChange={setMounts} />
            </div>
          )}
        </Section>
      )}
      {!attachable && <DirectoriesLeftOut sources={mounts.map(mount => mount.source)} />}

      <Section
        title={t('2 · Project')}
        locked={creatingProject}
        description={
          requiresProjectDirectory
            ? t('This target runs directly in a directory on its host.')
            : t('Choose a saved project or create a bundle from a repository.')
        }
      >
        {requiresProjectDirectory ? (
          <>
            {(viewerTarget?.recent_project_directories?.length ?? 0) > 0 && (
              <Field label={t('Recent directories')}>
                <select
                  value=""
                  onChange={event => {
                    if (event.target.value) setDirectory(event.target.value);
                  }}
                  className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                >
                  <option value="">{t('Choose a recent project…')}</option>
                  {viewerTarget?.recent_project_directories?.map(directory => (
                    <option key={directory} value={directory}>
                      {directory}
                    </option>
                  ))}
                </select>
              </Field>
            )}
            <PathInput
              id="new-project-directory"
              label={t('Project directory')}
              value={projectDirectory}
              onChange={setDirectory}
              targetId={targetId}
              kind="directories"
              placeholder="~/projects/app" // l10n-ignore: an example path, not words
              hint={
                newRepositoryOpen
                  ? t('Choose a folder that does not exist yet; it is created for you.')
                  : t("The directory must exist on the selected target's host.")
              }
            />
            <Check
              checked={newRepositoryOpen}
              onChange={setNewRepositoryOpen}
              label={t('Create a new GitHub repository here')}
            />
            {newRepositoryOpen && (
              <NewRepositoryForm
                place={{ targetId, directory: projectDirectory }}
                creating={creatingProject}
                failure={failedCreation}
                onSubmit={request => void handleCreateProject(request)}
              />
            )}
          </>
        ) : (
          <>
            {selectedBundle && <div className="flex items-center gap-2 rounded-lg border border-line bg-raised p-3">
              <div className="min-w-0 flex-1"><p className="text-xs text-muted">{t('Selected bundle')}</p><p className="truncate text-sm text-fg">{selectedBundle.id} · {selectedBundle.repositories.join(' · ')}</p></div>
              <button type="button" aria-label={tf('Delete bundle %s', selectedBundle.id)} onClick={() => void handleDeleteBundle(selectedBundle.id)} className="text-muted hover:text-danger"><Trash2 className="size-4" aria-hidden /></button>
            </div>}
            <input aria-label={t('Search bundles')} placeholder={t('Filter bundles or repositories…')} value={bundleSearch} onChange={event => setBundleSearch(event.target.value)} className="rounded-lg border border-line bg-bg px-3 py-2 text-sm text-fg" />
            <div role="listbox" aria-label={t('Project bundles')} className="max-h-60 overflow-y-auto overscroll-contain rounded-lg border border-line"
              onBlur={event => { if (!event.currentTarget.contains(event.relatedTarget)) setFocusedBundleId(null); }}>
              {filteredBundles.map((bundle, index) => <button key={bundle.id} type="button" role="option" aria-selected={bundle.id === bundleId}
                tabIndex={bundle.id === tabBundleId ? 0 : -1}
                onFocus={() => setFocusedBundleId(bundle.id)}
                onKeyDown={event => {
                  let next = index;
                  if (event.key === 'ArrowDown') next = Math.min(index + 1, filteredBundles.length - 1);
                  else if (event.key === 'ArrowUp') next = Math.max(index - 1, 0);
                  else if (event.key === 'Home') next = 0;
                  else if (event.key === 'End') next = filteredBundles.length - 1;
                  else return;
                  event.preventDefault();
                  event.currentTarget.parentElement?.querySelectorAll<HTMLButtonElement>('[role="option"]')[next]?.focus();
                }}
                onClick={() => setBundleId(bundle.id)} className="flex w-full items-center gap-2 border-b border-line px-3 py-2 text-left last:border-b-0 hover:bg-raised">
                <span className="min-w-0 flex-1"><span className="block truncate text-sm text-fg">{bundle.label} {recentBundleIds.has(bundle.id) && <span className="text-xs text-muted">{tc('recent bundle', 'Recent')}</span>}</span><span className="block truncate text-xs text-muted">{bundle.id} · {bundle.repositories.join(' · ')}</span></span>
                {bundle.id === bundleId && <span aria-hidden>✓</span>}
              </button>)}
              {!filteredBundles.length && <p className="p-3 text-sm text-muted">{t('No bundles found.')}</p>}
            </div>
            {(bundleSearch || bundleChoices.length > 5) && <p className="text-xs text-muted">{tn(bundleChoices.length, '%d of %d bundle', '%d of %d bundles', filteredBundles.length, bundleChoices.length)}</p>}
            <button type="button" aria-expanded={createOpen ?? bundleChoices.length === 0} onClick={() => setCreateOpen(!(createOpen ?? bundleChoices.length === 0))} className="text-left text-sm text-accent">{t('+ Create bundle from repository')}</button>
            <button type="button" aria-expanded={newRepositoryOpen} onClick={() => setNewRepositoryOpen(open => !open)} className="text-left text-sm text-accent">{t('+ Create a new GitHub repository')}</button>
            {newRepositoryOpen && <NewRepositoryForm creating={creatingProject} failure={failedCreation} onSubmit={request => void handleCreateProject(request)} />}
            {projectError && <p className="text-sm text-danger" role="alert">{projectError}</p>}
            {(createOpen ?? bundleChoices.length === 0) && (
            <div className="flex flex-col gap-2 rounded-lg border border-line bg-raised p-3">
              <Field label={t('Repository source')}>
                <textarea
                  value={newSource}
                  onChange={event => setNewSource(event.target.value)}
                  rows={2}
                  placeholder={t('One per line: owner/repo, https://…, or /path/to/checkout')}
                  spellCheck={false}
                  className="min-w-0 rounded-md border border-line bg-bg px-2.5 py-2 font-mono text-sm text-fg placeholder:text-muted/70"
                />
              </Field>
              <div className="flex flex-wrap gap-2">
                <button
                  type="button"
                  disabled={creatingBundle || !newSource.trim()}
                  onClick={() => void handleCreateBundle()}
                  className="inline-flex min-h-9 items-center gap-1.5 rounded-md bg-accent px-3 text-sm font-medium text-accent-fg disabled:opacity-50"
                >
                  {creatingBundle && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
                  {t('Create bundle')}
                </button>
                <button
                  type="button"
                  aria-expanded={discoveryOpen}
                  onClick={() => setDiscoveryOpen(open => !open)}
                  className="inline-flex min-h-9 items-center gap-1.5 rounded-md border border-line px-3 text-sm text-fg hover:bg-surface"
                >
                  <FolderSearch className="size-4" aria-hidden />
                  {t('Discover projects')}
                </button>
              </div>
              {discoveryOpen && (
                <div className="flex flex-col gap-2 border-t border-line pt-2">
                  <Field label={t('Folder path')}>
                    <input
                      value={discoveryPath}
                      onChange={event => setDiscoveryPath(event.target.value)}
                      placeholder="~/projects" // l10n-ignore: an example path, not words
                      spellCheck={false}
                      className="rounded-md border border-line bg-bg px-2.5 py-2 font-mono text-sm text-fg"
                    />
                  </Field>
                  <div className="flex flex-wrap gap-2">
                    <button
                      type="button"
                      disabled={discoveryLoading}
                      onClick={() => void runDiscovery(discoveryPath)}
                      className="inline-flex min-h-9 items-center gap-1.5 rounded-md border border-line px-3 text-sm text-fg hover:bg-surface disabled:opacity-50"
                    >
                      {discoveryLoading && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
                      {t('Browse folder')}
                    </button>
                    {discovery?.parent && (
                      <button
                        type="button"
                        onClick={() => {
                          setDiscoveryPath(discovery.parent!);
                          void runDiscovery(discovery.parent!);
                        }}
                        className="inline-flex min-h-9 items-center rounded-md border border-line px-3 text-sm text-fg hover:bg-surface"
                      >
                        {t('Up')}
                      </button>
                    )}
                  </div>
                  {discoveryError && (
                    <p className="text-sm text-danger" role="alert">
                      {discoveryError}
                    </p>
                  )}
                  {discovery?.entries.map(entry => (
                    <button
                      key={`${entry.kind}:${entry.source}`}
                      type="button"
                      onClick={() => chooseDiscoveryEntry(entry)}
                      className="flex min-w-0 flex-col rounded-md border border-line bg-bg px-2.5 py-1.5 text-left hover:bg-surface"
                    >
                      <span className="truncate text-sm text-fg">{entry.name}</span>
                      <span className="truncate text-xs text-muted">
                        {entry.kind === 'directory'
                          ? tf('%s · folder', entry.description || entry.source)
                          : tf('%s · repository', entry.description || entry.source)}
                      </span>
                    </button>
                  ))}
                  {discovery?.truncated && (
                    <p className="text-xs text-muted">{t('More entries exist; narrow the folder path.')}</p>
                  )}
                </div>
              )}
            </div>
            )}
          </>
        )}
      </Section>

      <Section title={t('3 · Account')} description={t("Availability is the daemon's last check.")}>
        <ProfilePicker picker={picker} profileId={profileId} primary={options?.primary_configured} />
        {autoPrimary ? <p className="text-xs text-muted">{t('Load-balanced across configured primary models.')}</p> : !autoProvider && <AvailabilityBadge status={profileBadge.status} reason={profileBadge.reason} />}
        {launchProfile && <p className="text-xs text-muted">{tf('%s via %s', launchProfile.harness, launchTarget?.host || launchTarget?.kind || targetId)}</p>}
        {museMultiRepository && (
          <p className="text-sm text-danger" role="alert">
            {t('Muse Code supports one workspace root, so it cannot open a multi-repository project. Choose another account or a single-repository project.')}
          </p>
        )}
        {museMounts && (
          <p className="text-sm text-danger" role="alert">
            {t('Muse Code supports one workspace root, so it cannot use additional mounts. Remove the additional mounts or choose another account.')}
          </p>
        )}
      </Section>

      <details className="rounded-xl border border-line bg-surface p-4">
        <summary className="cursor-pointer text-sm font-semibold text-fg">{t('Advanced options')}</summary>
        <div className="mt-3 flex flex-col gap-4">
          <Field label={t('Session title')}>
            <input
              value={title}
              onChange={event => setTitle(event.target.value)}
              placeholder={t('Derived from the project')}
              className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
            />
          </Field>

          <div className="flex flex-col gap-2">
            <h3 className="text-xs font-semibold uppercase tracking-wide text-muted">{t('Git start point')}</h3>
            <div className="grid gap-2 sm:grid-cols-3">
              <Field label={t('At (commit)')}>
                <input
                  value={at}
                  onChange={event => setAt(event.target.value)}
                  disabled={exactCheckoutUnavailable}
                  aria-describedby={exactCheckoutUnavailable ? exactCheckoutHintId : atInvalid ? atErrorId : undefined}
                  aria-invalid={atInvalid || undefined}
                  spellCheck={false}
                  className="rounded-md border border-line bg-bg px-2.5 py-2 font-mono text-sm text-fg disabled:opacity-50"
                />
              </Field>
              <Field label={t('Branch')}>
                <input
                  value={branch}
                  onChange={event => setBranch(event.target.value)}
                  disabled={startPointUnavailable}
                  aria-describedby={startPointUnavailable ? startPointHintId : undefined}
                  spellCheck={false}
                  className="rounded-md border border-line bg-bg px-2.5 py-2 font-mono text-sm text-fg disabled:opacity-50"
                />
              </Field>
              <Field label={t('Diff base')}>
                <input
                  value={base}
                  onChange={event => setBase(event.target.value)}
                  disabled={startPointUnavailable}
                  aria-describedby={startPointUnavailable ? startPointHintId : baseInvalid ? baseErrorId : undefined}
                  aria-invalid={baseInvalid || undefined}
                  spellCheck={false}
                  className="rounded-md border border-line bg-bg px-2.5 py-2 font-mono text-sm text-fg disabled:opacity-50"
                />
              </Field>
            </div>
            {startPointUnavailable && (
              <p id={startPointHintId} className="text-xs text-muted">
                {t('Branch and Diff base apply only with an isolated managed checkout.')}
              </p>
            )}
            {atInvalid && (
              <p id={atErrorId} className="text-xs text-danger" role="alert">
                {t('At (commit) must be a full commit ID.')}
              </p>
            )}
            {baseInvalid && (
              <p id={baseErrorId} className="text-xs text-danger" role="alert">
                {t('With Keep only commits reachable from At and Diff base, Diff base must be a full commit ID.')}
              </p>
            )}
            <label className="flex items-center gap-2 text-sm text-fg has-[:disabled]:text-muted">
              <input
                type="checkbox"
                // Unavailable, it shows what the launch does and keeps the
                // choice for a target or project that takes it.
                checked={noLaterHistory && !historyLimitUnavailable}
                onChange={event => setNoLaterHistory(event.target.checked)}
                disabled={historyLimitUnavailable}
                aria-describedby={
                  exactCheckoutUnavailable ? exactCheckoutHintId : multiRepository ? historyLimitHintId : undefined
                }
              />
              {t('Keep only commits reachable from At and Diff base')}
            </label>
            {exactCheckoutUnavailable ? (
              <p id={exactCheckoutHintId} className="text-xs text-muted">
                {t('At (commit) and Keep only commits reachable from At and Diff base apply only on an isolated target.')}
              </p>
            ) : multiRepository && (
              <p id={historyLimitHintId} className="text-xs text-muted">
                {t('Keep only commits reachable from At and Diff base applies only to a single-repository project.')}
              </p>
            )}
            <label className="flex items-center gap-2 text-sm text-fg">
              <input
                type="checkbox"
                disabled={!worktreeAvailable}
                checked={worktreeAvailable && createManagedWorktree}
                onChange={event => setCreateManagedWorktree(event.target.checked)}
              />
              {t('Create an isolated managed checkout')}
            </label>
            <p className="text-xs text-muted">
              {managedWorktree?.available
                ? t('The daemon can isolate this directory into a session-owned checkout.')
                : t('A managed checkout is only offered for a directory target where the daemon supports it.')}
            </p>
          </div>

          <div className="flex flex-col gap-2">
            <DelegationCheckboxes
              value={draft}
              onChange={editDelegation}
              workers={canDelegate}
              orchestrators={canDelegate && !!meta?.orchestrators_configured}
              oracle={canDelegate && oracleConfigured}
            />
            {draft.workers && (
              <details className="rounded-lg border border-line bg-raised p-3" open={loadModels}
                onToggle={event => setShowModels(event.currentTarget.open)}>
                <summary className="cursor-pointer text-xs text-muted">{t('Worker models')}</summary>
                {subagentOptionsLoading && (
                  <p className="text-xs text-muted" role="status">
                    {t('Loading delegation choices…')}
                  </p>
                )}
                {(subagentOptionsError || straightforwardEfforts.error || subtleEfforts.error) && (
                  <p className="text-xs text-danger" role="alert">
                    {subagentOptionsError || straightforwardEfforts.error || subtleEfforts.error}
                  </p>
                )}
                <div className="grid gap-2 sm:grid-cols-2">
                  <ChoiceSelect
                    label={t('Straightforward model')}
                    value={straightforwardModel}
                    choices={subagentOptions?.models ?? []}
                    model
                    onChange={value => editDelegation({ ...draft, straightforward: value ? JSON.parse(value) : undefined })}
                  />
                  <ChoiceSelect
                    label={t('Straightforward effort')}
                    value={draft.straightforward?.effort ?? ''}
                    choices={straightforwardEfforts.efforts}
                    onChange={effort => draft.straightforward && editDelegation({ ...draft, straightforward: { ...draft.straightforward, effort: effort || undefined } })}
                  />
                  <ChoiceSelect
                    label={t('Subtle model')}
                    value={subtleModel}
                    choices={subagentOptions?.models ?? []}
                    model
                    onChange={value => editDelegation({ ...draft, subtle: value ? JSON.parse(value) : undefined })}
                  />
                  <ChoiceSelect
                    label={t('Subtle effort')}
                    value={draft.subtle?.effort ?? ''}
                    choices={subtleEfforts.efforts}
                    onChange={effort => draft.subtle && editDelegation({ ...draft, subtle: { ...draft.subtle, effort: effort || undefined } })}
                  />
                </div>
              </details>
            )}
          </div>

          <div className="flex flex-col gap-2">
            <h3 className="text-xs font-semibold uppercase tracking-wide text-muted">{t('Review and opt-outs')}</h3>
            <Field label={t('Review mode')}>
              <select
                value={reviewMode}
                onChange={event => setReviewMode(event.target.value as ReviewMode)}
                className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
              >
                <option value="inherit">{t('Inherit configuration')}</option>
                <option value="push">{t('Review on push')}</option>
                <option value="off">{t('Off')}</option>
              </select>
            </Field>
            <div className="grid gap-1.5 sm:grid-cols-2">
              <Check checked={noProjectMemory} onChange={setNoProjectMemory} label={t('No project memory')} />
              <Check checked={noGithubEvents} onChange={setNoGithubEvents} label={t('No GitHub events')} />
              <Check
                checked={noGithubCredentials}
                onChange={setNoGithubCredentials}
                label={t('Withhold GitHub credentials')}
              />
              <Check
                checked={notificationsIgnored}
                onChange={setNotificationsIgnored}
                label={t('Start with notifications ignored')}
              />
            </div>
          </div>
        </div>
      </details>

      <Section title={t('4 · Preflight and launch')}>
        {preflightLoading && (
          <p className="flex items-center gap-2 text-sm text-muted" role="status">
            <LoaderCircle className="size-4 animate-spin" aria-hidden />
            {t('Checking this project…')}
          </p>
        )}
        {preflightError && (
          <div className="rounded-lg border border-danger/40 bg-danger/10 p-3 text-sm text-danger" role="alert">
            <p>{preflightError}</p>
            <button
              type="button"
              onClick={() => void runPreflight([])}
              className="mt-2 inline-flex min-h-8 items-center gap-1.5 rounded-md border border-danger/40 px-2.5 text-xs"
            >
              <RefreshCw className="size-3.5" aria-hidden />
              {t('Retry check')}
            </button>
          </div>
        )}
        {!preflightLoading && !preflightError && !preflightRequest && (
          <p className="text-sm text-muted">
            {requiresProjectDirectory
              ? t('Choose a project directory to run the preflight.')
              : t('Choose a project to run the preflight.')}
          </p>
        )}
        {pendingRepairs.length > 0 && (
          <div className="rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-warn">
            <p className="font-medium">{t('Git tracking needs repair before this project can launch.')}</p>
            <ul className="mt-1 list-disc space-y-1 pl-5 text-xs">
              {pendingRepairs.map(repair => (
                <li key={`${repair.path}:${repair.missing_remote}`}>
                  {tf(
                    '%s: %s tracks missing remote %s. Set its tracking remote to %s.',
                    repair.path,
                    repair.branch,
                    repair.missing_remote,
                    repair.replacement_remote,
                  )}
                </li>
              ))}
            </ul>
            <button
              type="button"
              onClick={() => void runPreflight(pendingRepairs)}
              className="mt-2 inline-flex min-h-8 items-center rounded-md border border-warn/50 px-2.5 text-xs"
            >
              {t('Repair tracking and recheck')}
            </button>
          </div>
        )}
        {dirtyRepositories.length > 0 && (
          <fieldset className="rounded-lg border border-warn/40 bg-warn/10 p-3">
            <legend className="px-1 text-sm font-medium text-warn">{t('Uncommitted changes found')}</legend>
            <p className="text-xs text-muted">
              {t(
                'These repositories have local changes. Acknowledge each to launch anyway; uncommitted work stays in the existing checkout.',
              )}
            </p>
            <div className="mt-2 flex flex-col gap-1.5">
              {dirtyRepositories.map(repository => (
                <label key={repository} className="flex items-center gap-2 text-sm text-fg">
                  <input
                    type="checkbox"
                    checked={acknowledgement[repository] === true}
                    onChange={event =>
                      setAcknowledgement(current => ({ ...current, [repository]: event.target.checked }))
                    }
                  />
                  {tf('I understand %s has uncommitted changes', repository)}
                </label>
              ))}
            </div>
          </fieldset>
        )}
        {preflight?.review_notice && (
          <p className="rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-warn">
            {preflight.review_notice}
          </p>
        )}
        {preflight?.local_changes_excluded && (
          <p className="rounded-lg border border-warn/40 bg-warn/10 p-3 text-sm text-warn">
            {t(
              'Unpublished commits and uncommitted local changes are excluded from the isolated workspace; only commits reachable from the published remote are used.',
            )}
          </p>
        )}
        {(preflight?.remote_repositories?.length ?? 0) > 0 && (
          <div className="flex flex-col gap-1 rounded-lg border border-line bg-raised p-3 text-xs text-muted">
            <p className="font-medium text-fg">{t('Network sources')}</p>
            {preflight?.remote_repositories?.map(repository => (
              <p key={repository.id}>
                {tf(
                  '%s: fetch %s · %s · push %s',
                  repository.id,
                  repository.fetch_url,
                  repository.default_branch,
                  repository.push_urls.length ? repository.push_urls.join(', ') : tc('push URLs', 'none'),
                )}
              </p>
            ))}
          </div>
        )}
        {/* Launch's own condition decides readiness, so this never contradicts a disabled Launch. */}
        {canLaunch && !dirtyRepositories.length && (
          <p className="text-sm text-ok">{t('Preflight passed. This project is ready to launch.')}</p>
        )}
        {launchError && (
          <p className="text-sm text-danger" role="alert">
            {launchError}
          </p>
        )}
        <button
          type="button"
          disabled={!canLaunch}
          onClick={() => void launch()}
          className="inline-flex min-h-10 w-full items-center justify-center gap-2 rounded-lg bg-accent px-4 text-sm font-semibold text-accent-fg disabled:opacity-50"
        >
          {launching && <LoaderCircle className="size-4 animate-spin" aria-hidden />}
          {t('Launch')}
        </button>
        {!canLaunch && !launching && (
          <p className="text-center text-xs text-muted">
            {/* An account that cannot open the chosen project and mounts comes
                first: no Git repair, acknowledgement or correction of those
                choices makes them launch. */}
            {museMultiRepository || museMounts
              ? t('Choose another account, or change the project or mounts above.')
              : preflight?.remote_repairs?.length
                ? t('Repair Git tracking before launching.')
                : dirtyRepositories.length && !dirtyAcknowledged
                  ? t('Acknowledge every repository with uncommitted changes.')
                  : atInvalid || baseInvalid
                    ? t('Correct the Git start point above.')
                    : allocationError || mountsIncomplete || !preflightFresh
                      ? t('Finish the project and resource choices above.')
                      : ''}
          </p>
        )}
      </Section>
    </section>
  );
}

function Check({
  checked,
  onChange,
  label,
}: {
  checked: boolean;
  onChange: (checked: boolean) => void;
  label: string;
}) {
  return (
    <label className="flex items-center gap-2 text-sm text-fg">
      <input type="checkbox" checked={checked} onChange={event => onChange(event.target.checked)} />
      {label}
    </label>
  );
}

function ChoiceSelect({
  label,
  value,
  choices,
  onChange,
  model = false,
}: {
  label: string;
  value: string;
  choices: { value: string; name: string; harness?: string; harness_name?: string }[];
  model?: boolean;
  onChange: (value: string) => void;
}) {
  return (
    <label className="flex min-w-0 flex-col gap-1 text-xs text-muted">
      <span>{label}</span>
      <select
        value={value}
        onChange={event => onChange(event.target.value)}
        className="min-w-0 rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
      >
        <option value="">{model ? t('Global default') : t('Default')}</option>
        {choices.map(choice => (
          <option key={model ? JSON.stringify([choice.harness, choice.value]) : choice.value}
            value={model ? JSON.stringify(choice.harness ? { harness: choice.harness, model: choice.value } : { model: choice.value }) : choice.value}>
            {model ? `${choice.value}${choice.harness_name || choice.harness ? ` [${choice.harness_name || choice.harness}]` : ''}` : choice.name || choice.value}
          </option>
        ))}
      </select>
    </label>
  );
}


function modelValue(choice?: SubagentChoice): string {
  if (!choice) return '';
  return JSON.stringify({ harness: choice.harness, model: choice.model });
}

function useSubagentEfforts(profileId: string, workers: boolean, selection: string): { efforts: SessionConfigChoice[]; error: string } {
  const [result, setResult] = useState<{ key: string; efforts: SessionConfigChoice[]; error: string }>({ key: '', efforts: [], error: '' });
  const key = JSON.stringify([profileId, workers, selection]);
  useEffect(() => {
    if (!workers || !selection) return undefined;
    const controller = new AbortController();
    const choice = JSON.parse(selection) as { harness?: string; model: string };
    getSubagentOptions(profileId, choice, controller.signal).then(options => {
      if (!controller.signal.aborted) setResult({ key, efforts: options.efforts, error: '' });
    }).catch(error => {
      if (!controller.signal.aborted) setResult({ key, efforts: [], error: describe(error) });
    });
    return () => controller.abort();
  }, [profileId, workers, selection, key]);
  return result.key === key ? result : { efforts: [], error: '' };
}
