import { useEffect, useMemo, useRef, useState } from 'react';
import { getProfileProviders, selectProviderProfile } from '../../api/client';
import type { LaunchProfile, MoveContainerSettings, QuotaProvider } from '../../api/types';
import { t, tf, tn } from '../../l10n';

function describe(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

export function providerForProfile(providers: Record<string, QuotaProvider>, id: string): QuotaProvider | undefined {
  return Object.hasOwn(providers, id) ? providers[id] : undefined;
}

function providerLabel(provider: QuotaProvider): string {
  if (typeof provider !== 'string') return provider.Other;
  if (provider === 'XAI') return 'xAI';
  if (provider === 'Zai') return 'Z.ai';
  return provider;
}

const NO_PROVIDERS: Record<string, QuotaProvider> = {};

// Owns both request identity and selection state, so a late answer cannot
// replace a later account, provider, or target choice.
export function useProfilePicker(
  profiles: LaunchProfile[],
  profileId: string,
  setProfileId: (id: string) => void,
  targetId: string,
  move?: { sessionId: string; catalogRevision: string; containerSettings: MoveContainerSettings },
  workspace?: { bundleId?: string; hasMounts?: boolean; repositories?: string; noGithubCredentials?: boolean },
) {
  const [providers, setProviders] = useState<Record<string, QuotaProvider>>({});
  const [lookupError, setLookupError] = useState<string | null>(null);
  const [loaded, setLoaded] = useState(false);
  const [providerRevision, setProviderRevision] = useState<string | undefined>();
  const catalogRevision = move?.catalogRevision;
  const moveSessionId = move?.sessionId;
  const [reload, setReload] = useState(0);
  const [retry, setRetry] = useState(0);
  const [autoProvider, setAutoProvider] = useState<QuotaProvider | null>(null);
  const [invalidated, setInvalidated] = useState<{ sessionId: string; choice: string } | null>(null);
  const bundleId = workspace?.bundleId;
  const hasMounts = workspace?.hasMounts;
  const noGithubCredentials = Boolean(!moveSessionId && workspace?.noGithubCredentials);
  const settingsKey = JSON.stringify(move?.containerSettings ?? [hasMounts, noGithubCredentials]);
  const repositories = workspace?.repositories;
  const [resolution, setResolution] = useState<{ id: string; target: string; bundleId?: string; settingsKey?: string; repositories?: string; revision?: string; sessionId?: string; confirmed: boolean } | null>(null);
  const resolutionRef = useRef(resolution);
  resolutionRef.current = resolution;
  const resolvedTarget = resolution?.confirmed && resolution.revision === catalogRevision && resolution.sessionId === moveSessionId &&
    resolution.bundleId === bundleId && resolution.settingsKey === settingsKey && resolution.repositories === repositories
    ? resolution.target : null;
  const [error, setError] = useState('');
  const [expanded, setExpanded] = useState<string[]>([]);
  const generation = useRef(0);
  const picked = useRef(false);

  useEffect(() => {
    const controller = new AbortController();
    getProfileProviders(controller.signal).then(result => {
      if (controller.signal.aborted) return;
      setProviders(result.providers);
      setProviderRevision(catalogRevision);
      setLookupError(null);
      setLoaded(true);
    }).catch(failure => {
      if (controller.signal.aborted) return;
      setProviders({});
      setProviderRevision(catalogRevision);
      setLookupError(describe(failure));
      setLoaded(true);
    });
    return () => controller.abort();
  }, [reload, catalogRevision]);

  const chooseProfile = (id: string) => {
    picked.current = true;
    generation.current += 1;
    setInvalidated(null);
    setAutoProvider(null);
    setProfileId(id);
  };
  const chooseProvider = (provider: QuotaProvider) => {
    picked.current = true;
    generation.current += 1;
    setResolution(null);
    setInvalidated(null);
    setAutoProvider(provider);
  };
  const retrySelection = () => {
    generation.current += 1;
    setInvalidated(null);
    setResolution(null);
    setRetry(value => value + 1);
  };
  const targetChanging = () => {
    generation.current += 1;
  };

  const providersCurrent = loaded && providerRevision === catalogRevision;
  const currentProviders = providersCurrent ? providers : NO_PROVIDERS;
  const groups = useMemo(() => {
    const result = new Map<string, { provider: QuotaProvider; profiles: LaunchProfile[] }>();
    for (const profile of profiles) {
      const provider = providerForProfile(currentProviders, profile.id);
      if (!provider) continue;
      const key = JSON.stringify(provider);
      const group = result.get(key) ?? { provider, profiles: [] };
      group.profiles.push(profile);
      result.set(key, group);
    }
    return [...result.entries()];
  }, [profiles, currentProviders]);
  const ungrouped = profiles.filter(profile => !providerForProfile(currentProviders, profile.id));
  const notice = providersCurrent ? lookupError ?? (ungrouped.length
    ? tf('No provider returned for %s.', ungrouped.map(profile => profile.id).join(', '))
    : null) : null;
  const selectedGroup = autoProvider && groups.find(([, group]) =>
    JSON.stringify(group.provider) === JSON.stringify(autoProvider),
  )?.[1];
  const providerAvailable = Boolean(selectedGroup);
  // A confirmation ends when anything it covered changes, even if the old value
  // returns: the selection effect then checks the account again.
  if (resolution?.confirmed && (!providerAvailable || resolvedTarget !== targetId)) {
    setResolution({ ...resolution, confirmed: false });
  }
  const accountAvailable = selectedGroup?.profiles.some(profile => profile.id === profileId) ?? false;
  const profileOffered = profiles.some(profile => profile.id === profileId);
  const choice = JSON.stringify(autoProvider ? ['provider', autoProvider] : ['profile', profileId]);
  const resolvedAccount = resolution?.sessionId === moveSessionId ? resolution?.id : undefined;
  const resolvedProvider = resolvedAccount ? providerForProfile(currentProviders, resolvedAccount) : undefined;
  const resolvedAccountMissing = Boolean(autoProvider && resolvedAccount && (
    !profiles.some(profile => profile.id === resolvedAccount) ||
    (providersCurrent && !lookupError && resolvedProvider &&
      JSON.stringify(resolvedProvider) !== JSON.stringify(autoProvider))
  ));
  const confirmedMissing = Boolean(moveSessionId && (autoProvider
    ? resolvedAccountMissing || (providersCurrent && !lookupError && ungrouped.length === 0 && !providerAvailable)
    : profileId && !profileOffered));
  const choiceInvalid = confirmedMissing || (invalidated !== null && invalidated.sessionId === moveSessionId && invalidated.choice === choice);
  const pending = autoProvider !== null && (!providerAvailable || resolvedTarget !== targetId || !accountAvailable);
  const actionReady = Boolean(profileId) && profileOffered && !pending && !choiceInvalid;

  useEffect(() => {
    if (confirmedMissing && moveSessionId) setInvalidated({ sessionId: moveSessionId, choice });
  }, [confirmedMissing, moveSessionId, choice]);


  useEffect(() => {
    if (!autoProvider || !providerAvailable || choiceInvalid) return;
    const controller = new AbortController();
    const request = ++generation.current;
    setError('');
    const previous = resolutionRef.current;
    const pinnedId = previous && previous.sessionId === moveSessionId &&
      previous.target === targetId && (!moveSessionId || previous.settingsKey === settingsKey) ? previous.id : null;
    selectProviderProfile({
      provider: autoProvider, profile_id: pinnedId, target_template_id: targetId || null,
      has_additional_mounts: hasMounts,
      ...(noGithubCredentials ? { no_github_credentials: true } : {}),
      ...(moveSessionId ? { move_session_id: moveSessionId, ...move?.containerSettings } : { bundle_id: bundleId }),
    }, controller.signal)
      .then(id => {
        if (!controller.signal.aborted && generation.current === request) {
          if (moveSessionId && pinnedId && id !== pinnedId) throw new Error(t('The selected account is no longer available.'));
          setProfileId(id);
          setResolution({ id, target: targetId, bundleId, settingsKey, repositories, revision: catalogRevision, sessionId: moveSessionId, confirmed: true });
        }
      })
      .catch(failure => {
        if (!controller.signal.aborted && generation.current === request) {
          if (pinnedId && moveSessionId) setInvalidated({ sessionId: moveSessionId, choice });
          setError(describe(failure));
        }
      });
    return () => controller.abort();
  }, [autoProvider, providerAvailable, choiceInvalid, targetId, bundleId, settingsKey, noGithubCredentials, repositories, retry, setProfileId, moveSessionId, catalogRevision, choice]);

  useEffect(() => {
    const provider = providerForProfile(currentProviders, profileId);
    if (autoProvider || !provider) return;
    const key = JSON.stringify(provider);
    setExpanded(current => current.includes(key) ? current : [...current, key]);
  }, [currentProviders, profileId, autoProvider]);

  const rejectSelection = (reason: string) => {
    if (!moveSessionId) return;
    generation.current += 1;
    setInvalidated({ sessionId: moveSessionId, choice });
    setError(reason);
    setReload(value => value + 1);
  };

  return {
    rejectSelection,
    providers: currentProviders, loaded: providersCurrent, picked, autoProvider, error, providerAvailable, accountAvailable, resolvedTarget,
    profileOffered, choiceInvalid, actionReady, lookupError, resolvedAccountMissing,
    expanded, setExpanded, groups, ungrouped, notice, chooseProfile, chooseProvider, retrySelection, targetChanging,
    pending,
    reload: () => setReload(value => value + 1),
  };
}

type Picker = ReturnType<typeof useProfilePicker>;

export function ProfilePicker({ picker, profileId, primary, onChange }: {
  picker: Picker;
  profileId: string;
  primary?: boolean;
  onChange?: () => void;
}) {
  const { autoProvider, pending, error, expanded, setExpanded, groups, ungrouped, notice, loaded } = picker;
  const retrySelection = () => {
    onChange?.();
    picker.retrySelection();
  };
  return (
    <div role="group" aria-label={t('Profile')} className="flex flex-col gap-2">
      {primary && (
        <button
          type="button"
          aria-pressed={!autoProvider && profileId === ''}
          onClick={() => {
            onChange?.();
            picker.chooseProfile('');
          }}
          className="rounded-lg border border-line p-2 text-left text-sm"
        >
          {t('Auto (Primary)')}
        </button>
      )}
      {groups.map(([key, group]) => {
        const label = providerLabel(group.provider);
        const selected = autoProvider !== null && JSON.stringify(autoProvider) === key;
        const isExpanded = expanded.includes(key);
        const selectionError = selected && (error || (picker.choiceInvalid
          ? [picker.resolvedAccountMissing ? t('The selected account is no longer available.') : '', t('Select this account again to continue.')].filter(Boolean).join(' ')
          : '') || (picker.resolvedTarget !== null && !picker.accountAvailable
          ? t('The selected account is no longer available.') : ''));
        return (
          <div key={key} className="rounded-lg border border-line">
            <div className="flex items-center">
              <button
                type="button"
                aria-pressed={selected}
                onClick={() => {
                  if (!selected) {
                    onChange?.();
                    picker.chooseProvider(group.provider);
                  } else if (selectionError || pending) {
                    retrySelection();
                  }
                }}
                className="min-w-0 flex-1 p-2 text-left text-sm"
              >
                {!selected || selectionError ? tf('Auto (%s)', label)
                  : pending ? tf('Auto (%s) · Resolving…', label)
                    : tf('Auto (%s) → %s', label, profileId)}
              </button>
              <button
                type="button"
                aria-label={isExpanded ? tf('Collapse %s accounts', label) : tf('Expand %s accounts', label)}
                aria-expanded={isExpanded}
                onClick={() => setExpanded(current => isExpanded
                  ? current.filter(value => value !== key) : [...current, key])}
                className="p-2 text-xs text-muted"
              >
                {tn(group.profiles.length, '%d account', '%d accounts', group.profiles.length)} {isExpanded ? '▴' : '▾'}
              </button>
            </div>
            {selectionError && (
              <div role="alert" className="flex items-center gap-2 px-2 pb-2 text-xs text-danger">
                {tf('Could not select an account: %s', selectionError)}
                <button type="button" onClick={retrySelection} className="underline">{t('Retry')}</button>
              </div>
            )}
            {isExpanded && group.profiles.map(profile => (
              <button
                key={profile.id}
                type="button"
                aria-pressed={!autoProvider && profileId === profile.id}
                onClick={() => {
                  onChange?.();
                  picker.chooseProfile(profile.id);
                }}
                className="block w-full border-t border-line px-4 py-2 text-left text-sm"
              >
                {profile.id} ({profile.harness})
              </button>
            ))}
          </div>
        );
      })}
      {loaded && autoProvider && !picker.providerAvailable && !picker.lookupError && ungrouped.length === 0 && (
        <div role="alert" className="text-xs text-danger">
          {t('The selected provider is no longer available.')}{' '}
          <button type="button" onClick={picker.reload} className="underline">{t('Retry')}</button>
        </div>
      )}
      {notice && (
        <div role="alert" className="text-xs text-danger">
          {tf('Could not load provider groups: %s', notice)}{' '}
          <button type="button" onClick={picker.reload} className="underline">{t('Retry')}</button>
        </div>
      )}
      {!loaded && <p role="status" className="text-xs text-muted">{t('Loading providers…')}</p>}
      {ungrouped.map(profile => (
        <button
          key={profile.id}
          type="button"
          aria-pressed={!autoProvider && profileId === profile.id}
          onClick={() => {
            onChange?.();
            picker.chooseProfile(profile.id);
          }}
          className="rounded-lg border border-line p-2 text-left text-sm"
        >
          {profile.id} ({profile.harness})
        </button>
      ))}
    </div>
  );
}
