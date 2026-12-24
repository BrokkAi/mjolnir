// Where New session and Resume start. Both belong to a workspace, and a fresh
// install has none, so the first use makes one rather than sending the person
// to the command line. The terminal dashboard does the same on its first run.

import { apiFetch } from '@/api/client';
import type { ViewerWorkspace } from '@/api/types';
import { describeError } from '@/features/conversation/format';
import { tf } from '@/l10n';
import { selectedWorkspaceId } from '@/stores/selectors';
import { selectSessionRow, useSessionStore } from '@/stores/useSessionStore';
import { useUiStore } from '@/stores/useUiStore';
import { focusedRoute } from './sessionNavigation';

// The name the terminal dashboard falls back to when the directory it runs in
// cannot name one. Stored as written, so it stays English. The daemon treats a
// name as the identity of a workspace, so creating this one twice returns the
// same workspace.
const FIRST_WORKSPACE_NAME = 'workspace';

let creating: Promise<string> | null = null;

/** One creation at a time: a second click joins the one in flight. */
function createFirstWorkspace(): Promise<string> {
  creating ??= apiFetch<{ workspace: ViewerWorkspace }>('/api/v1/workspaces', {
    method: 'POST',
    json: { name: FIRST_WORKSPACE_NAME },
  })
    .then(created => created.workspace.id)
    .finally(() => {
      creating = null;
    });
  return creating;
}

/** Open the New session or Resume screen in the workspace the person is working in, making the first workspace when there is none. */
export function openNewSession(screen: 'new' | 'resume'): void {
  const state = useSessionStore.getState();
  const { meta } = state;
  const workspaceId = selectedWorkspaceId(focusedRoute(), meta?.workspaces ?? [], id => selectSessionRow(state, id));
  if (workspaceId) {
    useUiStore.getState().navigate({ name: screen, workspaceId });
    return;
  }
  createFirstWorkspace().then(
    id => useUiStore.getState().navigate({ name: screen, workspaceId: id }),
    error => useUiStore.getState().pushToast('error', tf('Could not create a workspace: %s', describeError(error))),
  );
}
