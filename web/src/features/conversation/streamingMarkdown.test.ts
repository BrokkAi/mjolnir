import { describe, expect, it } from 'vitest';
import { splitStreamingMarkdownBlocks } from './streamingMarkdown';

describe('splitStreamingMarkdownBlocks', () => {
  it.each([
    ['> ```js\n> const a = 1;\n\n> const b = 2;\n> ```\n\nend', ['> ```js\n> const a = 1;\n\n> const b = 2;\n> ```\n\n'], 'end'],
    ['- item\n    ```js\n    a\n\n    b\n    ```\n\nend', ['- item\n    ```js\n    a\n\n    b\n    ```\n\n'], 'end'],
    ['> ```\n> code\nprose\n\nnext', ['> ```\n> code\nprose\n\n'], 'next'],
    ['first\n\nsecond', ['first\n\n'], 'second'],
    ['```\na\n\nb\n```\n\nend', ['```\na\n\nb\n```\n\n'], 'end'],
    ['~~~~\na\n\n~~~\nb\n~~~~\n\nx', ['~~~~\na\n\n~~~\nb\n~~~~\n\n'], 'x'],
    ['````\n```\n\n````\n\nx', ['````\n```\n\n````\n\n'], 'x'],
    ['| a | b |\n|---|---|\n| c | d |\n\nx', ['| a | b |\n|---|---|\n| c | d |\n\n'], 'x'],
    ['- a\n\n- b\n\nx', ['- a\n\n- b\n\n'], 'x'],
    ['- a\n\n    continued\n\nx', ['- a\n\n    continued\n\n'], 'x'],
    ['- a\n- b\n\nx', ['- a\n- b\n\n'], 'x'],
  ])('splits complete blocks', (text, stableBlocks, tail) => {
    expect(splitStreamingMarkdownBlocks(text)).toEqual({ stableBlocks, tail });
  });
  it('falls back for reference definitions outside fences', () => {
    const text = 'hello [x]\n\n[x]: /url\n';
    expect(splitStreamingMarkdownBlocks(text)).toEqual({ stableBlocks: [], tail: text });
  });
});
