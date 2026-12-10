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
const sessionsFilename = require.resolve('../../extension/sessions');
const loadSessions = compileFunction(fs.readFileSync(sessionsFilename, 'utf8'), ['require', 'module'], { filename: sessionsFilename });

function planningWindow({ sidebar = true, action, chat, available = true, workspaceFile, preference } = {}) {
  const project = { id: 'project', name: 'Project', path: fs.realpathSync(__dirname), planningAgent: 'codex', planningSession: 'pinned' };
  const dataDirectory = path.join(project.path, 'dashboard-data');
  const session = id => ({ id, agent: 'codex', owned: true, cwd: project.path });
  const calls = [];
  const saved = new Map();
  const disposable = { dispose() {} };
  const setting = { globalValue: preference, workspaceValue: 'terminal' };
  const respond = actions => {
    if (!actions.includes(action)) return;
    const choice = action;
    action = undefined;
    return choice;
  };
  const vscode = {
    extensions: { getExtension: () => sidebar },
    workspace: {
      workspaceFile: workspaceFile && { scheme: 'file', fsPath: path.join(dataDirectory, workspaceFile) },
      workspaceFolders: [{ uri: { scheme: 'file', fsPath: project.path } }],
      getConfiguration(section) {
        assert.equal(section, 'agentDashboard');
        return { inspect: key => { assert.equal(key, 'openCodexSessionsIn'); return setting; } };
      },
      createFileSystemWatcher: () => ({ onDidCreate: () => disposable, onDidChange: () => disposable })
    },
    RelativePattern: class {},
    window: {
      showWarningMessage: async (message, options, ...actions) => {
        calls.push(['warning', options.modal, ...actions]);
        return respond(actions);
      },
      showErrorMessage: async (message, options, ...actions) => {
        calls.push(['error', options.modal, options.detail, ...actions]);
        return respond(actions);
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
    canOpenCodexTerminal: session => session.owned,
    configuredCodexSidebar: () => true,
    openManagedCodexSidebar: async id => { calls.push(['sidebar', id]); return false; },
    async open(selected, runtime, options) {
      if (options.sidebar) return this.openManagedCodexSidebar(selected.id, runtime);
      calls.push(['terminal', selected.id, options.terminal]);
      return true;
    }
  };
  return { dashboard, project, calls, saved, setting, vscode };
}

test('session placement is a native User setting and is read when each action opens', async () => {
  const contribution = require('../../package.json').contributes.configuration.properties['agentDashboard.openCodexSessionsIn'];
  assert.equal(contribution.scope, 'application');
  assert.equal(contribution.default, 'sidebar');
  assert.deepEqual(contribution.enum, ['sidebar', 'terminal']);
  assert.deepEqual(contribution.enumItemLabels, ['Codex Sidebar', 'Terminal']);

  const { dashboard, project, setting } = planningWindow();
  const worktree = path.dirname(project.path);
  const worker = { id: 'saved-worker', agent: 'codex', owned: true, cwd: worktree };
  const reviewer = { ...worker, id: 'saved-reviewer', cwd: project.path };
  const task = { key: `${project.id}:TEST-01`, projectId: project.id, runId: 'run' };
  const run = { id: task.runId, agent: 'codex', sessionId: worker.id, worktree };
  const connection = { projectId: project.id, panel: {}, state: {
    projects: { [project.id]: project }, tasks: { [task.key]: task }, runs: { [run.id]: run }, sessions: { [`codex:${worker.id}`]: worker }
  } };
  const rpc = dashboard.runner.call;
  dashboard.runner.call = async (name, params) => {
    if (name !== 'watchCodex') return rpc(name, params);
    assert.equal(params.taskKey, task.key);
    if (!params.sessionId) return worker;
    assert.equal(params.sessionId, reviewer.id);
    return reviewer;
  };
  dashboard.open = async id => assert.equal(id, project.id);
  const launches = [];
  dashboard.sessions.open = async (session, runtime, { terminal, sidebar }) => {
    assert.equal(Boolean(terminal) !== Boolean(sidebar), true);
    launches.push([session.id, session.cwd, terminal ? 'terminal' : 'sidebar']);
    return true;
  };

  for (const placement of ['sidebar', 'terminal']) {
    setting.globalValue = placement === 'sidebar' ? undefined : placement;
    await dashboard.onMessage(connection, { type: 'session', taskKey: task.key });
    await dashboard.onMessage(connection, { type: 'reviewSession', taskKey: task.key, sessionId: reviewer.id });
    await dashboard.onMessage(connection, { type: 'planning', projectId: project.id });
    await dashboard.showProjectBoard(project);
    assert.deepEqual(launches.splice(0), [
      [worker.id, worktree, placement], [reviewer.id, reviewer.cwd, placement],
      ['pinned', project.path, placement], ['pinned', project.path, placement]
    ]);
  }
  setting.globalValue = 'sidebar';
  await dashboard.onMessage(connection, { type: 'session', taskKey: task.key, terminal: true });
  assert.deepEqual(launches, [[worker.id, worktree, 'terminal']]);
});

function outsideCodexCard({ preference, sidebar = true, launcher = 'codex-cli', boardStatus = 'idle' } = {}) {
  const { dashboard, project, setting, vscode } = planningWindow({ preference, sidebar });
  const session = { id: 'outside-thread', agent: 'codex', launcher, status: boardStatus, cwd: project.path };
  const sessionKey = `codex:${session.id}`;
  const task = { key: `${project.id}:TEST-01`, projectId: project.id, runId: 'run' };
  const run = { id: task.runId, agent: 'codex', sessionId: session.id, imported: true };
  const connection = { projectId: project.id, panel: {}, state: {
    projects: { [project.id]: project }, tasks: { [task.key]: task }, runs: { [run.id]: run }, sessions: { [sessionKey]: session }
  } };
  const result = { terminals: [], sidebar: [], drawers: [] };
  const inventory = { sessions: connection.state.sessions, reads: 0 };
  vscode.ViewColumn = { Beside: -2 };
  vscode.Uri = { parse: uri => uri };
  vscode.env = { uriScheme: 'vscode', asExternalUri: async uri => uri };
  vscode.commands.executeCommand = async (command, uri) => {
    if (command === 'vscode.open') result.sidebar.push(uri);
  };
  vscode.window.onDidCloseTerminal = () => ({ dispose() {} });
  vscode.window.createTerminal = ({ shellArgs, cwd }) => {
    result.terminals.push({ shellArgs, cwd });
    return { show() {} };
  };
  dashboard.runner.call = async (action, params) => {
    assert.equal(action, 'board');
    assert.equal(params.projectId, project.id);
    inventory.reads++;
    return { sessions: inventory.sessions };
  };
  dashboard.runner.health = async () => ({ codex: '/fixture/codex' });
  dashboard.showDetails = async (_connection, taskKey) => result.drawers.push(taskKey);
  const module = { exports: {} };
  loadSessions(name => name === 'vscode' ? vscode : require(name), module);
  dashboard.sessions = new module.exports.Sessions({ subscriptions: [] });
  const open = terminal => dashboard.onMessage(connection, { type: 'session', taskKey: task.key, terminal });
  return { open, task, session, sessionKey, result, inventory, setting, vscode };
}

test('an outside Codex card checks the original thread before its first launch', async t => {
  const cases = [
    { name: 'Terminal preference with an IDE thread that became active', preference: 'terminal', launcher: 'codex-vscode', status: 'active', expect: 'details' },
    { name: 'explicit terminal override with a CLI thread that became active', terminal: true, status: 'active', expect: 'details' },
    { name: 'Sidebar with an unconfirmed CLI thread', boardStatus: 'unknown', status: 'unknown', expect: 'details' },
    { name: 'Terminal with an unconfirmed CLI thread', preference: 'terminal', status: 'unknown', expect: 'details' },
    { name: 'Sidebar with an active IDE thread in its original workspace', launcher: 'codex-vscode', status: 'active', expect: 'sidebar' },
    { name: 'Terminal with a CLI thread confirmed idle', preference: 'terminal', boardStatus: 'unknown', status: 'idle', expect: 'terminal' },
    { name: 'Sidebar with a CLI thread confirmed idle', boardStatus: 'unknown', status: 'idle', expect: 'sidebar' },
    { name: 'Terminal with a removed thread', preference: 'terminal', expect: 'details' }
  ];
  for (const fixture of cases) {
    await t.test(fixture.name, async () => {
      const { open, task, session, sessionKey, result, inventory } = outsideCodexCard(fixture);
      inventory.sessions = { 'codex:replacement': { ...session, id: 'replacement' } };
      if (fixture.status) inventory.sessions[sessionKey] = { ...session, status: fixture.status };
      await open(fixture.terminal);
      assert.deepEqual(result, {
        terminals: fixture.expect === 'terminal' ? [{ shellArgs: ['resume', session.id], cwd: session.cwd }] : [],
        sidebar: fixture.expect === 'sidebar' ? [`vscode://openai.chatgpt/local/${session.id}`] : [],
        drawers: fixture.expect === 'details' ? [task.key] : []
      });
      assert.equal(inventory.reads, 1);
    });
  }
});

test('outside Codex recovery rechecks the original thread after the owner chooses an action', async t => {
  for (const [choice, status] of [['Open in Terminal', 'idle'], ['Open in Terminal', 'active'],
    ['Retry', 'active'], ['Open in Terminal', undefined]]) {
    await t.test(`${choice} with the thread ${status || 'missing'}`, async () => {
      const { open, task, session, sessionKey, result, inventory, setting, vscode } = outsideCodexCard({ sidebar: false });
      vscode.window.showErrorMessage = async (_message, { modal }, ...actions) => {
        assert.equal(modal, true);
        assert.deepEqual(actions, ['Retry', 'Open in Terminal']);
        // The runner observes the change before the board's next periodic refresh.
        inventory.sessions = { 'codex:replacement': { ...session, id: 'replacement' } };
        if (status) inventory.sessions[sessionKey] = { ...session, status };
        if (choice === 'Retry') setting.globalValue = 'terminal';
        return choice;
      };
      await open();
      assert.deepEqual(result.terminals, status === 'idle' ? [{ shellArgs: ['resume', session.id], cwd: session.cwd }] : []);
      assert.deepEqual(result.drawers, status === 'idle' ? [] : [task.key]);
      assert.equal(inventory.reads, 1);
    });
  }
});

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
    { terminal: false }, { terminal: false },
    { terminal: false, planning: true, planningInstructions: `Use ${project.path} for planning.` }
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
  const open = dashboard.sessions.open.bind(dashboard.sessions);
  dashboard.sessions.open = async (session, runtime, options) => {
    assert.deepEqual(session, reviewer);
    return open(session, runtime, options);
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
    return { id: sessionId, agent: 'codex', owned: true, cwd: project.path };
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

test('a Global Board worker link opens in the owning project and rejects a changed worker ID', async () => {
  const { dashboard, project, calls } = planningWindow({ action: 'Open in Terminal' });
  const task = { key: `${project.id}:TEST-01`, projectId: project.id, runId: 'run' };
  const worker = { id: 'worker', agent: 'codex', owned: true, cwd: path.dirname(project.path) };
  const run = { id: task.runId, agent: 'codex', sessionId: worker.id, worktree: worker.cwd };
  const connection = { projectId: '', panel: {}, state: {
    projects: { [project.id]: project }, tasks: { [task.key]: task }, runs: { [run.id]: run }, sessions: { [`codex:${worker.id}`]: worker }
  } };
  let queued, root;
  dashboard.projectWindowRoot = async () => root;
  dashboard.runner.queueWindowOpen = async (kind, directory, request) => {
    assert.deepEqual([kind, directory], ['worker-session', project.path]);
    queued = request;
  };
  dashboard.openFolder = async directory => calls.push(['folder', directory]);
  await dashboard.onMessage(connection, { type: 'session', taskKey: task.key });
  assert.deepEqual(calls, [['folder', project.path]]);
  assert.deepEqual(queued, { taskKey: task.key, sessionId: worker.id, terminal: false, projectId: project.id });

  let current = worker;
  const rpc = dashboard.runner.call;
  dashboard.runner.call = async (name, params) => {
    if (name !== 'watchCodex') return rpc(name, params);
    assert.deepEqual(params, { taskKey: task.key });
    return current;
  };
  dashboard.runner.takeWindowOpen = async () => queued;
  dashboard.open = async id => calls.push(['board', id]);
  let sidebarReady = true;
  dashboard.sessions.open = async (session, runtime, { sidebar, terminal }) => {
    assert.deepEqual(session, worker);
    assert.equal(Boolean(sidebar) !== Boolean(terminal), true);
    calls.push([sidebar ? 'sidebar' : 'terminal', session.id]);
    return terminal || sidebarReady;
  };
  root = project.path;
  await dashboard.resumeWindowOpen('worker-session', root);
  assert.deepEqual(calls.slice(-2), [['board', project.id], ['sidebar', worker.id]]);
  current = { ...worker, id: 'replacement' };
  await dashboard.resumeWindowOpen('worker-session', root);
  assert.deepEqual(calls.at(-1), ['error', true, 'The saved worker session changed. Reopen the current session from the board.', 'Retry']);

  current = worker;
  root = run.worktree;
  calls.length = 0;
  await dashboard.onMessage(connection, { type: 'session', taskKey: task.key });
  assert.deepEqual(calls, [['resolveProject', undefined], ['sidebar', worker.id]]);

  sidebarReady = false;
  dashboard.sessions.configuredCodexSidebar = () => false;
  await dashboard.onMessage(connection, { type: 'session', taskKey: task.key });
  assert.deepEqual(calls.slice(-3), [['warning', true, 'Connect Sidebar', 'Open in Terminal'],
    ['resolveProject', undefined], ['terminal', worker.id]]);
});

test('a planning connection failure retries the same pin and a missing sidebar offers an explicit terminal', async () => {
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
    ['codexPlanningSession', 'pinned'], ['error', true, 'The Codex extension is unavailable in this window.', 'Retry', 'Open in Terminal']
  ]);
});

test('the board sends the bundled guide and owner question once when a new Codex chat opens', async () => {
  const { dashboard, project, calls } = planningWindow({ sidebar: false, action: 'Retry', preference: 'terminal' });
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
    ['terminal', 'new-planning-chat', true], ['terminal', 'new-planning-chat', true]
  ]);
});

test('opening Planning Chat continues a pending Codex setup', async () => {
  const { dashboard, project, calls } = planningWindow();
  const opening = { ...project, planningSession: '', pendingCodexPlanning: { session: { id: 'reserved' } } };
  assert.deepEqual(await dashboard.choosePlanning(opening), { agent: 'codex' });
  assert.deepEqual(calls, []);
});

test('a missing pin presents an explicit replacement choice before changing the pin', async () => {
  const { dashboard, project, calls } = planningWindow({ sidebar: false, available: false, action: 'Choose Chat', chat: 'existing', preference: 'terminal' });
  await dashboard.planning(project);
  assert.deepEqual(calls.filter(([name]) => ['error', 'picker', 'planning', 'terminal'].includes(name)), [
    ['error', true, 'The pinned Codex chat pinned is unavailable.', 'Retry', 'Choose Chat'],
    ['picker', 'existing', 'Start a new planning chat'],
    ['planning', 'existing'],
    ['terminal', 'existing', true]
  ]);
});
