// Titles and Back targets for routes. The shell asks here so no screen
// repeats the mapping.

import { sessionTitle } from '../../api/types';
import type { SessionRow } from '../../api/types';
import { t } from '../../l10n';
import type { Route } from '../../stores/useUiStore';

type RowById = (id: string) => SessionRow | undefined;

export function routeTitle(route: Route, rowById: RowById): string {
  switch (route.name) {
    case 'priority':
      return t('Priority');
    case 'workspace':
      if (route.subagentParentId) return route.childKind === 'reviewer' ? t('Reviewers') : t('Sub-agents');
      return t('Workspaces');
    case 'conversation':
      return sessionTitle(rowById(route.sessionId), t('Conversation'));
    case 'new':
      return t('New session');
    case 'resume':
      return t('Resume');
    case 'move':
      return t('Move session');
    case 'targets':
      return t('Targets');
    case 'usage':
      return t('Usage Dashboard');
    case 'quota':
      return t('Quota');
    case 'settings':
      return t('Settings');
  }
}

/** Where Back goes from a screen that is not top-level. */
export function parentRoute(route: Route, rowById: RowById): Route {
  switch (route.name) {
    case 'conversation': {
      if (route.from === 'priority') return { name: 'priority' };
      if (route.subagentParentId) {
        return { name: 'workspace', subagentParentId: route.subagentParentId, childKind: route.childKind };
      }
      return { name: 'workspace', workspaceId: rowById(route.sessionId)?.workspace_id };
    }
    case 'new':
    case 'resume':
    case 'move':
      if (route.name === 'resume' && route.from === 'priority') return { name: 'priority' };
      return { name: 'workspace', workspaceId: route.workspaceId };
    case 'settings':
      return route.path.length ? { name: 'settings', path: route.path.slice(0, -1) } : { name: 'workspace' };
    case 'workspace':
      if (route.subagentParentId) {
        return { name: 'conversation', sessionId: route.subagentParentId };
      }
      return { name: 'workspace' };
    default:
      return { name: 'workspace' };
  }
}
