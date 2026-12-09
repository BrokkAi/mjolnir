import { useEffect, useRef, useState } from 'react';
import {
  ArrowUp, Bot, Check, ChevronDown, CircleStop, Code2, FileDiff, FilePen, FileText, GitBranch, GitCommitHorizontal,
  GitPullRequest, Loader2, MoreHorizontal, Paperclip, Search, ShieldAlert, Terminal, Upload, X,
} from 'lucide-react';
import { type Session, type TranscriptItem } from '../mock/fixtures';
import { childrenOf, useApp, useSession, useTranscript } from '../state';
import { ATTENTION_LABEL, AttentionGlyph, Button, Chip, hostName, IconButton, Prose, TargetIcon } from './ui';

const TOOL_ICON = { bash: Terminal, read: FileText, edit: FilePen, search: Search, agent: Bot };

function ToolRow({ item }: { item: Extract<TranscriptItem, { kind: 'tool' }> }) {
  const Icon = TOOL_ICON[item.tool];
  return (
    <div className="flex items-center gap-2 rounded border border-line bg-surface px-2.5 py-1.5 text-[12px]">
      <Icon size={13} className="shrink-0 text-muted" />
      <span className={`truncate ${item.tool === 'bash' ? 'font-mono' : ''}`}>{item.title}</span>
      {item.detail && <span className="truncate text-muted">{item.detail}</span>}
      <span className="ml-auto flex shrink-0 items-center gap-1.5 text-muted">
        {item.duration}
        {item.status === 'running' ? <Loader2 size={12} className="animate-spin text-ok" /> : item.status === 'failed' ? <X size={12} className="text-danger" /> : <Check size={12} className="text-ok" />}
      </span>
    </div>
  );
}

function QuestionCard({ sessionId, item }: { sessionId: string; item: Extract<TranscriptItem, { kind: 'question' }> }) {
  const answer = useApp(state => state.answer);
  if (item.answer) {
    return (
      <div className="rounded border border-line bg-surface px-3 py-2 text-[12px] text-muted">
        <span className="text-fg">{item.prompt.replace(/`/g, '')}</span> You answered: <span className="text-fg">{item.answer}</span>
      </div>
    );
  }
  return (
    <div className="rounded-md border border-warn/60 bg-surface p-3">
      <div className="flex items-center gap-2 font-semibold">
        <AttentionGlyph attention="needs_input" />
        <Prose text={item.prompt} />
      </div>
      {item.detail && <div className="mt-2 whitespace-pre-line text-[12px] text-muted">{item.detail}</div>}
      <div className="mt-3 flex flex-wrap gap-2">
        {item.options.map((option, index) => (
          <button
            key={option}
            type="button"
            data-option
            onClick={() => answer(sessionId, item.id, option)}
            className={`inline-flex items-center gap-2 rounded border px-2.5 py-1.5 text-[12px] ${
              index === 0 ? 'border-accent bg-accent text-accent-fg' : 'border-line bg-bg hover:bg-raised'
            }`}
          >
            <kbd className={index === 0 ? 'border-accent-fg/40 bg-transparent text-accent-fg' : ''}>{index + 1}</kbd>
            {option}
          </button>
        ))}
      </div>
      <p className="mt-2 text-[11px] text-muted">Or type a different answer below.</p>
    </div>
  );
}

function Item({ sessionId, item }: { sessionId: string; item: TranscriptItem }) {
  switch (item.kind) {
    case 'user':
      return (
        <div className="ml-auto max-w-[85%] rounded-lg bg-raised px-3 py-2">
          <Prose text={item.text} />
        </div>
      );
    case 'agent':
      return <Prose text={item.text} />;
    case 'tool':
      return <ToolRow item={item} />;
    case 'question':
      return <QuestionCard sessionId={sessionId} item={item} />;
    case 'notice': {
      const tone = item.tone === 'danger' ? 'border-danger/50 text-danger' : item.tone === 'ok' ? 'border-ok/50 text-ok' : 'border-line text-muted';
      return (
        <div className={`flex items-center gap-2 rounded border bg-surface px-3 py-1.5 text-[12px] ${tone}`}>
          {item.tone === 'danger' && <ShieldAlert size={13} />}
          {item.text}
        </div>
      );
    }
  }
}

function Header({ session, paneIndex, split }: { session: Session; paneIndex: number; split: boolean }) {
  const { set, notify, closePane } = useApp.getState();
  const [menu, setMenu] = useState(false);
  const blocked = session.review === 'findings';
  return (
    <header className="flex shrink-0 flex-col gap-1.5 border-b border-line bg-surface px-3 py-2">
      <div className="flex items-center gap-2">
        <AttentionGlyph attention={session.attention} />
        <h1 title={session.title} className="min-w-0 flex-1 truncate text-[14px] font-semibold">{session.title}</h1>
        <span className="hidden shrink-0 text-[11px] text-muted @3xl:inline">{ATTENTION_LABEL[session.attention]}</span>
        <div className="flex shrink-0 items-center gap-1.5">
          {session.files > 0 && (
            <>
              <Button onClick={() => notify('Mock: would commit ' + session.files + ' files')} title="Commit the session's changes">
                <GitCommitHorizontal size={13} /> <span className="hidden @xl:inline">Commit</span>
              </Button>
              <Button
                primary={!blocked}
                onClick={() => (blocked ? set({ panel: 'both', focused: paneIndex }) : notify('Mock: would push ' + session.branch + ' and open a pull request'))}
                title={blocked ? 'Review findings block the push. Click to see them.' : 'Push the branch and open a pull request'}
              >
                {blocked ? <ShieldAlert size={13} className="text-danger" /> : <GitPullRequest size={13} />}
                <span className="hidden @xl:inline">{blocked ? 'Push blocked' : 'Push & PR'}</span>
              </Button>
            </>
          )}
          <IconButton title="Open the workspace in your editor" onClick={() => notify('Mock: would open ' + hostName(session) + ' workspace in the editor')}>
            <Code2 size={15} />
          </IconButton>
          <div className="relative">
            <IconButton title="Session actions" active={menu} onClick={() => setMenu(!menu)}><MoreHorizontal size={15} /></IconButton>
            {menu && (
              <div className="absolute right-0 top-8 z-20 w-52 rounded-md border border-line bg-surface py-1 shadow-xl" onMouseLeave={() => setMenu(false)}>
                {['Suspend', 'Move to another host…', 'Restart worker', 'Request review', 'Export transcript', 'Destroy…'].map(action => (
                  <button
                    key={action}
                    type="button"
                    onClick={() => {
                      setMenu(false);
                      notify('Mock: ' + action.replace('…', ''));
                    }}
                    className={`block w-full px-3 py-1.5 text-left hover:bg-raised ${action.startsWith('Destroy') ? 'text-danger' : ''}`}
                  >
                    {action}
                  </button>
                ))}
              </div>
            )}
          </div>
          {split && <IconButton title="Close this pane" onClick={() => closePane(paneIndex)}><X size={15} /></IconButton>}
        </div>
      </div>
      <div className="flex items-center gap-1.5 overflow-hidden">
        <Chip>{session.project}</Chip>
        <Chip title="Where the session runs"><TargetIcon target={session.target} />{hostName(session)} · {session.target}</Chip>
        <Chip><GitBranch size={11} />{session.branch}</Chip>
        {session.files > 0 && (
          <button type="button" onClick={() => set({ panel: 'changes', focused: paneIndex })} title="Show changes">
            <Chip><FileDiff size={11} />{session.files} files <span className="text-ok">+{session.add}</span> <span className="text-danger">−{session.del}</span></Chip>
          </button>
        )}
        {session.review === 'findings' && <Chip tone="danger">review: 2 open</Chip>}
        {session.review === 'running' && <Chip tone="accent">review running</Chip>}
        {session.review === 'clean' && <Chip tone="ok">review clean</Chip>}
        <span className="ml-auto shrink-0 text-[11px] text-muted">{session.tokens} tokens</span>
      </div>
    </header>
  );
}

function Composer({ session }: { session: Session }) {
  const send = useApp(state => state.send);
  const notify = useApp(state => state.notify);
  const [text, setText] = useState('');
  const [mode, setMode] = useState('Default');
  const working = session.attention === 'working';
  const submit = () => {
    if (!text.trim()) return;
    send(session.id, text.trim());
    setText('');
  };
  return (
    <div className="shrink-0 px-4 pb-3">
      <div className="mx-auto max-w-[820px] rounded-lg border border-line bg-surface focus-within:border-accent">
        <textarea
          value={text}
          onChange={event => setText(event.target.value)}
          onKeyDown={event => {
            if (event.key === 'Enter' && !event.shiftKey) {
              event.preventDefault();
              submit();
            }
          }}
          rows={2}
          placeholder={
            session.attention === 'needs_input'
              ? 'Answer the question, or say something else…'
              : working
                ? 'Steer the running turn, or queue the next prompt…'
                : 'Ask for a change, a fix or an explanation…'
          }
          className="block w-full resize-none bg-transparent px-3 pt-2.5 text-[13px] outline-none placeholder:text-muted"
        />
        <div className="flex items-center gap-1 px-2 pb-2 text-[12px] text-muted">
          <IconButton title="Attach a file or image"><Paperclip size={14} /></IconButton>
          <button type="button" className="inline-flex min-w-0 items-center gap-1 whitespace-nowrap rounded px-1.5 py-1 hover:bg-raised" title="Harness and model">
            <span className="hidden @xl:inline">{session.harness} ·</span> {session.model} <ChevronDown size={12} />
          </button>
          <button type="button" className="hidden items-center gap-1 whitespace-nowrap rounded px-1.5 py-1 hover:bg-raised @lg:inline-flex" title="Subscription this session draws on">
            {session.profile} <ChevronDown size={12} />
          </button>
          <button
            type="button"
            title="Permission mode"
            onClick={() => setMode(mode === 'Default' ? 'Plan' : mode === 'Plan' ? 'Auto-accept' : 'Default')}
            className="inline-flex items-center gap-1 whitespace-nowrap rounded px-1.5 py-1 hover:bg-raised"
          >
            {mode} <ChevronDown size={12} />
          </button>
          <span className="ml-auto flex shrink-0 items-center gap-1.5">
            {working && (
              <button type="button" onClick={() => notify('Mock: would interrupt the turn')} className="inline-flex h-7 items-center gap-1 rounded border border-line px-2 hover:bg-raised">
                <CircleStop size={13} className="text-danger" /> Stop <kbd className="hidden @xl:inline">Esc</kbd>
              </button>
            )}
            <button
              type="button"
              onClick={submit}
              disabled={!text.trim()}
              title={working ? 'Steer (Enter)' : 'Send (Enter)'}
              className="inline-flex h-7 items-center gap-1 rounded bg-accent px-2 font-medium text-accent-fg disabled:opacity-40"
            >
              {working ? <Upload size={13} /> : <ArrowUp size={13} />} {working ? 'Steer' : 'Send'}
            </button>
          </span>
        </div>
      </div>
    </div>
  );
}

export function Conversation({ sessionId, paneIndex }: { sessionId: string; paneIndex: number }) {
  const session = useSession(sessionId);
  const transcript = useTranscript(sessionId);
  const sessions = useApp(state => state.sessions);
  const focused = useApp(state => state.focused === paneIndex);
  const split = useApp(state => state.panes.length > 1);
  const { focus, open } = useApp.getState();
  const scroller = useRef<HTMLDivElement>(null);
  const parent = session.parentId ? sessions.find(item => item.id === session.parentId) : undefined;
  const waiting = childrenOf(sessions, session.id).filter(child => child.attention === 'needs_input');

  useEffect(() => {
    scroller.current?.scrollTo({ top: scroller.current.scrollHeight });
  }, [sessionId, transcript.length]);

  return (
    <section
      onMouseDown={() => focus(paneIndex)}
      className={`@container flex min-w-0 flex-1 flex-col border-r border-line last:border-r-0 ${split && focused ? 'shadow-[inset_0_2px_0_var(--mj-accent)]' : ''}`}
    >
      <Header session={session} paneIndex={paneIndex} split={split} />
      {parent && (
        <button type="button" onClick={() => open(parent.id)} className="flex shrink-0 items-center gap-2 border-b border-line bg-bg px-3 py-1 text-left text-[12px] text-muted hover:text-fg">
          <Bot size={12} className="shrink-0" /> <span className="truncate">Sub-agent of <span className="text-fg">{parent.title}</span></span>
        </button>
      )}
      {waiting.map(child => (
        <button key={child.id} type="button" onClick={() => open(child.id)} className="flex shrink-0 items-center gap-2 border-b border-line bg-bg px-3 py-1.5 text-left text-[12px] hover:bg-raised">
          <AttentionGlyph attention="needs_input" />
          <span className="min-w-0 truncate"><span className="text-muted">Sub-agent</span> <span className="font-medium">{child.title}</span> <span className="text-muted">is waiting: {child.snippet}</span></span>
          <span className="ml-auto shrink-0 text-accent">Open</span>
        </button>
      ))}
      <div ref={scroller} className="min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto flex max-w-[820px] flex-col gap-3 px-4 py-4">
          {transcript.map((item, index) => <Item key={index} sessionId={sessionId} item={item} />)}
        </div>
      </div>
      <Composer session={session} />
    </section>
  );
}
