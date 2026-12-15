import { useCallback, useLayoutEffect, useRef, useState } from 'react';
import { ChevronDown, ChevronUp, X } from 'lucide-react';
import { useOperatorAway } from '@/features/notifications/operatorPresence';
import { useUiStore, type Route } from '@/stores/useUiStore';
import { t, tf } from '@/l10n';
import { findRenderedText } from './findRenderedText';
import { canNavigate } from './sessionNavigation';
import './findBar.css';

const OPEN_FIND = 'mj-open-find';
const ALL_MATCHES = 'mj-find-matches';
const ACTIVE_MATCH = 'mj-find-active';

export function openFind(): void {
  window.dispatchEvent(new Event(OPEN_FIND));
}

interface Results {
  matches: Range[];
  active: number;
  reveal: boolean;
}

function refresh(matches: Range[], previous: Results | null): Results {
  // Keep reading the same occurrence if new text appears earlier in the page.
  const selected = previous?.matches[previous.active];
  const kept = selected ? matches.findIndex(range =>
    range.startContainer === selected.startContainer && range.startOffset === selected.startOffset &&
    range.endContainer === selected.endContainer && range.endOffset === selected.endOffset,
  ) : -1;
  const active = kept >= 0 ? kept : Math.min(previous?.active ?? 0, Math.max(0, matches.length - 1));
  return { matches, active, reveal: kept < 0 };
}

/** Scroll inside out. Leave the page at the result. Only reset clipped
 * labels and previews, where the reader has no way to scroll back. */
function revealMatch(range: Range, scroll: boolean): () => void {
  const restore: Array<() => void> = [];
  for (let parent = range.startContainer.parentElement; parent; parent = parent.parentElement) {
    const element = parent;
    const css = getComputedStyle(element);
    const hiddenX = css.overflowX === 'hidden';
    const hiddenY = css.overflowY === 'hidden';
    const horizontal = (hiddenX || (scroll && /auto|scroll/.test(css.overflowX))) && element.scrollWidth > element.clientWidth;
    const vertical = (hiddenY || (scroll && /auto|scroll/.test(css.overflowY))) && element.scrollHeight > element.clientHeight;
    if (!horizontal && !vertical) continue;
    if (horizontal && css.textOverflow === 'ellipsis') {
      element.setAttribute('data-find-clip', '');
      restore.push(() => element.removeAttribute('data-find-clip'));
    }
    const hit = range.getBoundingClientRect();
    const box = element.getBoundingClientRect();
    const left = box.left + element.clientLeft;
    const top = box.top + element.clientTop;
    if (horizontal && (hit.left < left || hit.right > left + element.clientWidth)) {
      const x = element.scrollLeft;
      if (hiddenX) restore.push(() => { element.scrollLeft = x; });
      element.scrollLeft = x + hit.left - left - Math.max(0, (element.clientWidth - hit.width) / 2);
    }
    if (vertical && (hit.top < top || hit.bottom > top + element.clientHeight)) {
      const y = element.scrollTop;
      if (hiddenY) restore.push(() => { element.scrollTop = y; });
      element.scrollTop = y + hit.top - top - Math.max(0, (element.clientHeight - hit.height) / 2);
    }
  }
  return () => restore.forEach(reset => reset());
}

export function FindBar() {
  const route = useUiStore(state => state.route);
  const layers = useUiStore(state => state.layers.length);
  const { away } = useOperatorAway();
  const [opened, setOpened] = useState<{ route: Route; previous: Element | null } | null>(null);
  const [query, setQuery] = useState('');
  const [results, setResults] = useState<Results | null>(null);
  const bar = useRef<HTMLDivElement>(null);
  const input = useRef<HTMLInputElement>(null);

  const close = useCallback((restoreFocus = false) => {
    setOpened(null);
    setQuery('');
    setResults(null);
    const previous = opened?.previous;
    if (restoreFocus && previous instanceof HTMLElement && previous.isConnected && canNavigate()) previous.focus({ preventScroll: true });
  }, [opened]);

  useLayoutEffect(() => {
    const show = () => {
      if (!canNavigate()) return;
      if (input.current) {
        input.current.focus();
        input.current.select();
      } else {
        setOpened({ route, previous: document.activeElement });
      }
    };
    window.addEventListener(OPEN_FIND, show);
    return () => window.removeEventListener(OPEN_FIND, show);
  }, [route]);

  useLayoutEffect(() => {
    if (opened && (away || route !== opened.route || !canNavigate())) close();
  }, [opened, route, layers, away, close]);

  useLayoutEffect(() => {
    const currentBar = bar.current;
    if (!currentBar) return;
    let cancelled = false;
    let running = false;
    let dirty = false;
    // Coalesce streaming updates without starving a search already in progress.
    // A different query cancels the whole loop.
    const schedule = async () => {
      if (running) { dirty = true; return; }
      running = true;
      try {
        do {
          await new Promise<number>(resolve => requestAnimationFrame(resolve));
          if (cancelled) return;
          dirty = false;
          // Add ranges in the scanner's cancellable slices. Publish the
          // complete highlight once, without a second pass over the page.
          const all = new Highlight();
          const matches: Range[] = [];
          await findRenderedText(query, currentBar, () => cancelled, range => {
            matches.push(range);
            all.add(range);
          });
          if (cancelled) return;
          CSS.highlights.set(ALL_MATCHES, all);
          setResults(previous => refresh(matches, previous));
        } while (dirty);
      } catch (error) {
        if (!cancelled) console.error('Could not search rendered text', error);
      } finally {
        running = false;
      }
    };
    const observer = new MutationObserver(records => {
      if (!canNavigate()) { close(); return; }
      if (query && records.some(record => !currentBar.contains(record.target))) void schedule();
    });
    observer.observe(document.body, {
      childList: true, characterData: true, subtree: true,
      attributes: true, attributeFilter: ['class', 'style', 'hidden', 'open', 'role'],
    });
    // Responsive layout can show or hide text without a DOM mutation.
    if (query) {
      window.addEventListener('resize', schedule);
      void schedule();
    }
    return () => {
      cancelled = true;
      window.removeEventListener('resize', schedule);
      observer.disconnect();
      CSS.highlights.delete(ALL_MATCHES);
    };
  }, [query, close]);

  useLayoutEffect(() => {
    if (!results?.matches.length) return;
    const range = results.matches[results.active];
    const active = new Highlight(range);
    active.priority = 1;
    CSS.highlights.set(ACTIVE_MATCH, active);
    const restore = revealMatch(range, results.reveal);
    return () => {
      restore();
      CSS.highlights.delete(ACTIVE_MATCH);
    };
  }, [results]);

  if (!opened || away || route !== opened.route) return null;
  const matches = results?.matches;
  const count = results && (results.matches.length ? tf('%d of %d', results.active + 1, results.matches.length) : t('No results'));
  const step = (direction: number) => {
    setResults(current => {
      if (!current?.matches.length) return current;
      const size = current.matches.length;
      return { ...current, active: (current.active + direction + size) % size, reveal: true };
    });
    input.current?.focus();
  };
  return (
    <div ref={bar} role="search" aria-label={t('Find in page')} className="flex shrink-0 items-center justify-end gap-1 border-b border-line bg-surface px-3 py-1.5" onKeyDown={event => {
      if (event.nativeEvent.isComposing || event.keyCode === 229) return;
      if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); close(true); }
      else if (event.key === 'Enter' && event.target === input.current) { event.preventDefault(); event.stopPropagation(); step(event.shiftKey ? -1 : 1); }
    }}>
      <input ref={input} autoFocus type="search" autoComplete="off" spellCheck={false}
        aria-label={t('Find in page')} placeholder={t('Find in page')} value={query}
        onChange={event => { setResults(null); setQuery(event.target.value); }}
        className="w-64 min-w-0 rounded border border-line bg-bg px-2 py-1 text-fg outline-none focus:border-accent" />
      <span role="status" aria-label={count || undefined} className="min-w-24 whitespace-nowrap px-1 text-center text-xs text-muted tabular-nums">{count}</span>
      <button type="button" title={t('Previous match')} aria-label={t('Previous match')} disabled={!matches?.length} onClick={() => step(-1)} className="rounded p-1 hover:bg-raised disabled:opacity-40"><ChevronUp size={16} aria-hidden /></button>
      <button type="button" title={t('Next match')} aria-label={t('Next match')} disabled={!matches?.length} onClick={() => step(1)} className="rounded p-1 hover:bg-raised disabled:opacity-40"><ChevronDown size={16} aria-hidden /></button>
      <button type="button" title={t('Close')} aria-label={t('Close')} onClick={() => close(true)} className="rounded p-1 hover:bg-raised"><X size={16} aria-hidden /></button>
    </div>
  );
}
