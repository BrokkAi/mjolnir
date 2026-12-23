import { useEffect, useMemo, useState } from 'react';
import { ArrowLeftRight, ChevronDown, ChevronRight, Plus, ScanSearch } from 'lucide-react';
import type { ViewerTarget } from '@/api/types';
import { useSessionStore } from '@/stores/useSessionStore';
import { useUiStore } from '@/stores/useUiStore';
import { t } from '@/l10n';
import { bridge, type ConnectionState } from './bridge';
import { useDesktop } from './store';
import { TargetIcon, withElements } from './ui';

/** The connection state, read once: choosing another connection reloads the window. */
export function useConnections(): ConnectionState | null {
  const [state, setState] = useState<ConnectionState | null>(null);
  useEffect(() => {
    void bridge?.state().then(setState);
  }, []);
  return state;
}

interface Machine {
  id: string;
  label: string;
  targets: ViewerTarget[];
}

/**
 * The runtimes a session can be started on, by machine. A runtime Mjolnir
 * supplies by default whose engine this host does not have is left out, as
 * New session leaves it out: the person never asked for it.
 */
function machinesOf(targets: ViewerTarget[]): Machine[] {
  const machines = new Map<string, Machine>();
  for (const target of targets) {
    if (target.runtime_missing && target.default_candidate) continue;
    const id = target.machine ?? '';
    let machine = machines.get(id);
    if (!machine) {
      machine = { id, label: id === 'local' ? t('This computer') : id || t('Runtimes'), targets: [] };
      machines.set(id, machine);
    }
    machine.targets.push(target);
  }
  // This computer first, then the others by name.
  return [...machines.values()].sort((a, b) => Number(b.id === 'local') - Number(a.id === 'local') || a.label.localeCompare(b.label));
}

function StatusDot({ target }: { target: ViewerTarget }) {
  const tone = target.availability.status === 'available' ? 'bg-ok' : target.availability.status === 'missing' ? 'bg-danger' : 'border border-muted';
  return <span className={`size-1.5 shrink-0 rounded-full ${tone}`} aria-hidden />;
}

/**
 * Where this window's Mjolnir runs sessions, and the ways to change that: Add
 * machine puts another computer this Mjolnir can SSH to on the list, Detect
 * runtimes finds what this computer and every machine run now, and Switch
 * shows the sessions of Mjolnir on another computer in this window instead.
 */
export function WhereSessionsRun() {
  const targets = useSessionStore(state => state.meta?.targets);
  const noEngine = useSessionStore(state => state.meta?.no_container_engine ?? false);
  const folded = useDesktop(state => state.collapsed['group:where-sessions-run'] ?? false);
  const { setCollapsed } = useDesktop.getState();
  const connections = useConnections();
  const machines = useMemo(() => machinesOf(targets ?? []), [targets]);
  const active = connections?.connections.find(item => item.id === connections.activeId);
  const ui = () => useUiStore.getState();
  const runtimeCount = machines.reduce((count, machine) => count + machine.targets.length, 0);

  return (
    <section aria-label={t('Where sessions run')} className="max-h-[45%] shrink-0 overflow-y-auto border-t border-line pb-2">
      <button
        type="button"
        aria-expanded={!folded}
        onClick={() => setCollapsed('group:where-sessions-run', !folded)}
        className="sticky top-0 z-10 flex w-full items-center gap-1 bg-surface px-2 py-1.5 text-left text-[11px] font-semibold uppercase tracking-wide text-muted hover:text-fg"
      >
        {folded ? <ChevronRight size={11} /> : <ChevronDown size={11} />}
        <span>{t('Where sessions run')}</span>
        <span className="font-normal">{runtimeCount}</span>
      </button>
      {!folded && (
        <div className="flex flex-col gap-1.5 px-2 text-[12px]">
          {bridge && (
            <div className="flex items-center gap-1.5 text-[11px] text-muted">
              <span className="min-w-0 truncate">
                {withElements(t('Mjolnir on %s'), <span className="text-fg">{active && !active.local ? active.name : t('this computer')}</span>)}
              </span>
              <button
                type="button"
                onClick={() => useDesktop.getState().openModal({ kind: 'connections' })}
                title={t('Show the sessions of Mjolnir on another computer in this window')}
                className="ml-auto inline-flex shrink-0 items-center gap-1 rounded px-1.5 py-0.5 hover:bg-raised hover:text-fg"
              >
                <ArrowLeftRight size={11} aria-hidden /> {t('Switch…')}
              </button>
            </div>
          )}
          {machines.map(machine => (
            <div key={machine.id}>
              <h3 className="flex items-center gap-1.5 py-0.5 text-[11px] font-medium text-muted">
                <TargetIcon kind={machine.id === 'local' ? 'local' : 'ssh'} size={11} />
                {machine.label}
              </h3>
              <ul>
                {machine.targets.map(target => (
                  <li key={target.id}>
                    <button
                      type="button"
                      onClick={() => ui().navigate({ name: 'targets' })}
                      title={target.availability.status === 'missing' ? target.availability.reason : `${target.id} · ${target.kind}`}
                      className="flex w-full items-center gap-2 rounded py-0.5 pl-4 pr-1 text-left hover:bg-raised/60"
                    >
                      <StatusDot target={target} />
                      <span className="truncate text-fg/90">{target.id}</span>
                      <span className="ml-auto shrink-0 text-[11px] text-muted">
                        {target.availability.status === 'missing' ? t('unavailable') : target.kind}
                      </span>
                    </button>
                  </li>
                ))}
              </ul>
            </div>
          ))}
          {noEngine && (
            <p className="text-[11px] text-muted">{t('No Podman or Docker on this computer. Install one to run sessions in containers here.')}</p>
          )}
          <div className="flex flex-wrap gap-1.5 pt-0.5">
            <button
              type="button"
              onClick={() => ui().addMachine(ui().route)}
              title={t('Run sessions on another computer you can SSH to')}
              className="inline-flex h-7 items-center gap-1 rounded border border-line px-2 text-[12px] text-fg hover:bg-raised"
            >
              <Plus size={12} aria-hidden /> {t('Add machine')}
            </button>
            <button
              type="button"
              onClick={() => ui().detectRuntimes(ui().route)}
              title={t('Find what this computer and every machine can run now')}
              className="inline-flex h-7 items-center gap-1 rounded border border-line px-2 text-[12px] text-fg hover:bg-raised"
            >
              <ScanSearch size={12} aria-hidden /> {t('Detect runtimes')}
            </button>
          </div>
        </div>
      )}
    </section>
  );
}
