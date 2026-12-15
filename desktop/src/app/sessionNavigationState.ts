/** Freeze the visit order while Ctrl is held. The actual focused session
 * is the cursor, even when a requested switch couldn't be made. */
export class RecentSessions {
  private recent: string[] = [];
  private cycling = false;

  visit(id: string): void {
    if (this.cycling || this.recent[0] === id) return;
    this.recent = [id, ...this.recent.filter(other => other !== id)];
  }

  clear(): void {
    this.recent = [];
    this.cycling = false;
  }

  next(current: string | null, reverse: boolean, valid: (id: string) => boolean, eligible: (id: string) => boolean = () => true): string | null {
    if (current && valid(current)) this.visit(current);
    this.recent = this.recent.filter(valid);
    const count = this.recent.length;
    const index = current ? this.recent.indexOf(current) : -1;
    if (!count || (count === 1 && index >= 0)) return null;
    const direction = reverse ? -1 : 1;
    const candidates = index < 0 ? count : count - 1;
    for (let step = 1; step <= candidates; step++) {
      const at = index < 0 ? (step - 1) : (index + direction * step + count) % count;
      const id = this.recent[at];
      if (eligible(id)) {
        this.cycling = true;
        return id;
      }
    }
    return null;
  }

  finish(current: string | null): void {
    if (!this.cycling) return;
    this.cycling = false;
    if (current) this.visit(current);
  }
}
