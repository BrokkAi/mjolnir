/** Split completed blocks without splitting fenced code or reference definitions. */
export function splitStreamingMarkdownBlocks(text: string): { stableBlocks: string[]; tail: string } {
  const stableBlocks: string[] = [];
  const lines = text.match(/[^\n]*\n|[^\n]+$/g) ?? [];
  let start = 0;
  let position = 0;
  let fence: { char: string; length: number } | undefined;
  let hasContent = false;
  let listBlock = false;
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const content = line.replace(/\r?\n$/, '');
    const marker = content.match(/^ {0,3}(`{3,}|~{3,})(.*)$/);
    if (fence) {
      if (marker && marker[1][0] === fence.char && marker[1].length >= fence.length && /^\s*$/.test(marker[2])) fence = undefined;
    } else {
      if (/^ {0,3}\[[^\]]+\]:/.test(content)) return { stableBlocks: [], tail: text };
      if (!hasContent && content.trim()) listBlock = /^ {0,3}(?:[-+*]|\d+[.)])\s/.test(content);
      if (marker && !(marker[1][0] === '`' && marker[2].includes('`'))) fence = { char: marker[1][0], length: marker[1].length };
      else if (/^\s*$/.test(content) && line.endsWith('\n') && i + 1 < lines.length) {
        const end = position + line.length;
        const next = lines[i + 1] ?? '';
        // Wait until the next non-blank line arrives so loose lists and indented continuations stay together.
        if (next.trim() !== '' && !/^(?: {4}|\t)/.test(next) && !(listBlock && /^(?: {2,}|\t| {0,3}(?:[-+*]|\d+[.)])\s)/.test(next))) {
          if (hasContent) stableBlocks.push(text.slice(start, end));
          start = end;
          hasContent = false;
          listBlock = false;
        }
      }
    }
    if (content.trim()) hasContent = true;
    position += line.length;
  }
  return { stableBlocks, tail: text.slice(start) };
}
