import type { SubagentChoice, SubagentPolicy } from '../api/types';
import { t } from '../l10n';

export interface Delegation {
  workers: boolean;
  orchestrators: boolean;
  oracle: boolean;
  straightforward?: SubagentChoice;
  subtle?: SubagentChoice;
}

// Older Mjolnir policies grant workers and any configured oracle.
export function delegation(policy: SubagentPolicy): Delegation {
  const managed = policy.mode === 'mjolnir' ? policy : undefined;
  return {
    workers: !!managed && !managed.no_workers,
    orchestrators: !!managed?.orchestrators,
    oracle: !!managed && !managed.no_oracle,
    straightforward: managed?.straightforward,
    subtle: managed?.subtle,
  };
}

export function delegationPolicy(draft: Delegation): SubagentPolicy {
  if (!draft.workers && !draft.oracle) return { mode: 'none' };
  return {
    mode: 'mjolnir',
    straightforward: draft.straightforward,
    subtle: draft.subtle,
    orchestrators: draft.orchestrators || undefined,
    no_workers: !draft.workers || undefined,
    no_oracle: !draft.oracle || undefined,
  };
}

export function DelegationCheckboxes({ value, onChange, workers, orchestrators, oracle, locked = false }: {
  value: Delegation;
  locked?: boolean;
  onChange: (next: Delegation) => void;
  workers: boolean;
  orchestrators: boolean;
  oracle: boolean;
}) {
  const checkbox = (key: 'workers' | 'orchestrators' | 'oracle', label: string, available: boolean) => (
    <label className="flex min-h-9 items-center gap-2 text-sm text-fg has-[:disabled]:text-muted">
      <input
        type="checkbox"
        checked={value[key] && (!locked || available)}
        disabled={!available && !value[key]}
        onChange={event => {
          const next = { ...value, [key]: event.target.checked };
          if (key === 'orchestrators' && next.orchestrators) next.workers = true;
          if (!next.workers) next.orchestrators = false;
          onChange(next);
        }}
      />
      {label}
    </label>
  );
  return (
    <fieldset disabled={locked} className="flex flex-wrap gap-x-5">
      <legend className="text-xs font-semibold uppercase tracking-wide text-muted">{t('Delegation')}</legend>
      {checkbox('workers', t('Workers'), workers)}
      {checkbox('orchestrators', t('Orchestrators'), workers && orchestrators)}
      {checkbox('oracle', t('Oracle'), oracle)}
    </fieldset>
  );
}
