// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { compileFunction } = require('node:vm');

const filename = require.resolve('../../extension/extension');
const loadDashboard = compileFunction(fs.readFileSync(filename, 'utf8') + '\nreturn Dashboard;', ['require', 'module'], { filename });

function planningWindow({ sidebar = true, action, chat, available = true, workspaceFile } = {}) {
  const project = { id: 'project', name: 'Project', path: fs.realpathSync(__dirname), planningAgent: 'codex', planningSession: 'pinned' };
  const dataDirectory = path.join(project.path, 'dashboard-data');
  const session = id => ({ id, agent: 'codex', owned: true, cwd: project.path });
  const calls = [];
  const saved = new Map();
  const disposable = { dispose() {} };
  const vscode = {
    extensions: { getExtension: () => sidebar },
    workspace: {
      workspaceFile: workspaceFile && { scheme: 'file', fsPath: path.join(dataDirectory, workspaceFile) },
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
  dashboard.panels = new Map();
  dashboard.context = {
    subscriptions: [],
    workspaceState: { get: key => saved.get(key), update: async (key, value) => saved.set(key, value) }
  };
  dashboard.planningInstructions = async () => '';
  dashboard.showPlanningInstructions = async () => {};
  dashboard.runner = {
    dataDir: dataDirectory,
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
    openManagedCodexSidebar: async id => { calls.push(['sidebar', id]); return false; },
    open: async (selected, runtime, options) => { calls.push(['terminal', selected.id, options.terminal]); return true; }
  };
  return { dashboard, project, calls, saved };
}

test('a separate Codex server offers reload and an explicit terminal choice', async () => {
  const { dashboard, project, calls, saved } = planningWindow();
  await dashboard.planning(project);
  assert.deepEqual(calls.slice(-2), [['sidebar', 'pinned'], ['warning', true, 'Reload Window', 'Open in Terminal']]);
  assert.equal(saved.size, 0);
  assert.equal(calls.some(([name]) => name === 'command' || name === 'terminal'), false);
});

test('board navigation and Planning Chat route to the same registered project and pin', async () => {
  const { dashboard, project, calls } = planningWindow();
  const requests = new Map();
  dashboard.projectWindowRoot = async () => undefined;
  dashboard.openFolder = async directory => calls.push(['folder', directory]);
  dashboard.runner.queueWindowOpen = async (kind, directory, request) => {
    assert.equal(directory, project.path);
    requests.set(kind, request);
  };
  await dashboard.openProjectBoard(project);
  await dashboard.planning(project);
  assert.deepEqual(requests.get('board'), { projectId: project.id });
  assert.equal(requests.get('planning').pinnedCodex, project.planningSession);

  dashboard.projectWindowRoot = async () => project.path;
  dashboard.runner.takeWindowOpen = async (kind, directory) => {
    assert.equal(directory, project.path);
    const request = requests.get(kind);
    requests.delete(kind);
    return request;
  };
  dashboard.open = async id => calls.push(['board', id]);
  await dashboard.resumeWindowOpen('board', project.path);
  assert.deepEqual(calls.slice(-3), [['board', project.id], ['codexPlanningSession', 'pinned'], ['sidebar', 'pinned']]);
  // Navigation can reveal the board even when its optional sidebar is unavailable.
  assert.equal(calls.some(([name]) => name === 'warning' || name === 'terminal'), false);
  dashboard.sessions.openManagedCodexSidebar = async id => { calls.push(['ready sidebar', id]); return true; };
  await dashboard.resumeWindowOpen('planning', project.path);
  assert.deepEqual(calls.slice(-2), [['codexPlanningSession', 'pinned'], ['ready sidebar', 'pinned']]);
  assert.equal(requests.size, 0);
});

test('Global Board task details wait for the matching Project Board to load', async () => {
  const { dashboard, project } = planningWindow();
  const other = { id: 'other', path: path.join(project.path, 'other') };
  const task = { key: `${project.id}:TEST-01`, projectId: project.id };
  const otherTask = { key: `${other.id}:TEST-01`, projectId: other.id };
  const projects = { [project.id]: project, [other.id]: other };
  const state = { projects, tasks: { [task.key]: task }, runs: {} };
  const source = { projectId: '', state: { projects, tasks: { ...state.tasks, [otherTask.key]: otherTask } } };
  const target = { projectId: project.id, panel: { visible: true } };
  const messages = [];
  const requests = [];
  dashboard.projectWindowRoot = async () => undefined;
  dashboard.runner.queueWindowOpen = async (...args) => requests.push(args);
  dashboard.openFolder = async directory => assert.equal(directory, project.path);
  dashboard.open = async id => {
    assert.equal(id, project.id);
    return target;
  };
  dashboard.runner.call = async (method, params) => {
    if (method === 'resolveProject') return Object.values(projects).find(candidate => candidate.path === params.path);
    assert.equal(method, 'board');
    assert.equal(params.projectId, project.id);
    return state;
  };
  dashboard.post = async (connection, message) => {
    assert.equal(connection, target);
    messages.push(message);
  };
  dashboard.refreshAll = () => {};

  await dashboard.onMessage(source, { type: 'details', taskKey: task.key });
  assert.deepEqual(requests, [['board', project.path, { projectId: project.id, taskKey: task.key }]]);
  dashboard.runner.takeWindowOpen = async () => requests.shift()[2];
  await dashboard.resumeWindowOpen('board', project.path);
  assert.equal(messages.some(message => message.type === 'details'), false);
  await dashboard.onMessage(target, { type: 'ready' });
  assert.deepEqual(messages.filter(message => message.open).map(message => message.key), [task.key]);

  await dashboard.onMessage(target, { type: 'details', taskKey: task.key });
  assert.deepEqual(messages.filter(message => message.open).map(message => message.key), [task.key, task.key]);
  assert.deepEqual(requests, []);

  dashboard.runner.takeWindowOpen = async () => ({ projectId: project.id, taskKey: otherTask.key });
  await dashboard.resumeWindowOpen('board', project.path);
  assert.equal(messages.at(-1).type, 'error');
  assert.equal(messages.some(message => message.key === otherTask.key), false);
});

test('a selected window reload reopens the exact pin when the sidebar bridge is ready', async t => {
  for (const [name, workspaceFile] of [['bare folder', undefined], ['single-folder .code-workspace', 'Project.code-workspace']]) {
    await t.test(name, async () => {
      const { dashboard, project, calls, saved } = planningWindow({ action: 'Reload Window', workspaceFile });
      await dashboard.planning(project);
      assert.deepEqual(calls.at(-1), ['command', 'workbench.action.reloadWindow']);
      assert.equal(saved.get('planningReload').request.session.id, 'pinned');
      dashboard.sessions.openManagedCodexSidebar = async id => { calls.push(['reloaded sidebar', id]); return true; };
      await dashboard.watchWindowOpens();
      assert.equal(saved.get('planningReload'), undefined);
      assert.equal(dashboard.context.subscriptions.length > 0, !workspaceFile);
      await dashboard.watchWindowOpens();
      assert.deepEqual(calls.filter(([name]) => name === 'reloaded sidebar'), [['reloaded sidebar', 'pinned']]);
      assert.equal(calls.some(([name]) => name === 'terminal' || name === 'planning'), false);
    });
  }
});

test('the master workspace skips project reloads even if it contains one project', async () => {
  const { dashboard, project, calls, saved } = planningWindow({ workspaceFile: 'Dashboard.code-workspace' });
  const pending = { path: project.path, request: { projectId: project.id, session: { agent: 'codex', id: 'pinned' } } };
  saved.set('planningReload', pending);
  await dashboard.watchWindowOpens();
  assert.equal(saved.get('planningReload'), pending);
  assert.deepEqual(calls, []);
  assert.equal(dashboard.context.subscriptions.length, 0);
});

test('a saved reload for another folder does not open in the current workspace', async () => {
  const { dashboard, project, calls, saved } = planningWindow({ workspaceFile: 'Project.code-workspace' });
  saved.set('planningReload', { path: path.dirname(project.path), request: { projectId: project.id, session: { agent: 'codex', id: 'pinned' } } });
  await dashboard.watchWindowOpens();
  assert.equal(saved.get('planningReload'), undefined);
  assert.deepEqual(calls, []);
});

test('the explicit terminal choice keeps the pinned runner-owned thread', async () => {
  const { dashboard, project, calls } = planningWindow({ action: 'Open in Terminal' });
  await dashboard.planning(project);
  assert.deepEqual(calls.filter(([name]) => name === 'codexPlanningSession' || name === 'terminal'), [
    ['codexPlanningSession', 'pinned'], ['codexPlanningSession', 'pinned'], ['terminal', 'pinned', true]
  ]);
  assert.equal(calls.some(([name]) => name === 'command' || name === 'planning'), false);
});

test('a failed reviewer sidebar command offers a retry and explicitly resumes the same reviewer in a terminal', async () => {
  const { dashboard, project, calls } = planningWindow({ action: 'Open in Terminal' });
  const taskKey = `${project.id}:TEST-01`;
  const reviewer = { id: 'reviewer', cwd: path.dirname(project.path), agent: 'codex', owned: true };
  const call = dashboard.runner.call;
  dashboard.runner.call = async (name, params) => {
    if (name !== 'watchCodex') return call(name, params);
    assert.deepEqual(params, { taskKey, sessionId: reviewer.id });
    calls.push([name, reviewer.id]);
    return reviewer;
  };
  dashboard.sessions.openManagedCodexSidebar = async id => {
    calls.push(['sidebar', id]);
    throw new Error('The Codex sidebar command failed.');
  };
  dashboard.sessions.open = async (session, _, options) => {
    assert.deepEqual(session, reviewer);
    calls.push(['terminal', session.id, options.terminal]);
    return true;
  };
  await dashboard.openReviewSession(project, taskKey, reviewer.id);
  assert.deepEqual(calls.filter(([name]) => name !== 'resolveProject'), [
    ['watchCodex', reviewer.id], ['sidebar', reviewer.id],
    ['error', true, 'The Codex sidebar command failed.', 'Retry', 'Open in Terminal'],
    ['watchCodex', reviewer.id], ['terminal', reviewer.id, true]
  ]);
});

test('review session routing and reload keep the same reviewer in its project window', async () => {
  const { dashboard, project, calls, saved } = planningWindow({ action: 'Reload Window' });
  const taskKey = `${project.id}:TEST-01`;
  const sessionId = 'reviewer';
  let queued, root;
  dashboard.projectWindowRoot = async () => root;
  dashboard.runner.queueWindowOpen = async (kind, directory, request) => {
    assert.equal(kind, 'review-session');
    assert.equal(directory, project.path);
    queued = request;
  };
  dashboard.openFolder = async directory => calls.push(['folder', directory]);
  dashboard.runner.takeWindowOpen = async (kind, directory) => {
    assert.equal(kind, 'review-session');
    assert.equal(directory, project.path);
    const request = queued;
    queued = undefined;
    return request;
  };
  dashboard.open = async id => calls.push(['board', id]);
  const call = dashboard.runner.call;
  dashboard.runner.call = async (name, params) => {
    if (name !== 'watchCodex') return call(name, params);
    assert.deepEqual(params, { taskKey, sessionId });
    return { id: sessionId };
  };
  await dashboard.openReviewSession(project, taskKey, sessionId);
  assert.deepEqual(calls, [['folder', project.path]]);
  assert.deepEqual(queued, { projectId: project.id, taskKey, sessionId });

  root = project.path;
  await dashboard.resumeWindowOpen('review-session', root);
  assert.deepEqual(saved.get('reviewSessionReload'), { path: root, request: { projectId: project.id, taskKey, sessionId } });
  assert.deepEqual(calls.slice(-4), [
    ['board', project.id], ['sidebar', sessionId], ['warning', true, 'Reload Window', 'Open in Terminal'],
    ['command', 'workbench.action.reloadWindow']
  ]);
  dashboard.runner.takeWindowOpen = async () => null;
  dashboard.sessions.openManagedCodexSidebar = async id => { calls.push(['connected sidebar', id]); return true; };
  await dashboard.watchWindowOpens();
  await dashboard.watchWindowOpens();
  assert.equal(saved.get('reviewSessionReload'), undefined);
  assert.deepEqual(calls.filter(([name]) => name === 'connected sidebar' || name === 'terminal'), [['connected sidebar', sessionId]]);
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
  await dashboard.planning(project);
  assert.deepEqual(calls.filter(([name]) => name !== 'resolveProject'), [
    ['codexPlanningSession', 'pinned'], ['error', true, 'The Codex App Server could not start.', 'Retry'],
    ['codexPlanningSession', 'pinned'], ['terminal', 'pinned', false]
  ]);
});

test('the board sends the bundled guide and owner question once when a new Codex chat opens', async () => {
  const { dashboard, project, calls } = planningWindow({ sidebar: false, action: 'Retry' });
  delete project.planningSession;
  delete dashboard.planningInstructions;
  dashboard.context.extensionPath = path.resolve(__dirname, '../..');
  const create = [];
  const call = dashboard.runner.call;
  let reads = 0;
  dashboard.runner.call = async (name, params) => {
    if (name === 'planningChoices') return [];
    if (name === 'planning') {
      create.push(params);
      return call(name, { ...params, sessionId: 'new-planning-chat' });
    }
    if (name === 'codexPlanningSession' && ++reads === 1) throw new Error('The Codex App Server disconnected.');
    return call(name, params);
  };
  const board = { state: { projects: { [project.id]: project }, tasks: {} } };
  for (let opening = 0; opening < 2; opening++) await dashboard.onMessage(board, { type: 'planning', projectId: project.id });

  assert.equal(create.length, 1);
  assert.equal(create[0].projectId, project.id);
  const { instructions } = create[0];
  const guide = fs.readFileSync(path.join(dashboard.context.extensionPath, 'templates', 'AGENTS.md'), 'utf8');
  assert.ok(instructions.includes(JSON.stringify(project.path)));
  assert.ok(instructions.includes(JSON.stringify(path.join(project.path, 'PLAN.md'))));
  assert.ok(instructions.endsWith(guide));
  assert.match(instructions, /What would you like this project to accomplish\?/);
  assert.equal(reads, 3);
  assert.deepEqual(calls.filter(([name]) => name === 'terminal'), [
    ['terminal', 'new-planning-chat', false], ['terminal', 'new-planning-chat', false]
  ]);
});

test('opening Planning Chat continues a pending Codex setup', async () => {
  const { dashboard, project, calls } = planningWindow();
  const opening = { ...project, planningSession: '', pendingCodexPlanning: { session: { id: 'reserved' } } };
  assert.deepEqual(await dashboard.choosePlanning(opening), { agent: 'codex' });
  assert.deepEqual(calls, []);
});

test('a missing pin presents an explicit replacement choice before changing the pin', async () => {
  const { dashboard, project, calls } = planningWindow({ sidebar: false, available: false, action: 'Choose Chat', chat: 'existing' });
  await dashboard.planning(project);
  assert.deepEqual(calls.filter(([name]) => ['error', 'picker', 'planning', 'terminal'].includes(name)), [
    ['error', true, 'The pinned Codex chat pinned is unavailable.', 'Retry', 'Choose Chat'],
    ['picker', 'existing', 'Start a new planning chat'],
    ['planning', 'existing'],
    ['terminal', 'existing', false]
  ]);
});
