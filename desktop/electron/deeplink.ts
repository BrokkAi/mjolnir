export type DeepLinkTarget =
  | { kind: 'session'; sessionId: string }
  | { kind: 'priority'; tab: 'activity' | 'notifications' | null; decisionId: string | null };

const VALID_ID = /^[A-Za-z0-9_-]+$/;

function priorityTarget(tab: 'activity' | 'notifications' | null = null, decisionId: string | null = null): DeepLinkTarget {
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
  const validId = (id: string | undefined): id is string => id !== undefined && VALID_ID.test(id);

  switch (url.host.toLowerCase()) {
    case 'session':
      return path.length === 1 && validId(path[0]) ? { kind: 'session', sessionId: path[0] } : null;
    case 'priority':
      if (path.length === 0) return priorityTarget();
      if (path.length === 1 && path[0] === 'activity') return priorityTarget('activity');
      if (path.length === 1 && path[0] === 'decisions') return priorityTarget('notifications');
      if (path.length === 2 && path[0] === 'decisions' && validId(path[1])) return priorityTarget('notifications', path[1]);
      return null;
    case 'notifications':
      return path.length === 0 ? priorityTarget() : null;
    case 'decisions':
      return path.length === 0 ? priorityTarget('notifications') : null;
    case 'decision':
      return path.length === 1 && validId(path[0]) ? priorityTarget('notifications', path[0]) : null;
    default:
      return null;
  }
}
