/** A run in displayed text and the DOM positions that produced it. */
interface TextRun {
  start: number;
  end: number;
  startNode: Text;
  startOffset: number;
  endNode: Text;
  endOffset: number;
  collapsed: boolean;
}

/** Find visible text in document order, joining inline spans within a block. */
export async function findRenderedText(
  query: string,
  bar: HTMLElement,
  cancelled: () => boolean,
  onMatch: (range: Range, isCurrent: () => boolean) => void,
): Promise<boolean> {
  if (!query || cancelled()) return !cancelled();
  const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT);
  // Search can yield between reading a node and building a range. Check
  // only the selected hit, including intervening syntax-highlight spans.
  const snapshots = new WeakMap<Text, { data: string; ordinal: number }>();
  let ordinal = 0;
  function validator(range: Range): () => boolean {
    const start = range.startContainer;
    const end = range.endContainer;
    const startOffset = range.startOffset;
    const endOffset = range.endOffset;
    return () => {
      if (!(start instanceof Text) || !(end instanceof Text) ||
          range.startContainer !== start || range.endContainer !== end ||
          range.startOffset !== startOffset || range.endOffset !== endOffset ||
          !document.body.contains(start) || !document.body.contains(end)) return false;
      // A responsive label can disappear between reading it and selecting
      // it. Check its current layout before consuming the Find action.
      const block = blockOf(start);
      if (!block || (end !== start && blockOf(end) !== block) || !range.getClientRects().length) return false;
      // Streaming may keep appending to this node throughout a long scan.
      // Only the portion that contributed to the match must still agree.
      if (start === end) return snapshots.get(start)?.data.slice(startOffset, endOffset) === start.data.slice(startOffset, endOffset);
      const current = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
      current.currentNode = start;
      let node: Node | null = start;
      let previous: number | undefined;
      while (node instanceof Text) {
        const snapshot = snapshots.get(node);
        if (!snapshot || (previous !== undefined && snapshot.ordinal !== previous + 1)) return false;
        const from = node === start ? startOffset : 0;
        const to = node === end ? endOffset : undefined;
        if (snapshot.data.slice(from, to) !== node.data.slice(from, to)) return false;
        if (node === end) return true;
        previous = snapshot.ordinal;
        node = current.nextNode();
      }
      return false;
    };
  }
  const styles = new Map<Element, CSSStyleDeclaration>();
  const style = (element: Element) => {
    let value = styles.get(element);
    if (!value) { value = getComputedStyle(element); styles.set(element, value); }
    return value;
  };
  const blockOf = (node: Node): Element | null => {
    let block: Element | null = null;
    for (let element = node instanceof Element ? node : node.parentElement; element; element = element.parentElement) {
      if (element === bar || element.hasAttribute('data-find-ignore') || element.hasAttribute('hidden') || element.classList.contains('sr-only')) return null;
      if (element instanceof HTMLInputElement || element instanceof HTMLTextAreaElement || element instanceof HTMLSelectElement) return null;
      if (element instanceof HTMLDetailsElement && !element.open) {
        const summary = Array.from(element.children).find(child => child.tagName === 'SUMMARY');
        if (!summary?.contains(node)) return null;
      }
      const computed = style(element);
      if (computed.display === 'none' || computed.visibility === 'hidden' || computed.visibility === 'collapse' || computed.contentVisibility === 'hidden') return null;
      if (!block && computed.display !== 'inline' && computed.display !== 'contents') block = element;
    }
    return block ?? document.body;
  };
  const expression = new RegExp(query.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), 'giu');
  let block: Element | null = null;
  let chunks: string[] = [];
  let length = 0;
  let lastChar = '';
  let runs: TextRun[] = [];
  let pending: { startNode: Text; startOffset: number; endNode: Text; endOffset: number } | null = null;
  let sliceStart = performance.now();
  async function yieldSlice() {
    await new Promise<void>(resolve => setTimeout(resolve, 0));
    sliceStart = performance.now();
  }
  function append(node: Text, data: string, start: number, end: number) {
    if (pending && length && lastChar !== '\n') {
      runs.push({ start: length, end: length + 1, ...pending, collapsed: true });
      chunks.push(' ');
      length++;
    }
    pending = null;
    if (end === start) return;
    runs.push({ start: length, end: length + end - start, startNode: node, startOffset: start, endNode: node, endOffset: end, collapsed: false });
    chunks.push(data.slice(start, end));
    length += end - start;
    lastChar = data[end - 1];
  }
  async function appendText(node: Text, data: string, whiteSpace: string) {
    if (whiteSpace === 'pre' || whiteSpace === 'pre-wrap' || whiteSpace === 'break-spaces') {
      append(node, data, 0, data.length);
      return;
    }
    // In pre-line, line breaks remain visible but the other whitespace folds.
    const pieces = whiteSpace === 'pre-line' ? /[ \t\r\f]+|\n/g : /[ \t\r\n\f]+/g;
    let cursor = 0;
    let piece: RegExpExecArray | null;
    while ((piece = pieces.exec(data)) !== null) {
      const start = piece.index;
      const end = start + piece[0].length;
      // An interior single space is already rendered as-is: keep it in the
      // surrounding run instead of allocating separate mappings for words.
      if (piece[0] === ' ' && start > cursor && end < data.length) {
        if (performance.now() - sliceStart >= 8) await yieldSlice();
        if (cancelled()) return;
        continue;
      }
      if (start > cursor) append(node, data, cursor, start);
      if (whiteSpace === 'pre-line' && piece[0] === '\n') {
        pending = null;
        append(node, data, start, end);
      } else {
        if (pending) { pending.endNode = node; pending.endOffset = end; }
        else pending = { startNode: node, startOffset: start, endNode: node, endOffset: end };
      }
      cursor = end;
      if (performance.now() - sliceStart >= 8) await yieldSlice();
      if (cancelled()) return;
    }
    if (cursor < data.length) append(node, data, cursor, data.length);
  }
  async function flush() {
    if (length) {
      const text = chunks.join('');
      expression.lastIndex = 0;
      let match: RegExpExecArray | null;
      let first = 0;
      let last = 0;
      while ((match = expression.exec(text)) !== null) {
        while (runs[first].end <= match.index) first++;
        if (last < first) last = first;
        const end = match.index + match[0].length;
        while (runs[last].end < end) last++;
        const startRun = runs[first];
        const endRun = runs[last];
        const startOffset = startRun.startOffset + (startRun.collapsed ? 0 : match.index - startRun.start);
        const endOffset = endRun.collapsed ? endRun.endOffset : endRun.startOffset + end - endRun.start;
        // Streaming can replace or shorten a text node while this scan yields.
        if (startRun.startNode.isConnected && endRun.endNode.isConnected && startOffset <= startRun.startNode.length && endOffset <= endRun.endNode.length) {
          const range = document.createRange();
          range.setStart(startRun.startNode, startOffset);
          range.setEnd(endRun.endNode, endOffset);
          onMatch(range, validator(range));
        }
        if (performance.now() - sliceStart >= 8) await yieldSlice();
        if (cancelled()) return;
      }
    }
    chunks = [];
    length = 0;
    lastChar = '';
    runs = [];
    pending = null;
  }
  let node: Node | null;
  while ((node = walker.nextNode())) {
    const parent = node.parentNode;
    if (node instanceof Text) snapshots.set(node, { data: node.data, ordinal: ordinal++ });
    if (node instanceof HTMLBRElement) {
      if (blockOf(node)) { await flush(); block = null; }
    } else if (node instanceof Text && node.data) {
      const nextBlock = blockOf(node);
      if (nextBlock) {
        if (nextBlock !== block) { await flush(); block = nextBlock; }
        if (cancelled()) return false;
        const element = node.parentElement;
        if (element && node.isConnected && blockOf(node) === nextBlock) {
          const data = snapshots.get(node)!.data;
          await appendText(node, data, style(element).whiteSpace);
        }
      }
    }
    if (performance.now() - sliceStart >= 8) await yieldSlice();
    if (cancelled() || node.parentNode !== parent || !document.body.contains(node)) return false;
  }
  await flush();
  return !cancelled();
}
