import { test } from 'node:test';
import assert from 'node:assert/strict';
import type { Menu, MenuItemConstructorOptions, Tray } from 'electron';
import { TrayController, type TrayTarget } from '../electron/tray.ts';

test('a tray menu shows both counts and drops targets after a clear or connection switch', () => {
  let menu: MenuItemConstructorOptions[] = [];
  let connection = 'a';
  const opened: TrayTarget[] = [];
  const tray = { on: () => tray, setToolTip() {}, setTitle() {}, setContextMenu() {}, destroy() {} } as unknown as Tray;
  const controller = new TrayController({
    platform: 'linux',
    createTray: () => tray,
    buildMenu: items => { menu = items; return {} as Menu; },
    getConnectionId: () => connection,
    actions: {
      openPriority() {}, openTarget: target => opened.push(target), show() {},
      setAway() {}, setMinimizeToTray() {}, quit() {},
    },
  });
  const state = {
    connectionId: 'a', connected: true, count: 1, working: 3,
    urgent: [{ sessionId: 's', decisionId: 'd', label: 'urgent' }], away: false, minimizeToTray: false,
  };
  controller.setState(state);
  assert.equal(menu[0].label, '1 needs you · 3 working');
  const click = menu[2].click!;
  const choose = () => click({} as never, {} as never, {} as never);
  choose();
  assert.deepEqual(opened, state.urgent);
  connection = 'b';
  choose();
  assert.equal(opened.length, 1);
  connection = 'a';
  controller.clearState();
  choose();
  assert.equal(opened.length, 1);
  assert.equal(controller.isActive(), false);
  controller.dispose();
});
