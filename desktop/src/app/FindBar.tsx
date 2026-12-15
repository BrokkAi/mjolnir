import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { ChevronDown, ChevronUp, X } from 'lucide-react';
import { useOperatorAway } from '@/features/notifications/operatorPresence';
import { useUiStore } from '@/stores/useUiStore';
import { t, tf } from '@/l10n';
import { canNavigate } from './sessionNavigation';
import './findBar.css';

const OPEN_FIND = 'mj-open-find';
const ALL_MATCHES = 'mj-find-matches';
const ACTIVE_MATCH = 'mj-find-active';

export function openFind(): void {
  window.dispatchEvent(new Event(OPEN_FIND));
}

function clearHighlights() {
  CSS.highlights.delete(ALL_MATCHES);
  CSS.highlights.delete(ACTIVE_MATCH);
}

/** Find visible text in document order, joining adjacent inline spans. */
async function findRenderedText(query: string, bar: HTMLElement, cancelled: () => boolean): Promise<Range[]> {
  const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
  const styles = new Map<Element, CSSStyleDeclaration>();
  const style = (element: Element) => {
    let value = styles.get(element);
    if (!value) { value = getComputedStyle(element); styles.set(element, value); }
    return value;
  };
  const blockOf = (node: Text): Element | null => {
    let block: Element | null = null;
    for (let element = node.parentElement; element; element = element.parentElement) {
      if (element === bar || element instanceof HTMLInputElement || element instanceof HTMLTextAreaElement || element instanceof HTMLSelectElement || element.hasAttribute('hidden') || element.classList.contains('sr-only')) return null;
      if (element instanceof HTMLDetailsElement && !element.open) {
        const summary = Array.from(element.children).find(child => child instanceof HTMLElement && child.tagName === 'SUMMARY');
        if (!summary?.contains(node)) return null;
      }
      const computed = style(element);
      if (computed.display === 'none' || computed.visibility === 'hidden' || computed.visibility === 'collapse' || computed.contentVisibility === 'hidden') return null;
      if (!block && computed.display !== 'inline' && computed.display !== 'contents') block = element;
    }
    return block ?? document.body;
  };
  const expression = new RegExp(query.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), 'giu');
  const matches: Range[] = [];
  let block: Element | null = null;
  let text = '';
  let parts: Array<{ node: Text; start: number; end: number }> = [];
  let sliceStart = performance.now();
  async function yieldIfNeeded() {
    if (performance.now() - sliceStart < 8) return;
    await new Promise<void>(resolve => setTimeout(resolve, 0));
    sliceStart = performance.now();
  }
  async function flush() {
    if (!text) return;
    expression.lastIndex = 0;
    let match: RegExpExecArray | null;
    let first = 0;
    let last = 0;
    while ((match = expression.exec(text)) !== null) {
      while (parts[first].end <= match.index) first++;
      if (last < first) last = first;
      const end = match.index + match[0].length;
      while (parts[last].end < end) last++;
      const startOffset = match.index - parts[first].start;
      const endOffset = end - parts[last].start;
      // Streaming can replace or shorten a text node while this scan yields.
      if (parts[first].node.isConnected && parts[last].node.isConnected && startOffset <= parts[first].node.length && endOffset <= parts[last].node.length) {
        const range = document.createRange();
        range.setStart(parts[first].node, startOffset);
        range.setEnd(parts[last].node, endOffset);
        matches.push(range);
      }
      await yieldIfNeeded();
      if (cancelled()) return;
    }
    text = '';
    parts = [];
  }
  let node: Node | null;
  while ((node = walker.nextNode())) {
    const item = node as Text;
    const nextBlock = blockOf(item);
    if (nextBlock !== block) {
      await flush();
      if (cancelled()) return [];
      block = nextBlock;
    }
    if (nextBlock && item.data) {
      const start = text.length;
      text += item.data;
      parts.push({ node: item, start, end: text.length });
    }
    await yieldIfNeeded();
    if (cancelled()) return [];
  }
  await flush();
  return matches;
}

/** Scroll only for the selected range; finding matches does not measure layout. */
function reveal(range: Range) {
  let element = range.startContainer.parentElement;
  while (element) {
    const css = getComputedStyle(element);
    if (/(auto|scroll)/.test(css.overflowY) && element.scrollHeight > element.clientHeight) {
      const target = range.getBoundingClientRect();
      const box = element.getBoundingClientRect();
      if (target.top < box.top || target.bottom > box.bottom) element.scrollTop += target.top - box.top - element.clientHeight / 2;
    }
    if (/(auto|scroll)/.test(css.overflowX) && element.scrollWidth > element.clientWidth) {
      const target = range.getBoundingClientRect();
      const box = element.getBoundingClientRect();
      if (target.left < box.left || target.right > box.right) element.scrollLeft += target.left - box.left - element.clientWidth / 2;
    }
    element = element.parentElement;
  }
}

export function FindBar() {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState('');
  const [selection, setSelection] = useState<{ matches: Range[]; active: number; reveal: boolean }>({ matches: [], active: 0, reveal: false });
  const { matches, active } = selection;
  const [searching, setSearching] = useState(false);
  const route = useUiStore(state => state.route);
  const layers = useUiStore(state => state.layers.length);
  const { away } = useOperatorAway();
  const openedRoute = useRef(route);
  const bar = useRef<HTMLDivElement>(null);
  const input = useRef<HTMLInputElement>(null);
  const previous = useRef<HTMLElement | null>(null);

  const close = useCallback((restoreFocus: boolean) => {
    clearHighlights();
    setOpen(false);
    setQuery('');
    setSelection({ matches: [], active: 0, reveal: false });
    setSearching(false);
    if (restoreFocus && previous.current?.isConnected) previous.current.focus();
    previous.current = null;
  }, []);

  useEffect(() => {
    const show = () => {
      if (!canNavigate()) return;
      if (open) {
        input.current?.focus();
        input.current?.select();
      } else {
        const focused = document.activeElement;
        previous.current = focused instanceof HTMLElement ? focused : null;
        openedRoute.current = route;
        setOpen(true);
      }
    };
    window.addEventListener(OPEN_FIND, show);
    return () => window.removeEventListener(OPEN_FIND, show);
  }, [open, route]);

  useLayoutEffect(() => {
    if (!open) return;
    if (away || route !== openedRoute.current || !canNavigate()) { close(false); return; }
    input.current?.focus();
    input.current?.select();
  }, [open, route, away, layers, close]);

  useEffect(() => {
    let cancelled = false;
    setSelection({ matches: [], active: 0, reveal: false });
    const currentBar = bar.current;
    if (!open || !currentBar || away || route !== openedRoute.current) return;

    setSearching(Boolean(query));
    // Finish the current scan even while text streams in. Queue only one
    // refresh for all changes since it started. Query edits cancel this loop.
    let running = false;
    let dirty = false;
    let first = true;
    const schedule = async () => {
      if (running) {
        dirty = true;
        return;
      }
      running = true;
      try {
        do {
          await new Promise<number>(resolve => requestAnimationFrame(resolve));
          if (cancelled) return;
          dirty = false;
          const found = await findRenderedText(query, currentBar, () => cancelled);
          if (cancelled) return;
          const initial = first;
          first = false;
          setSelection(current => {
            const selected = current.matches[current.active];
            const preserved = selected ? found.findIndex(range =>
              range.startContainer === selected.startContainer && range.startOffset === selected.startOffset &&
              range.endContainer === selected.endContainer && range.endOffset === selected.endOffset,
            ) : -1;
            const active = preserved >= 0 ? preserved : Math.min(current.active, Math.max(0, found.length - 1));
            return { matches: found, active, reveal: initial };
          });
          setSearching(false);
        } while (dirty);
      } catch (error) {
        if (!cancelled) {
          console.error('Could not search rendered text', error);
          setSearching(false);
        }
      } finally {
        running = false;
      }
    };
    const observer = new MutationObserver(records => {
      if (!canNavigate()) { close(false); return; }
      if (query && records.some(record => !currentBar.contains(record.target))) void schedule();
    });
    observer.observe(document.body, { childList: true, characterData: true, attributes: true, attributeFilter: ['class', 'style', 'hidden', 'open'], subtree: true });
    if (query) void schedule();
    return () => {
      cancelled = true;
      observer.disconnect();
      clearHighlights();
    };
  }, [open, query, route, away, close]);

  useEffect(() => {
    if (!matches.length) return;
    const all = new Highlight();
    for (const range of matches) all.add(range);
    CSS.highlights.set(ALL_MATCHES, all);
    return () => { CSS.highlights.delete(ALL_MATCHES); };
  }, [matches]);

  useEffect(() => {
    if (!matches.length) return;
    CSS.highlights.set(ACTIVE_MATCH, new Highlight(matches[active]));
    if (selection.reveal) reveal(matches[active]);
    return () => { CSS.highlights.delete(ACTIVE_MATCH); };
  }, [selection]);

  if (!open || away || route !== openedRoute.current) return null;
  const count = query && !searching ? (matches.length ? tf('%d of %d', active + 1, matches.length) : t('No results')) : '';
  const step = (forward: boolean) => {
    setSelection(current => current.matches.length ? { ...current, active: (current.active + (forward ? 1 : -1) + current.matches.length) % current.matches.length, reveal: true } : current);
  };
  return (
    <div ref={bar} role="search" aria-label={t('Find in page')} className="fixed right-4 top-12 z-30 flex items-center gap-1 rounded-lg border border-line bg-surface p-2 shadow-xl" onKeyDown={event => {
      if (event.nativeEvent.isComposing) return;
      if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); close(true); }
      else if (event.key === 'Enter' && event.target === input.current) { event.preventDefault(); event.stopPropagation(); step(!event.shiftKey); }
    }}>
      <input ref={input} type="search" autoComplete="off" spellCheck={false} aria-label={t('Find in page')} value={query} onChange={event => setQuery(event.target.value)} className="w-48 rounded border border-line bg-bg px-2 py-1 text-fg outline-none focus:border-accent" />
      <span role="status" aria-label={count || undefined} className="whitespace-nowrap px-1 text-xs text-muted">{count}</span>
      <button type="button" title={t('Previous match')} aria-label={t('Previous match')} disabled={!matches.length} onClick={() => step(false)} className="rounded p-1 hover:bg-raised disabled:opacity-40"><ChevronUp size={16} aria-hidden /></button>
      <button type="button" title={t('Next match')} aria-label={t('Next match')} disabled={!matches.length} onClick={() => step(true)} className="rounded p-1 hover:bg-raised disabled:opacity-40"><ChevronDown size={16} aria-hidden /></button>
      <button type="button" title={t('Close')} aria-label={t('Close')} onClick={() => close(true)} className="rounded p-1 hover:bg-raised"><X size={16} aria-hidden /></button>
    </div>
  );
}
