import { useEffect, useMemo, useRef, useState } from 'react';
import type { HighlightedFile, Token } from './diffHighlight';
import './diffHighlight.css';
import { ChevronDown, ChevronRight } from 'lucide-react';
import { t } from '@/l10n';
import { parseUnifiedDiff, type DiffFile } from './diff';

/** What a changed file's tag says, in the language shown when it is drawn. */
const STATUS_LABEL: Record<DiffFile['status'], (() => string) | null> = {
  modified: null,
  added: () => t('new'),
  deleted: () => t('deleted'),
  renamed: () => t('renamed'),
  binary: () => t('binary'),
};

let nextRequest = 0;

function HighlightedLine({ tokens, fallback }: { tokens: Token[] | undefined; fallback: string }) {
  if (!tokens?.length) return fallback || ' ';
  return tokens.map((token, i) => <span key={i} className={token.classes.join(' ')}>{token.text}</span>);
}

function FileBlock({ file, worker }: { file: DiffFile; worker: Worker | null }) {
  const section = useRef<HTMLElement>(null);
  const [highlighted, setHighlighted] = useState<{ file: DiffFile; lines: HighlightedFile | null } | null>(null);
  const [open, setOpen] = useState(true);
  const label = STATUS_LABEL[file.status]?.() ?? null;
  useEffect(() => {
    setHighlighted(null);
    if (!worker || !open || !section.current || file.status === 'binary') return;
    const id = ++nextRequest;
    const receive = (event: MessageEvent<{ id: number; lines: HighlightedFile | null }>) => {
      if (event.data.id === id) setHighlighted({ file, lines: event.data.lines });
    };
    worker.addEventListener('message', receive);
    const observer = new IntersectionObserver(entries => {
      if (entries.some(entry => entry.isIntersecting)) {
        observer.disconnect();
        worker.postMessage({ id, file });
      }
    });
    observer.observe(section.current);
    return () => { observer.disconnect(); worker.removeEventListener('message', receive); };
  }, [file, open, worker]);
  return (
    <section ref={section} className="border-b border-line" aria-label={file.path}>
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen(!open)}
        className="sticky top-0 z-10 flex w-full items-center gap-1.5 border-b border-line bg-surface px-2 py-1.5 text-left hover:bg-raised"
      >
        {open ? <ChevronDown size={12} aria-hidden /> : <ChevronRight size={12} aria-hidden />}
        <span className="min-w-0 truncate font-mono text-[12px]" title={file.path}>
          {file.oldPath && <span className="text-muted">{file.oldPath} → </span>}
          {file.path}
        </span>
        {label && <span className="shrink-0 rounded bg-raised px-1.5 text-[10px] text-muted">{label}</span>}
        <span className="ml-auto shrink-0 font-mono text-[11px]">
          <span className="text-ok">+{file.additions}</span> <span className="text-danger">−{file.deletions}</span>
        </span>
      </button>
      {open && (
        <div className="diff-syntax overflow-x-auto font-mono text-[12px] leading-[1.55]">
          {file.status === 'binary' && <p className="px-3 py-2 font-sans text-muted">{t('Binary file; no text diff.')}</p>}
          <div className="min-w-max">
            {file.hunks.map((hunk, hunkIndex) => (
              <div key={hunkIndex}>
                <div className="bg-raised px-3 py-0.5 text-[11px] text-muted">{hunk.header}</div>
                {hunk.lines.map((line, index) => (
                  <div
                    key={index}
                    className={`flex ${line.kind === 'add' ? 'bg-ok/10' : line.kind === 'del' ? 'bg-danger/10' : ''}`}
                  >
                    <span className="w-10 shrink-0 select-none pr-1.5 text-right text-muted/60">{line.oldLine ?? ''}</span>
                    <span className="w-10 shrink-0 select-none pr-1.5 text-right text-muted/60">{line.newLine ?? ''}</span>
                    <span className={`w-4 shrink-0 select-none text-center ${line.kind === 'add' ? 'text-ok' : line.kind === 'del' ? 'text-danger' : 'text-muted'}`}>
                      {line.kind === 'add' ? '+' : line.kind === 'del' ? '−' : ''}
                    </span>
                    <span className={`whitespace-pre pr-3 ${line.kind === 'note' ? 'font-sans italic text-muted' : ''}`}><HighlightedLine tokens={(highlighted?.file === file ? highlighted.lines : null)?.[hunkIndex]?.[index]} fallback={line.text} /></span>
                  </div>
                ))}
              </div>
            ))}
          </div>
        </div>
      )}
    </section>
  );
}

/** A unified diff with line numbers, one foldable block per file. */
export function DiffView({ text }: { text: string }) {
  const files = useMemo(() => parseUnifiedDiff(text), [text]);
  const [worker, setWorker] = useState<Worker | null>(null);
  useEffect(() => {
    try {
      const next = new Worker(new URL('./diffHighlight.worker.ts', import.meta.url), { type: 'module' });
      next.addEventListener('error', event => console.error('Diff highlighting worker failed', event.message));
      setWorker(next);
      return () => { next.terminate(); };
    } catch (error) {
      console.error('Could not start diff highlighting worker', error);
    }
  }, []);
  if (files.length === 0) {
    // Not a diff this parser knows: show what the daemon sent, unchanged.
    return <pre className="select-text whitespace-pre-wrap px-3 py-2 font-mono text-[12px]">{text}</pre>;
  }
  return (
    <div className="select-text" data-testid="diff-view">
      {files.map((file, index) => <FileBlock key={`${index}:${file.path}`} file={file} worker={worker} />)}
    </div>
  );
}
