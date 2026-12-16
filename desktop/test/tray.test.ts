import { test } from 'node:test';
import assert from 'node:assert/strict';
import type { Menu, MenuItemConstructorOptions, Tray } from 'electron';
import { TrayController, type TrayState, type TrayTarget } from '../electron/tray.ts';

function makeTray(platform: NodeJS.Platform = 'win32') {
  let menu: MenuItemConstructorOptions[] = [];
  let connection = 'a';
  const opened: TrayTarget[] = [];
  let priority = 0;
  const preferences: boolean[] = [];
  const tray = { on: () => tray, setToolTip() {}, setTitle() {}, setContextMenu() {}, destroy() {} } as unknown as Tray;
  const controller = new TrayController({
    platform,
    createTray: () => tray,
    buildMenu: items => { menu = items; return {} as Menu; },
    getConnectionId: () => connection,
    actions: {
      openPriority() { priority++; }, openTarget: target => opened.push(target), show() {},
      setAway() {}, setMinimizeToTray: enabled => preferences.push(enabled), quit() {},
    },
  });
  const state = (patch: Partial<TrayState> = {}): TrayState => ({
    connectionId: 'a', pageIdentity: 'a-1', connected: true, count: 1, working: 3,
    urgent: [{ sessionId: 's', decisionId: 'd', label: 'urgent' }], away: false, minimizeToTray: false,
    ...patch,
  });
  const choose = (item: MenuItemConstructorOptions, clicked: object = {}) =>
    item.click?.(clicked as never, {} as never, {} as never);
  return {
    controller, choose, opened, preferences, state,
    menu: () => menu,
    setConnection: (id: string) => { connection = id; },
    priorityCount: () => priority,
  };
}

test('a tray menu shows both counts and drops targets after a clear or connection switch', () => {
  const { controller, opened, state, menu, setConnection } = makeTray('linux');
  controller.setState(state());
  assert.equal(menu()[0].label, '1 needs you · 3 working');
  const item = menu()[2];
  const chooseOld = () => item.click!({} as never, {} as never, {} as never);
  chooseOld();
  assert.deepEqual(opened, state().urgent);
  setConnection('b');
  chooseOld();
  assert.equal(opened.length, 1);
  setConnection('a');
  controller.clearState();
  chooseOld();
  assert.equal(opened.length, 1);
  assert.equal(controller.isActive(), false);
  controller.dispose();
});

test('tray clicks survive a new report for the same page but reject removed targets and previous connections', () => {
  const { controller, choose, opened, state, menu, priorityCount, setConnection } = makeTray();
  controller.setState(state());
  const openPriority = menu()[1];
  const quickJump = menu()[2];
  // A count change replaces the report and rebuilds the menu without changing the page.
  controller.setState(state({
    count: 2,
    urgent: [
      { sessionId: 's', decisionId: 'd', label: 'urgent' },
      { sessionId: 't', decisionId: 'e', label: 'second' },
    ],
  }));
  choose(openPriority);
  choose(quickJump);
  assert.equal(priorityCount(), 1);
  assert.deepEqual(opened, [{ sessionId: 's', decisionId: 'd', label: 'urgent' }]);

  // A removed target is refused.
  controller.setState(state({ urgent: [{ sessionId: 't', decisionId: 'e', label: 'second' }] }));
  choose(quickJump);
  assert.equal(opened.length, 1);

  // Switching away and back gives the same connection id a new document identity; the old menu is stale.
  setConnection('b');
  controller.clearState();
  setConnection('a');
  controller.setState(state({ pageIdentity: 'a-2', urgent: [{ sessionId: 's', decisionId: 'd', label: 'urgent' }] }));
  choose(openPriority);
  choose(quickJump);
  assert.equal(priorityCount(), 1);
  assert.equal(opened.length, 1);

  // A current menu still works after switching back.
  choose(menu()[1]);
  choose(menu()[2]);
  assert.equal(priorityCount(), 2);
  assert.equal(opened.length, 2);
  controller.dispose();
});

test('the Minimize to tray checkbox reflects saved preferences offline and after a rebuilt menu', () => {
  const { controller, choose, preferences, state, menu } = makeTray();
  const checkbox = () => menu().find(item => item.type === 'checkbox')!;
  controller.setMinimizeToTray(true);
  assert.equal(menu()[0].label, 'Disconnected');
  assert.equal(checkbox().checked, true);
  controller.setState(state({ minimizeToTray: true }));
  assert.equal(checkbox().checked, true);
  // A count change replaces the report object; the clicked checkbox still applies its checked value.
  const staleCheckbox = checkbox();
  controller.setState(state({ count: 2, minimizeToTray: true }));
  choose(staleCheckbox, { checked: true });
  assert.deepEqual(preferences, [true]);
  controller.setState(state({ pageIdentity: null, connectionId: null, connected: false, minimizeToTray: true }));
  controller.clearState();
  assert.equal(checkbox().checked, true);
  controller.setMinimizeToTray(false);
  assert.equal(checkbox().checked, false);
  controller.dispose();
});
