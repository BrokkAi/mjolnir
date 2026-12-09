import type { ReactNode } from 'react';
import { Box, Cloud, Laptop, Server } from 'lucide-react';
import { hosts, type Attention, type Session, type TargetKind } from '../mock/fixtures';

export const ATTENTION_LABEL: Record<Attention, string> = {
  needs_input: 'Needs your answer',
  failed: 'Failed',
  important: 'Important',
  unread: 'Unread',
  working: 'Working',
  unreachable: 'Unreachable',
  idle: 'Idle',
};

/** One glyph per attention state. Shape carries the meaning as well as colour. */
export function AttentionGlyph({ attention }: { attention: Attention }) {
  const base = 'inline-flex h-4 w-4 shrink-0 items-center justify-center rounded-full text-[10px] font-bold leading-none';
  switch (attention) {
    case 'needs_input':
      return <span title={ATTENTION_LABEL[attention]} className={`${base} bg-warn text-accent-fg`}>?</span>;
    case 'failed':
      return <span title={ATTENTION_LABEL[attention]} className={`${base} bg-danger text-accent-fg`}>×</span>;
    case 'important':
      return <span title={ATTENTION_LABEL[attention]} className={`${base} bg-accent text-accent-fg`}>!</span>;
    case 'unread':
      return <span title={ATTENTION_LABEL[attention]} className={base}><span className="h-2 w-2 rounded-full bg-accent" /></span>;
    case 'working':
      return <span title={ATTENTION_LABEL[attention]} className={base}><span className="h-2 w-2 animate-pulse rounded-full bg-ok" /></span>;
    case 'unreachable':
      return <span title={ATTENTION_LABEL[attention]} className={`${base} border border-dashed border-muted text-muted`}>–</span>;
    default:
      return <span title={ATTENTION_LABEL[attention]} className={base}><span className="h-2 w-2 rounded-full border border-muted" /></span>;
  }
}

export function TargetIcon({ target, size = 12 }: { target: TargetKind; size?: number }) {
  if (target === 'local') return <Laptop size={size} />;
  if (target === 'container') return <Box size={size} />;
  if (target === 'ec2') return <Cloud size={size} />;
  return <Server size={size} />;
}

export function hostName(session: Session): string {
  return hosts.find(host => host.id === session.hostId)?.name ?? session.hostId;
}

export function Chip({ children, title, tone }: { children: ReactNode; title?: string; tone?: 'warn' | 'danger' | 'ok' | 'accent' }) {
  const color = tone === 'warn' ? 'text-warn' : tone === 'danger' ? 'text-danger' : tone === 'ok' ? 'text-ok' : tone === 'accent' ? 'text-accent' : 'text-muted';
  return (
    <span title={title} className={`inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded border border-line bg-bg px-1.5 py-0.5 text-[11px] ${color}`}>
      {children}
    </span>
  );
}

export function IconButton({ children, title, active, onClick }: { children: ReactNode; title: string; active?: boolean; onClick?: () => void }) {
  return (
    <button
      type="button"
      title={title}
      aria-label={title}
      aria-pressed={active}
      onClick={onClick}
      className={`inline-flex h-7 w-7 items-center justify-center rounded hover:bg-raised ${active ? 'bg-raised text-fg' : 'text-muted'}`}
    >
      {children}
    </button>
  );
}

export function Button({ children, onClick, primary, title }: { children: ReactNode; onClick?: () => void; primary?: boolean; title?: string }) {
  return (
    <button
      type="button"
      title={title}
      onClick={onClick}
      className={`inline-flex h-7 shrink-0 items-center gap-1.5 whitespace-nowrap rounded border px-2.5 text-[12px] font-medium ${
        primary ? 'border-accent bg-accent text-accent-fg hover:opacity-90' : 'border-line bg-surface text-fg hover:bg-raised'
      }`}
    >
      {children}
    </button>
  );
}

/** Paragraphs, "- " lists and `code` spans: enough for fixture text. */
export function Prose({ text }: { text: string }) {
  const inline = (line: string) =>
    line.split(/(`[^`]+`)/).map((part, index) =>
      part.startsWith('`') ? (
        <code key={index} className="rounded bg-raised px-1 py-0.5 font-mono text-[12px]">{part.slice(1, -1)}</code>
      ) : (
        part
      ),
    );
  return (
    <div className="space-y-2 leading-relaxed">
      {text.split('\n\n').map((block, index) => {
        const lines = block.split('\n');
        const items = lines.filter(line => /^(- |\d+\. )/.test(line));
        const lead = lines.filter(line => !/^(- |\d+\. )/.test(line));
        return (
          <div key={index}>
            {lead.length > 0 && <p>{inline(lead.join(' '))}</p>}
            {items.length > 0 && (
              <ul className="mt-1 list-disc space-y-0.5 pl-5">
                {items.map((item, i) => <li key={i}>{inline(item.replace(/^(- |\d+\. )/, ''))}</li>)}
              </ul>
            )}
          </div>
        );
      })}
    </div>
  );
}
