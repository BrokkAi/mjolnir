import { useMemo, useState } from 'react';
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

function FileBlock({ file }: { file: DiffFile }) {
  const [open, setOpen] = useState(true);
  const label = STATUS_LABEL[file.status]?.() ?? null;
  return (
    <section className="border-b border-line" aria-label={file.path}>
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
        <div className="overflow-x-auto font-mono text-[12px] leading-[1.55]">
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
                    <span className={`whitespace-pre pr-3 ${line.kind === 'note' ? 'font-sans italic text-muted' : ''}`}>{line.text || ' '}</span>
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
  if (files.length === 0) {
    // Not a diff this parser knows: show what the daemon sent, unchanged.
    return <pre className="select-text whitespace-pre-wrap px-3 py-2 font-mono text-[12px]">{text}</pre>;
  }
  return (
    <div className="select-text" data-testid="diff-view">
      {files.map((file, index) => <FileBlock key={`${index}:${file.path}`} file={file} />)}
    </div>
  );
}
