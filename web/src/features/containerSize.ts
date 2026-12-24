import { t, tf, tn } from '../l10n';
import type { ContainerSizeSource, HostContainerSize, SessionResourceAllocation, ViewerTarget } from '../api/types';
import { GIB, displayGiB, displayGiBLimit, formatGiB, parseGiB } from './gib';

export const MIN_CPUS = 2;
export const MIN_MEMORY_GIB = 4;

/** The CPU and memory fields of one target, holding a size the user typed. */
export interface SizeEdit {
  targetId: string;
  cpu: string;
  memory: string;
}

export function sizeFields(targetId: string, size?: HostContainerSize): SizeEdit {
  return { targetId, cpu: size ? String(size.cpus) : '', memory: size ? formatGiB(size.memory_bytes) : '' };
}

export function containerSizeOf(allocation?: SessionResourceAllocation | null): HostContainerSize | undefined {
  return allocation?.kind === 'container'
    ? { cpus: allocation.cpus, memory_bytes: allocation.memory_bytes }
    : undefined;
}

/** The most one container on `target` may have: its host's totals, when known. */
export function hostTotals(target?: ViewerTarget): HostContainerSize | undefined {
  return target?.container_capacity?.total ?? target?.container_host_limits;
}

/**
 * The size a new container on `target` gets when the launch names none, for display only: the daemon
 * decides it at launch. `projectSize` is the size the project configures.
 */
export function defaultContainerSize(
  target?: ViewerTarget,
  projectSize?: HostContainerSize,
): { size: HostContainerSize; source: ContainerSizeSource } | undefined {
  const own = containerSizeOf(target?.default_resource_allocation);
  if (!own) return undefined;
  if (!projectSize) return { size: own, source: target?.default_container_size_source ?? 'baseline' };
  const limit = hostTotals(target);
  return {
    size: {
      cpus: Math.min(projectSize.cpus, limit?.cpus ?? Infinity),
      memory_bytes: Math.min(projectSize.memory_bytes, limit?.memory_bytes ?? Infinity),
    },
    source: 'bundle',
  };
}

const SOURCE_NOTE: Record<ContainerSizeSource, () => string> = {
  bundle: () => t("This is the project's default size."),
  target: () => t("This is the target's default size."),
  remembered: () => t('This is the size saved for this host.'),
  baseline: () => t("This is Mjolnir's default size."),
};

export function defaultSizeNote(source: ContainerSizeSource): string {
  return SOURCE_NOTE[source]();
}

/** Why `size` is too small for a new container; empty when it is not. */
function belowMinimum(size: HostContainerSize): string {
  if (size.cpus < MIN_CPUS) return tf('CPU must be a whole number of at least %d.', MIN_CPUS);
  if (size.memory_bytes < MIN_MEMORY_GIB * GIB) {
    return tf('Memory must be at least %s GiB.', displayGiB(MIN_MEMORY_GIB * GIB));
  }
  return '';
}

/**
 * The size typed into the fields, or why `target` cannot have it. `exempt` is what the daemon accepts
 * below the minimum for a new container: any size for a session that is moved or resumed, and only the
 * session's recorded size when its container settings are saved.
 */
export function readSizeEdit(
  edit: SizeEdit,
  target?: ViewerTarget,
  exempt?: HostContainerSize | 'any',
): { size?: HostContainerSize; error: string } {
  const cpus = Number(edit.cpu);
  if (!Number.isInteger(cpus) || cpus < 1) {
    return { error: tf('CPU must be a whole number of at least %d.', exempt === 'any' ? 1 : MIN_CPUS) };
  }
  const limit = hostTotals(target);
  const memory = parseGiB(edit.memory);
  if (memory === null) return { error: t('Memory must be a positive number of GiB.') };
  const size = { cpus, memory_bytes: memory };
  const allowedBelowMinimum =
    exempt === 'any' || (exempt?.cpus === cpus && exempt.memory_bytes === memory);
  const tooSmall = allowedBelowMinimum ? '' : belowMinimum(size);
  if (tooSmall) return { error: tooSmall };
  if (limit && cpus > limit.cpus) {
    return {
      error: tn(limit.cpus, 'CPU exceeds the %d CPU on this host.', 'CPU exceeds the %d CPUs on this host.', limit.cpus),
    };
  }
  if (limit && memory > limit.memory_bytes) {
    return { error: tf('Memory exceeds the %s GiB on this host.', displayGiBLimit(limit.memory_bytes)) };
  }
  return { size, error: '' };
}

/** Why the daemon would refuse a new container of `size` on `target` now; empty when it would not. */
export function newContainerRefusal(size: HostContainerSize, target?: ViewerTarget): string {
  const tooSmall = belowMinimum(size);
  if (tooSmall) return tooSmall;
  const capacity = target?.container_capacity;
  if (!capacity || !target?.container_memory_hard_limit_reason) return '';
  if (!capacity.complete) {
    return t('Mjolnir cannot compute the RAM left on this host because a live container has no recorded size.');
  }
  return size.memory_bytes > capacity.remaining.memory_bytes
    ? tf('This host has %s GiB of RAM left; choose less.', displayGiBLimit(capacity.remaining.memory_bytes))
    : '';
}
