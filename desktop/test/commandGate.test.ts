import assert from 'node:assert/strict';
import test from 'node:test';
import { commandDisposition, type CommandContext, type DesktopModal } from '../src/app/commandGate.ts';

const ready: CommandContext = {
  signedIn: true,
  loaded: true,
  away: false,
  modal: null,
  sessionMenuOpen: false,
  webLayersOpen: false,
  domModalOpen: false,
};

test('Boot ignores commands until signed in with a snapshot', () => {
  for (const command of ['palette', 'new-session', 'page-back', 'end-afk']) {
    assert.equal(commandDisposition(command, { ...ready, signedIn: false }), 'ignore');
    assert.equal(commandDisposition(command, { ...ready, loaded: false }), 'ignore');
  }
});

test('only end-afk passes through AFK and any underlying dialog', () => {
  const away: CommandContext = { ...ready, away: true, modal: { kind: 'palette' }, domModalOpen: true };
  assert.equal(commandDisposition('palette', away), 'ignore');
  assert.equal(commandDisposition('priority', { ...ready, away: true }), 'ignore');
  assert.equal(commandDisposition('end-afk', away), 'run');
});

const modals: DesktopModal[] = [
  { kind: 'palette' }, { kind: 'shortcuts' }, { kind: 'phone' },
  { kind: 'connections' }, { kind: 'push-branch', sessionId: 's' },
];
for (const modal of modals) {
  test(`${modal.kind} blocks shortcuts and menu commands except palette and shortcuts self-toggles`, () => {
    for (const domModalOpen of [false, true]) {
      const context = { ...ready, modal, domModalOpen };
      for (const command of ['settings', 'priority', 'phone', 'go-afk', 'new-session', 'toggle-terminal', 'find', 'next-session', 'page-back']) {
        assert.equal(commandDisposition(command, context), 'ignore', command);
      }
      for (const command of ['palette', 'shortcuts']) {
        assert.equal(commandDisposition(command, context), command === modal.kind ? 'close-modal' : 'ignore');
      }
    }
  });
}

test('session menus and web layers take precedence even over self-toggles', () => {
  for (const layer of [{ sessionMenuOpen: true }, { webLayersOpen: true }]) {
    assert.equal(commandDisposition('settings', { ...ready, ...layer }), 'ignore');
    assert.equal(commandDisposition('palette', { ...ready, ...layer, modal: { kind: 'palette' } }), 'ignore');
  }
});

test('commands pass through unless a DOM dialog or menu owns input', () => {
  for (const command of ['settings', 'palette', 'shortcuts', 'page-back', 'session-menu']) {
    assert.equal(commandDisposition(command, ready), 'run');
    assert.equal(commandDisposition(command, { ...ready, domModalOpen: true }), 'ignore');
  }
});
