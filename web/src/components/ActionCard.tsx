import { useId, useState, type ComponentProps, type MouseEvent, type ReactNode } from 'react';
import { t, tc } from '../l10n';
import { InlineMarkdown, MarkdownContent } from './MarkdownContent';

export const CARD_BUTTON_CLASS = 'min-h-10 rounded-lg border border-line px-3 text-sm font-medium disabled:opacity-50';
export const CARD_PRIMARY_BUTTON_CLASS = 'min-h-10 rounded-lg bg-accent px-4 text-sm font-semibold text-accent-fg disabled:opacity-50';

/**
 * A button that abandons its card (Cancel, Decline, Dismiss): red when it
 * discards the question for good, and kept away from the primary button by the
 * caller. When `guard` says the person has typed text the abandon would throw
 * away, the first click asks in place; the safe choice comes first and takes
 * the focus. The question replaces the button, so a double click lands on its
 * text, not on the answer.
 */
export function ActionCardAbandonButton({ label, discardLabel, guard, danger = true, tall, disabled, title, onAbandon }: {
  label: string; discardLabel: string; guard: boolean; danger?: boolean; tall?: boolean; disabled?: boolean; title?: string; onAbandon: () => void;
}) {
  const [asking, setAsking] = useState(false);
  const base = `${tall ? 'min-h-11' : 'min-h-10'} rounded-lg px-3 text-sm disabled:opacity-50`;
  if (asking && guard && !disabled) {
    return <span role="alert" className="flex flex-wrap items-center gap-2" onKeyDown={event => { if (event.key === 'Escape') { event.stopPropagation(); setAsking(false); } }}>
      <span className="text-sm text-danger">{t('Your typed answer will be lost.')}</span>
      <button type="button" autoFocus className={`${base} border border-line font-medium`} onClick={() => setAsking(false)}>{t('Keep editing')}</button>
      <button type="button" className={`${base} bg-danger font-semibold text-accent-fg`} onClick={() => { setAsking(false); onAbandon(); }}>{discardLabel}</button>
    </span>;
  }
  return <button type="button" disabled={disabled} title={title} className={`${base} border font-medium ${danger ? 'border-danger/50 text-danger' : 'border-line'}`} onClick={() => { if (guard) setAsking(true); else onAbandon(); }}>{label}</button>;
}

export function ActionCardShell({ active, bounded, className = '', children, ...props }: ComponentProps<'article'> & { active?: boolean; bounded?: boolean }) {
  return <article tabIndex={0} {...props} className={`min-w-0 rounded-2xl border bg-surface p-4 ${active ? 'border-accent/60 ring-1 ring-accent/40' : 'border-line'} ${bounded ? 'max-h-[70dvh] min-h-0 overflow-y-auto overscroll-contain [overflow-anchor:none]' : ''} ${className}`}>{children}</article>;
}

export function ActionCardBadge({ tone, children }: { tone: 'accent' | 'warn' | 'muted'; children: ReactNode }) {
  return <span className={`rounded-full border px-2 py-1 font-semibold ${tone === 'warn' ? 'border-warn/50 bg-warn/10 text-warn' : tone === 'accent' ? 'border-accent/50 text-accent' : 'border-line text-muted'}`}>{children}</span>;
}

export function ActionCardOption({ index, label, recommended, description, markdownDescription, preview, selected, multiple, disabled, radioName, autoFocus, showShortcut = true, onSelect }: {
  index: number; label: string; recommended?: boolean; description?: string; markdownDescription?: boolean; preview?: string; selected: boolean; multiple?: boolean; disabled?: boolean; radioName?: string; autoFocus?: boolean; showShortcut?: boolean; onSelect: () => void;
}) {
  const [expanded, setExpanded] = useState(false);
  const descId = useId();
  const long = !!preview && (preview.length > 480 || preview.split('\n').length > 6);
  const header = <>
    {multiple && <span aria-hidden>{selected ? '☑ ' : '☐ '}</span>}
    <span className="font-semibold">{index + 1}. {markdownDescription ? <InlineMarkdown text={label} /> : label}</span>{' '}
    {recommended && <span className="text-xs text-accent">{tc('decision option', 'Recommended')}</span>}
    {showShortcut && index < 9 && <span className="float-right text-xs text-muted">⌘{index + 1} / Ctrl+{index + 1}</span> /* l10n-ignore: key names */}
  </>;
  const pick = (event: MouseEvent<HTMLDivElement>) => {
    if (disabled || (event.target as HTMLElement).closest('a,button,pre,code,label,input')) return;
    // The click that ends a drag highlighting text in this option is not a pick.
    const selection = window.getSelection();
    const option = event.currentTarget;
    if (selection && !selection.isCollapsed && (option.contains(selection.anchorNode) || option.contains(selection.focusNode))) return;
    onSelect();
  };
  return <div onClick={pick} className={`rounded-lg border focus-within:ring-2 focus-within:ring-accent ${selected ? 'border-accent bg-accent/10' : 'border-line'}`}>
    {!multiple && radioName ? <label className={`block w-full cursor-pointer p-3 text-left [overflow-wrap:anywhere] ${disabled ? 'opacity-50' : ''}`}>
      <input type="radio" autoFocus={autoFocus} name={radioName} checked={selected} onChange={onSelect} disabled={disabled} aria-describedby={description ? descId : undefined} className="sr-only" />
      {header}
    </label> : <button type="button" autoFocus={autoFocus} role={multiple ? 'checkbox' : undefined} aria-checked={multiple ? selected : undefined} aria-pressed={multiple ? undefined : selected} aria-describedby={description ? descId : undefined} disabled={disabled} onClick={onSelect} className="block w-full p-3 text-left [overflow-wrap:anywhere] disabled:opacity-50">{header}</button>}
    {description && <div id={descId} className="px-3 pb-3">{markdownDescription ? <MarkdownContent text={description} compact className="mt-1 text-sm text-muted [&_p]:text-muted [&_li]:text-muted" /> : <span className="block text-sm text-muted">{description}</span>}</div>}
    {preview && <div className="px-3 pb-3"><div className={long && !expanded ? 'max-h-[7.5rem] overflow-hidden' : ''}><pre className="overflow-x-auto rounded-md border border-line bg-bg p-2 text-xs"><code>{preview}</code></pre></div>{long && <button type="button" aria-expanded={expanded} onClick={() => setExpanded(!expanded)} className="mt-1 text-xs text-accent">{expanded ? t('Collapse preview') : t('Expand preview')}</button>}</div>}
  </div>;
}
