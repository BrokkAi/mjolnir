import { DialogButton, ModalFrame } from '../lifecycle/ModalFrame';

// Temporary Google TOS guard, kept easy to revert when the restriction changes.
export const GEMINI_SUBAGENT_TOS_WARNING = "Using Gemini models as subagents outside Antigravity is against Google's Terms of Service";

export function isGeminiModel(model: string): boolean {
  const trimmed = model.trim();
  const withoutProvider = trimmed.includes('/') ? trimmed.slice(trimmed.indexOf('/') + 1) : trimmed;
  const normalized = withoutProvider
    .toLowerCase()
    .replace(/^(?:global|us|eu)\./, '')
    .replace(/\[[^\]]*\]$/, '');
  return normalized.startsWith('gemini') || normalized.startsWith('argon') || normalized.startsWith('g1-');
}

export function GeminiSubagentWarningModal({
  message,
  onClose,
}: {
  message: string | null;
  onClose: () => void;
}) {
  if (message === null) return null;

  return (
    <ModalFrame
      title="Model not allowed"
      onClose={onClose}
      footer={<DialogButton tone="primary" onClick={onClose}>OK</DialogButton>}
    >
      <p className="text-sm leading-relaxed text-fg">{message}</p>
    </ModalFrame>
  );
}
