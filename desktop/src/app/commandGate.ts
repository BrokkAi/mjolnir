export type DesktopModal =
  | { kind: 'palette' }
  | { kind: 'connections' }
  | { kind: 'phone' }
  | { kind: 'shortcuts' }
  | { kind: 'push-branch'; sessionId: string };

export interface CommandContext {
  signedIn: boolean;
  loaded: boolean;
  away: boolean;
  modal: DesktopModal | null;
  sessionMenuOpen: boolean;
  webLayersOpen: boolean;
  domModalOpen: boolean;
}

export type CommandDisposition = 'run' | 'close-modal' | 'ignore';

export function commandDisposition(command: string, ctx: CommandContext): CommandDisposition {
  if (!ctx.signedIn || !ctx.loaded) return 'ignore';
  if (command === 'end-afk') return 'run';
  if (ctx.away || ctx.sessionMenuOpen || ctx.webLayersOpen) return 'ignore';
  if (ctx.modal) {
    if ((command === 'palette' || command === 'shortcuts') && command === ctx.modal.kind) return 'close-modal';
    return 'ignore';
  }
  return ctx.domModalOpen ? 'ignore' : 'run';
}
