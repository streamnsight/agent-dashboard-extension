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
    openManagedPlanningSidebar: async id => { calls.push(['sidebar', id]); return false; },
    open: async (selected, runtime, options) => { calls.push(['terminal', selected.id, options.terminal]); return true; }
  };
  return { dashboard, project, calls, saved, vscode };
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
  dashboard.sessions.openManagedPlanningSidebar = async id => { calls.push(['ready sidebar', id]); return true; };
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

test('Claude board and Planning Chat opens route the exact session to its worktree', async () => {
  const { dashboard, project, calls } = planningWindow();
  const cwd = path.dirname(project.path);
  const session = { agent: 'claude', id: 'original', cwd, status: 'idle' };
  dashboard.planningInstructions = async directory => `Use ${directory} for planning.`;
  Object.assign(project, { planningAgent: session.agent, planningSession: session.id });
  const originalCall = dashboard.runner.call;
  dashboard.runner.call = async (method, params) => {
    if (method === 'planning') return session;
    if (method === 'board') return { projects: { [project.id]: project }, sessions: { 'claude:original': session } };
    return originalCall(method, params);
  };
  dashboard.projectWindowRoot = async () => project.path;
  dashboard.openFolder = async directory => assert.equal(directory, cwd);
  const requests = [];
  dashboard.runner.queueWindowOpen = async (kind, root, request) => {
    assert.equal(kind, 'claude-session');
    assert.equal(root, cwd);
    requests.push(request);
  };
  for (const projectId of ['', project.id]) {
    await dashboard.openNativeSession({ projectId, panel: { viewColumn: 1 } }, {}, session, {});
  }
  await dashboard.planning(project);
  assert.deepEqual(requests.map(request => [request.id, request.planningProjectId]), [
    [session.id, undefined], [session.id, undefined], [session.id, project.id]
  ]);
  assert.equal(calls.some(([name]) => name === 'terminal'), false);
  dashboard.runner.takeWindowOpen = async () => requests.shift();
  dashboard.sessions.open = async (selected, runtime, { refreshSession, ...options }) => {
    assert.deepEqual(selected, session);
    assert.deepEqual(await refreshSession(), session);
    if (options.planning) {
      project.planningSession = 'replacement';
      await assert.rejects(refreshSession(), /Planning Chat pin changed/);
    }
    calls.push(['claude', selected.id, options]);
    return true;
  };
  while (requests.length) await dashboard.resumeWindowOpen('claude-session', cwd);
  assert.deepEqual(calls.filter(([name]) => name === 'claude').map(([, , options]) => options), [
    { terminal: false, fromWindowOpen: true }, { terminal: false, fromWindowOpen: true },
    { terminal: false, fromWindowOpen: true, planning: true, planningInstructions: `Use ${project.path} for planning.` }
  ]);
});

test('opening a Claude job from its worktree checks current Agent View status', async () => {
  const { dashboard, project } = planningWindow();
  const id = 'f0f95163-c4e9-4d9d-96c6-9de763817689';
  const key = `claude:${id}`;
  const saved = { id, agent: 'claude', launcher: 'claude-background', cwd: project.path, token: id.slice(0, 8), status: 'done' };
  const waiting = { ...saved, status: 'waiting', pid: 1234, reason: 'Approve the original request' };
  let current = waiting;
  dashboard.projectWindowRoot = async () => project.path;
  dashboard.runner.call = async method => {
    assert.equal(method, 'board');
    return { sessions: { [key]: current }, projects: {} };
  };
  dashboard.sessions.open = async (session, runtime, options) => {
    assert.deepEqual(session, waiting);
    assert.equal(options.terminal, false);
    current = { ...saved, agentViewMissing: true };
    assert.deepEqual(await options.refreshSession(), current);
    return true;
  };
  const connection = { panel: { viewColumn: 1 }, state: {
    sessions: { [key]: saved }, runs: { job: { agent: 'claude', sessionId: id } }
  } };
  await dashboard.openSession(connection, { runId: 'job' });
  assert.equal(current.agentViewMissing, true);
});

test('Claude cards and Planning Chat keep a waiting editor session in the current multi-root workspace', async () => {
  const { dashboard, project, vscode } = planningWindow({ workspaceFile: 'Dashboard.code-workspace' });
  vscode.workspace.workspaceFolders.push({ uri: { scheme: 'file', fsPath: path.dirname(project.path) } });
  const id = '58a3673e-4a1c-48ad-b194-94ed705092a4';
  const key = `claude:${id}`;
  const saved = { id, agent: 'claude', launcher: 'claude-interactive', cwd: project.path, status: 'idle' };
  const waiting = { ...saved, launcher: 'claude-vscode', status: 'waiting', pid: 1234, reason: 'Approve the original request' };
  Object.assign(project, { planningAgent: 'claude', planningSession: id });
  const originalCall = dashboard.runner.call;
  dashboard.runner.call = async (method, args) => {
    if (method === 'board') return { projects: { [project.id]: project }, sessions: { [key]: waiting } };
    if (method === 'planning') return waiting;
    return originalCall(method, args);
  };
  dashboard.runner.queueWindowOpen = async () => assert.fail('queued a new window for a live editor');
  dashboard.openFolder = async () => assert.fail('opened a folder window for a live editor');
  const opened = [];
  dashboard.sessions.open = async (session, runtime, options) => {
    assert.deepEqual(session, waiting);
    assert.deepEqual(await options.refreshSession(), waiting);
    opened.push(options.planning ? 'planning' : 'card');
    return true;
  };
  const task = { projectId: project.id, runId: 'editor' };
  const state = { runs: { editor: { agent: 'claude', sessionId: id } }, sessions: { [key]: saved } };
  for (const projectId of ['', project.id]) {
    await dashboard.openSession({ projectId, panel: { viewColumn: 1 }, state }, task);
  }
  await dashboard.planning(project);
  assert.deepEqual(opened, ['card', 'card', 'planning']);
});

test('a selected window reload reopens the exact pin when the sidebar bridge is ready', async t => {
  for (const [name, workspaceFile] of [['bare folder', undefined], ['single-folder .code-workspace', 'Project.code-workspace']]) {
    await t.test(name, async () => {
      const { dashboard, project, calls, saved } = planningWindow({ action: 'Reload Window', workspaceFile });
      await dashboard.planning(project);
      assert.deepEqual(calls.at(-1), ['command', 'workbench.action.reloadWindow']);
      assert.equal(saved.get('planningReload').request.session.id, 'pinned');
      dashboard.sessions.openManagedPlanningSidebar = async id => { calls.push(['reloaded sidebar', id]); return true; };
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
