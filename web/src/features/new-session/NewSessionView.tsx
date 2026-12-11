import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import { FolderSearch, LoaderCircle, RefreshCw, Trash2 } from 'lucide-react';
import {
  createBundle,
  deleteBundle,
  discoverProjects,
  getLaunchOptions,
  getProjects,
  getProfileProviders,
  selectProviderProfile,
  getSubagentOptions,
  preflightNew,
} from '../../api/client';
import {
  serializeAdditionalMount,
  type AdditionalMount,
  type CreateBundleRequest,
  type LaunchAvailability,
  type LaunchOptions,
  type LaunchProfile,
  type LaunchTarget,
  type LocalRemoteRepair,
  type NewSessionAction,
  type NewSessionPreflightRequest,
  type PreflightNew,
  type ProjectCatalogView,
  type ProjectDiscovery,
  type ProjectEntry,
  type QuotaProvider,
  type SessionReview,
  type SessionRow,
  type SubagentChoice,
  type SubagentOptions,
  type SubagentPolicy,
  type ViewerProfile,
  type ViewerTarget,
} from '../../api/types';
import { t, tc, tf, tn } from '../../l10n';
import { useSessionStore } from '../../stores/useSessionStore';
import { useUiStore } from '../../stores/useUiStore';
import { NoContainerEngine } from '../../components/NoContainerEngine';
import { MountsEditor } from './MountsEditor';
import { PathInput } from './PathInput';
import { GIB, displayGiB, formatGiB, parseGiB } from '../gib';

/** Props the shell passes. Keep this shape when replacing the placeholder. */
export type NewSessionViewProps = { workspaceId: string };

const MIN_CPUS = 2;
const MIN_MEMORY = 4 * GIB;

type DelegationMode = 'default' | 'native' | 'mjolnir' | 'none';
type ReviewMode = 'inherit' | 'push' | 'off';

interface BundleChoice {
  id: string;
  label: string;
  repositories: string[];
  saved: boolean;
  search?: string;
}

function providerLabel(provider: QuotaProvider): string {
  if (typeof provider !== 'string') return provider.Other;
  if (provider === 'XAI') return 'xAI';
  if (provider === 'Zai') return 'Z.ai';
  return provider;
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
 * The targets a session can be started on. A runtime Mjolnir supplies by
 * default whose engine this host does not have is left out, as the launch
 * options ask: the user has no such runtime and never asked for it.
 */
function listedTargets(options: LaunchOptions | null): LaunchTarget[] {
  return (options?.targets ?? []).filter(target => !(target.runtime_missing && target.default_candidate));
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
  children,
}: {
  title: string;
  description?: string;
  children: ReactNode;
}) {
  return (
    <section className="flex flex-col gap-3 rounded-xl border border-line bg-surface p-4">
      <div>
        <h2 className="text-sm font-semibold text-fg">{title}</h2>
        {description && <p className="mt-0.5 text-xs text-muted">{description}</p>}
      </div>
      {children}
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
  const [providers, setProviders] = useState<Record<string, QuotaProvider>>({});
  const [providerLookupError, setProviderLookupError] = useState<string | null>(null);
  const [providersLoaded, setProvidersLoaded] = useState(false);
  const [providersReloadNonce, setProvidersReloadNonce] = useState(0);
  const [providerSelectRetryNonce, setProviderSelectRetryNonce] = useState(0);
  const [autoProvider, setAutoProvider] = useState<QuotaProvider | null>(null);
  const [resolvedTarget, setResolvedTarget] = useState<string | null>(null);
  const [providerError, setProviderError] = useState('');
  const [expandedProviders, setExpandedProviders] = useState<string[]>([]);
  const [bundleSearch, setBundleSearch] = useState('');
  const [focusedBundleId, setFocusedBundleId] = useState<string | null>(null);
  const [createOpen, setCreateOpen] = useState<boolean | null>(null);
  const [targetId, setTargetId] = useState('');
  const [bundleId, setBundleId] = useState('');
  const [projectDirectory, setProjectDirectory] = useState('');

  const [cpuText, setCpuText] = useState('');
  const [memoryText, setMemoryText] = useState('');
  const [rememberSize, setRememberSize] = useState(false);
  const [mounts, setMounts] = useState<AdditionalMount[]>([]);

  const [preflight, setPreflight] = useState<PreflightNew | null>(null);
  const [preflightLoading, setPreflightLoading] = useState(false);
  const [preflightError, setPreflightError] = useState('');
  const [appliedKey, setAppliedKey] = useState('');
  const [acknowledgement, setAcknowledgement] = useState<Record<string, boolean>>({});

  const [createManagedWorktree, setCreateManagedWorktree] = useState(false);
  const [at, setAt] = useState('');
  const [branch, setBranch] = useState('');
  const [base, setBase] = useState('');
  const [noLaterHistory, setNoLaterHistory] = useState(false);
  const [title, setTitle] = useState('');

  const [delegationMode, setDelegationMode] = useState<DelegationMode>('default');
  const [straightforwardModel, setStraightforwardModel] = useState('');
  const [straightforwardEffort, setStraightforwardEffort] = useState('');
  const [subtleModel, setSubtleModel] = useState('');
  const [subtleEffort, setSubtleEffort] = useState('');
  const [orchestrators, setOrchestrators] = useState(false);
  const [subagentOptions, setSubagentOptions] = useState<SubagentOptions | null>(null);
  const [subagentOptionsLoading, setSubagentOptionsLoading] = useState(false);
  const [subagentOptionsError, setSubagentOptionsError] = useState('');

  const [oracleEdit, setOracleEdit] = useState<{ scope: string; enabled: boolean } | null>(null);
  const [oracleModel, setOracleModel] = useState('');
  const [oracleEffort, setOracleEffort] = useState('');
  const [reviewMode, setReviewMode] = useState<ReviewMode>('inherit');

  const [noProjectMemory, setNoProjectMemory] = useState(false);
  const [noGithubEvents, setNoGithubEvents] = useState(false);
  const [noGithubCredentials, setNoGithubCredentials] = useState(false);
  const [notificationsIgnored, setNotificationsIgnored] = useState(false);

  const [newSource, setNewSource] = useState('');
  const [includeProject, setIncludeProject] = useState(true);
  const [creatingBundle, setCreatingBundle] = useState(false);
  const [createdBundles, setCreatedBundles] = useState<BundleChoice[]>([]);
  const [projectError, setProjectError] = useState('');

  const [discoveryOpen, setDiscoveryOpen] = useState(false);
  const [discoveryPath, setDiscoveryPath] = useState('');
  const [discovery, setDiscovery] = useState<ProjectDiscovery | null>(null);
  const [discoveryLoading, setDiscoveryLoading] = useState(false);
  const [discoveryError, setDiscoveryError] = useState('');

  const [launching, setLaunching] = useState(false);
  const [launchError, setLaunchError] = useState('');

  const initialized = useRef(false);
  const worktreeKey = useRef('');
  const sizingTarget = useRef('');
  const lastTarget = useRef('');
  const projectDirectories = useRef<Record<string, string>>({});
  const preflightController = useRef<AbortController | null>(null);
  const preflightRequestRef = useRef<NewSessionPreflightRequest | null>(null);
  const selectionRef = useRef({ targetId: '', projectDirectory: '' });
  const providerGeneration = useRef(0);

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
    const controller = new AbortController();
    getProfileProviders(controller.signal)
      .then(result => {
        if (controller.signal.aborted) return;
        setProviders(result.providers);
        setProviderLookupError(null);
        setProvidersLoaded(true);
      })
      .catch(error => {
        if (controller.signal.aborted) return;
        providerGeneration.current += 1;
        setAutoProvider(null);
        setProviders({});
        setProviderLookupError(describe(error));
        setProvidersLoaded(true);
      });
    return () => controller.abort();
  }, [providersReloadNonce]);

  useEffect(() => {
    if (!options || !providersLoaded || initialized.current) return;
    initialized.current = true;
    const preferredProfile = options.default?.profile_id;
    const preferredTarget = options.default?.target_id;
    setProfileId(
      preferredProfile && options.profiles.some(profile => profile.id === preferredProfile)
        ? preferredProfile
        : options.primary_configured
          ? ''
          : (options.profiles[0]?.id ?? ''),
    );
    const preferred = options.profiles.find(profile => profile.id === preferredProfile) ?? (!options.primary_configured ? options.profiles[0] : undefined);
    if (preferred && providers[preferred.id]) setExpandedProviders([JSON.stringify(providers[preferred.id])]);
    setTargetId(initialTarget(listedTargets(options), preferredTarget));
  }, [options, providers, providersLoaded]);

  useEffect(() => {
    if (!autoProvider) return;
    const controller = new AbortController();
    const generation = ++providerGeneration.current;
    setResolvedTarget(null);
    setProviderError('');
    selectProviderProfile({ provider: autoProvider, profile_id: null, target_template_id: targetId || null }, controller.signal)
      .then(id => { if (!controller.signal.aborted && providerGeneration.current === generation) { setProfileId(id); setResolvedTarget(targetId); } })
      .catch(error => { if (!controller.signal.aborted && providerGeneration.current === generation) setProviderError(describe(error)); });
    return () => controller.abort();
  }, [autoProvider, targetId, providerSelectRetryNonce]);

  useEffect(() => {
    if (!initialized.current || bundleId) return;
    const first = options?.default?.bundle_id ?? options?.bundles[0]?.id ?? projects?.projects[0]?.bundle_id ?? '';
    if (first) setBundleId(first);
  }, [options, projects, bundleId, providersLoaded]);

  const viewerTarget = useMemo<ViewerTarget | undefined>(
    () => meta?.targets.find(target => target.id === targetId),
    [meta, targetId],
  );
  const viewerProfile = useMemo<ViewerProfile | undefined>(
    () => meta?.profiles.find(profile => profile.id === profileId),
    [meta, profileId],
  );
  const launchTarget = useMemo<LaunchTarget | undefined>(
    () => options?.targets.find(target => target.id === targetId),
    [options, targetId],
  );
  // An empty profile asks the daemon to pick among the configured primary models.
  const autoPrimary = !autoProvider && options?.primary_configured === true && profileId === '';
  const providerPending = autoProvider !== null && resolvedTarget !== targetId;
  const providerGroups = useMemo(() => {
    const groups = new Map<string, { provider: QuotaProvider; profiles: LaunchProfile[] }>();
    for (const profile of options?.profiles ?? []) {
      const provider = providers[profile.id];
      if (!provider) continue;
      const key = JSON.stringify(provider);
      const group = groups.get(key) ?? { provider, profiles: [] };
      group.profiles.push(profile);
      groups.set(key, group);
    }
    return [...groups.entries()];
  }, [options, providers]);
  const ungroupedProfiles = (options?.profiles ?? []).filter(profile => !providers[profile.id]);
  const providerNotice = providerLookupError ?? (providersLoaded && ungroupedProfiles.length
    ? tf('No provider returned for %s.', ungroupedProfiles.map(profile => profile.id).join(', '))
    : null);

  useEffect(() => {
    if (!providersLoaded) return;
    if (autoProvider && !providerGroups.some(([, group]) => JSON.stringify(group.provider) === JSON.stringify(autoProvider))) {
      providerGeneration.current += 1;
      setAutoProvider(null);
    }
  }, [autoProvider, providerGroups, providersLoaded]);

  useEffect(() => {
    if (autoProvider || !providers[profileId]) return;
    const key = JSON.stringify(providers[profileId]);
    setExpandedProviders(current => current.includes(key) ? current : [...current, key]);
  }, [providers, profileId, autoProvider]);

  const launchProfile = useMemo(
    () => options?.profiles.find(profile => profile.id === profileId),
    [options, profileId],
  );

  const requiresProjectDirectory =
    launchTarget?.requires_project_directory ?? viewerTarget?.requires_project_directory ?? false;
  const resourceKind = viewerTarget?.resource_allocation_kind ?? 'fixed';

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

  const bundleChoices = useMemo<BundleChoice[]>(() => {
    const choices = new Map<string, BundleChoice>();
    for (const bundle of options?.bundles ?? []) {
      choices.set(bundle.id, {
        id: bundle.id,
        label: bundle.id,
        repositories: bundle.repositories.map(repository => repository.github || repository.id),
        search: [bundle.primary_repository, ...bundle.repositories.flatMap(repository => [repository.id, repository.github ?? '', repository.destination])].join(' '),
        saved: true,
      });
    }
    for (const project of projects?.projects ?? []) {
      const existing = choices.get(project.bundle_id);
      choices.set(project.bundle_id, {
        id: project.bundle_id,
        label: project.name || existing?.label || project.bundle_id,
        repositories: project.project.bundle.repositories.map(
          repository => repository.github || repository.id,
        ),
        search: [existing?.search ?? '', project.project.bundle.primary_repo, ...project.project.bundle.repositories.flatMap(repository => [repository.id, repository.github ?? '', repository.destination])].join(' '),
        saved: true,
      });
    }
    for (const bundle of createdBundles) {
      if (!choices.has(bundle.id)) choices.set(bundle.id, bundle);
    }
    const defaultId = options?.default?.bundle_id;
    const rank = (id: string) => (bundleActivity.has(id) ? 0 : id === defaultId ? 1 : 2);
    return [...choices.values()].sort((a, b) =>
      rank(a.id) - rank(b.id) ||
      (bundleActivity.get(b.id) ?? 0) - (bundleActivity.get(a.id) ?? 0) ||
      a.label.localeCompare(b.label));
  }, [options, projects, createdBundles, bundleActivity]);
  const recentBundleIds = useMemo(
    () => new Set([...bundleActivity.keys(), options?.default?.bundle_id].filter(Boolean)),
    [bundleActivity, options],
  );
  const filteredBundles = bundleChoices.filter(bundle => `${bundle.id} ${bundle.label} ${bundle.repositories.join(' ')} ${bundle.search ?? ''}`.toLowerCase().includes(bundleSearch.toLowerCase()));
  const selectedBundle = bundleChoices.find(bundle => bundle.id === bundleId);
  const tabBundleId = filteredBundles.find(bundle => bundle.id === focusedBundleId)?.id ??
    filteredBundles.find(bundle => bundle.id === bundleId)?.id ?? filteredBundles[0]?.id;

  const completeMounts = useMemo(
    () => mounts.filter(mount => mount.source.trim() && mount.destination.trim()),
    [mounts],
  );

  /* ---------------------------------------------------------------------- */
  /* Sizing                                                                  */
  /* ---------------------------------------------------------------------- */

  useEffect(() => {
    if (!targetId || !meta || sizingTarget.current === targetId) return;
    sizingTarget.current = targetId;
    const target = meta.targets.find(item => item.id === targetId);
    if (target?.resource_allocation_kind !== 'container') {
      setCpuText('');
      setMemoryText('');
      setRememberSize(false);
      return;
    }
    const remembered = target.remembered_container_size;
    const fallback = target.default_resource_allocation;
    const cpus = remembered?.cpus ?? (fallback?.kind === 'container' ? fallback.cpus : MIN_CPUS);
    const memory =
      remembered?.memory_bytes ?? (fallback?.kind === 'container' ? fallback.memory_bytes : MIN_MEMORY);
    setCpuText(String(cpus));
    setMemoryText(formatGiB(memory));
    setRememberSize(false);
  }, [targetId, meta]);

  useEffect(() => {
    if (!targetId || !meta || lastTarget.current === targetId) return;
    lastTarget.current = targetId;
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

  const allocation = useMemo(() => {
    if (resourceKind !== 'container') return null;
    const cpus = Number(cpuText);
    const memory = parseGiB(memoryText);
    if (!Number.isInteger(cpus) || cpus < 1 || memory === null) return null;
    return { kind: 'container' as const, cpus, memory_bytes: memory };
  }, [resourceKind, cpuText, memoryText]);

  const allocationError = useMemo(() => {
    if (resourceKind !== 'container') return '';
    const cpus = Number(cpuText);
    if (!Number.isInteger(cpus) || cpus < MIN_CPUS) {
      return tf('CPU must be a whole number of at least %d.', MIN_CPUS);
    }
    const memory = parseGiB(memoryText);
    if (memory === null) return t('Memory must be a positive number of GiB.');
    if (memory < MIN_MEMORY) return tf('Memory must be at least %s GiB.', displayGiB(MIN_MEMORY));
    const limit = viewerTarget?.container_capacity?.total ?? viewerTarget?.container_host_limits;
    if (limit && cpus > limit.cpus) {
      return tn(limit.cpus, 'CPU exceeds the %d CPU on this host.', 'CPU exceeds the %d CPUs on this host.', limit.cpus);
    }
    if (limit && memory > limit.memory_bytes) {
      return tf('Memory exceeds the %s GiB on this host.', displayGiB(limit.memory_bytes));
    }
    const remaining = viewerTarget?.container_capacity?.remaining;
    if (
      viewerTarget?.container_memory_hard_limit_reason &&
      (!viewerTarget.container_capacity?.complete ||
        (remaining && memory > remaining.memory_bytes))
    ) {
      return viewerTarget.container_capacity?.complete
        ? tf('This host has %s GiB of RAM left; choose less.', displayGiB(remaining?.memory_bytes ?? 0))
        : t('Mjolnir cannot compute the RAM left on this host because a live container has no recorded size.');
    }
    return '';
  }, [resourceKind, cpuText, memoryText, viewerTarget]);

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

  useEffect(() => {
    setSubagentOptions(null);
    setSubagentOptionsError('');
    if (delegationMode !== 'mjolnir' || !profileId) return undefined;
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
  }, [delegationMode, profileId]);

  const profileCapabilities = meta?.profile_capabilities?.profiles?.[profileId];
  const capabilityChoices =
    profileCapabilities?.choices.status === 'ready' ? profileCapabilities.choices.value : null;
  const oracleModels = capabilityChoices?.models ?? [];
  const oracleEfforts = capabilityChoices?.efforts ?? [];
  const provider = autoProvider ?? ownEntry(providers, profileId);
  // The preference maps share a namespace with legacy profile IDs.
  const providerKey = provider ? `provider:${JSON.stringify(provider)}` : '';
  const oracleScope = autoProvider ? providerKey : profileId;
  const oracleOverride = oracleEdit?.scope === oracleScope ? oracleEdit.enabled : null;
  const rememberedOracle =
    ownEntry(meta?.last_oracle_choices, providerKey) ??
    ownEntry(meta?.last_oracle_choices, profileId);
  const rememberedDelegation =
    ownEntry(meta?.last_subagent_policies, providerKey) ??
    ownEntry(meta?.last_subagent_policies, profileId) ??
    meta?.last_subagent_policies?.[''];
  const oracleApplicable = Boolean(
    meta?.oracle_configured || viewerTarget?.oracle_configured || rememberedOracle !== undefined,
  );
  const showsSavedOracle = provider !== undefined && rememberedOracle !== undefined;
  const oracleEnabled = oracleOverride ?? (showsSavedOracle ? rememberedOracle : undefined) ?? false;

  /* ---------------------------------------------------------------------- */
  /* Project actions                                                         */
  /* ---------------------------------------------------------------------- */

  const refreshCatalogs = useCallback(async () => {
    try {
      const [launch, catalog] = await Promise.all([getLaunchOptions(), getProjects()]);
      setOptions(launch);
      setProjects(catalog);
    } catch (error) {
      setProjectError(describe(error));
    }
  }, []);

  const handleDeleteBundle = useCallback(
    async (id: string) => {
      setProjectError('');
      try {
        await deleteBundle(id);
        setOptions(current =>
          current ? { ...current, bundles: current.bundles.filter(bundle => bundle.id !== id) } : current,
        );
        setProjects(current =>
          current
            ? { ...current, projects: current.projects.filter(project => project.bundle_id !== id) }
            : current,
        );
        setCreatedBundles(current => current.filter(bundle => bundle.id !== id));
        if (bundleId === id) setBundleId('');
      } catch (error) {
        setProjectError(describe(error));
      }
    },
    [bundleId],
  );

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
      const request: CreateBundleRequest =
        sources.length === 1
          ? { source: sources[0], include_project: includeProject }
          : { sources, include_project: includeProject };
      const result = await createBundle(request);
      setCreatedBundles(current => [
        ...current.filter(bundle => bundle.id !== result.bundle_id),
        {
          id: result.bundle_id,
          label: sources[0],
          repositories: sources,
          saved: includeProject,
        },
      ]);
      setBundleId(result.bundle_id);
      setNewSource('');
      if (result.project) {
        setProjects(current =>
          current
            ? {
                ...current,
                projects: [
                  result.project!,
                  ...current.projects.filter(project => project.bundle_id !== result.bundle_id),
                ],
              }
            : current,
        );
      }
    } catch (error) {
      setProjectError(describe(error));
    } finally {
      setCreatingBundle(false);
    }
  }, [newSource, includeProject]);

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
  const mountsIncomplete = mounts.some(mount => !mount.source.trim() || !mount.destination.trim());

  const subagentPolicy = useMemo<SubagentPolicy | null>(() => {
    if (delegationMode === 'default') return null;
    if (delegationMode === 'native') return { mode: 'native' };
    if (delegationMode === 'none') return { mode: 'none' };
    const straightforward: SubagentChoice | undefined = straightforwardModel
      ? { model: straightforwardModel, ...(straightforwardEffort ? { effort: straightforwardEffort } : {}) }
      : undefined;
    const subtle: SubagentChoice | undefined = subtleModel
      ? { model: subtleModel, ...(subtleEffort ? { effort: subtleEffort } : {}) }
      : undefined;
    return {
      mode: 'mjolnir',
      ...(straightforward ? { straightforward } : {}),
      ...(subtle ? { subtle } : {}),
      ...(orchestrators ? { orchestrators: true } : {}),
    };
  }, [delegationMode, straightforwardModel, straightforwardEffort, subtleModel, subtleEffort, orchestrators]);

  const canLaunch =
    !loading &&
    !launching &&
    preflightFresh &&
    !preflightError &&
    dirtyAcknowledged &&
    !mountsIncomplete &&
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
    if (resourceKind === 'container' && allocation) {
      action.resource_allocation = allocation;
      action.remember_container_size = rememberSize;
    }
    if (requiresProjectDirectory) {
      action.create_managed_worktree = worktreeAvailable ? createManagedWorktree : false;
    }
    if (at.trim()) action.at = at.trim();
    if (branch.trim()) action.branch = branch.trim();
    if (base.trim()) action.base = base.trim();
    if (noLaterHistory && at.trim()) action.no_later_history = true;
    if (subagentPolicy) action.subagents = subagentPolicy;
    if (oracleOverride !== null) action.oracle = oracleOverride;
    if (oracleEnabled && oracleModel) {
      action.oracle_choice = {
        model: oracleModel,
        ...(oracleEffort ? { effort: oracleEffort } : {}),
      };
    }
    if (reviewMode !== 'inherit') {
      action.review = { mode: reviewMode } satisfies SessionReview;
    }
    if (noProjectMemory) action.no_project_memory = true;
    if (noGithubEvents) action.no_github_events = true;
    if (noGithubCredentials) action.no_github_credentials = true;
    if (notificationsIgnored) action.notifications_ignored = true;
    if (title.trim()) action.title = title.trim();
    try {
      await dispatchAction(action);
      pushToast('success', t('Session launch requested.'));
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
    allocation,
    rememberSize,
    worktreeAvailable,
    createManagedWorktree,
    at,
    branch,
    base,
    noLaterHistory,
    subagentPolicy,
    oracleEnabled,
    oracleOverride,
    oracleModel,
    oracleEffort,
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
  const limits = capacity?.total ?? viewerTarget?.container_host_limits;
  const remaining = capacity?.remaining;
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
          <button
            type="button"
            onClick={() => void refreshCatalogs()}
            className="mt-2 inline-flex min-h-8 items-center gap-1.5 rounded-md border border-danger/40 px-2.5 text-xs"
          >
            <RefreshCw className="size-3.5" aria-hidden />
            {t('Retry project catalog')}
          </button>
        </div>
      )}

      <Section title={t('1 · Target')} description={t('Choose where the session runs.')}>
          <div className="flex flex-col gap-1">
            <Field label={t('Target')}>
              <select
                value={targetId}
                onChange={event => { providerGeneration.current += 1; setTargetId(event.target.value); }}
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

      {(resourceKind === 'container' || !requiresProjectDirectory) && (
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
                    value={cpuText}
                    onChange={event => setCpuText(event.target.value)}
                    className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                  />
                </Field>
                <Field label={t('Memory (GiB)')}>
                  <input
                    type="number"
                    min={4}
                    step="any"
                    inputMode="decimal"
                    value={memoryText}
                    onChange={event => setMemoryText(event.target.value)}
                    className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                  />
                </Field>
              </div>
              <p className="text-xs text-muted">
                {capacity?.complete
                  ? tf(
                      'Host: %s · left: %s.',
                      tn(
                        capacity.total.cpus,
                        '%d CPU and %s GiB RAM',
                        '%d CPUs and %s GiB RAM',
                        capacity.total.cpus,
                        displayGiB(capacity.total.memory_bytes),
                      ),
                      tn(
                        capacity.remaining.cpus,
                        '%d CPU and %s GiB RAM',
                        '%d CPUs and %s GiB RAM',
                        capacity.remaining.cpus,
                        displayGiB(capacity.remaining.memory_bytes),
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
                          displayGiB(limits.memory_bytes),
                        ),
                      )
                    : t('Host capacity is not available; the daemon still enforces its provisioning limits.')}
              </p>
              {remaining && parseGiB(memoryText) !== null && (parseGiB(memoryText) ?? 0) > remaining.memory_bytes && !allocationError && (
                <p className="text-xs text-warn">
                  {tf(
                    'This asks for more RAM than the %s GiB left on the host; it can still start.',
                    displayGiB(remaining.memory_bytes),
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
                  onChange={event => setRememberSize(event.target.checked)}
                />
                {t('Remember this size for this host')}
              </label>
            </div>
          )}
          {!requiresProjectDirectory && (
            <div className="flex flex-col gap-2 border-t border-line pt-3">
              <h3 className="text-xs font-semibold uppercase tracking-wide text-muted">{t('Additional mounts')}</h3>
              <MountsEditor mounts={mounts} onChange={setMounts} />
            </div>
          )}
        </Section>
      )}

      <Section
        title={t('2 · Project')}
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
              hint={t("The directory must exist on the selected target's host.")}
            />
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
              <label className="flex items-center gap-2 text-sm text-fg">
                <input
                  type="checkbox"
                  checked={includeProject}
                  onChange={event => setIncludeProject(event.target.checked)}
                />
                {t('Save as a project in the catalog')}
              </label>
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
        <div role="group" aria-label={t('Profile')} className="flex flex-col gap-2">
          {options?.primary_configured && <button type="button" aria-pressed={autoPrimary} onClick={() => { providerGeneration.current += 1; setAutoProvider(null); setProfileId(''); }} className="rounded-lg border border-line p-2 text-left text-sm">{t('Auto (Primary)')}</button>}
          {providerGroups.map(([key, group]) => {
            const label = providerLabel(group.provider);
            const selected = autoProvider !== null && JSON.stringify(autoProvider) === key;
            const expanded = expandedProviders.includes(key);
            return <div key={key} className="rounded-lg border border-line">
              <div className="flex items-center"><button type="button" aria-pressed={selected} onClick={() => { if (!selected) { providerGeneration.current += 1; setResolvedTarget(null); setAutoProvider(group.provider); } else if (providerError || providerPending) { providerGeneration.current += 1; setProviderSelectRetryNonce(value => value + 1); } }} className="min-w-0 flex-1 p-2 text-left text-sm">{!selected || providerError ? tf('Auto (%s)', label) : providerPending ? tf('Auto (%s) · Resolving…', label) : tf('Auto (%s) → %s', label, profileId)}</button>
                <button type="button" aria-label={expanded ? tf('Collapse %s accounts', label) : tf('Expand %s accounts', label)} aria-expanded={expanded} onClick={() => setExpandedProviders(current => expanded ? current.filter(value => value !== key) : [...current, key])} className="p-2 text-xs text-muted">{tn(group.profiles.length, '%d account', '%d accounts', group.profiles.length)} {expanded ? '▴' : '▾'}</button></div>
              {selected && providerError && <div role="alert" className="flex items-center gap-2 px-2 pb-2 text-xs text-danger">{tf('Could not select an account: %s', providerError)} <button type="button" onClick={() => { providerGeneration.current += 1; setProviderSelectRetryNonce(value => value + 1); }} className="underline">{t('Retry')}</button></div>}
              {expanded && group.profiles.map(profile => <button key={profile.id} type="button" aria-pressed={!autoProvider && profileId === profile.id} onClick={() => { providerGeneration.current += 1; setAutoProvider(null); setProfileId(profile.id); }} className="block w-full border-t border-line px-4 py-2 text-left text-sm">{profile.id} ({profile.harness})</button>)}
            </div>;
          })}
          {providerNotice && <div role="alert" className="text-xs text-danger">{tf('Could not load provider groups: %s', providerNotice)} <button type="button" onClick={() => setProvidersReloadNonce(value => value + 1)} className="underline">{t('Retry')}</button></div>}
          {providersLoaded && ungroupedProfiles.map(profile => <button key={profile.id} type="button" aria-pressed={!autoProvider && profileId === profile.id} onClick={() => { providerGeneration.current += 1; setAutoProvider(null); setProfileId(profile.id); }} className="rounded-lg border border-line p-2 text-left text-sm">{profile.id} ({profile.harness})</button>)}
        </div>
        {autoPrimary ? <p className="text-xs text-muted">{t('Load-balanced across configured primary models.')}</p> : !autoProvider && <AvailabilityBadge status={profileBadge.status} reason={profileBadge.reason} />}
        {launchProfile && <p className="text-xs text-muted">{tf('%s via %s', launchProfile.harness, launchTarget?.host || launchTarget?.kind || targetId)}</p>}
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
                  spellCheck={false}
                  className="rounded-md border border-line bg-bg px-2.5 py-2 font-mono text-sm text-fg"
                />
              </Field>
              <Field label={t('Branch')}>
                <input
                  value={branch}
                  onChange={event => setBranch(event.target.value)}
                  spellCheck={false}
                  className="rounded-md border border-line bg-bg px-2.5 py-2 font-mono text-sm text-fg"
                />
              </Field>
              <Field label={t('Diff base')}>
                <input
                  value={base}
                  onChange={event => setBase(event.target.value)}
                  spellCheck={false}
                  className="rounded-md border border-line bg-bg px-2.5 py-2 font-mono text-sm text-fg"
                />
              </Field>
            </div>
            <label className="flex items-center gap-2 text-sm text-fg">
              <input
                type="checkbox"
                checked={noLaterHistory}
                onChange={event => setNoLaterHistory(event.target.checked)}
              />
              {t('Keep only commits reachable from At and Diff base')}
            </label>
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
            <h3 className="text-xs font-semibold uppercase tracking-wide text-muted">{t('Delegation')}</h3>
            <Field label={t('Sub-agent policy')}>
              <select
                value={delegationMode}
                onChange={event => setDelegationMode(event.target.value as DelegationMode)}
                className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
              >
                <option value="default">
                  {rememberedDelegation
                    ? tf('Use saved choice (%s)', rememberedDelegation.mode)
                    : t('Use the launch default')}
                </option>
                <option value="native">{tc('sub-agent policy', 'Native')}</option>
                <option value="mjolnir">Mjolnir</option> {/* l10n-ignore: the product name */}
                <option value="none">{tc('sub-agent policy', 'None')}</option>
              </select>
            </Field>
            {delegationMode === 'mjolnir' && (
              <div className="flex flex-col gap-2 rounded-lg border border-line bg-raised p-3">
                {subagentOptionsLoading && (
                  <p className="text-xs text-muted" role="status">
                    {t('Loading delegation choices…')}
                  </p>
                )}
                {subagentOptionsError && (
                  <p className="text-xs text-danger" role="alert">
                    {subagentOptionsError}
                  </p>
                )}
                <div className="grid gap-2 sm:grid-cols-2">
                  <ChoiceSelect
                    label={t('Straightforward model')}
                    value={straightforwardModel}
                    choices={subagentOptions?.models ?? []}
                    onChange={setStraightforwardModel}
                  />
                  <ChoiceSelect
                    label={t('Straightforward effort')}
                    value={straightforwardEffort}
                    choices={subagentOptions?.efforts ?? []}
                    onChange={setStraightforwardEffort}
                  />
                  <ChoiceSelect
                    label={t('Subtle model')}
                    value={subtleModel}
                    choices={subagentOptions?.models ?? []}
                    onChange={setSubtleModel}
                  />
                  <ChoiceSelect
                    label={t('Subtle effort')}
                    value={subtleEffort}
                    choices={subagentOptions?.efforts ?? []}
                    onChange={setSubtleEffort}
                  />
                </div>
                <label className="flex items-center gap-2 text-sm text-fg">
                  <input
                    type="checkbox"
                    checked={orchestrators}
                    onChange={event => setOrchestrators(event.target.checked)}
                  />
                  {t('Orchestrators')}
                </label>
                {!meta?.orchestrators_configured && (
                  <p className="text-xs text-muted">
                    {t("Configure orchestrator models in mj's TUI Settings → Sub-agents.")}
                  </p>
                )}
              </div>
            )}
          </div>

          <div className="flex flex-col gap-2">
            <h3 className="text-xs font-semibold uppercase tracking-wide text-muted">{t('Oracle')}</h3>
            {showsSavedOracle ? (
              <label className="flex items-center gap-2 text-sm text-fg">
                <input
                  type="checkbox"
                  checked={oracleEnabled}
                  onChange={event => setOracleEdit({ scope: oracleScope, enabled: event.target.checked })}
                />
                {t('Enable the oracle tool')}
              </label>
            ) : (
              <Field label={t('Oracle preference')}>
                <select
                  value={oracleOverride === null ? 'inherit' : oracleOverride ? 'on' : 'off'}
                  onChange={event => setOracleEdit(
                    event.target.value === 'inherit'
                      ? null
                      : { scope: oracleScope, enabled: event.target.value === 'on' },
                  )}
                  className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                >
                  <option value="inherit">{t("Use the selected provider's default")}</option>
                  <option value="on">{t('Enabled')}</option>
                  <option value="off">{t('Disabled')}</option>
                </select>
              </Field>
            )}
            {oracleEnabled && (
              <div className="grid gap-2 sm:grid-cols-2">
                <label className="flex flex-col gap-1 text-xs text-muted">
                  <span>{t('Oracle model')}</span>
                  <select
                    value={oracleModel}
                    onChange={event => setOracleModel(event.target.value)}
                    className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                  >
                    <option value="">{t('Profile default')}</option>
                    {oracleModels.map(choice => (
                      <option key={choice.value} value={choice.value}>
                        {choice.name || choice.value}
                      </option>
                    ))}
                  </select>
                </label>
                <label className="flex flex-col gap-1 text-xs text-muted">
                  <span>{t('Oracle effort')}</span>
                  <select
                    value={oracleEffort}
                    onChange={event => setOracleEffort(event.target.value)}
                    className="rounded-md border border-line bg-bg px-2.5 py-2 text-sm text-fg"
                  >
                    <option value="">{t('Profile default')}</option>
                    {oracleEfforts.map(choice => (
                      <option key={choice.value} value={choice.value}>
                        {choice.name || choice.value}
                      </option>
                    ))}
                  </select>
                </label>
              </div>
            )}
            {!oracleApplicable && (
              <p className="text-xs text-muted">{t('The target does not advertise an oracle; the choice is left to the profile.')}</p>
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
        {preflightFresh && !dirtyRepositories.length && pendingRepairs.length === 0 && (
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
            {preflight?.remote_repairs?.length
              ? t('Repair Git tracking before launching.')
              : dirtyRepositories.length && !dirtyAcknowledged
                ? t('Acknowledge every repository with uncommitted changes.')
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
}: {
  label: string;
  value: string;
  choices: { value: string; name: string }[];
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
        <option value="">{t('Profile default')}</option>
        {choices.map(choice => (
          <option key={choice.value} value={choice.value}>
            {choice.name || choice.value}
          </option>
        ))}
      </select>
    </label>
  );
}

