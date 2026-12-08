'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { compileFunction } = require('node:vm');

const filename = require.resolve('../../extension/extension');
const loadDashboard = compileFunction(fs.readFileSync(filename, 'utf8') + '\nreturn Dashboard;', ['require', 'module'], { filename });

function planningWindow({ sidebar = true, action, chat, available = true } = {}) {
  const project = { id: 'project', name: 'Project', path: fs.realpathSync(__dirname), planningAgent: 'codex', planningSession: 'pinned' };
  const session = id => ({ id, agent: 'codex', owned: true, cwd: project.path });
  const calls = [];
  const saved = new Map();
  const disposable = { dispose() {} };
  const vscode = {
    extensions: { getExtension: () => sidebar },
    workspace: {
      workspaceFolders: [{ uri: { scheme: 'file', fsPath: project.path } }],
      createFileSystemWatcher: () => ({ onDidCreate: () => disposable, onDidChange: () => disposable })
    },
    RelativePattern: class {},
    window: {
      showWarningMessage: async (message, options, ...actions) => {
        calls.push(['warning', options.modal, ...actions]);
        return action;
      },
      showErrorMessage: async (message, options, ...actions) => {
        calls.push(['error', options.modal, options.detail, ...actions]);
        return action;
      },
      showQuickPick: async items => {
        calls.push(['picker', ...items.map(item => item.label)]);
        return items.find(item => item.label === chat);
      }
    },
    commands: { executeCommand: async command => calls.push(['command', command]) }
  };
  const Dashboard = loadDashboard(name => {
    if (name === 'vscode') return vscode;
    if (name === './runner-platform') return { codexBundle: 'fixture' };
    return name.startsWith('node:') ? require(name) : {};
  }, { exports: {} });
  const dashboard = Object.create(Dashboard.prototype);
  dashboard.context = {
    subscriptions: [],
    workspaceState: { get: key => saved.get(key), update: async (key, value) => saved.set(key, value) }
  };
  dashboard.planningInstructions = async () => '';
  dashboard.showPlanningInstructions = async () => {};
  dashboard.runner = {
    windowRequestPath: () => path.join(project.path, 'request.json'),
    takeWindowOpen: async () => null,
    health: async () => ({}),
    call: async (name, params) => {
      calls.push([name, params.sessionId]);
      switch (name) {
        case 'resolveProject': return { ...project };
        case 'codexPlanningSession': return available || params.sessionId !== 'pinned' ? session(params.sessionId) : null;
        case 'planningChoices': return [session('pinned'), session('existing')];
        case 'planning': project.planningSession = params.sessionId; return session(params.sessionId);
        default: assert.fail(`unexpected request ${name}`);
      }
    }
  };
  dashboard.sessions = {
    configuredCodexSidebar: () => true,
    openManagedPlanningSidebar: async id => { calls.push(['sidebar', id]); return false; },
    open: async (selected, runtime, options) => { calls.push(['terminal', selected.id, options.terminal]); return true; }
  };
  return { dashboard, project, calls, saved };
}

test('a separate Codex server offers reload and an explicit terminal choice', async () => {
  const { dashboard, project, calls, saved } = planningWindow();
  await dashboard.planning(project, false);
  assert.deepEqual(calls.slice(-2), [['sidebar', 'pinned'], ['warning', true, 'Reload Window', 'Open in Terminal']]);
  assert.equal(saved.size, 0);
  assert.equal(calls.some(([name]) => name === 'command' || name === 'terminal'), false);
});

test('a selected window reload reopens the exact pin when the sidebar bridge is ready', async () => {
  const { dashboard, project, calls, saved } = planningWindow({ action: 'Reload Window' });
  await dashboard.planning(project, false);
  assert.deepEqual(calls.at(-1), ['command', 'workbench.action.reloadWindow']);
  assert.equal(saved.get('planningReload').request.session.id, 'pinned');
  dashboard.sessions.openManagedPlanningSidebar = async id => { calls.push(['reloaded sidebar', id]); return true; };
  await dashboard.watchWindowOpens();
  await dashboard.watchWindowOpens();
  assert.deepEqual(calls.filter(([name]) => name === 'reloaded sidebar'), [['reloaded sidebar', 'pinned']]);
  assert.equal(calls.some(([name]) => name === 'terminal' || name === 'planning'), false);
});

test('the explicit terminal choice keeps the pinned runner-owned thread', async () => {
  const { dashboard, project, calls } = planningWindow({ action: 'Open in Terminal' });
  await dashboard.planning(project, false);
  assert.deepEqual(calls.filter(([name]) => name === 'codexPlanningSession' || name === 'terminal'), [
    ['codexPlanningSession', 'pinned'], ['codexPlanningSession', 'pinned'], ['terminal', 'pinned', true]
  ]);
  assert.equal(calls.some(([name]) => name === 'command' || name === 'planning'), false);
});

test('a connection failure offers a persistent retry of the same pinned thread', async () => {
  const { dashboard, project, calls } = planningWindow({ sidebar: false, action: 'Retry' });
  const call = dashboard.runner.call;
  let attempt = 0;
  dashboard.runner.call = async (name, params) => {
    if (name === 'codexPlanningSession' && ++attempt === 1) {
      calls.push([name, params.sessionId]);
      throw new Error('The Codex App Server could not start.');
    }
    return call(name, params);
  };
  await dashboard.planning(project, false);
  assert.deepEqual(calls.filter(([name]) => name !== 'resolveProject'), [
    ['codexPlanningSession', 'pinned'], ['error', true, 'The Codex App Server could not start.', 'Retry'],
    ['codexPlanningSession', 'pinned'], ['terminal', 'pinned', false]
  ]);
});

test('a missing pin presents an explicit replacement choice before changing the pin', async () => {
  const { dashboard, project, calls } = planningWindow({ sidebar: false, available: false, action: 'Choose Chat', chat: 'existing' });
  await dashboard.planning(project, false);
  assert.deepEqual(calls.filter(([name]) => ['error', 'picker', 'planning', 'terminal'].includes(name)), [
    ['error', true, 'The pinned Codex chat pinned is unavailable.', 'Retry', 'Choose Chat'],
    ['picker', 'existing', 'Start a new planning chat'],
    ['planning', 'existing'],
    ['terminal', 'existing', false]
  ]);
});
