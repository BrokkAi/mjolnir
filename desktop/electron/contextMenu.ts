import type { MenuItemConstructorOptions } from 'electron';
import { t } from './l10n.ts';

export interface ContextMenuInput {
  isEditable: boolean;
  misspelledWord: string;
  dictionarySuggestions: readonly string[];
  linkURL: string;
  mediaType: string;
  srcURL: string;
  x: number;
  y: number;
  selectionText: string;
  editFlags: { canUndo: boolean; canRedo: boolean; canCut: boolean; canCopy: boolean; canPaste: boolean; canSelectAll: boolean };
}
export interface ContextMenuHandlers {
  replaceMisspelling: (suggestion: string) => void;
  addToDictionary: (word: string) => void;
  openLink: (url: string) => void;
  copyText: (text: string) => void;
  copyImageAt: (x: number, y: number) => void;
}
export function isSafeHttpUrl(raw: string): boolean {
  try { const url = new URL(raw); return url.protocol === 'http:' || url.protocol === 'https:'; }
  catch { return false; }
}
export function buildContextMenuTemplate(params: ContextMenuInput, handlers: ContextMenuHandlers): MenuItemConstructorOptions[] {
  const result: MenuItemConstructorOptions[] = [];
  const group = (items: MenuItemConstructorOptions[]) => {
    if (!items.length) return;
    if (result.length) result.push({ type: 'separator' });
    result.push(...items);
  };
  if (params.isEditable && params.misspelledWord.trim().length > 0) {
    const items: MenuItemConstructorOptions[] = params.dictionarySuggestions.slice(0, 5).map(suggestion => ({ label: suggestion.replace(/&/g, '&&'), click: () => handlers.replaceMisspelling(suggestion) }));
    if (!items.length) items.push({ label: t('No spelling suggestions'), enabled: false });
    items.push({ label: t('Add to dictionary'), click: () => handlers.addToDictionary(params.misspelledWord) });
    group(items);
  }
  if (isSafeHttpUrl(params.linkURL)) group([
    { label: t('Open link'), click: () => handlers.openLink(params.linkURL) },
    { label: t('Copy link'), click: () => handlers.copyText(params.linkURL) },
  ]);
  if (params.mediaType === 'image' && params.srcURL.length > 0) group([{ label: t('Copy image'), click: () => handlers.copyImageAt(params.x, params.y) }]);
  if (params.isEditable) group([
    { role: 'undo', label: t('Undo'), enabled: params.editFlags.canUndo },
    { role: 'redo', label: t('Redo'), enabled: params.editFlags.canRedo },
    { type: 'separator' },
    { role: 'cut', label: t('Cut'), enabled: params.editFlags.canCut },
    { role: 'copy', label: t('Copy'), enabled: params.editFlags.canCopy },
    { role: 'paste', label: t('Paste'), enabled: params.editFlags.canPaste },
    { role: 'selectAll', label: t('Select All'), enabled: params.editFlags.canSelectAll },
  ]);
  else if (params.selectionText.trim().length > 0) group([{ role: 'copy', label: t('Copy'), enabled: params.editFlags.canCopy }]);
  return result;
}
