import { highlightFile } from './diffHighlight';
import type { DiffFile } from './diff';

self.onmessage = (event: MessageEvent<{ id: number; file: DiffFile }>) => {
  const { id, file } = event.data;
  try {
    self.postMessage({ id, lines: highlightFile(file) });
  } catch (error) {
    console.error('Could not highlight diff', error);
    self.postMessage({ id, lines: null });
  }
};
