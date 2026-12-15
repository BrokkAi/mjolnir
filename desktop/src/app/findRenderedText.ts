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
export async function findRenderedText(query: string, bar: HTMLElement, cancelled: () => boolean): Promise<Range[]> {
  if (!query || cancelled()) return [];
  const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT);
  const styles = new Map<Element, CSSStyleDeclaration>();
  const style = (element: Element) => {
    let value = styles.get(element);
    if (!value) { value = getComputedStyle(element); styles.set(element, value); }
    return value;
  };
  const blockOf = (node: Node): Element | null => {
    let block: Element | null = null;
    for (let element = node instanceof Element ? node : node.parentElement; element; element = element.parentElement) {
      if (element === bar || element instanceof HTMLInputElement || element instanceof HTMLTextAreaElement || element instanceof HTMLSelectElement || element.hasAttribute('hidden') || element.classList.contains('sr-only')) return null;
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
  const matches: Range[] = [];
  let block: Element | null = null;
  let text = '';
  let runs: TextRun[] = [];
  let pending: { startNode: Text; startOffset: number; endNode: Text; endOffset: number } | null = null;
  let sliceStart = performance.now();
  async function yieldIfNeeded() {
    if (performance.now() - sliceStart < 8) return;
    await new Promise<void>(resolve => setTimeout(resolve, 0));
    sliceStart = performance.now();
  }
  function append(node: Text, start: number, end: number) {
    if (pending && text && !text.endsWith('\n')) {
      runs.push({ start: text.length, end: text.length + 1, ...pending, collapsed: true });
      text += ' ';
    }
    pending = null;
    runs.push({ start: text.length, end: text.length + end - start, startNode: node, startOffset: start, endNode: node, endOffset: end, collapsed: false });
    text += node.data.slice(start, end);
  }
  async function appendText(node: Text) {
    const whiteSpace = style(node.parentElement!).whiteSpace;
    if (whiteSpace === 'pre' || whiteSpace === 'pre-wrap' || whiteSpace === 'break-spaces') {
      append(node, 0, node.length);
      return;
    }
    // In pre-line, line breaks remain visible but the other whitespace folds.
    const pieces = whiteSpace === 'pre-line' ? /[ \t\r\f]+|\n|[^ \t\r\n\f]+/g : /[ \t\r\n\f]+|[^ \t\r\n\f]+/g;
    let piece: RegExpExecArray | null;
    while ((piece = pieces.exec(node.data)) !== null) {
      const start = piece.index;
      const end = start + piece[0].length;
      if (whiteSpace === 'pre-line' && piece[0] === '\n') {
        pending = null;
        append(node, start, end);
      } else if (/^[ \t\r\n\f]/.test(piece[0])) {
        if (pending) { pending.endNode = node; pending.endOffset = end; }
        else pending = { startNode: node, startOffset: start, endNode: node, endOffset: end };
      } else {
        append(node, start, end);
      }
      await yieldIfNeeded();
      if (cancelled()) return;
    }
  }
  async function flush() {
    if (text) {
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
          matches.push(range);
        }
        await yieldIfNeeded();
        if (cancelled()) return;
      }
    }
    text = '';
    runs = [];
    pending = null;
  }
  let node: Node | null;
  while ((node = walker.nextNode())) {
    if (node instanceof HTMLBRElement) {
      if (blockOf(node)) { await flush(); block = null; }
    } else if (node instanceof Text && node.data) {
      const nextBlock = blockOf(node);
      if (nextBlock) {
        if (nextBlock !== block) { await flush(); block = nextBlock; }
        if (cancelled()) return [];
        await appendText(node);
      }
    }
    await yieldIfNeeded();
    if (cancelled()) return [];
  }
  await flush();
  return cancelled() ? [] : matches;
}
