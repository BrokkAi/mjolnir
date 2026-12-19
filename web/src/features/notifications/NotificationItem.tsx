// Lazy full-message loading shared by Priority rows.

import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { getNotificationMessage } from '../../api/client';
import type { NotificationMessageSelector } from '../../api/types';
import { MarkdownContent } from '../../components/MarkdownContent';
import { t, tf } from '../../l10n';

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

export function LazyMessage({
  sessionId,
  selector,
  summary = false,
  expanded = false,
}: {
  sessionId: string;
  selector: NotificationMessageSelector;
  summary?: boolean;
  expanded?: boolean;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const [visible, setVisible] = useState(!summary && typeof IntersectionObserver === 'undefined');
  useEffect(() => { if (expanded) setVisible(true); }, [expanded]);
  useEffect(() => {
    if (visible || !ref.current) return;
    if (typeof IntersectionObserver === 'undefined') return;
    const observer = new IntersectionObserver(entries => {
      if (entries.some(entry => entry.isIntersecting)) {
        setVisible(true);
        observer.disconnect();
      }
    });
    observer.observe(ref.current);
    return () => observer.disconnect();
  }, [visible]);
  const [text, setText] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [attempt, setAttempt] = useState(0);
  const selectorKey = JSON.stringify(selector);

  useEffect(() => {
    if (!visible) return;
    let cancelled = false;
    setText(null);
    setError(null);
    getNotificationMessage(sessionId, selector).then(
      answer => { if (!cancelled) setText(answer.text || ''); },
      failure => { if (!cancelled) setError(messageOf(failure)); },
    );
    return () => { cancelled = true; };
  }, [sessionId, selectorKey, attempt, visible]); // eslint-disable-line react-hooks/exhaustive-deps

  useLayoutEffect(() => {
    if (text !== null || error !== null) {
      ref.current?.dispatchEvent(new Event('activity-message-settled', { bubbles: true }));
    }
  }, [text, error]);

  const renderMessage = () => {
    if (!visible) return <div className="h-5" />;
    if (summary && !expanded && text !== null) return <MarkdownContent compact className="mt-1 line-clamp-2" text={text || t('Message not available.')} />;
    if (error) {
      return (
        <div className="mt-2 rounded-lg border border-danger/40 bg-danger/10 p-2">
          <p role="alert" className="break-words text-[13px] text-danger">
            {tf('Could not read the message: %s', error)}
          </p>
          <button
            type="button"
            onClick={() => setAttempt(value => value + 1)}
            className="mt-1 min-h-9 rounded border border-line bg-surface px-2 text-xs font-semibold text-fg"
          >
            {t('Retry')}
          </button>
        </div>
      );
    }
    if (text === null) {
      return (
        <p role="status" data-message-loading className="mt-2 text-[13px] text-muted">
          {t('Loading message…')}
        </p>
      );
    }
    return (
      <div className="mt-2 rounded-lg border border-line bg-bg p-3">
        <MarkdownContent text={text || t('Message not available.')} compact />
      </div>
    );
  };
  return <div ref={ref}>{renderMessage()}</div>;
}
