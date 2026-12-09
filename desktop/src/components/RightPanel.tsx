import { useState } from 'react';
import { Bot, ChevronDown, ChevronRight, ShieldAlert, ShieldCheck, X } from 'lucide-react';
import { diffFor, findings, type DiffFile, type Finding, type Session } from '../mock/fixtures';
import { childrenOf, useApp, useSession, type PanelMode } from '../state';
import { AttentionGlyph, Button, IconButton } from './ui';

const SEVERITY: Record<Finding['severity'], string> = { P1: 'bg-danger text-accent-fg', P2: 'bg-warn text-accent-fg', P3: 'bg-raised text-muted' };

function FindingCard({ finding, compact, onJump }: { finding: Finding; compact?: boolean; onJump?: () => void }) {
  const closed = finding.status !== 'open';
  return (
    <div className={`rounded border border-line bg-surface p-2.5 ${closed ? 'opacity-60' : ''}`}>
      <div className="flex items-start gap-2">
        <span className={`mt-0.5 shrink-0 rounded px-1 text-[10px] font-bold ${SEVERITY[finding.severity]}`}>{finding.severity}</span>
        <span className={`font-medium ${closed ? 'line-through' : ''}`}>{finding.title}</span>
        {closed && <span className="ml-auto shrink-0 text-[11px] text-ok">{finding.status}</span>}
      </div>
      {!compact && <p className="mt-1.5 text-[12px] leading-relaxed text-muted">{finding.body}</p>}
      <div className="mt-1.5 flex items-center gap-2 text-[11px] text-muted">
        <button type="button" onClick={onJump} className="truncate font-mono text-accent hover:underline">
          {finding.file.split('/').pop()}:{finding.line}
        </button>
        <span className="ml-auto shrink-0">{finding.reviewer}</span>
      </div>
    </div>
  );
}

function FileDiffView({ file, notes }: { file: DiffFile; notes: Finding[] }) {
  const [open, setOpen] = useState(true);
  return (
    <div id={'file-' + file.path} className="border-b border-line">
      <button type="button" onClick={() => setOpen(!open)} className="sticky top-0 z-10 flex w-full items-center gap-1.5 bg-surface px-2 py-1.5 text-left hover:bg-raised">
        {open ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
        <span className="truncate font-mono text-[12px]">{file.path}</span>
        {notes.some(note => note.status === 'open') && <ShieldAlert size={12} className="shrink-0 text-danger" />}
        <span className="ml-auto shrink-0 text-[11px]"><span className="text-ok">+{file.add}</span> <span className="text-danger">−{file.del}</span></span>
      </button>
      {open && !file.hunks && <p className="px-3 py-2 text-[12px] text-muted">Not expanded in the mock.</p>}
      {open &&
        file.hunks?.map((hunk, hunkIndex) => {
          let [oldLine, newLine] = hunk.start;
          return (
            <div key={hunkIndex} className="font-mono text-[12px] leading-[1.55]">
              <div className="bg-raised px-3 py-0.5 text-[11px] text-muted">@@ −{hunk.start[0]} +{hunk.start[1]} @@</div>
              {hunk.lines.map((line, index) => {
                const kind = line[0];
                const left = kind === '+' ? '' : String(oldLine++);
                const right = kind === '-' ? '' : String(newLine++);
                const anchored = kind !== '-' ? notes.filter(note => note.line === Number(right)) : [];
                return (
                  <div key={index}>
                    <div className={`flex ${kind === '+' ? 'bg-add' : kind === '-' ? 'bg-del' : ''}`}>
                      <span className="w-9 shrink-0 select-none pr-1 text-right text-muted/70">{left}</span>
                      <span className="w-9 shrink-0 select-none pr-1 text-right text-muted/70">{right}</span>
                      <span className={`w-4 shrink-0 select-none text-center ${kind === '+' ? 'text-ok' : kind === '-' ? 'text-danger' : ''}`}>{kind.trim()}</span>
                      <span className="whitespace-pre-wrap break-all pr-2">{line.slice(1)}</span>
                    </div>
                    {anchored.map(note => (
                      <div key={note.id} className="border-y border-danger/40 bg-bg px-3 py-2 font-sans">
                        <FindingCard finding={note} />
                      </div>
                    ))}
                  </div>
                );
              })}
            </div>
          );
        })}
    </div>
  );
}

function Changes({ session, inline }: { session: Session; inline: boolean }) {
  const files = diffFor(session);
  const notes = inline ? findings[session.id] ?? [] : [];
  if (files.length === 0) return <p className="px-4 py-8 text-center text-muted">This session has not changed any files.</p>;
  return (
    <div>
      {files.map(file => <FileDiffView key={file.path} file={file} notes={notes.filter(note => note.file === file.path)} />)}
    </div>
  );
}

function Review({ session, compact }: { session: Session; compact?: boolean }) {
  const { notify, send } = useApp.getState();
  const list = findings[session.id] ?? [];
  const open = list.filter(finding => finding.status === 'open');
  const jump = (finding: Finding) => document.getElementById('file-' + finding.file)?.scrollIntoView({ block: 'start' });
  if (session.review === 'none') {
    return (
      <div className="px-4 py-8 text-center text-muted">
        <p>No review has run on this session.</p>
        <div className="mt-3 flex justify-center"><Button onClick={() => notify('Mock: would request a review')}>Request review</Button></div>
      </div>
    );
  }
  if (session.review === 'running') return <p className="px-4 py-8 text-center text-muted">Review round 1 is running: two reviewers, about 3 minutes left.</p>;
  if (session.review === 'clean') {
    return <p className="flex items-center justify-center gap-2 px-4 py-8 text-ok"><ShieldCheck size={15} /> Review clean. Nothing blocks the push.</p>;
  }
  return (
    <div className="space-y-2 p-2">
      <div className="rounded border border-danger/50 bg-surface p-2.5">
        <div className="flex items-center gap-2 font-semibold text-danger"><ShieldAlert size={14} /> Push blocked: {open.length} open findings</div>
        <p className="mt-1 text-[12px] text-muted">Round 2 of review. A third round that is not clean pauses for your decision.</p>
        <div className="mt-2 flex flex-wrap gap-1.5">
          <Button primary onClick={() => send(session.id, 'Fix the open review findings, then request review again.')}>Send findings to the agent</Button>
          <Button onClick={() => notify('Mock: would ask for a reason, then override the review')}>Override…</Button>
        </div>
      </div>
      {list.map(finding => <FindingCard key={finding.id} finding={finding} compact={compact} onJump={() => jump(finding)} />)}
    </div>
  );
}

function Agents({ session }: { session: Session }) {
  const sessions = useApp(state => state.sessions);
  const open = useApp(state => state.open);
  const root = session.parentId ? sessions.find(item => item.id === session.parentId)! : session;
  const kids = childrenOf(sessions, root.id);
  const row = (item: Session, child: boolean) => (
    <button
      key={item.id}
      type="button"
      onClick={event => open(item.id, event.altKey)}
      className={`flex w-full items-start gap-2 border-b border-line py-2 pr-3 text-left hover:bg-raised ${child ? 'pl-7' : 'pl-3'} ${item.id === session.id ? 'bg-raised' : ''}`}
    >
      <span className="mt-0.5"><AttentionGlyph attention={item.attention} /></span>
      <span className="min-w-0 flex-1">
        <span className="block truncate font-medium">{item.title}</span>
        <span className="block truncate text-[12px] text-muted">{item.snippet}</span>
        <span className="block text-[11px] text-muted">{item.role ?? 'parent'} · {item.harness} · {item.model} · {item.profile}</span>
      </span>
      <span className="shrink-0 text-right text-[11px] text-muted">{item.tokens}<br />{item.files > 0 && <>+{item.add} −{item.del}</>}</span>
    </button>
  );
  return (
    <div>
      {row(root, false)}
      {kids.map(kid => row(kid, true))}
      {kids.length === 0 && <p className="px-4 py-8 text-center text-muted">This session has not started any sub-agents.</p>}
      {kids.length > 0 && <p className="px-3 py-2 text-[11px] text-muted">Click to open. Alt-click opens beside the current session.</p>}
    </div>
  );
}

export function RightPanel({ sessionId }: { sessionId: string }) {
  const session = useSession(sessionId);
  const mode = useApp(state => state.panel)!;
  const sessions = useApp(state => state.sessions);
  const set = useApp(state => state.set);
  const split = useApp(state => state.panes.length > 1);
  const openFindings = (findings[sessionId] ?? []).filter(finding => finding.status === 'open').length;
  const agentCount = childrenOf(sessions, session.parentId ?? session.id).length;
  const tabs: { mode: PanelMode; label: string; badge?: number }[] = [
    { mode: 'changes', label: 'Changes', badge: session.files || undefined },
    { mode: 'review', label: 'Review', badge: openFindings || undefined },
    { mode: 'both', label: 'Both' },
    { mode: 'agents', label: 'Agents', badge: agentCount || undefined },
  ];
  return (
    <aside className={`flex shrink-0 flex-col border-l border-line bg-bg ${split ? 'w-[400px]' : 'w-[520px]'}`}>
      <div className="flex h-9 shrink-0 items-center gap-0.5 border-b border-line bg-surface px-1.5">
        {tabs.map(tab => (
          <button
            key={tab.mode}
            type="button"
            aria-pressed={mode === tab.mode}
            onClick={() => set({ panel: tab.mode })}
            className={`inline-flex items-center gap-1.5 rounded px-2 py-1 text-[12px] ${mode === tab.mode ? 'bg-raised text-fg' : 'text-muted hover:text-fg'}`}
          >
            {tab.mode === 'agents' && <Bot size={12} />}
            {tab.label}
            {tab.badge !== undefined && (
              <span className={`rounded-full px-1.5 text-[10px] ${tab.mode === 'review' ? 'bg-danger text-accent-fg' : 'bg-line text-fg'}`}>{tab.badge}</span>
            )}
          </button>
        ))}
        <span className="ml-auto"><IconButton title="Close panel" onClick={() => set({ panel: null })}><X size={14} /></IconButton></span>
      </div>
      {mode === 'both' ? (
        <div className="flex min-h-0 flex-1 flex-col">
          <div className="max-h-[38%] shrink-0 overflow-y-auto border-b border-line"><Review session={session} compact /></div>
          <div className="min-h-0 flex-1 overflow-y-auto"><Changes session={session} inline /></div>
        </div>
      ) : (
        <div className="min-h-0 flex-1 overflow-y-auto">
          {mode === 'changes' && <Changes session={session} inline={false} />}
          {mode === 'review' && <Review session={session} />}
          {mode === 'agents' && <Agents session={session} />}
        </div>
      )}
    </aside>
  );
}
