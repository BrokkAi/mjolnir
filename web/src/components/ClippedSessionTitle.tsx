import { sessionTitle, type SessionRow } from '../api/types';

// In a single-line title, reserve space for the suffix supplied by the server.
export function ClippedSessionTitle({ row, fallback }: { row?: SessionRow; fallback?: string }) {
  const title = sessionTitle(row, fallback);
  if (!row?.display_title || !title.startsWith(row.title) || title === row.title) return title;
  return (
    <span className="inline-flex max-w-full align-bottom">
      <span className="truncate">{row.title}</span>
      <span className="shrink-0 whitespace-pre">{title.slice(row.title.length)}</span>
    </span>
  );
}
