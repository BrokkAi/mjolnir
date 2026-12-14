import { useEffect, useMemo, useRef, useState } from 'react';
import { getProfileProviders, selectProviderProfile } from '../../api/client';
import type { LaunchProfile, QuotaProvider } from '../../api/types';
import { t, tf, tn } from '../../l10n';

function describe(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function providerLabel(provider: QuotaProvider): string {
  if (typeof provider !== 'string') return provider.Other;
  if (provider === 'XAI') return 'xAI';
  if (provider === 'Zai') return 'Z.ai';
  return provider;
}

// Owns both request identity and selection state, so a late answer cannot
// replace a later account, provider, or target choice.
export function useProfilePicker(
  profiles: LaunchProfile[],
  profileId: string,
  setProfileId: (id: string) => void,
  targetId: string,
) {
  const [providers, setProviders] = useState<Record<string, QuotaProvider>>({});
  const [lookupError, setLookupError] = useState<string | null>(null);
  const [loaded, setLoaded] = useState(false);
  const [reload, setReload] = useState(0);
  const [retry, setRetry] = useState(0);
  const [autoProvider, setAutoProvider] = useState<QuotaProvider | null>(null);
  const [resolvedTarget, setResolvedTarget] = useState<string | null>(null);
  const [error, setError] = useState('');
  const [expanded, setExpanded] = useState<string[]>([]);
  const generation = useRef(0);
  const picked = useRef(false);

  useEffect(() => {
    const controller = new AbortController();
    getProfileProviders(controller.signal).then(result => {
      if (controller.signal.aborted) return;
      setProviders(result.providers);
      setLookupError(null);
      setLoaded(true);
    }).catch(failure => {
      if (controller.signal.aborted) return;
      setProviders({});
      setLookupError(describe(failure));
      setLoaded(true);
    });
    return () => controller.abort();
  }, [reload]);

  const chooseProfile = (id: string) => {
    picked.current = true;
    generation.current += 1;
    setAutoProvider(null);
    setProfileId(id);
  };
  const chooseProvider = (provider: QuotaProvider) => {
    picked.current = true;
    generation.current += 1;
    setResolvedTarget(null);
    setAutoProvider(provider);
  };
  const retrySelection = () => {
    generation.current += 1;
    setResolvedTarget(null);
    setRetry(value => value + 1);
  };
  const targetChanging = () => {
    generation.current += 1;
    setResolvedTarget(null);
  };

  const groups = useMemo(() => {
    const result = new Map<string, { provider: QuotaProvider; profiles: LaunchProfile[] }>();
    for (const profile of profiles) {
      const provider = providers[profile.id];
      if (!provider) continue;
      const key = JSON.stringify(provider);
      const group = result.get(key) ?? { provider, profiles: [] };
      group.profiles.push(profile);
      result.set(key, group);
    }
    return [...result.entries()];
  }, [profiles, providers]);
  const ungrouped = profiles.filter(profile => !providers[profile.id]);
  const notice = lookupError ?? (loaded && ungrouped.length
    ? tf('No provider returned for %s.', ungrouped.map(profile => profile.id).join(', '))
    : null);
  const selectedGroup = autoProvider && groups.find(([, group]) =>
    JSON.stringify(group.provider) === JSON.stringify(autoProvider),
  )?.[1];
  const providerAvailable = Boolean(selectedGroup);
  const accountAvailable = selectedGroup?.profiles.some(profile => profile.id === profileId) ?? false;

  useEffect(() => {
    if (!autoProvider || !providerAvailable) return;
    const controller = new AbortController();
    const request = ++generation.current;
    setResolvedTarget(null);
    setError('');
    selectProviderProfile({ provider: autoProvider, profile_id: null, target_template_id: targetId || null }, controller.signal)
      .then(id => {
        if (!controller.signal.aborted && generation.current === request) {
          setProfileId(id);
          setResolvedTarget(targetId);
        }
      })
      .catch(failure => {
        if (!controller.signal.aborted && generation.current === request) setError(describe(failure));
      });
    return () => controller.abort();
  }, [autoProvider, providerAvailable, targetId, retry, setProfileId]);

  useEffect(() => {
    if (autoProvider || !providers[profileId]) return;
    const key = JSON.stringify(providers[profileId]);
    setExpanded(current => current.includes(key) ? current : [...current, key]);
  }, [providers, profileId, autoProvider]);

  return {
    providers, loaded, picked, autoProvider, error, providerAvailable, accountAvailable, resolvedTarget,
    expanded, setExpanded, groups, ungrouped, notice, chooseProfile, chooseProvider, retrySelection, targetChanging,
    pending: autoProvider !== null && (!providerAvailable || resolvedTarget !== targetId || !accountAvailable),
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
        const selectionError = selected && (error || (picker.resolvedTarget !== null && !picker.accountAvailable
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
      {autoProvider && !picker.providerAvailable && (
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
