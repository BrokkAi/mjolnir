import type { DiffFile } from './diff';
import type { HighlightedFile } from './diffHighlight';

/** Owns the worker's single listener and only the visible requests in flight. */
export class DiffHighlightRequests {
  private nextId = 0;
  private readonly pending = new Map<number, (lines: HighlightedFile | null) => void>();
  private stopped = false;
  private readonly worker: Worker;

  constructor(worker: Worker) {
    this.worker = worker;
    worker.addEventListener('message', this.receive);
    worker.addEventListener('error', this.fail);
    worker.addEventListener('messageerror', this.fail);
  }

  private receive = (event: MessageEvent<{ id: number; lines: HighlightedFile | null }>) => {
    const callback = this.pending.get(event.data.id);
    if (!callback) return;
    this.pending.delete(event.data.id);
    callback(event.data.lines);
  };

  private fail = (event: Event) => {
    console.error('Diff highlighting worker failed', event);
    this.stopped = true;
    this.pending.clear();
  };

  request(file: DiffFile, callback: (lines: HighlightedFile | null) => void): () => void {
    if (this.stopped) return () => {};
    const id = ++this.nextId;
    this.pending.set(id, callback);
    try {
      this.worker.postMessage({ id, file });
    } catch (error) {
      this.pending.delete(id);
      console.error('Could not request diff highlighting', error);
    }
    return () => { this.pending.delete(id); };
  }

  dispose() {
    this.stopped = true;
    this.pending.clear();
    this.worker.removeEventListener('message', this.receive);
    this.worker.removeEventListener('error', this.fail);
    this.worker.removeEventListener('messageerror', this.fail);
    this.worker.terminate();
  }
}
