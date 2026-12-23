import { useEffect, useLayoutEffect, useRef, useState, type ReactNode, type RefObject } from 'react';
import { operatorAwayShown } from '@/features/notifications/operatorPresence';

const FOCUSABLE =
  'button:not([disabled]), a[href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

/**
 * Capture the focused element during render (before React commits `inert`
 * onto underlying surfaces or runs `autoFocus`), ensure focus enters `panel`,
 * and restore it synchronously on unmount.
 */
export function useModalFocus(panel: RefObject<HTMLElement | null>): void {
  const [opener] = useState(() => document.activeElement instanceof HTMLElement ? document.activeElement : null);
  useLayoutEffect(() => {
    const dialog = panel.current;
    if (!dialog) return;
    if (!dialog.contains(document.activeElement)) dialog.focus();
    return () => {
      if (opener?.isConnected && (!document.activeElement || document.activeElement === document.body || dialog.contains(document.activeElement))) {
        opener.focus({ preventScroll: true });
      }
    };
  }, [opener, panel]);
}

export function DesktopModal({ label, onClose, className, top = 'pt-[10vh]', children }: {
  label: string;
  onClose: () => void;
  className?: string;
  top?: string;
  children: ReactNode;
}) {
  const panel = useRef<HTMLDivElement>(null);
  const closeRef = useRef(onClose);
  closeRef.current = onClose;
  useModalFocus(panel);

  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (operatorAwayShown() || event.isComposing || event.keyCode === 229) return;
      if (event.key === 'Escape') {
        event.preventDefault();
        event.stopPropagation();
        closeRef.current();
        return;
      }
      if (event.key !== 'Tab' || !panel.current) return;
      const items = Array.from(panel.current.querySelectorAll<HTMLElement>(FOCUSABLE)).filter(item => item.tabIndex >= 0);
      const index = items.findIndex(item => item === document.activeElement);
      if (index < 0 || index === (event.shiftKey ? 0 : items.length - 1)) {
        event.preventDefault();
        (event.shiftKey ? items.at(-1) : items[0])?.focus();
      }
    };
    window.addEventListener('keydown', onKey, true);
    return () => window.removeEventListener('keydown', onKey, true);
  }, []);

  return (
    <div className={`no-drag fixed inset-0 z-[60] flex justify-center bg-black/40 ${top}`} onMouseDown={onClose}>
      <div
        ref={panel}
        role="dialog"
        aria-modal="true"
        aria-label={label}
        tabIndex={-1}
        className={`h-fit max-w-[calc(100vw-2rem)] rounded-lg border border-line bg-surface shadow-2xl outline-none ${className ?? ''}`}
        onMouseDown={event => event.stopPropagation()}
      >
        {children}
      </div>
    </div>
  );
}
