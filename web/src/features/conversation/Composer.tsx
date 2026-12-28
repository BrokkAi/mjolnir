import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
  type ClipboardEvent,
  type DragEvent,
  type KeyboardEvent as ReactKeyboardEvent,
} from 'react';
import {
  AlertTriangle,
  History,
  ImagePlus,
  ListEnd,
  LoaderCircle,
  Map as MapIcon,
  Mic,
  Paperclip,
  SendHorizontal,
  SlidersHorizontal,
  Square,
  X,
} from 'lucide-react';
import { getClientState, uploadAttachment } from '../../api/client';
import { isParkedRoot } from '../../api/types';
import type {
  FileAttachmentRef,
  UploadedAttachment,
  ViewerConfigChoice,
  ViewerConfigOption,
  ViewerOperationKind,
  ViewerPromptImage,
  ViewerSession,
} from '../../api/types';
import { useSessionStore } from '../../stores/useSessionStore';
import { listenForNavigationInput } from '../../stores/useUiStore';
import { useTranscriptStore } from '../../stores/useTranscriptStore';
import { CommandPalette, paletteMatches, type PaletteItem } from './CommandPalette';
import { PromptHistoryModal } from './PromptHistoryModal';
import {
  flushDraftSave,
  beginDraftRead,
  clearSentDraft,
  draftRevision,
  editDraft,
  finishDraftRead,
  getDraftSaveError,
  getPendingDraft,
  subscribeDraftClear,
  subscribeDraftSaveError,
} from './draftQueue';
import { dictationSupported, useDictation, type DictationPhase } from './dictation';
import { describeError } from './format';
import { t, tf } from '../../l10n';
import { visiblePath } from '../../visibleText';
import { SteeringNotice } from './SteeringNotice';
import { turnControlView } from './turnControls';

/**
 * The mobile-safe composer.
 *
 * The textarea is rendered exactly once for the life of a session: focus,
 * keyboard insets, palette state and attachment changes may all re-render it,
 * but nothing unmounts it, so the keyboard never closes under the reader. The
 * dock pads with `pb-keyboard` (the keyboard or the home indicator, whichever
 * is larger) and never resizes `body`.
 */

const DICTATION_LABEL: Record<DictationPhase, () => string> = {
  idle: () => t('Dictate'),
  starting: () => t('Starting dictation…'),
  recording: () => t('Stop dictation and insert the text'),
  transcribing: () => t('Transcribing…'),
};

/** The cancel button for each kind of operation, so a translation names the operation as its language does. */
const CANCEL_OPERATION_LABEL: Record<ViewerOperationKind, () => string> = {
  create: () => t('Cancel create'),
  resume: () => t('Cancel resume'),
  move: () => t('Cancel move'),
  suspend: () => t('Cancel suspend'),
  destroy: () => t('Cancel destroy'),
  stop: () => t('Cancel stop'),
  cleanup: () => t('Cancel cleanup'),
  checkpoint: () => t('Cancel checkpoint'),
};

const MAX_TEXTAREA_HEIGHT_PX = 160;
const MIN_TEXTAREA_HEIGHT_PX = 36;

export function newCommandId(): string {
  try {
    if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
      return crypto.randomUUID();
    }
  } catch {
    // `randomUUID` needs a secure context; the fallback below is equivalent here.
  }
  const bytes = new Uint8Array(16);
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(bytes);
  } else {
    for (let index = 0; index < bytes.length; index += 1) {
      bytes[index] = Math.floor(Math.random() * 256);
    }
  }
  return `web-${Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('')}`;
}

interface Attachment {
  id: string;
  kind: 'image' | 'file';
  name: string;
  uploading: boolean;
  error?: string;
  previewUrl?: string;
  image?: ViewerPromptImage;
  file?: FileAttachmentRef;
}

function isFileUpload(uploaded: UploadedAttachment): uploaded is { file: FileAttachmentRef } {
  return 'file' in uploaded && Boolean((uploaded as { file?: FileAttachmentRef }).file);
}

function applyUpload(item: Attachment, uploaded: UploadedAttachment): Attachment {
  if (isFileUpload(uploaded)) {
    return { ...item, uploading: false, name: uploaded.file.filename || item.name, file: uploaded.file };
  }
  return {
    ...item,
    uploading: false,
    image: {
      data_base64: '',
      mime_type: uploaded.mime_type,
      width: uploaded.width,
      height: uploaded.height,
      ...(uploaded.attachment ? { attachment: uploaded.attachment } : {}),
    },
  };
}

function revokePreviews(items: readonly Attachment[]): void {
  for (const item of items) {
    if (!item.previewUrl) continue;
    try {
      URL.revokeObjectURL(item.previewUrl);
    } catch {
      // A revoked or unsupported object URL is not a reason to fail a send.
    }
  }
}

function useCoarsePointer(): boolean {
  return useMemo(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return false;
    try {
      return window.matchMedia('(pointer: coarse)').matches;
    } catch {
      return false;
    }
  }, []);
}

function choiceLabel(choice: ViewerConfigChoice): string {
  return choice.name || String(choice.value);
}

export function configSelection(option: ViewerConfigOption) {
  const value = option.current == null ? '' : String(option.current);
  const choice = option.choices.find(choice => String(choice.value) === value);
  return { value, matchesChoice: Boolean(choice), label: choice ? choiceLabel(choice) : value };
}

export interface ComposerProps {
  session: ViewerSession;
  /** Re-attach the transcript to the end after an accepted submission. */
  onFollowBottom?: () => void;
  /** Show the microphone button. Only the desktop app offers dictation; the web viewer does not. */
  offerDictation?: boolean;
  /** After acceptance, return false to keep typing here. Otherwise the desktop owns focus. */
  onSendAndNext?: () => boolean | void;
}

export function Composer({ session, onFollowBottom, offerDictation = false, onSendAndNext }: ComposerProps) {
  const capabilities = session.capabilities;
  const transitioning = Boolean(session.transitioning || session.verdict.transition);
  const canPrompt = capabilities.open && capabilities.prompt && !transitioning;
  const canShell = capabilities.open && capabilities.run_shell && !transitioning;
  const canType = canPrompt || canShell;
  const coarsePointer = useCoarsePointer();

  // Text the reader left unsent survives leaving and re-entering the session.
  const [text, setTextState] = useState(() => getPendingDraft(session.id) ?? '');
  const textRef = useRef(text);
  const edits = useRef(0);
  const setText = useCallback((next: string, fromUser = true) => {
    textRef.current = next;
    if (fromUser) { edits.current++; editDraft(session.id, next); }
    setTextState(next);
  }, [session.id]);
  const [attachments, setAttachments] = useState<Attachment[]>([]);
  const [submitting, setSubmitting] = useState(false);
  const [dragging, setDragging] = useState(false);
  const submittingRef = useRef(false);
  const [error, setError] = useState<string | null>(null);
  const [paletteDismissed, setPaletteDismissed] = useState(false);
  const [paletteIndex, setPaletteIndex] = useState(0);
  const [configOpen, setConfigOpen] = useState(false);
  const [configPending, setConfigPending] = useState<string | null>(null);
  const [planPending, setPlanPending] = useState(false);
  const [interruptPending, setInterruptPending] = useState<string | null>(null);
  const [historyOpen, setHistoryOpen] = useState(false);

  const draftSaveFailed = useSyncExternalStore(
    useCallback(listener => subscribeDraftSaveError(session.id, listener), [session.id]),
    () => getDraftSaveError(session.id) !== null,
  );
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);
  const pendingSelectionRef = useRef<number | null>(null);
  const imageInputRef = useRef<HTMLInputElement | null>(null);
  const fileInputRef = useRef<HTMLInputElement | null>(null);

  // Load the server draft once per session open. Text typed while the request
  // is in flight wins: the draft must never overwrite the reader's words.
  // Cleanup flushes unsaved text so leaving the session never loses an edit.
  useEffect(() => {
    const id = session.id;
    pendingSelectionRef.current = null;
    setText(getPendingDraft(id) ?? '', false);
    const unsubscribe = subscribeDraftClear(id, () => setText('', false));
    let cancelled = false;
    const readToken = beginDraftRead(id);
    if (readToken) void getClientState(id)
      .then(state => {
        if (cancelled) return;
        const serverDraft = state.draft ?? '';
        if (finishDraftRead(id, readToken, serverDraft)) setText(serverDraft, false);
      })
      .catch(() => {
        // A missing draft is not worth an error; typing will save a new one.
      });
    return () => {
      cancelled = true;
      unsubscribe();
      flushDraftSave(id);
    };
  }, [session.id, setText]);

  // Grow the textarea in place. CSSOM assignment is allowed under the strict
  // `style-src 'self'` policy; a style attribute never appears in the HTML.
  useLayoutEffect(() => {
    const element = textareaRef.current;
    if (!element) return;
    if (pendingSelectionRef.current !== null) {
      const caret = Math.min(pendingSelectionRef.current, element.value.length);
      pendingSelectionRef.current = null;
      element.setSelectionRange(caret, caret);
    }
    element.style.height = 'auto';
    const height = Math.min(
      Math.max(element.scrollHeight || MIN_TEXTAREA_HEIGHT_PX, MIN_TEXTAREA_HEIGHT_PX),
      MAX_TEXTAREA_HEIGHT_PX,
    );
    element.style.height = `${height}px`;
  }, [text]);

  // Dictated text goes where the caret is, set off from its neighbours by a space.
  const insertDictation = useCallback(
    (spoken: string) => {
      const element = textareaRef.current;
      const current = textRef.current;
      const start = element?.selectionStart ?? current.length;
      const end = element?.selectionEnd ?? current.length;
      const before = current.slice(0, start);
      const after = current.slice(end);
      const inserted = `${before && !/\s$/.test(before) ? ' ' : ''}${spoken}${after && !/^\s/.test(after) ? ' ' : ''}`;
      setText(before + inserted + after);
      const caret = before.length + inserted.length;
      requestAnimationFrame(() => {
        element?.focus();
        element?.setSelectionRange(caret, caret);
      });
    },
    [setText],
  );
  const dictation = useDictation(session.id, session.profile_id, insertDictation, setError);
  const canDictate = useMemo(() => offerDictation && dictationSupported(), [offerDictation]);

  const commands = useMemo(() => session.available_commands ?? [], [session.available_commands]);
  const matches = useMemo(
    () => (paletteDismissed ? [] : paletteMatches(text, commands)),
    [text, commands, paletteDismissed],
  );
  const selectedPaletteIndex = matches.length ? Math.min(paletteIndex, matches.length - 1) : 0;

  useEffect(() => {
    setPaletteIndex(0);
  }, [text]);

  const acceptPalette = useCallback(
    (item: PaletteItem) => {
      setText(item.insert);
      setPaletteDismissed(true);
      textareaRef.current?.focus();
    },
    [setText],
  );

  const pickFiles = useCallback(
    async (list: ArrayLike<File> | null, kind: 'image' | 'file') => {
      if (!list || list.length === 0) return;
      edits.current++;
      for (const file of Array.from(list)) {
        if (kind === 'image' && !session.prompt_images_supported) continue;
        const id = newCommandId();
        let previewUrl: string | undefined;
        if (kind === 'image') {
          try {
            if (typeof URL.createObjectURL === 'function') previewUrl = URL.createObjectURL(file);
          } catch {
            // A thumbnail is an enhancement; the upload still proceeds.
          }
        }
        setAttachments(current => [...current, { id, kind, name: file.name, uploading: true, previewUrl }]);
        try {
          const uploaded = await uploadAttachment(session.id, file, kind);
          setAttachments(current =>
            current.map(item => (item.id === id ? applyUpload(item, uploaded) : item)),
          );
        } catch (failure) {
          setAttachments(current =>
            current.map(item =>
              item.id === id ? { ...item, uploading: false, error: describeError(failure) } : item,
            ),
          );
        }
      }
    },
    [session.id, session.prompt_images_supported],
  );

  /** Pasted and dropped files: images go up as images when the harness takes them, everything else as files. */
  const attachDroppedOrPastedFiles = useCallback(
    async (files: File[]) => {
      const asImages = session.prompt_images_supported;
      const images = asImages ? files.filter(file => file.type.startsWith('image/')) : [];
      const others = asImages ? files.filter(file => !file.type.startsWith('image/')) : files;
      await Promise.all([pickFiles(images, 'image'), pickFiles(others, 'file')]);
    },
    [pickFiles, session.prompt_images_supported],
  );

  const onPaste = (event: ClipboardEvent<HTMLTextAreaElement>) => {
    if (!canPrompt) return;
    const data = event.clipboardData;
    let files = Array.from(data.files);
    if (files.length === 0) {
      files = Array.from(data.items)
        .filter(item => item.kind === 'file')
        .flatMap(item => item.getAsFile() ?? []);
    }
    if (files.length === 0) return;
    // A screenshot arrives with no text; keep the text of a mixed paste.
    if (!data.getData('text/plain')) event.preventDefault();
    void attachDroppedOrPastedFiles(files);
  };

  const carriesFiles = (event: DragEvent<HTMLDivElement>) => event.dataTransfer.types.includes('Files');

  const onDragOver = (event: DragEvent<HTMLDivElement>) => {
    if (!canPrompt || !carriesFiles(event)) return;
    event.preventDefault();
    setDragging(true);
  };

  const onDragLeave = (event: DragEvent<HTMLDivElement>) => {
    if (event.currentTarget.contains(event.relatedTarget as Node | null)) return;
    setDragging(false);
  };

  const onDrop = (event: DragEvent<HTMLDivElement>) => {
    setDragging(false);
    if (!canPrompt || !carriesFiles(event)) return;
    event.preventDefault();
    void attachDroppedOrPastedFiles(Array.from(event.dataTransfer.files));
  };

  const removeAttachment = useCallback((id: string) => {
    edits.current++;
    setAttachments(current => {
      const target = current.find(item => item.id === id);
      if (!target) return current;
      revokePreviews([target]);
      return current.filter(item => item.id !== id);
    });
  }, []);

  const submit = useCallback(async (advance = false) => {
    if (submittingRef.current) return;
    const value = textRef.current;
    const items = attachments;
    const revision = edits.current;
    const sentTextRevision = draftRevision(session.id);
    const focused = document.activeElement;
    if (!value.trim() && items.length === 0) return;
    if (items.some(item => item.uploading)) {
      setError(t('Wait for every attachment to finish uploading.'));
      return;
    }
    if (items.some(item => item.error)) {
      setError(t('Remove the failed attachment before sending.'));
      return;
    }
    const shell = value.startsWith('!');
    if (shell) {
      if (!canShell) {
        setError(t('Shell commands are not available in this session right now.'));
        return;
      }
      if (items.length > 0) {
        setError(t('Shell commands cannot carry attachments.'));
        return;
      }
      if (!value.slice(1).trim()) {
        setError(t('Type the command after “!”.'));
        return;
      }
    } else if (!canPrompt) {
      setError(t('This session cannot take prompts right now.'));
      return;
    }

    const commandId = newCommandId();
    let moved = false;
    const noteFocusChange = () => { moved = true; };
    const stopInput = listenForNavigationInput(noteFocusChange);
    document.addEventListener('focusin', noteFocusChange);
    window.addEventListener('blur', noteFocusChange);
    submittingRef.current = true;
    setSubmitting(true);
    setError(null);
    // The optimistic row is keyed by the same `command_id` the server echoes,
    // so it is replaced by the real entry instead of duplicating it.
    useTranscriptStore.getState().addOptimisticPrompt(session.id, commandId, value);
    try {
      if (shell) {
        await useSessionStore.getState().dispatchAction({
          action: 'run-shell',
          session_id: session.id,
          command: value.slice(1),
          command_id: commandId,
        });
      } else {
        const images: ViewerPromptImage[] = [];
        const files: FileAttachmentRef[] = [];
        for (const item of items) {
          if (item.image) images.push(item.image);
          if (item.file) files.push(item.file);
        }
        await useSessionStore.getState().dispatchAction({
          action: 'prompt',
          session_id: session.id,
          text: value,
          command_id: commandId,
          ...(images.length ? { images } : {}),
          ...(files.length ? { files } : {}),
        });
      }
      // Clear only what was sent: words typed while the request was in
      // flight belong to the next message and must survive its response.
      const mayRefocus = !moved && edits.current === revision && document.activeElement === focused;
      clearSentDraft(session.id, sentTextRevision, value);
      setAttachments(current => current.filter(item => !items.includes(item)));
      revokePreviews(items);
      onFollowBottom?.();
      if (mayRefocus && (!advance || onSendAndNext?.() === false)) textareaRef.current?.focus();
    } catch (failure) {
      useTranscriptStore.getState().removePendingPrompt(session.id, commandId);
      setError(describeError(failure));
    } finally {
      stopInput();
      document.removeEventListener('focusin', noteFocusChange);
      window.removeEventListener('blur', noteFocusChange);
      submittingRef.current = false;
      setSubmitting(false);
    }
  }, [attachments, canPrompt, canShell, onFollowBottom, onSendAndNext, session.id, setText]);

  const togglePlanMode = useCallback(async () => {
    if (planPending) return;
    setPlanPending(true);
    setError(null);
    try {
      await useSessionStore.getState().dispatchAction({
        action: 'set-plan-mode',
        session_id: session.id,
        active: !session.plan_mode_active,
      });
    } catch (failure) {
      setError(describeError(failure));
    } finally {
      setPlanPending(false);
    }
  }, [planPending, session.id, session.plan_mode_active]);

  const chooseConfig = useCallback(
    async (option: ViewerConfigOption, value: string) => {
      if (configPending) return;
      setConfigPending(option.key);
      setError(null);
      try {
        await useSessionStore.getState().dispatchAction({
          action: 'set-config',
          session_id: session.id,
          key: option.key,
          value,
        });
        setConfigOpen(false);
      } catch (failure) {
        setError(describeError(failure));
      } finally {
        setConfigPending(null);
      }
    },
    [configPending, session.id],
  );

  const runInterrupt = useCallback(
    async (key: string, action: () => Promise<unknown>) => {
      if (interruptPending) return;
      setInterruptPending(key);
      setError(null);
      try {
        await action();
      } catch (failure) {
        setError(describeError(failure));
      } finally {
        setInterruptPending(null);
      }
    },
    [interruptPending],
  );

  const insertNewline = (target: HTMLTextAreaElement) => {
    if (!canType) return;
    // execCommand('insertText') keeps the browser's native undo stack and
    // caret scroll in Chromium/Electron, firing React's onChange synchronously.
    // Fall back to controlled state + layout-effect caret restore where it is
    // unavailable (e.g. jsdom).
    if (document.activeElement === target && typeof document.execCommand === 'function') {
      const beforeStart = target.selectionStart;
      document.execCommand('insertText', false, '\n');
      if (target.selectionStart !== beforeStart) {
        setPaletteDismissed(false);
        setError(null);
        return;
      }
    }
    const current = textRef.current;
    const pending = pendingSelectionRef.current;
    const start = pending ?? Math.min(target.selectionStart ?? current.length, current.length);
    const end = pending ?? Math.min(Math.max(target.selectionEnd ?? start, start), current.length);
    const next = `${current.slice(0, start)}\n${current.slice(end)}`;
    const caret = start + 1;
    if (next === current) {
      pendingSelectionRef.current = null;
      target.setSelectionRange(caret, caret);
    } else {
      pendingSelectionRef.current = caret;
      setText(next);
    }
    setPaletteDismissed(false);
    setError(null);
  };

  const onKeyDown = (event: ReactKeyboardEvent<HTMLTextAreaElement>) => {
    if (event.nativeEvent.isComposing || event.keyCode === 229) return;
    if (event.key === 'Tab' && (event.ctrlKey || event.metaKey)) return;
    if (matches.length > 0) {
      if (event.key === 'ArrowDown') {
        event.preventDefault();
        setPaletteIndex(index => (index + 1) % matches.length);
        return;
      }
      if (event.key === 'ArrowUp') {
        event.preventDefault();
        setPaletteIndex(index => (index - 1 + matches.length) % matches.length);
        return;
      }
      if (event.key === 'Tab' || (event.key === 'Enter' && !event.shiftKey && !event.metaKey && !event.ctrlKey && !event.altKey)) {
        event.preventDefault();
        if (event.key === 'Enter' && event.repeat) { event.stopPropagation(); return; }
        acceptPalette(matches[selectedPaletteIndex]);
        return;
      }
      if (event.key === 'Escape') {
        event.preventDefault();
        setPaletteDismissed(true);
        return;
      }
    }
    if (event.key !== 'Enter') return;
    // Ctrl+Shift+Enter / Cmd+Shift+Enter runs Send & Next (desktop), and
    // Cmd+Enter sends even on a touch device.
    const sendAndNext = (event.metaKey || event.ctrlKey) && event.shiftKey && !event.altKey;
    const cmdSend = event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey;
    const plainSend = !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey && !coarsePointer;
    if (sendAndNext || cmdSend || plainSend) {
      event.preventDefault();
      // A held shortcut can outlive this composer and reach the next one.
      if (event.repeat) { event.stopPropagation(); return; }
      void submit(Boolean(sendAndNext && onSendAndNext));
      return;
    }
    // Leave plain Enter on touch devices and Shift+Enter native.
    if (!event.ctrlKey && !event.altKey && !event.metaKey) return;
    // Browsers/Electron do not insert a newline natively on Ctrl+Enter or Alt+Enter.
    if (!event.metaKey) {
      event.preventDefault();
      insertNewline(event.currentTarget);
    }
  };

  const onSendButtonKeyDown = (event: ReactKeyboardEvent<HTMLButtonElement>) => {
    if (event.key === 'Enter' && event.repeat && !event.nativeEvent.isComposing && event.keyCode !== 229) {
      event.preventDefault();
      event.stopPropagation();
    }
  };

  const policyKeys = useMemo(() => new Set(session.policy_config_keys ?? []), [session.policy_config_keys]);
  const allConfig = session.config_options ?? [];
  const modelOption = allConfig.find(option => option.key === 'model');
  const effortOption = allConfig.find(option => option.key === 'effort') ??
    allConfig.find(option => option.key === 'thought_level') ?? allConfig.find(option => option.key === 'reasoning_effort');
  const configOptions = allConfig.filter(option => option !== modelOption && option !== effortOption && !policyKeys.has(option.key));
  const canConfig = Boolean(capabilities.set_config) && !transitioning && configOptions.length > 0;

  const turnControls = turnControlView(session);
  const interrupt = turnControls.published ? turnControls.interrupt !== null : turnControls.legacyInterrupt;
  // Pending and unconfirmed deliveries show their status instead of a second press.
  const primaryControl = turnControls.pending || turnControls.uncertain || turnControls.unavailable ? null : turnControls.primary;
  const controlStatus = turnControls.pending
    ? turnControls.message || t('Steering…')
    : turnControls.uncertain
      ? t('Unconfirmed')
      : null;
  const interruptAll = Boolean(capabilities.interrupt_all) && session.verdict.interrupt_all;
  const cancelOperation = Boolean(capabilities.cancel_operation) && Boolean(session.operation?.cancellable);
  const showActions = interrupt || interruptAll || cancelOperation || primaryControl !== null || controlStatus !== null;

  const hasContent = text.trim().length > 0 || attachments.length > 0;
  const uploading = attachments.some(item => item.uploading);
  const sendDisabled =
    !canType || submitting || !hasContent || uploading || (text.startsWith('!') && !canShell);
  const shellMode = text.startsWith('!');
  const placeholder = !capabilities.open
    ? t('This session is not live.')
    : transitioning
      ? t('This session is transitioning…')
      : canPrompt
        ? isParkedRoot(session)
          ? t('Send a message to wake this session…')
          : t('Message the agent…')
        : canShell
          ? t('Shell command (!command)…')
          : t('This session cannot take messages.');

  return (
    <div className="shrink-0 border-t border-line bg-surface pb-keyboard" data-testid="composer" data-has-attachments={attachments.length > 0}>
      <div className="mx-auto w-full max-w-3xl px-3 py-2">
        {error && (
          <div
            role="alert"
            className="mb-2 flex items-start gap-2 rounded-lg border border-danger/40 bg-danger/10 px-2.5 py-1.5 text-[12px] text-danger"
          >
            <AlertTriangle className="mt-0.5 size-3.5 shrink-0" aria-hidden />
            <span className="min-w-0 flex-1 break-words">{error}</span>
            <button type="button" aria-label={t('Dismiss error')} onClick={() => setError(null)}>
              <X className="size-3.5" aria-hidden />
            </button>
          </div>
        )}

        {dictation.notice && (
          <p className="mb-2 text-[11.5px] text-muted" role="status">
            {dictation.notice}
          </p>
        )}

        {draftSaveFailed && (
          <p className="mb-2 text-[11.5px] text-muted" role="status">
            {t('Draft not saved — will retry when online')}
          </p>
        )}

        {!canType && (
          <p className="mb-2 rounded-lg border border-line bg-bg/60 px-2.5 py-1.5 text-[11.5px] text-muted" role="status">
            {placeholder}
          </p>
        )}

        <SteeringNotice session={session} />

        {showActions && (
          <div className="mb-2 flex flex-wrap items-center gap-1.5">
            {primaryControl && (
              <button
                type="button"
                disabled={interruptPending !== null}
                title={turnControls.message || primaryControl.label}
                onClick={() =>
                  void runInterrupt('turn-primary', () =>
                    useSessionStore.getState().dispatchAction({
                      action: 'turn-control',
                      session_id: session.id,
                      command: primaryControl.command,
                    }),
                  )
                }
                className="inline-flex min-h-8 items-center gap-1.5 rounded-full border border-accent/50 bg-accent/10 px-2.5 py-1 text-[11.5px] font-medium text-accent disabled:opacity-60"
              >
                {interruptPending === 'turn-primary' && <LoaderCircle className="size-3.5 animate-spin" aria-hidden />}
                {primaryControl.label}
              </button>
            )}
            {controlStatus && (
              <span
                className="inline-flex min-h-8 items-center rounded-full border border-line px-2.5 py-1 text-[11.5px] text-muted"
                title={turnControls.message || controlStatus}
              >
                {controlStatus}
              </span>
            )}
            {interrupt && (
              <button
                type="button"
                disabled={interruptPending !== null}
                onClick={() =>
                  void runInterrupt('interrupt', () =>
                    useSessionStore.getState().dispatchAction(
                      // The published command names the displayed turn; only a session
                      // that publishes no controls gets the untargeted action.
                      turnControls.interrupt
                        ? { action: 'turn-control', session_id: session.id, command: turnControls.interrupt }
                        : { action: 'interrupt-turn', session_id: session.id },
                    ),
                  )
                }
                className="inline-flex min-h-8 items-center gap-1.5 rounded-full border border-warn/50 bg-warn/10 px-2.5 py-1 text-[11.5px] font-medium text-warn disabled:opacity-60"
              >
                {interruptPending === 'interrupt' ? (
                  <LoaderCircle className="size-3.5 animate-spin" aria-hidden />
                ) : (
                  <Square className="size-3" aria-hidden />
                )}
                {t('Interrupt')}
              </button>
            )}
            {interruptAll && (
              <button
                type="button"
                disabled={interruptPending !== null}
                onClick={() =>
                  void runInterrupt('interrupt-all', () =>
                    useSessionStore.getState().dispatchAction({
                      action: 'interrupt-all',
                      session_id: session.id,
                    }),
                  )
                }
                className="inline-flex min-h-8 items-center gap-1.5 rounded-full border border-danger/50 bg-danger/10 px-2.5 py-1 text-[11.5px] font-medium text-danger disabled:opacity-60"
              >
                {interruptPending === 'interrupt-all' ? (
                  <LoaderCircle className="size-3.5 animate-spin" aria-hidden />
                ) : (
                  <Square className="size-3" aria-hidden />
                )}
                {t('Interrupt all')}
              </button>
            )}
            {cancelOperation && (
              <button
                type="button"
                disabled={interruptPending !== null}
                onClick={() =>
                  void runInterrupt('cancel', () =>
                    useSessionStore.getState().dispatchAction({
                      action: 'cancel',
                      session_id: session.id,
                    }),
                  )
                }
                className="inline-flex min-h-8 items-center gap-1.5 rounded-full border border-line px-2.5 py-1 text-[11.5px] text-muted hover:text-fg disabled:opacity-60"
              >
                {interruptPending === 'cancel' ? (
                  <LoaderCircle className="size-3.5 animate-spin" aria-hidden />
                ) : (
                  <X className="size-3.5" aria-hidden />
                )}
                {(session.operation && CANCEL_OPERATION_LABEL[session.operation.kind]?.()) ?? t('Cancel operation')}
              </button>
            )}
          </div>
        )}

        {attachments.length > 0 && (
          <ul className="mb-2 flex flex-wrap gap-1.5" aria-label={t('Attachments')}>
            {attachments.map(item => (
              <li
                key={item.id}
                className="inline-flex max-w-full items-center gap-1.5 rounded-full border border-line bg-raised py-1 pl-1.5 pr-1 text-[11px]"
              >
                {item.previewUrl ? (
                  <img src={item.previewUrl} alt="" className="size-5 shrink-0 rounded object-cover" />
                ) : (
                  <Paperclip className="size-3.5 shrink-0 text-muted" aria-hidden />
                )}
                <span className="max-w-40 overflow-hidden text-ellipsis whitespace-pre text-fg">{visiblePath(item.name)}</span>
                {item.uploading && <LoaderCircle className="size-3 animate-spin text-muted" aria-label={t('Uploading')} />}
                {item.error && (
                  <span className="text-danger" title={item.error}>
                    {t('failed')}
                  </span>
                )}
                <button
                  type="button"
                  aria-label={tf('Remove %s', visiblePath(item.name))}
                  onClick={() => removeAttachment(item.id)}
                  className="grid size-5 shrink-0 place-items-center rounded-full text-muted hover:bg-surface hover:text-fg"
                >
                  <X className="size-3" aria-hidden />
                </button>
              </li>
            ))}
          </ul>
        )}

        <div className="relative">
          {matches.length > 0 && (
            <CommandPalette
              items={matches}
              selected={selectedPaletteIndex}
              onHover={setPaletteIndex}
              onPick={acceptPalette}
            />
          )}
          {configOpen && configOptions.length > 0 && (
            <div className="absolute inset-x-0 bottom-full z-30 mb-1 max-h-72 overflow-y-auto overscroll-contain rounded-xl border border-line bg-surface p-1 shadow-xl">
              {configOptions.map(option => (
                <section key={option.key} className="py-1">
                  <p className="px-2 pb-0.5 text-[10.5px] uppercase tracking-wide text-muted">{option.label}</p>
                  <ul>
                    {option.choices.map(choice => {
                      const chosen = String(choice.value) === String(option.current);
                      return (
                        <li key={String(choice.value)}>
                          <button
                            type="button"
                            onClick={() => void chooseConfig(option, String(choice.value))}
                            disabled={configPending !== null || chosen}
                            aria-pressed={chosen}
                            className={`flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-[12.5px] ${
                              chosen ? 'bg-accent/10 text-accent' : 'text-fg hover:bg-raised'
                            } disabled:opacity-100`}
                          >
                            <span className="min-w-0 flex-1 truncate">{choiceLabel(choice)}</span>
                            {configPending === option.key && (
                              <LoaderCircle className="size-3.5 animate-spin" aria-hidden />
                            )}
                          </button>
                        </li>
                      );
                    })}
                  </ul>
                </section>
              ))}
              {policyKeys.size > 0 && (
                <p className="border-t border-line px-2 py-1 text-[10.5px] text-muted">
                  {tf('Managed by policy: %s', [...policyKeys].join(', '))}
                </p>
              )}
            </div>
          )}

          <div
            className={`flex items-end gap-1.5 rounded-xl border bg-bg p-1.5 ${dragging ? 'border-accent' : 'border-line'}`}
            onDragOver={onDragOver}
            onDragLeave={onDragLeave}
            onDrop={onDrop}
          >
            {canPrompt && (
              <div className="flex shrink-0 items-center gap-0.5 self-end pb-0.5">
                {session.prompt_images_supported && (
                  <>
                    <input
                      ref={imageInputRef}
                      type="file"
                      accept="image/*"
                      multiple
                      className="hidden"
                      aria-hidden="true"
                      tabIndex={-1}
                      onChange={event => {
                        void pickFiles(event.currentTarget.files, 'image');
                        event.currentTarget.value = '';
                      }}
                    />
                    <button
                      type="button"
                      aria-label={t('Attach image')}
                      onClick={() => imageInputRef.current?.click()}
                      className="grid size-8 place-items-center rounded-lg text-muted hover:bg-raised hover:text-fg"
                    >
                      <ImagePlus className="size-4" aria-hidden />
                    </button>
                  </>
                )}
                <>
                  <input
                    ref={fileInputRef}
                    type="file"
                    multiple
                    className="hidden"
                    aria-hidden="true"
                    tabIndex={-1}
                    onChange={event => {
                      void pickFiles(event.currentTarget.files, 'file');
                      event.currentTarget.value = '';
                    }}
                  />
                  <button
                    type="button"
                    aria-label={t('Attach file')}
                    onClick={() => fileInputRef.current?.click()}
                    className="grid size-8 place-items-center rounded-lg text-muted hover:bg-raised hover:text-fg"
                  >
                    <Paperclip className="size-4" aria-hidden />
                  </button>
                </>
              </div>
            )}
            <textarea
              ref={textareaRef}
              rows={1}
              value={text}
              disabled={!canType}
              onChange={event => {
                pendingSelectionRef.current = null;
                setText(event.target.value);
                setPaletteDismissed(false);
                setError(null);
              }}
              onKeyDown={onKeyDown}
              onPaste={onPaste}
              placeholder={placeholder}
              aria-label={t('Message')}
              className="min-h-9 max-h-composer-input min-w-0 flex-1 resize-none bg-transparent px-1 py-2 text-[15px] leading-snug text-fg outline-none placeholder:text-muted disabled:opacity-60"
            />
            {canDictate && canType && (
              <div className="flex shrink-0 items-center gap-1 self-end pb-0.5">
                {dictation.phase === 'recording' && (
                  <>
                    <span className="font-mono text-[11px] tabular-nums text-danger" aria-live="off">
                      {Math.floor(dictation.seconds / 60)}:{String(dictation.seconds % 60).padStart(2, '0')}
                    </span>
                    <button
                      type="button"
                      aria-label={t('Discard recording')}
                      title={t('Discard recording')}
                      onClick={dictation.discard}
                      className="grid size-8 place-items-center rounded-lg text-muted hover:bg-raised hover:text-fg"
                    >
                      <X className="size-4" aria-hidden />
                    </button>
                  </>
                )}
                <button
                  type="button"
                  aria-label={DICTATION_LABEL[dictation.phase]()}
                  title={DICTATION_LABEL[dictation.phase]()}
                  aria-pressed={dictation.phase === 'recording'}
                  disabled={dictation.phase === 'starting' || dictation.phase === 'transcribing'}
                  onClick={dictation.toggle}
                  className={`grid size-8 place-items-center rounded-lg disabled:opacity-60 ${
                    dictation.phase === 'recording' ? 'animate-pulse bg-danger text-white' : 'text-muted hover:bg-raised hover:text-fg'
                  }`}
                >
                  {dictation.phase === 'transcribing' || dictation.phase === 'starting' ? (
                    <LoaderCircle className="size-4 animate-spin" aria-hidden />
                  ) : dictation.phase === 'recording' ? (
                    <Square className="size-3.5 fill-current" aria-hidden />
                  ) : (
                    <Mic className="size-4" aria-hidden />
                  )}
                </button>
              </div>
            )}
            {onSendAndNext && <button
              type="button"
              onClick={() => void submit(true)}
              onKeyDown={onSendButtonKeyDown}
              aria-label={t('Send & Next')}
              title={t('Send & Next')}
              disabled={sendDisabled && !submitting}
              aria-disabled={sendDisabled}
              aria-keyshortcuts="Control+Shift+Enter Meta+Shift+Enter"
              className="grid size-9 shrink-0 self-end place-items-center rounded-lg border border-line text-fg aria-disabled:text-muted"
            >
              <ListEnd className="size-4" aria-hidden />
            </button>}
            <button
              type="button"
              aria-label={t('Send')}
              onClick={() => void submit()}
              onKeyDown={onSendButtonKeyDown}
              disabled={sendDisabled && !submitting}
              aria-disabled={sendDisabled}
              className="grid size-9 shrink-0 self-end place-items-center rounded-lg bg-accent text-accent-fg aria-disabled:bg-raised aria-disabled:text-muted"
            >
              {submitting ? (
                <LoaderCircle className="size-4 animate-spin" aria-hidden />
              ) : (
                <SendHorizontal className="size-4" aria-hidden />
              )}
            </button>
          </div>
        </div>

        <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
          {capabilities.set_plan_mode && (
            <button
              type="button"
              aria-pressed={Boolean(session.plan_mode_active)}
              aria-label={session.plan_mode_active ? t('Disable plan mode') : t('Enable plan mode')}
              disabled={planPending || !canType}
              onClick={() => void togglePlanMode()}
              className={`inline-flex min-h-7 items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-medium disabled:opacity-60 ${
                session.plan_mode_active
                  ? 'border-accent bg-accent/15 text-accent'
                  : 'border-line text-muted hover:text-fg'
              }`}
            >
              {planPending ? (
                <LoaderCircle className="size-3 animate-spin" aria-hidden />
              ) : (
                <MapIcon className="size-3" aria-hidden />
              )}
              {t('Plan mode')}
            </button>
          )}
          {[modelOption, effortOption].map((option, index) => {
            if (!option) return null;
            const { value: currentValue, matchesChoice } = configSelection(option);
            return (
              <select
                key={option.key}
                aria-label={index === 0 ? t('Model') : t('Effort')}
                value={currentValue}
                disabled={configPending !== null || !canType || !capabilities.set_config || policyKeys.has(option.key) || (option.choices.length <= 1 && matchesChoice)}
                onChange={event => void chooseConfig(option, event.target.value)}
                className="min-h-7 max-w-44 truncate rounded-full border border-line bg-raised px-2.5 text-[11px] font-medium text-fg"
              >
                {!matchesChoice && <option value={currentValue} disabled>{currentValue || `${option.label}…`}</option>}
                {option.choices.map(choice => <option key={String(choice.value)} value={String(choice.value)}>{choiceLabel(choice)}</option>)}
              </select>
            );
          })}
          {canConfig && (
            <button type="button" aria-label={t('More configuration')} aria-expanded={configOpen}
              onClick={() => setConfigOpen(open => !open)}
              className="inline-flex min-h-7 items-center rounded-full border border-line px-2.5 text-muted">
              <SlidersHorizontal className="size-3" aria-hidden />
            </button>
          )}
          <button
            type="button"
            onClick={() => setHistoryOpen(true)}
            className="inline-flex min-h-7 items-center gap-1.5 rounded-full border border-line px-2.5 py-0.5 text-[11px] text-muted hover:text-fg"
          >
            <History className="size-3" aria-hidden />
            {t('History')}
          </button>
          {shellMode && <span className="ml-auto text-[10.5px] text-muted">{canShell ? t('Shell command · runs in this session') : t('Shell commands are unavailable')}</span>}
        </div>
      </div>

      {historyOpen && (
        <PromptHistoryModal
          sessionId={session.id}
          onClose={() => setHistoryOpen(false)}
          onPick={prompt => setText(prompt)}
        />
      )}
    </div>
  );
}
