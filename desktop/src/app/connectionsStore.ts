import { create } from 'zustand';
import { bridge, type Connection, type ConnectionState } from './bridge';
import { applyConnectionSnapshot } from './connectionState';

const useConnectionStore = create<{ state: ConnectionState | null }>(() => ({ state: null }));

if (bridge) {
  const receive = (incoming: ConnectionState) => {
    const current = useConnectionStore.getState().state;
    const state = applyConnectionSnapshot(current, incoming);
    if (state !== current) useConnectionStore.setState({ state });
  };
  bridge.onConnectionState(receive);
  void bridge.stateNow().then(receive);
}

export function useConnectionState(): ConnectionState | null {
  return useConnectionStore(store => store.state);
}

export function useActiveConnection(): Connection | undefined {
  return useConnectionStore(({ state }) => state?.connections.find(item => item.id === state.activeId));
}
