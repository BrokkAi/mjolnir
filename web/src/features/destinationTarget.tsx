import { tf } from '../l10n';
import type { ViewerTarget } from '../api/types';

/**
 * The target a Move or Resume form sends a session to, and what the form may
 * do with the session's attached directories there.
 *
 * The live snapshot lists only enabled targets, while a session's compatible
 * targets come from every configured one, so a chosen target can be missing
 * from it (#3053). A missing target is unresolved: the form offers no edits
 * and names no container settings, so the daemon keeps the saved ones or
 * refuses the target with its own reason.
 */
export type Destination =
  | {
    directories: 'unresolved';
    target?: undefined;
    /** The snapshot has loaded and does not list the chosen target. */
    unlisted: boolean;
  }
  | {
    /**
     * `none`: a bare target attaches no directories; the saved ones stay for a later container.
     * `remove-only`: a Nitro sandbox attaches none either, but the session keeps its saved ones for
     * a later container, so they can only be removed.
     * `editable`: the target attaches directories.
     */
    directories: 'none' | 'remove-only' | 'editable';
    target: ViewerTarget;
  };

/** `targets` is the snapshot's list, or undefined until the snapshot loads. */
export function destinationOf(targets: readonly ViewerTarget[] | undefined, targetId: string): Destination {
  const target = targets?.find(item => item.id === targetId);
  if (!target) return { directories: 'unresolved', unlisted: !!targets && !!targetId };
  if (target.requires_project_directory) return { directories: 'none', target };
  return { directories: target.offers_attached_directories ? 'editable' : 'remove-only', target };
}

/** Says why the form offers no container settings for a target the snapshot does not list. */
export function UnlistedDestination({ destination, targetId }: { destination: Destination; targetId: string }) {
  if (destination.directories !== 'unresolved' || !destination.unlisted) return null;
  return (
    <p className="whitespace-pre-wrap break-words text-xs text-muted">
      {tf('%s is not among the enabled targets, so its container size and attached directories cannot be changed here.', targetId)}
    </p>
  );
}
