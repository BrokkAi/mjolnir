import { useCallback, useLayoutEffect, useRef, useState } from 'react';
import { ChevronDown, ChevronUp, X } from 'lucide-react';
import { useOperatorAway } from '@/features/notifications/operatorPresence';
import { useUiStore, type Route } from '@/stores/useUiStore';
import { t, tf } from '@/l10n';
import { findRenderedText } from './findRenderedText';
import { canNavigate } from './sessionNavigation';
import { useDesktop } from './store';
import './findBar.css';

const OPEN_FIND = 'mj-open-find';
export const FIND_SELECTION = 'mj-find-selection';
const ALL_MATCHES = 'mj-find-matches';
const ACTIVE_MATCH = 'mj-find-active';

export function openFind(): void {
  window.dispatchEvent(new Event(OPEN_FIND));
}

interface Match {
  range: Range;
  isCurrent: () => boolean;
}

interface Results {
  matches: Match[];
  // -1 leaves matches unselected until the reader steps to one.
  active: number;
  selected: StaticRange | null;
}

function samePosition(a: AbstractRange, b: AbstractRange): boolean {
  return a.startContainer === b.startContainer && a.startOffset === b.startOffset &&
    a.endContainer === b.endContainer && a.endOffset === b.endOffset;
}

function retainedIndex(matches: Match[], previous: Results): number {
  if (!previous.selected) return -1;
  // Incremental edits can shift a live range. Replacing nodeValue instead
  // collapses it, in which case the saved endpoints still identify the hit.
  const live = previous.matches[previous.active].range;
  const selected = live.collapsed ? previous.selected : live;
  return matches.findIndex(match => samePosition(match.range, selected));
}

const SCROLLABLE = /auto|scroll|hidden/;

// A label can scroll back to its start after Find closes, for example
// when the title gets shorter. Let its native scroll event end the override.
function restoreEllipsis(this: Element) {
  if (this.scrollLeft !== 0) return;
  this.removeAttribute('data-find-clip');
  this.removeEventListener('scroll', restoreEllipsis);
}

// Sidebar groups, diffs and Priority pin their first child to the top.
// Settings pins its footer to the bottom. Reserve their actual heights even
// before scrolling brings them into view, unless the match is in the bar.
function stickyHeight(bar: Element | null, edge: 'top' | 'bottom', range: Range): number {
  if (!bar?.matches(`.sticky.${edge}-0`) || bar.contains(range.startContainer)) return 0;
  return bar.getBoundingClientRect().height;
}

/** Scroll inside out, including clipped previews. Leave the page at the result. */
function revealMatch(range: Range): void {
  let header = 0;
  let footer = 0;
  for (let element = range.startContainer.parentElement; element; element = element.parentElement) {
    header += stickyHeight(element.firstElementChild, 'top', range);
    footer += stickyHeight(element.lastElementChild, 'bottom', range);
    const css = getComputedStyle(element);
    const horizontal = SCROLLABLE.test(css.overflowX) && element.scrollWidth > element.clientWidth;
    const vertical = SCROLLABLE.test(css.overflowY) && element.scrollHeight > element.clientHeight;
    if (!horizontal && !vertical) continue;
    const hit = range.getBoundingClientRect();
    const box = element.getBoundingClientRect();
    const left = box.left + element.clientLeft;
    // Chromium stops painting text past an ellipsis even after scrolling.
    const ellipsis = css.textOverflow === 'ellipsis' || element.hasAttribute('data-find-clip');
    if (horizontal && (ellipsis || hit.left < left || hit.right > left + element.clientWidth)) {
      element.scrollLeft += hit.left - left - Math.max(0, (element.clientWidth - hit.width) / 2);
      if (ellipsis && element.scrollLeft !== 0) {
        element.setAttribute('data-find-clip', '');
        element.addEventListener('scroll', restoreEllipsis);
      }
    }
    if (vertical) {
      const top = box.top + element.clientTop + header;
      const height = element.clientHeight - header - footer;
      if (hit.top < top || hit.bottom > top + height) {
        element.scrollTop += hit.top - top - Math.max(0, (height - hit.height) / 2);
      }
      header = footer = 0;
    }
  }
}

export function FindBar() {
  const route = useUiStore(state => state.route);
  const layers = useUiStore(state => state.layers.length);
  const modal = useDesktop(state => state.modal);
  const sessionMenu = useDesktop(state => state.sessionMenu);
  const { away } = useOperatorAway();
  const [opened, setOpened] = useState<{ route: Route; previous: Element | null } | null>(null);
  const [query, setQuery] = useState('');
  const [results, setResults] = useState<Results | null>(null);
  const bar = useRef<HTMLDivElement>(null);
  const input = useRef<HTMLInputElement>(null);
  const navigate = useRef<((direction: number) => void) | null>(null);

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
  }, [opened, route, layers, modal, sessionMenu, away, close]);

  useLayoutEffect(() => {
    const currentBar = bar.current;
    if (!currentBar) return;
    let cancelled = false;
    let running = false;
    let dirty = false;
    let current: Results | null = null;
    let pendingStep = 0;

    // Validate, reveal and consume an action together. If a scan went stale,
    // its mutation already scheduled a fresh pass. Leave the action pending.
    function publish(matches: Match[], all?: Highlight) {
      const reveal = !current || pendingStep !== 0;
      let index = current ? (all ? retainedIndex(matches, current) : current.active) : 0;
      if (pendingStep && matches.length) {
        const from = index < 0 && pendingStep < 0 ? 0 : index;
        index = (from + pendingStep % matches.length + matches.length) % matches.length;
      }
      const hit = matches[index];
      if (hit && (hit.range.collapsed || !hit.isCurrent())) return;

      pendingStep = 0;
      current = { matches, active: hit ? index : -1, selected: hit ? new StaticRange(hit.range) : null };
      if (all) CSS.highlights.set(ALL_MATCHES, all);
      CSS.highlights.delete(ACTIVE_MATCH);
      if (hit) {
        const active = new Highlight(hit.range);
        active.priority = 1;
        CSS.highlights.set(ACTIVE_MATCH, active);
        if (reveal && canNavigate()) {
          hit.range.startContainer.dispatchEvent(new Event(FIND_SELECTION, { bubbles: true }));
          revealMatch(hit.range);
        }
      }
      setResults(current);
    }

    navigate.current = direction => {
      if (!current?.matches.length) return;
      pendingStep += direction;
      publish(current.matches);
    };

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
          const matches: Match[] = [];
          const complete = await findRenderedText(query, currentBar, () => cancelled, (range, isCurrent) => {
            matches.push({ range, isCurrent });
            all.add(range);
          });
          if (cancelled) return;
          // A removed traversal node can cut the scan short. The observer
          // schedules another pass without discarding the current selection.
          if (!complete) continue;
          publish(matches, all);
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
      attributes: true, attributeFilter: ['class', 'style', 'hidden', 'open', 'role', 'data-find-ignore'],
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
      navigate.current = null;
      CSS.highlights.delete(ALL_MATCHES);
      CSS.highlights.delete(ACTIVE_MATCH);
    };
  }, [query, close]);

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
    navigate.current?.(direction);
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
