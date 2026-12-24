export interface PriorityTarget {
  tab: 'activity' | 'notifications' | null;
  decisionId: string | null;
}

export type DeepLinkTarget =
  | { kind: 'session'; sessionId: string }
  | ({ kind: 'priority' } & PriorityTarget);

export function validLinkId(id: unknown): id is string {
  return typeof id === 'string' && /^[A-Za-z0-9_-]+$/.test(id);
}

function priorityTarget(tab: PriorityTarget['tab'] = null, decisionId: string | null = null): DeepLinkTarget {
  return { kind: 'priority', tab, decisionId };
}

export function parseDeepLink(link: string | undefined): DeepLinkTarget | null {
  if (!link) return null;

  let url: URL;
  try {
    url = new URL(link);
  } catch {
    return null;
  }
  if (url.protocol !== 'mjolnir:' || url.username || url.password || url.port) return null;

  const path = url.pathname.replace(/\/+$/, '').split('/').slice(1);

  switch (url.host.toLowerCase()) {
    case 'session':
      return path.length === 1 && validLinkId(path[0]) ? { kind: 'session', sessionId: path[0] } : null;
    case 'priority':
      if (path.length === 0) return priorityTarget();
      if (path.length === 1 && path[0] === 'activity') return priorityTarget('activity');
      if (path.length === 1 && path[0] === 'decisions') return priorityTarget('notifications');
      if (path.length === 2 && path[0] === 'decisions' && validLinkId(path[1])) return priorityTarget('notifications', path[1]);
      return null;
    case 'notifications':
      return path.length === 0 ? priorityTarget() : null;
    case 'decisions':
      return path.length === 0 ? priorityTarget('notifications') : null;
    case 'decision':
      return path.length === 1 && validLinkId(path[0]) ? priorityTarget('notifications', path[0]) : null;
    default:
      return null;
  }
}
