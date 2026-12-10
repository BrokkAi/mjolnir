import { createContext, useContext, useEffect, useState, type ReactNode } from 'react';
import { activeLocale } from '../../l10n';

const TranscriptDay = createContext<string | null>(null);
const clockOptions = { hour: '2-digit', minute: '2-digit' } as const;

export function TranscriptDayProvider({ children }: { children: ReactNode }) {
  const [day, setDay] = useState(() => new Date().toDateString());
  useEffect(() => {
    let timer: ReturnType<typeof setTimeout>;
    function updateDay() {
      clearTimeout(timer);
      const now = new Date();
      setDay(now.toDateString());
      const midnight = new Date(now);
      midnight.setHours(24, 0, 0, 0);
      timer = setTimeout(updateDay, midnight.getTime() - now.getTime());
    }
    updateDay();
    document.addEventListener('visibilitychange', updateDay);
    return () => {
      clearTimeout(timer);
      document.removeEventListener('visibilitychange', updateDay);
    };
  }, []);
  return <TranscriptDay.Provider value={day}>{children}</TranscriptDay.Provider>;
}

export function TranscriptTimestamp({ ms, className = 'shrink-0 tabular-nums' }: {
  ms: number | null | undefined;
  className?: string;
}) {
  const today = useContext(TranscriptDay) ?? new Date().toDateString();
  if (ms == null) return null;
  const time = new Date(ms);
  if (!Number.isFinite(time.getTime())) return null;
  const text = time.toDateString() === today
    ? time.toLocaleTimeString(activeLocale(), clockOptions)
    : time.toLocaleString(activeLocale(), { year: 'numeric', month: 'short', day: 'numeric', ...clockOptions });
  return <time className={className} dateTime={time.toISOString()}>{text}</time>;
}
