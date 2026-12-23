import type { ConnectionState } from '../../electron/connections.ts';

export const LOCAL_ID = 'local';

// An IPC seed can arrive after a newer change notification.
export function applyConnectionSnapshot(current: ConnectionState | null, incoming: ConnectionState): ConnectionState {
  return current && incoming.revision <= current.revision ? current : incoming;
}
