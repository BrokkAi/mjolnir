import { Plus, Trash2 } from 'lucide-react';
import type { AdditionalMount, MountAccess } from '../../api/types';
import { t, tf } from '../../l10n';
import { visiblePath } from '../../visibleText';

const ACCESS_OPTIONS: { value: MountAccess; label: () => string }[] = [
  { value: 'ro', label: () => t('Read-only') },
  { value: 'cow', label: () => t('Copy-on-write') },
  { value: 'rw', label: () => t('Read-write') },
];

export interface MountsEditorProps {
  onRemove?: (index: number) => void;
  addable?: boolean;
  mounts: AdditionalMount[];
  onChange: (mounts: AdditionalMount[]) => void;
}

/** One row per attached host directory; the wire form is built by the view. */
export function MountsEditor({ mounts, onChange, onRemove, addable = true }: MountsEditorProps) {
  const update = (index: number, patch: Partial<AdditionalMount>) =>
    onChange(mounts.map((mount, at) => (at === index ? { ...mount, ...patch } : mount)));

  return (
    <div className="flex flex-col gap-2">
      {mounts.map((mount, index) => (
        <div
          key={index}
          className="grid grid-cols-1 gap-2 rounded-lg border border-line bg-raised p-2.5 sm:grid-cols-[1fr_1fr_auto_auto]"
        >
          {addable ? (
            <>
              <label className="flex min-w-0 flex-col gap-1 text-xs text-muted">
                <span>{t('Host directory')}</span>
                <input
                  aria-label={tf('Mount source %d', index + 1)}
                  value={mount.source}
                  onChange={event => update(index, { source: event.target.value })}
                  placeholder="/host/path" // l10n-ignore: an example path, not words
                  spellCheck={false}
                  className="min-w-0 rounded-md border border-line bg-bg px-2 py-1.5 text-sm text-fg placeholder:text-muted/70"
                />
              </label>
              <label className="flex min-w-0 flex-col gap-1 text-xs text-muted">
                <span>{t('Destination')}</span>
                <input
                  aria-label={tf('Mount destination %d', index + 1)}
                  value={mount.destination}
                  onChange={event => update(index, { destination: event.target.value })}
                  placeholder="/workspace/path" // l10n-ignore: an example path, not words
                  spellCheck={false}
                  className="min-w-0 rounded-md border border-line bg-bg px-2 py-1.5 text-sm text-fg placeholder:text-muted/70"
                />
              </label>
              <label className="flex flex-col gap-1 text-xs text-muted">
                <span>{t('Access')}</span>
                <select
                  aria-label={tf('Mount access %d', index + 1)}
                  value={mount.access}
                  onChange={event => update(index, { access: event.target.value as MountAccess })}
                  className="rounded-md border border-line bg-bg px-2 py-1.5 text-sm text-fg"
                >
                  {ACCESS_OPTIONS.map(option => (
                    <option key={option.value} value={option.value}>
                      {option.label()}
                    </option>
                  ))}
                </select>
              </label>
            </>
          ) : (
            <span className="whitespace-pre-wrap break-words text-sm sm:col-span-3">
              {visiblePath(mount.source)} → {visiblePath(mount.destination)} ({ACCESS_OPTIONS.find(option => option.value === mount.access)?.label()})
            </span>
          )}
          <button
            type="button"
            aria-label={tf('Remove mount %d', index + 1)}
            onClick={() => onRemove ? onRemove(index) : onChange(mounts.filter((_mount, at) => at !== index))}
            className="inline-flex min-h-9 items-center justify-center self-end rounded-md border border-line px-2 text-muted hover:bg-surface hover:text-danger"
          >
            <Trash2 className="size-4" aria-hidden />
          </button>
        </div>
      ))}
      {addable && (
        <button
          type="button"
          onClick={() => onChange([...mounts, { source: '', destination: '', access: 'ro' }])}
          className="inline-flex min-h-9 items-center gap-1.5 self-start rounded-md border border-line px-2.5 text-sm text-fg hover:bg-raised"
        >
          <Plus className="size-4" aria-hidden />
          {t('Add mount')}
        </button>
      )}
      {mounts.some(mount => !mount.source.trim() || !mount.destination.trim()) && (
        <p className="text-xs text-warn">{t('Every attached directory needs a host path and a destination.')}</p>
      )}
    </div>
  );
}

export function DirectoriesLeftOut({ sources }: { sources: string[] }) {
  const shown = sources.filter(source => source.trim()).map(visiblePath);
  if (!shown.length) return null;
  return (
    <p role="status" className="whitespace-pre-wrap break-words rounded-lg border border-warn/30 bg-warn/10 p-3 text-sm text-warn">
      {tf('This target cannot attach directories. The session starts without these: %s', shown.join(', '))}
    </p>
  );
}

// Keep each original alongside its container edits so Nitro can only remove saved rows.
export type MountDraft = { mount: AdditionalMount; saved?: AdditionalMount };

export function mountDrafts(saved: AdditionalMount[]): MountDraft[] {
  return saved.map(mount => ({ mount, saved: mount }));
}

export function activeMounts(drafts: MountDraft[], removeOnly: boolean) {
  return removeOnly ? drafts.flatMap(d => d.saved ? [d.saved] : []) : drafts.map(d => d.mount);
}

export function omittedSources(saved: { source: string }[], drafts: MountDraft[]) {
  const extras = drafts.filter(d => d.mount.source !== d.saved?.source).map(d => d.mount.source);
  return [...new Set([...saved.map(m => m.source), ...extras].filter(source => source.trim()))];
}

export function MountDraftEditor({ drafts, mounts, removeOnly, onChange }: {
  drafts: MountDraft[];
  mounts: AdditionalMount[];
  removeOnly: boolean;
  onChange: (next: MountDraft[]) => void;
}) {
  return (
    <MountsEditor
      addable={!removeOnly}
      mounts={mounts}
      onChange={next => onChange(next.map((mount, i) => ({ ...drafts[i], mount })))}
      onRemove={index => {
        const removed = removeOnly ? drafts.filter(d => d.saved)[index] : drafts[index];
        onChange(drafts.filter(d => d !== removed));
      }}
    />
  );
}
