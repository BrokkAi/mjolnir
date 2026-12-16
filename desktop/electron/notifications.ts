import { randomBytes } from 'node:crypto';
import type { Notification as NativeNotification, NotificationConstructorOptions } from 'electron';
import type { DeepLinkTarget } from './deeplink.ts';
import type { NotificationDismissal } from '../../web/src/api/types.ts';
import type { AttentionContext, TrayTarget } from './attentionContext.ts';
export type { AttentionContext } from './attentionContext.ts';
export interface OfferedDismissal { target: NotificationDismissal; card: boolean }

export type NotificationIntent =
  | { kind: 'accept'; sessionId: string; decisionId: string; optionId: string }
  | { kind: 'reply'; sessionId: string; decisionId: string; text: string }
  | { kind: 'dismiss-decision'; sessionId: string; decisionId: string }
  | { kind: 'dismiss-session'; sessionId: string; dismissal: OfferedDismissal }
  | { kind: 'mute'; sessionId: string };

export interface NotificationOffer {
  context: AttentionContext;
  incarnation: string;
  target: DeepLinkTarget;
  category: 'decision' | 'ready' | 'completed';
  title: string;
  body: string;
  silent: boolean;
  sessionId: string;
  dismissal?: OfferedDismissal;
  canMute?: boolean;
  decision?: { decisionId: string; recommendedOptionId?: string; canReply: boolean; canDismiss?: boolean };
}

export type DesktopNotification = Omit<NotificationOffer, 'silent'> & { foregroundRelevant: boolean };
export type NotificationAction = { context: AttentionContext; incarnation: string; intent: NotificationIntent };

export interface NotificationLabels {
  urgentDecisions: string;
  readyForInput: string;
  completedSessions: string;
  acceptRecommendation: string;
  dismiss: string;
  muteSession: string;
  reply: string;
}

interface NotificationAPI {
  new(options: NotificationConstructorOptions): NativeNotification;
  isSupported(): boolean;
  getHistory(): Promise<NativeNotification[]>;
  remove(ids: string | string[]): void;
}

interface NotificationCallbacks {
  onOpen(connectionId: string, target: DeepLinkTarget): void;
  onAction(context: AttentionContext, incarnation: string, intent: NotificationIntent): void;
  onError(error: string): void;
}

interface Entry {
  connectionId: string;
  native: NativeNotification;
}

const ID_PREFIX = 'mj2-';

function notificationKey(connectionId: string, sessionId: string, decisionId?: string): string {
  return JSON.stringify([connectionId, sessionId, decisionId]);
}

// Windows toast tags are short; each offer needs a new native identity so an
// old Action Center activation cannot address its replacement.
function notificationId(): string {
  return ID_PREFIX + randomBytes(6).toString('hex');
}

export class NotificationManager {
  private readonly entries = new Map<string, Entry>();

  private readonly api: NotificationAPI;
  private readonly platform: NodeJS.Platform;
  private readonly labels: () => NotificationLabels;
  private readonly callbacks: NotificationCallbacks;

  private constructor(api: NotificationAPI, platform: NodeJS.Platform, labels: () => NotificationLabels, callbacks: NotificationCallbacks) {
    this.api = api;
    this.platform = platform;
    this.labels = labels;
    this.callbacks = callbacks;
  }

  // Old native notifications cannot safely recover their action metadata after a
  // restart. Remove our macOS history before allowing new offers. Windows has no
  // history enumeration in Electron; old activations have no live callback.
  static async create(api: NotificationAPI, platform: NodeJS.Platform, labels: () => NotificationLabels, callbacks: NotificationCallbacks): Promise<NotificationManager> {
    if (platform === 'darwin' && api.isSupported()) {
      const history = await api.getHistory();
      const ids = history.map(item => item.id).filter(id => id.startsWith(ID_PREFIX));
      if (ids.length) api.remove(ids);
    }
    return new NotificationManager(api, platform, labels, callbacks);
  }

  offer(offer: NotificationOffer): void {
    if (!this.api.isSupported()) return;
    const context = { ...offer.context };
    const incarnation = offer.incarnation;
    const sessionId = offer.sessionId;
    const key = notificationKey(context.connectionId, sessionId, offer.decision?.decisionId);
    const previous = this.entries.get(key);
    // Invalidate before close: some platforms emit close synchronously.
    this.entries.delete(key);
    previous?.native.close();

    const labels = this.labels();
    const actions: { label: string; intent: NotificationIntent }[] = [];
    const decision = offer.decision ? { ...offer.decision } : undefined;
    if (sessionId && decision?.recommendedOptionId) actions.push({ label: labels.acceptRecommendation, intent: { kind: 'accept', sessionId, decisionId: decision.decisionId, optionId: decision.recommendedOptionId } });
    if (sessionId && decision?.canDismiss) actions.push({ label: labels.dismiss, intent: { kind: 'dismiss-decision', sessionId, decisionId: decision.decisionId } });
    if (!decision && offer.dismissal && sessionId) actions.push({ label: labels.dismiss, intent: { kind: 'dismiss-session', sessionId, dismissal: structuredClone(offer.dismissal) } });
    if (offer.canMute && offer.sessionId) actions.push({ label: labels.muteSession, intent: { kind: 'mute', sessionId: offer.sessionId } });
    const hasReply = Boolean(sessionId && decision?.canReply && (this.platform === 'darwin' || this.platform === 'win32'));
    // macOS ignores all but the first action when inline reply is present.
    const visibleActions = this.platform === 'darwin' && hasReply ? actions.slice(0, 1) : actions;
    const groupTitle = offer.category === 'decision' ? labels.urgentDecisions : offer.category === 'ready' ? labels.readyForInput : labels.completedSessions;
    const native = new this.api({
      id: notificationId(), groupId: `mj-${offer.category}`, groupTitle,
      title: offer.title.slice(0, 120), body: offer.body.slice(0, 400), silent: offer.silent,
      actions: visibleActions.map(action => ({ type: 'button', text: action.label })),
      hasReply, replyPlaceholder: hasReply ? labels.reply : undefined,
    });
    const entry: Entry = { connectionId: context.connectionId, native };
    this.entries.set(key, entry);
    const current = () => this.entries.get(key) === entry;
    const target = { ...offer.target };
    let actionAvailable = true;
    const dispatch = (intent: NotificationIntent) => {
      if (!current() || !actionAvailable) return;
      actionAvailable = false;
      this.callbacks.onAction(context, incarnation, intent);
    };
    native.on('click', () => {
      if (current()) this.callbacks.onOpen(entry.connectionId, target);
    });
    native.on('action', details => {
      const intent = visibleActions[details.actionIndex]?.intent;
      if (intent) dispatch(intent);
    });
    native.on('reply', details => {
      if (hasReply && decision && details.reply.trim()) {
        dispatch({ kind: 'reply', sessionId, decisionId: decision.decisionId, text: details.reply });
      }
    });
    // A timed-out Windows toast remains actionable in Action Center.
    native.on('close', details => {
      if (current() && details.reason === 'userCanceled') this.entries.delete(key);
    });
    native.on('failed', (_event, error) => {
      if (!current()) return;
      this.entries.delete(key);
      this.callbacks.onError(error);
    });
    native.show();
  }

  // Some hosts never report close. Release resolved notices when we have
  // a live snapshot for their daemon, keeping other daemons' clicks intact.
  retain(connectionId: string, waiting: readonly TrayTarget[]): void {
    if (!this.entries.size) return;
    const live = new Set(waiting.map(item => notificationKey(connectionId, item.sessionId, item.decisionId)));
    for (const [key, entry] of this.entries) {
      if (entry.connectionId !== connectionId || live.has(key)) continue;
      this.entries.delete(key);
      entry.native.close();
    }
  }

  clearConnection(connectionId: string): void {
    this.retain(connectionId, []);
  }

  dispose(): void {
    const entries = [...this.entries.values()];
    this.entries.clear();
    for (const entry of entries) entry.native.close();
  }
}
