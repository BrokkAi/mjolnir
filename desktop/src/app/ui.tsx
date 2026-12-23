import { Fragment, type ReactNode } from 'react';
import { Box, Cloud, Laptop, Server } from 'lucide-react';
import type { SessionAttention } from '@/api/types';
import { ATTENTION_LABEL } from './model';
import { SPLIT_MIN, SPLIT_MAX, splitPosition } from './store';

export function DragStrip() {
  return <div className="drag-region absolute inset-x-0 top-0 z-10 h-10" aria-hidden />;
}

/**
 * A translated sentence with elements in the places of its `%s` (or, when a
 * translation reorders them, `%[n]s`) directives: what `tf` does for text,
 * for a sentence that holds a styled word such as a command.
 */
export function withElements(sentence: string, ...elements: ReactNode[]): ReactNode {
  const parts: ReactNode[] = [];
  let next = 0;
  let from = 0;
  for (const match of sentence.matchAll(/%(?:\[(\d+)\])?s/g)) {
    const position = match[1] ? Number(match[1]) - 1 : next;
    next = position + 1;
    parts.push(sentence.slice(from, match.index), <Fragment key={parts.length}>{elements[position]}</Fragment>);
    from = match.index + match[0].length;
  }
  parts.push(sentence.slice(from));
  return <>{parts}</>;
}

/** One glyph per attention state. Shape carries the meaning as well as colour. */
export function AttentionGlyph({ attention, label }: { attention: SessionAttention; label?: string }) {
  const base = 'inline-flex size-4 shrink-0 items-center justify-center rounded-full text-[10px] font-bold leading-none';
  const title = label ?? ATTENTION_LABEL[attention]();
  switch (attention) {
    case 'needs_input':
      return <span title={title} className={`${base} bg-warn text-accent-fg`}>?</span>;
    case 'failed':
      return <span title={title} className={`${base} bg-danger text-accent-fg`}>×</span>;
    case 'important':
      return <span title={title} className={`${base} bg-accent text-accent-fg`}>!</span>;
    case 'unread':
      return <span title={title} className={base}><span className="size-2 rounded-full bg-accent" /></span>;
    case 'working':
      return <span title={title} className={base}><span className="size-2 animate-pulse rounded-full bg-ok" /></span>;
    case 'unreachable':
      return <span title={title} className={`${base} border border-dashed border-muted text-muted`}>–</span>;
    default:
      return <span title={title} className={base}><span className="size-2 rounded-full border border-muted" /></span>;
  }
}

export function TargetIcon({ kind, size = 12 }: { kind: string; size?: number }) {
  if (kind === 'bare' || kind === 'local' || kind === 'localhost') return <Laptop size={size} className="shrink-0" aria-hidden />;
  if (kind.includes('ec2') || kind.includes('cloud')) return <Cloud size={size} className="shrink-0" aria-hidden />;
  if (kind.includes('ssh') || kind.includes('remote')) return <Server size={size} className="shrink-0" aria-hidden />;
  return <Box size={size} className="shrink-0" aria-hidden />;
}

export function Chip({ children, title, tone }: { children: ReactNode; title?: string; tone?: 'warn' | 'danger' | 'ok' | 'accent' }) {
  const color = tone === 'warn' ? 'text-warn' : tone === 'danger' ? 'text-danger' : tone === 'ok' ? 'text-ok' : tone === 'accent' ? 'text-accent' : 'text-muted';
  return (
    <span title={title} className={`inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded border border-line bg-bg px-1.5 py-0.5 text-[11px] ${color}`}>
      {children}
    </span>
  );
}

export function IconButton({ children, title, active, onClick, disabled }: { children: ReactNode; title: string; active?: boolean; onClick?: () => void; disabled?: boolean }) {
  return (
    <button
      type="button"
      title={title}
      aria-label={title}
      aria-pressed={active}
      disabled={disabled}
      onClick={onClick}
      className={`inline-flex size-7 shrink-0 items-center justify-center rounded hover:bg-raised disabled:opacity-40 ${active ? 'bg-raised text-fg' : 'text-muted'}`}
    >
      {children}
    </button>
  );
}

export function Button({ children, onClick, primary, title, disabled }: { children: ReactNode; onClick?: () => void; primary?: boolean; title?: string; disabled?: boolean }) {
  return (
    <button
      type="button"
      title={title}
      disabled={disabled}
      onClick={onClick}
      className={`inline-flex h-7 shrink-0 items-center gap-1.5 whitespace-nowrap rounded border px-2.5 text-[12px] font-medium disabled:opacity-50 ${
        primary ? 'border-accent bg-accent text-accent-fg hover:opacity-90' : 'border-line bg-surface text-fg hover:bg-raised'
      }`}
    >
      {children}
    </button>
  );
}

type DividerProps = { onDrag: (clientX: number) => void } | {
  label: string;
  percent: number;
  onResize: (percent: number) => void;
  onCommit: (percent: number) => void;
};

/** A one-pixel divider with a wider grab area and pointer capture across frames. */
export function Divider(props: DividerProps) {
  const split = 'percent' in props ? props : null;
  return (
    <div
      role="separator"
      aria-orientation="vertical"
      aria-label={split?.label}
      tabIndex={split ? 0 : undefined}
      aria-valuemin={split ? SPLIT_MIN : undefined}
      aria-valuemax={split ? SPLIT_MAX : undefined}
      aria-valuenow={split?.percent}
      onKeyDown={event => {
        if (!split) return;
        let value: number;
        switch (event.key) {
          case 'ArrowLeft': value = split.percent - 5; break;
          case 'ArrowRight': value = split.percent + 5; break;
          case 'Home': value = SPLIT_MIN; break;
          case 'End': value = SPLIT_MAX; break;
          case 'Enter': value = 50; break;
          default: return;
        }
        event.preventDefault();
        split.onCommit(splitPosition(value));
      }}
      onDoubleClick={() => split?.onCommit(50)}
      onPointerDown={event => {
        if (event.button !== 0 || !event.isPrimary) return;
        event.preventDefault();
        event.currentTarget.setPointerCapture(event.pointerId);
      }}
      onPointerMove={event => {
        const bar = event.currentTarget;
        if (!bar.hasPointerCapture(event.pointerId)) return;
        if ('onDrag' in props) props.onDrag(event.clientX);
        else {
          const { left, width } = bar.parentElement!.getBoundingClientRect();
          if (width) props.onResize(splitPosition((event.clientX - left) / width * 100));
        }
      }}
      onLostPointerCapture={() => split?.onCommit(split.percent)}
      className="group relative w-px shrink-0 touch-none cursor-col-resize bg-line"
    >
      <span className="absolute inset-y-0 -left-1 z-20 w-2 group-hover:bg-accent/60 group-focus-visible:bg-accent" />
    </div>
  );
}
