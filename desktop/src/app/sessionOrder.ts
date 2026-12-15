// Session list ordering, matching the TUI's CompareByCreation: oldest first
// by created_at, with an unreadable timestamp last and the session id as a
// deterministic tiebreak.

export interface CreationOrdered {
  id: string;
  created_at: string;
}

function creationSeconds(createdAt: string): number | undefined {
  const millis = Date.parse(createdAt);
  if (!Number.isFinite(millis)) return undefined;
  return Math.floor(millis / 1000);
}

export function compareSessionCreation(a: CreationOrdered, b: CreationOrdered): number {
  const left = creationSeconds(a.created_at);
  const right = creationSeconds(b.created_at);
  if ((left === undefined) !== (right === undefined)) return left === undefined ? 1 : -1;
  if (left !== undefined && right !== undefined && left !== right) return left - right;
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
}
