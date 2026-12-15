import { useEffect, useState } from 'react';
import type { ManagedHarnessChoice } from '../../api/types';
import { t, tf } from '../../l10n';

/** Choose a managed agent, saving it (and its key when needed) before sign-in. */
export function ManagedSetupDialog({
  options,
  onClose,
  onSubmit,
}: {
  options: ManagedHarnessChoice[];
  onClose: () => void;
  onSubmit: (choice: ManagedHarnessChoice, key?: string) => Promise<string | null>;
}) {
  const [kind, setKind] = useState(options[0]?.kind ?? '');
  const [key, setKey] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!options.some(option => option.kind === kind)) setKind(options[0]?.kind ?? '');
  }, [kind, options]);

  const chosen = options.find(option => option.kind === kind) ?? null;
  const keyVariable = chosen?.key_variable ?? '';

  const submit = async () => {
    if (!chosen || busy) return;
    if (keyVariable && !key.trim()) {
      setError(tf('Enter %s to save it.', keyVariable));
      return;
    }
    setBusy(true);
    setError(null);
    const failure = await onSubmit(chosen, keyVariable ? key.trim() : undefined);
    if (failure) {
      setError(failure);
      setBusy(false);
    }
  };

  const buttonLabel = keyVariable ? t('Save key') : chosen?.login ? t('Set up and sign in') : t('Set up');

  return (
    <div className="fixed inset-0 z-[70] flex items-center justify-center bg-black/50 p-2 sm:p-6">
      <div
        role="dialog"
        aria-modal="true"
        aria-label={t('Set up a managed agent')}
        className="flex max-h-[85dvh] w-full max-w-lg flex-col overflow-hidden rounded-xl border border-line bg-surface shadow-2xl"
      >
        <header className="flex shrink-0 items-center gap-3 border-b border-line px-4 py-3">
          <h2 className="min-w-0 flex-1 truncate text-sm font-semibold">{t('Set up a managed agent')}</h2>
          <button
            type="button"
            onClick={onClose}
            disabled={busy}
            className="h-9 rounded-lg border border-line px-3 text-xs font-medium text-fg hover:bg-raised disabled:opacity-50"
          >
            {t('Cancel')}
          </button>
        </header>
        <div className="min-h-0 flex-1 overflow-y-auto px-4 py-3">
          <p className="text-xs text-muted">
            {t('Choose an agent. Mjolnir prepares its exact pinned version and opens its sign-in flow.')}
          </p>
          <div role="radiogroup" aria-label={t('Agent')} className="mt-3 flex flex-col gap-2">
            {options.map(option => {
              const selected = option.kind === kind;
              return (
                <button
                  key={option.kind}
                  type="button"
                  role="radio"
                  aria-checked={selected}
                  disabled={busy}
                  onClick={() => {
                    setKind(option.kind);
                    setKey('');
                    setError(null);
                  }}
                  className={`rounded-lg border p-3 text-left disabled:opacity-60 ${
                    selected ? 'border-accent bg-raised' : 'border-line bg-surface hover:bg-raised/60'
                  }`}
                >
                  <span className="block text-sm font-medium text-fg">{option.name}</span>
                  <span className="mt-0.5 block text-xs text-muted">{option.description}</span>
                </button>
              );
            })}
          </div>
          {keyVariable && (
            <label className="mt-3 flex flex-col gap-1.5 text-xs text-muted">
              <span>{tf('Enter %s. Mjolnir saves it in secrets.toml beside your configuration, so it does not need to be exported.', keyVariable)}</span>
              <input
                type="password"
                autoComplete="new-password"
                value={key}
                disabled={busy}
                aria-label={keyVariable}
                placeholder={keyVariable}
                onChange={event => setKey(event.target.value)}
                onKeyDown={event => {
                  if (event.key === 'Enter') {
                    event.preventDefault();
                    void submit();
                  }
                }}
                className="h-10 w-full min-w-0 rounded-lg border border-line bg-bg px-2.5 font-mono text-sm text-fg disabled:opacity-60"
              />
            </label>
          )}
          {error && <p role="alert" className="mt-3 break-words text-xs text-danger">{error}</p>}
          <p className="mt-3 text-xs text-muted">
            {t('Where it runs is chosen when you create a session. Use a local Podman, Docker, or Apple container when you want the agent isolated from your normal host account.')}
          </p>
        </div>
        <footer className="flex shrink-0 justify-end gap-2 border-t border-line px-4 py-3">
          <button
            type="button"
            disabled={!chosen || busy}
            onClick={() => void submit()}
            className="h-10 rounded-lg bg-accent px-3 text-sm font-semibold text-accent-fg disabled:opacity-50"
          >
            {busy ? t('Saving…') : buttonLabel}
          </button>
        </footer>
      </div>
    </div>
  );
}
