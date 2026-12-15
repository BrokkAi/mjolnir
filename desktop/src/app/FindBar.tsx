import { useCallback, useEffectEvent, useLayoutEffect, useRef, useState } from 'react';
import { ChevronDown, ChevronUp, X } from 'lucide-react';
import { useOperatorAway } from '@/features/notifications/operatorPresence';
import { useUiStore, type Route } from '@/stores/useUiStore';
import { t, tf } from '@/l10n';
import { findRenderedText } from './findRenderedText';
import { canNavigate } from './sessionNavigation';
import './findBar.css';

const OPEN_FIND = 'mj-open-find';
export const FIND_SELECTION = 'mj-find-selection';
const ALL_MATCHES = 'mj-find-matches';
const ACTIVE_MATCH = 'mj-find-active';

export function openFind(): void {
  window.dispatchEvent(new Event(OPEN_FIND));
}

interface Results {
  matches: Range[];
  // -1 leaves matches unselected until the reader steps to one.
  active: number;
  selected: StaticRange | null;
}

function select(matches: Range[], active: number): Results {
  // A live Range loses its offsets when React updates a text node in place.
  const range = matches[active];
  if (!range || range.collapsed) return { matches, active: -1, selected: null };
  return { matches, active, selected: new StaticRange(range) };
}

function samePosition(a: AbstractRange, b: AbstractRange): boolean {
  return a.startContainer === b.startContainer && a.startOffset === b.startOffset &&
    a.endContainer === b.endContainer && a.endOffset === b.endOffset;
}

function refresh(matches: Range[], previous: Results | null): Results {
  if (!previous) return select(matches, 0);
  if (!previous.selected) return select(matches, -1);
  // Incremental edits can shift a live range. Replacing nodeValue instead
  // collapses it, in which case the saved endpoints still identify the hit.
  const live = previous.matches[previous.active];
  const selected = live.collapsed ? previous.selected : live;
  const kept = matches.findIndex(range => samePosition(range, selected));
  // A rescan can retain the selection, never transfer it to another pane.
  if (kept < 0) return select(matches, -1);
  return { matches, active: kept, selected: previous.selected };
}

const SCROLLABLE = /auto|scroll|hidden/;

// A label can scroll back to its start after Find closes, for example
// when the title gets shorter. Let its native scroll event end the override.
function restoreEllipsis(this: Element) {
  if (this.scrollLeft !== 0) return;
  this.removeAttribute('data-find-clip');
  this.removeEventListener('scroll', restoreEllipsis);
}

/** Scroll inside out, including clipped previews. Leave the page at the result. */
function revealMatch(range: Range): void {
  for (let element = range.startContainer.parentElement; element; element = element.parentElement) {
    const css = getComputedStyle(element);
    const horizontal = SCROLLABLE.test(css.overflowX) && element.scrollWidth > element.clientWidth;
    const vertical = SCROLLABLE.test(css.overflowY) && element.scrollHeight > element.clientHeight;
    if (!horizontal && !vertical) continue;
    const hit = range.getBoundingClientRect();
    const box = element.getBoundingClientRect();
    const left = box.left + element.clientLeft;
    const top = box.top + element.clientTop;
    // Chromium stops painting text past an ellipsis even after scrolling.
    const ellipsis = css.textOverflow === 'ellipsis' || element.hasAttribute('data-find-clip');
    if (horizontal && (ellipsis || hit.left < left || hit.right > left + element.clientWidth)) {
      element.scrollLeft += hit.left - left - Math.max(0, (element.clientWidth - hit.width) / 2);
      if (ellipsis && element.scrollLeft !== 0) {
        element.setAttribute('data-find-clip', '');
        element.addEventListener('scroll', restoreEllipsis);
      }
    }
    if (vertical && (hit.top < top || hit.bottom > top + element.clientHeight)) {
      element.scrollTop += hit.top - top - Math.max(0, (element.clientHeight - hit.height) / 2);
    }
  }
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
          const complete = await findRenderedText(query, currentBar, () => cancelled, range => {
            matches.push(range);
            all.add(range);
          });
          if (cancelled) return;
          // A removed traversal node can cut the scan short. The observer
          // schedules another pass without discarding the current selection.
          if (!complete) continue;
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
    // A breakpoint can change visible text without a DOM mutation.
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
    if (!results?.selected) return;
    const range = results.matches[results.active];
    const active = new Highlight(range);
    active.priority = 1;
    CSS.highlights.set(ACTIVE_MATCH, active);
    return () => { CSS.highlights.delete(ACTIVE_MATCH); };
  }, [results]);

  // Only an edit or a step creates a selection. A rescan can update the
  // live range without moving the reader or pausing another conversation.
  const selected = results?.selected;
  const reveal = useEffectEvent(() => {
    const range = results?.matches[results.active];
    // Streaming can remove the hit between scanning and committing. A live
    // range may then point at a surviving ancestor instead of the text.
    if (!range || range.collapsed || !range.startContainer.isConnected ||
        !(range.startContainer instanceof Text) || !(range.endContainer instanceof Text) ||
        !range.getClientRects().length || !canNavigate()) return;
    range.startContainer.dispatchEvent(new Event(FIND_SELECTION, { bubbles: true }));
    revealMatch(range);
  });
  useLayoutEffect(() => {
    if (selected) reveal();
  }, [selected]);

  // Let the focused control handle Escape first, then dismiss Find before
  // the window shortcut can navigate away from the current page.
  useLayoutEffect(() => {
    if (!opened) return;
    const escape = (event: KeyboardEvent) => {
      if (event.key !== 'Escape' || event.defaultPrevented || event.isComposing ||
          event.keyCode === 229 || !canNavigate()) return;
      event.preventDefault();
      event.stopPropagation();
      close(bar.current?.contains(document.activeElement));
    };
    document.addEventListener('keydown', escape);
    return () => document.removeEventListener('keydown', escape);
  }, [opened, close]);

  if (!opened || away || route !== opened.route) return null;
  const matches = results?.matches;
  const count = results && (results.matches.length ? tf('%d of %d', results.active + 1, results.matches.length) : t('No results'));
  const step = (direction: number) => {
    setResults(current => {
      if (!current?.matches.length) return current;
      const size = current.matches.length;
      if (current.active < 0) return select(current.matches, direction > 0 ? 0 : size - 1);
      return select(current.matches, (current.active + direction + size) % size);
    });
    input.current?.focus();
  };
  return (
    <div ref={bar} role="search" aria-label={t('Find in page')} className="flex shrink-0 items-center justify-end gap-1 border-b border-line bg-surface px-3 py-1.5" onKeyDown={event => {
      if (event.nativeEvent.isComposing || event.keyCode === 229) return;
      if (event.key === 'Enter' && event.target === input.current) { event.preventDefault(); event.stopPropagation(); step(event.shiftKey ? -1 : 1); }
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
