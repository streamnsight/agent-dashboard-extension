// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const { readFileSync } = require('node:fs');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const { compileFunction } = require('node:vm');

const filename = require.resolve('../../extension/sessions');
const loadSessions = compileFunction(readFileSync(filename, 'utf8'), ['require', 'module'], { filename });

function createLauncher(vscode, execFile) {
  const module = { exports: {} };
  loadSessions(name => {
    if (name === 'vscode') return vscode;
    if (name === 'node:child_process' && execFile) return { execFile };
    return require(name);
  }, module);
  return new module.exports.Sessions({ subscriptions: [] });
}

test('a discovered Codex desktop card links to the exact live thread', async () => {
  const requests = [];
  const vscode = {
    window: { onDidCloseTerminal: () => ({ dispose() {} }) },
    workspace: {},
    Uri: { parse: uri => uri },
    env: {
      async openExternal(uri) {
        requests.push(uri);
        return true;
      }
    }
  };
  const session = { id: 'desktop-thread', agent: 'codex', launcher: 'codex-desktop', status: 'active' };
  assert.equal(await createLauncher(vscode).open(session, {}), true);
  assert.deepEqual(requests, ['codex://threads/desktop-thread']);
});

test('a runner-owned Codex thread reuses its terminal on the original App Server', async () => {
  const terminals = [];
  let reveals = 0;
  const vscode = {
    window: {
      terminals,
      onDidCloseTerminal: () => ({ dispose() {} }),
      createTerminal(options) {
        const terminal = { creationOptions: options, show: () => reveals++ };
        terminals.push(terminal);
        return terminal;
      }
    },
    ViewColumn: { Beside: -2 }
  };
  const launcher = createLauncher(vscode);
  const session = { id: 'original-thread', agent: 'codex', launcher: 'codex-app-server', owned: true, status: 'waiting', cwd: '/task/worktree' };
  const runtime = { codex: '/bin/codex', codexSocket: '/runner/codex.sock' };
  assert.equal(await launcher.open(session, runtime, { sidebar: true }), false);
  assert.equal(await launcher.open(session, runtime, { terminal: true }), true);
  assert.equal(await createLauncher(vscode).open({ ...session, status: 'active' }, runtime), true);
  assert.equal(terminals.length, 1);
  const launch = terminals[0].creationOptions;
  assert.deepEqual(launch.shellArgs, ['resume', '--remote', 'unix:///runner/codex.sock', session.id]);
  assert.equal(launch.shellPath, runtime.codex);
  assert.equal(launch.cwd, session.cwd);
  assert.equal(launch.location.viewColumn, -2);
  launcher.openManagedCodexSidebar = async (id, server) => {
    assert.deepEqual([id, server], [session.id, runtime]);
    return true;
  };
  assert.equal(await launcher.open(session, runtime, { planning: true, sidebar: true }), true);
  assert.equal(reveals, 2);
});

test('a saved Codex CLI planning chat resumes by ID in its original directory', async () => {
  const launches = [];
  const launcher = createLauncher({
    window: {
      onDidCloseTerminal: () => ({ dispose() {} }),
      createTerminal(options) { launches.push(options); return { show() {} }; }
    },
    ViewColumn: { Beside: -2 }
  });
  const session = { id: 'saved-thread', agent: 'codex', launcher: 'codex-cli', status: 'unknown', cwd: __dirname };
  const runtime = { codex: process.execPath };
  const planning = { planning: true };
  assert.equal(await launcher.open({ ...session, status: 'active' }, runtime, planning), false);
  assert.equal(await launcher.open(session, runtime, { ...planning, sidebar: true }), false);
  assert.equal(await launcher.open(session, runtime, { ...planning, terminal: true }), true);
  assert.deepEqual(launches.map(({ shellArgs, cwd }) => ({ shellArgs, cwd })), [{ shellArgs: ['resume', session.id], cwd: session.cwd }]);
});

test('Planning Chat checks the original directory, executable, and managed endpoint before creating a terminal', async () => {
  const launcher = createLauncher({
    window: { onDidCloseTerminal: () => ({ dispose() {} }), createTerminal: () => assert.fail('opened a terminal') }
  });
  const session = { id: 'pinned-thread', agent: 'codex', owned: true, cwd: __dirname };
  const runtime = { codex: process.execPath, codexSocket: __filename };
  const options = { planning: true };
  await assert.rejects(launcher.open({ ...session, cwd: __filename }, runtime, options), /working directory is unavailable/);
  await assert.rejects(launcher.open(session, { ...runtime, codex: path.join(__dirname, 'missing-codex') }, options), /executable is unavailable/);
  await assert.rejects(launcher.open(session, runtime, options), /App Server socket is unavailable/);
});

test('an immediate Planning Chat terminal exit is reported even with code zero', async () => {
  const launches = [];
  const failures = [];
  let closed;
  const exit = { Unknown: 0, Process: 2, User: 3 };
  const launcher = createLauncher({
    window: {
      onDidCloseTerminal: listener => { closed = listener; return { dispose() {} }; },
      createTerminal(options) {
        const terminal = { creationOptions: options, show() {} };
        launches.push(terminal);
        return terminal;
      }
    },
    TerminalExitReason: exit,
    ViewColumn: { Beside: -2 }
  });
  const session = { id: 'pinned-thread', agent: 'codex', status: 'idle', cwd: __dirname };
  const options = { planning: true, onLaunchFailure: reason => failures.push(reason) };
  for (const status of [{ code: 0, reason: exit.Process }, { reason: exit.User }]) {
    assert.equal(await launcher.open(session, { codex: process.execPath }, options), true);
    const terminal = launches.at(-1);
    terminal.exitStatus = status;
    closed(terminal);
  }
  assert.deepEqual(failures, ['The Codex terminal exited during startup (exit code 0).']);
  assert.deepEqual(launches.map(terminal => terminal.creationOptions.shellArgs), [['resume', session.id], ['resume', session.id]]);
});

test('activating the Codex sidebar can establish the bridge before opening the pinned thread', async () => {
  const calls = [];
  const launcher = createLauncher({
    window: { onDidCloseTerminal: () => ({ dispose() {} }), createTerminal: () => assert.fail('opened a terminal') },
    workspace: { getConfiguration: () => ({ get: () => path.join(__dirname, 'bin', 'codex-sidebar') }) },
    commands: { executeCommand: async (...args) => calls.push(args) },
    Uri: { parse: uri => uri },
    env: { uriScheme: 'vscode', asExternalUri: async uri => uri }
  });
  launcher.sharedCodex = async () => calls.some(([command]) => command === 'chatgpt.openSidebar');
  assert.equal(await launcher.openManagedCodexSidebar('pinned-thread', { dataDir: __dirname }), true);
  assert.deepEqual(calls, [['chatgpt.openSidebar'], ['vscode.open', 'vscode://openai.chatgpt/local/pinned-thread']]);
});

test('managed sessions wait for the shared bridge while saved native IDE chats can open in the sidebar', async () => {
  const calls = [];
  const launcher = createLauncher({
    window: { onDidCloseTerminal: () => ({ dispose() {} }), createTerminal: () => assert.fail('opened a terminal') },
    extensions: { getExtension: id => id === 'openai.chatgpt' },
    commands: { executeCommand: async (...args) => calls.push(args) },
    Uri: { parse: uri => uri },
    env: { uriScheme: 'vscode', asExternalUri: async uri => uri + '?windowId=2' }
  });
  const session = { id: 'original-thread', agent: 'codex' };
  for (const status of ['idle', 'done', 'failed', 'waiting']) {
    assert.equal(await launcher.open({ ...session, owned: true, status }, {}, { sidebar: true }), false);
  }
  assert.deepEqual(calls, []);
  assert.equal(await launcher.open({ ...session, launcher: 'codex-vscode', status: 'idle' }, {}, { sidebar: true }), true);
  assert.deepEqual(calls, [
    ['chatgpt.openSidebar'], ['vscode.open', 'vscode://openai.chatgpt/local/original-thread?windowId=2']
  ]);
});

test('managed task cards open the exact thread only when this window shares its Codex App Server', async () => {
  const calls = [];
  const launcher = createLauncher({
    window: { onDidCloseTerminal: () => ({ dispose() {} }), createTerminal: () => assert.fail('opened a terminal') },
    commands: { executeCommand: async (...args) => calls.push(args) },
    Uri: { parse: uri => uri },
    env: { uriScheme: 'vscode', asExternalUri: async uri => uri + '?windowId=3' }
  });
  const session = { id: 'managed-thread', agent: 'codex', owned: true, status: 'active' };
  assert.equal(await launcher.open(session, {}, { sidebar: true }), false);
  launcher.sharedCodex = async runtime => runtime.codexSocket === '/shared/codex.sock';
  assert.equal(await launcher.open(session, { codexSocket: '/shared/codex.sock' }, { sidebar: true }), true);
  assert.deepEqual(calls, [
    ['chatgpt.openSidebar'], ['vscode.open', 'vscode://openai.chatgpt/local/managed-thread?windowId=3']
  ]);
});

test('an outside live Codex IDE thread can only use its original context, and Terminal never starts a second client', async () => {
  const calls = [];
  const cwd = require('node:fs').realpathSync(__dirname);
  const launcher = createLauncher({
    window: { onDidCloseTerminal: () => ({ dispose() {} }), createTerminal: () => assert.fail('opened a competing terminal') },
    workspace: { workspaceFolders: [{ uri: { fsPath: cwd, scheme: 'file' } }] },
    extensions: { getExtension: () => true },
    commands: { executeCommand: async (...args) => calls.push(args) },
    Uri: { parse: uri => uri },
    env: { uriScheme: 'vscode', asExternalUri: async uri => uri }
  });
  const session = { id: 'outside-thread', agent: 'codex', launcher: 'codex-vscode', status: 'active', cwd };
  const runtime = { codex: process.execPath };
  assert.equal(await launcher.open({ ...session, cwd: path.dirname(cwd) }, runtime, { sidebar: true }), false);
  assert.equal(await launcher.open(session, runtime, { sidebar: true }), true);
  for (const state of [{ status: 'active' }, { status: 'waiting' }, { status: 'unknown', fromHook: true },
    { status: 'unknown', input: { question: 'Waiting for a reply' } }]) {
    const live = { ...session, ...state };
    assert.equal(launcher.canOpenCodexTerminal(live), false);
    assert.equal(await launcher.open(live, runtime, { terminal: true }), false);
    assert.equal(await launcher.open({ ...live, launcher: 'codex-cli' }, runtime, { sidebar: true }), false);
  }
  assert.deepEqual(calls, [['chatgpt.openSidebar'], ['vscode.open', 'vscode://openai.chatgpt/local/outside-thread']]);
});

const claudeId = 'f0f95163-c4e9-4d9d-96c6-9de763817689';
const claudeRuntime = { claude: '/bin/claude' };

function claudeMessage(sessionId, cwd) {
  return JSON.stringify({ type: 'user', sessionId, cwd, message: { role: 'user', content: 'Original fixture message' } });
}

async function claudeWindow(t, { installed = true, history = true, choice, failLink = false, longDirectory = false, projectDirectory, execFile } = {}) {
  const config = await fs.mkdtemp(path.join(os.tmpdir(), 'dashboard-claude-'));
  t.after(() => fs.rm(config, { force: true, recursive: true }));
  const root = await fs.realpath(config);
  const cwd = longDirectory ? path.join(root, 'checkout', 'worktree'.repeat(28)) : root;
  if (history) {
    const bucket = cwd.replace(/[^a-zA-Z0-9]/g, '-');
    const directory = path.join(config, 'projects', projectDirectory || (longDirectory ? `${bucket.slice(0, 200)}-hash` : bucket));
    await fs.mkdir(directory, { recursive: true });
    await fs.writeFile(path.join(directory, `${claudeId}.jsonl`), claudeMessage(claudeId, cwd) + '\n');
  }
  const terminals = [], calls = [];
  const environment = [{ name: 'CLAUDE_CONFIG_DIR', value: config }];
  if (projectDirectory) environment.push({ name: 'CLAUDE_CODE_PROJECT_DIR_NAME', value: projectDirectory });
  const vscode = {
    window: {
      terminals,
      tabGroups: { activeTabGroup: { viewColumn: 1 } },
      onDidCloseTerminal: () => ({ dispose() {} }),
      async showWarningMessage(...args) {
        calls.push(['warning', ...args]);
        return typeof choice === 'function' ? choice() : choice;
      },
      createTerminal(options) {
        calls.push(['terminal', options.cwd, options.shellArgs]);
        const terminal = { creationOptions: options, show: () => calls.push(['show']) };
        terminals.push(terminal);
        return terminal;
      }
    },
    workspace: { workspaceFolders: [{ uri: { scheme: 'file', fsPath: root } }], getConfiguration: () => ({ get: () => environment }) },
    extensions: { getExtension: id => id === 'anthropic.claude-code' && installed },
    commands: { async executeCommand(...args) { calls.push(args); if (failLink && args[0] === 'vscode.open') throw new Error('handler failed'); } },
    Uri: { parse: uri => uri },
    env: { uriScheme: 'vscode-insiders', asExternalUri: async uri => `${uri}&windowId=3` },
    ViewColumn: { Beside: -2 }
  };
  return { launcher: createLauncher(vscode, execFile), chat: { id: claudeId, agent: 'claude', cwd, status: 'idle' }, calls, terminals, config, vscode };
}

test('Claude saved sessions and stopped managed jobs open by full ID in the native chat', async t => {
  const { launcher, chat, calls } = await claudeWindow(t);
  for (const session of [chat, { ...chat, launcher: 'claude-background', status: 'done', managed: true, token: 'f0f95163' }]) {
    assert.equal(await launcher.open(session, claudeRuntime), true);
  }
  assert.deepEqual(calls, Array(2).fill(['vscode.open', `vscode-insiders://anthropic.claude-code/open?session=${claudeId}&windowId=3`]));
});

test('a saved Claude editor opens only in the workspace rooted at its original folder', async t => {
  const { launcher, chat, calls, config, vscode } = await claudeWindow(t, { history: false });
  const cwd = path.join(chat.cwd, 'nested');
  const bucket = path.join(config, 'projects', cwd.replace(/[^a-zA-Z0-9]/g, '-'));
  await fs.mkdir(cwd);
  await fs.mkdir(bucket, { recursive: true });
  await fs.writeFile(path.join(bucket, `${claudeId}.jsonl`), `${claudeMessage(claudeId, cwd)}\n`);
  const saved = { ...chat, cwd, launcher: 'claude-vscode' };
  assert.equal(await launcher.open(saved, claudeRuntime), false);

  const folder = { uri: { scheme: 'file', fsPath: cwd } };
  vscode.workspace.workspaceFolders.push(folder);
  assert.equal(await launcher.open(saved, claudeRuntime), false);
  assert.deepEqual(calls, []);

  vscode.workspace.workspaceFolders = [folder];
  assert.equal(await launcher.open(saved, claudeRuntime), true);
  assert.deepEqual(calls, [['vscode.open', `vscode-insiders://anthropic.claude-code/open?session=${claudeId}&windowId=3`]]);
});

test('Claude Planning Chat reuses a live terminal and supplies the guide on each launch', async t => {
  const { launcher, chat, calls, terminals } = await claudeWindow(t, { choice: 'Open in Terminal' });
  const session = { ...chat, planningGuidePending: true };
  const options = { planning: true, planningInstructions: 'Registered plan and planning guide' };
  assert.equal(await launcher.open(session, claudeRuntime, options), true);
  assert.equal(await launcher.open(session, claudeRuntime, options), true);
  assert.equal(terminals.length, 1);
  terminals[0].exitStatus = { code: 0 };
  assert.equal(await launcher.open(session, claudeRuntime, options), true);
  assert.equal(terminals.length, 2);
  const args = ['--resume', chat.id, '--permission-mode', 'manual', '--append-system-prompt', options.planningInstructions];
  assert.deepEqual(calls.filter(([type]) => type === 'terminal'), Array(2).fill(['terminal', chat.cwd, args]));
  assert.equal(calls.filter(([type]) => type === 'show').length, 3);
  for (const [, warning, action] of calls.filter(([type]) => type === 'warning')) {
    assert.match(warning, /with its planning instructions/);
    assert.equal(action, 'Open in Terminal');
  }
});

test('a saved Claude session in a long worktree path opens with the original ID', async t => {
  const { launcher, chat, calls } = await claudeWindow(t, { longDirectory: true });
  assert.equal(await launcher.open(chat, claudeRuntime), true);
  assert.deepEqual(calls, [['vscode.open', `vscode-insiders://anthropic.claude-code/open?session=${claudeId}&windowId=3`]]);
});

test('a saved Claude worktree session can use history stored in its registered checkout', async t => {
  const { launcher, chat, calls, config } = await claudeWindow(t);
  const worktree = path.join(chat.cwd, 'linked worktree');
  const unrelated = path.join(chat.cwd, 'unrelated repo');
  const git = (...args) => execFileSync('git', args, { cwd: chat.cwd });
  git('init', '--quiet');
  git('-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.test', '-c', 'commit.gpgSign=false',
    'commit', '--quiet', '--allow-empty', '-m', 'fixture');
  git('worktree', 'add', '--quiet', '--detach', worktree);
  git('init', '--quiet', unrelated);

  assert.equal(await launcher.hasClaudeHistory({ ...chat, cwd: unrelated }), false);
  assert.equal(await launcher.open({ ...chat, cwd: worktree }, claudeRuntime), true);
  const bucket = chat.cwd.replace(/[^a-zA-Z0-9]/g, '-');
  await fs.writeFile(path.join(config, 'projects', bucket, `${chat.id}.jsonl`), claudeMessage(chat.id, worktree) + '\n');
  const token = chat.id.slice(0, 8);
  const legacy = { ...chat, id: token, token, cwd: worktree, launcher: 'claude-background', agentViewMissing: true };
  assert.equal(await launcher.open(legacy, claudeRuntime), true);
  assert.deepEqual(calls, Array(2).fill(['vscode.open', `vscode-insiders://anthropic.claude-code/open?session=${claudeId}&windowId=3`]));
});

test('a live Agent View job only attaches after the terminal choice, with the original token after UUID discovery', async t => {
  const { launcher, chat, calls } = await claudeWindow(t, { choice: 'Open in Terminal' });
  const job = { ...chat, id: 'f0f95163', launcher: 'claude-background', token: 'f0f95163', status: 'waiting', managed: true };
  assert.equal(await launcher.open(job, claudeRuntime), true);
  assert.equal(await launcher.open({ ...job, id: claudeId, status: 'done', pid: 123 }, claudeRuntime), true);
  assert.match(calls[0][1], /live Agent View job/);
  assert.deepEqual(calls.slice(1), [['terminal', chat.cwd, ['attach', job.token]], ['show'], ['show']]);
});

test('a stopped Agent View job resumes the saved UUID in the terminal', async t => {
  const { launcher, chat, calls, terminals, config } = await claudeWindow(t, {
    installed: false, projectDirectory: 'job_history', choice: 'Open in Terminal'
  });
  const job = { ...chat, launcher: 'claude-background', status: 'done', token: chat.id.slice(0, 8), managed: true };
  assert.equal(await launcher.open(job, claudeRuntime), true);
  assert.match(calls[0][1], /Install or enable/);
  assert.deepEqual(calls[0].slice(2), ['Open in Terminal']);
  assert.deepEqual(calls[1], ['terminal', chat.cwd, ['--resume', chat.id, '--permission-mode', 'manual']]);
  assert.equal(terminals[0].creationOptions.env.CLAUDE_CONFIG_DIR, config);
  assert.equal(terminals[0].creationOptions.env.CLAUDE_CODE_PROJECT_DIR_NAME, 'job_history');
});

test('a stopped job stored by its short token resumes its saved UUID', async t => {
  const { launcher, chat, calls, config, terminals } = await claudeWindow(t, {
    installed: false, history: false, projectDirectory: 'job_history', choice: 'Open in Terminal'
  });
  const directory = path.join(config, 'projects', 'job_history');
  await fs.mkdir(directory, { recursive: true });
  const snapshot = JSON.stringify({ type: 'file-history-snapshot', contents: '.'.repeat(300 * 1024) });
  const message = claudeMessage(chat.id, chat.cwd);
  await fs.writeFile(path.join(directory, `${chat.id}.jsonl`), [snapshot, message, snapshot, ''].join('\n'));
  const token = chat.id.slice(0, 8);
  const job = { ...chat, id: token, token, launcher: 'claude-background', status: 'unknown', agentViewMissing: true, managed: true };
  assert.equal(await launcher.open(job, claudeRuntime), true);
  assert.deepEqual(calls.find(([type]) => type === 'terminal'),
    ['terminal', chat.cwd, ['--resume', chat.id, '--permission-mode', 'manual']]);
  assert.equal(terminals[0].creationOptions.env.CLAUDE_CODE_PROJECT_DIR_NAME, 'job_history');
});

test('an absent short-token job requires a unique transcript in the owning worktree', async t => {
  const { launcher, chat, calls, config } = await claudeWindow(t, {
    history: false, projectDirectory: 'job_history', choice: 'Open in Terminal'
  });
  const directory = path.join(config, 'projects', 'job_history');
  const token = chat.id.slice(0, 8);
  const job = { ...chat, id: token, token, launcher: 'claude-background', status: 'unknown', agentViewMissing: true };
  const save = (id, cwd) => fs.writeFile(path.join(directory, `${id}.jsonl`), claudeMessage(id, cwd) + '\n');
  await fs.mkdir(directory, { recursive: true });
  assert.equal(await launcher.open(job, claudeRuntime), undefined);
  await save(chat.id, path.join(chat.cwd, 'another-worktree'));
  assert.equal(await launcher.open(job, claudeRuntime), undefined);
  await save(chat.id, chat.cwd);
  await save(`${token}-0000-4000-8000-000000000000`, chat.cwd);
  assert.equal(await launcher.open(job, claudeRuntime), undefined);
  assert.equal(calls.length, 3);
  for (const [type, message, ...actions] of calls) {
    assert.equal(type, 'warning');
    assert.match(message, /could not identify its saved UUID/);
    assert.deepEqual(actions, []);
  }
});

test('a terminal choice after an Agent View job exits resumes its UUID', async t => {
  let current;
  const { launcher, chat, calls } = await claudeWindow(t, { choice: () => {
    current = { ...current, pid: 0, agentViewMissing: true };
    return 'Open in Terminal';
  } });
  const job = { ...chat, launcher: 'claude-background', status: 'waiting', token: chat.id.slice(0, 8), pid: 1234 };
  current = job;
  assert.equal(await launcher.open(job, claudeRuntime, { refreshSession: async () => current }), true);
  assert.match(calls[0][1], /live Agent View job/);
  assert.deepEqual(calls[1], ['terminal', chat.cwd, ['--resume', chat.id, '--permission-mode', 'manual']]);
});

test('a terminal choice after a Planning Chat is saved resumes its UUID with the guide', async t => {
  const { launcher, chat, calls, config } = await claudeWindow(t, { history: false, choice: async () => {
    const directory = path.join(config, 'projects', chat.cwd.replace(/[^a-zA-Z0-9]/g, '-'));
    await fs.mkdir(directory, { recursive: true });
    await fs.writeFile(path.join(directory, `${chat.id}.jsonl`), claudeMessage(chat.id, chat.cwd) + '\n');
    return 'Open in Terminal';
  } });
  const pin = { ...chat, launcher: 'claude-new', status: 'unknown' };
  const planningInstructions = 'Use the registered project plan.';
  assert.equal(await launcher.open(pin, claudeRuntime, { planning: true, planningInstructions }), true);
  assert.match(calls[0][1], /assigns its own ID/);
  assert.deepEqual(calls[1], ['terminal', chat.cwd,
    ['--resume', chat.id, '--permission-mode', 'manual', '--append-system-prompt', planningInstructions]]);
});

test('a terminal choice for an existing Planning Chat still resumes if its transcript disappears', async t => {
  const { launcher, chat, calls, config } = await claudeWindow(t, { installed: false, choice: async () => {
    const bucket = chat.cwd.replace(/[^a-zA-Z0-9]/g, '-');
    await fs.rm(path.join(config, 'projects', bucket, `${chat.id}.jsonl`));
    return 'Open in Terminal';
  } });
  const pin = { ...chat, launcher: 'claude-new', status: 'unknown' };
  assert.equal(await launcher.open(pin, claudeRuntime, { planning: true }), true);
  assert.deepEqual(calls[1], ['terminal', chat.cwd, ['--resume', chat.id, '--permission-mode', 'manual']]);
});

test('an unknown Claude job opens its saved UUID only after Agent View confirms it is absent', async t => {
  const { launcher, chat, calls } = await claudeWindow(t);
  const job = { ...chat, launcher: 'claude-background', status: 'unknown', token: chat.id.slice(0, 8), managed: true };
  assert.equal(await launcher.open(job, claudeRuntime), undefined);
  assert.match(calls[0][1], /live Agent View job/);
  assert.equal(await launcher.open({ ...job, agentViewMissing: true }, claudeRuntime), true);
  assert.deepEqual(calls[1], ['vscode.open', `vscode-insiders://anthropic.claude-code/open?session=${chat.id}&windowId=3`]);
});

test('a live foreground terminal keeps its request, and a live Claude editor chat uses its exact saved ID', async t => {
  const { launcher, chat, calls } = await claudeWindow(t, {
    choice: 'Open in Terminal', execFile: (file, args, options, done) => done(null, { stdout: `${process.pid}\n` })
  });
  assert.equal(await launcher.open({ ...chat, launcher: 'claude-interactive', pid: 123 }, claudeRuntime, { terminal: true }), undefined);
  assert.match(calls[0][1], /original Claude Code terminal/);
  assert.equal(calls[0].length, 2);
  assert.equal(await launcher.open({ ...chat, launcher: 'claude-vscode', pid: 456, status: 'waiting' }, claudeRuntime), true);
  assert.deepEqual(calls[1], ['vscode.open', `vscode-insiders://anthropic.claude-code/open?session=${claudeId}&windowId=3`]);
});

test('a shared workspace folder does not authorize opening another window’s live Claude editor', async t => {
  const { launcher, chat, calls, vscode } = await claudeWindow(t, {
    execFile: (file, args, options, done) => done(null, { stdout: `${process.ppid}\n` })
  });
  const waiting = { ...chat, launcher: 'claude-vscode', pid: 123, status: 'waiting' };
  assert.equal(await launcher.open(waiting, claudeRuntime), undefined);
  assert.equal(await launcher.open({ ...waiting, pid: undefined }, claudeRuntime, { planning: true }), undefined);
  vscode.workspace.workspaceFolders[0].uri.fsPath = path.join(chat.cwd, 'another-folder');
  assert.equal(await launcher.open({ ...waiting, pid: 0, status: 'idle' }, claudeRuntime), false);
  assert.equal(calls.length, 2);
  for (const [kind, message, ...actions] of calls) {
    assert.equal(kind, 'warning');
    assert.match(message, /original VS Code window/);
    assert.deepEqual(actions, []);
  }
});

test('a new Claude Planning Chat requires consent and starts with the pinned ID and instructions', async t => {
  const { launcher, chat, calls } = await claudeWindow(t, { history: false });
  const planned = { ...chat, launcher: 'claude-new' };
  const options = { planning: true, planningInstructions: 'Use the project plan.' };
  assert.equal(await launcher.open(planned, claudeRuntime, options), undefined);
  assert.match(calls[0][1], /assigns its own ID/);
  assert.deepEqual(calls[0].slice(2), ['Open in Terminal']);
  assert.equal(calls.length, 1);
  assert.equal(await launcher.open(planned, claudeRuntime, { ...options, terminal: true }), true);
  assert.deepEqual(calls[1], ['terminal', chat.cwd, ['--session-id', claudeId, '--permission-mode', 'manual', '--append-system-prompt', options.planningInstructions]]);
});

test('a reserved Claude pin with saved history in a named project directory opens by its UUID', async t => {
  const { launcher, chat, calls } = await claudeWindow(t, { projectDirectory: 'planning_history' });
  const savedPin = { ...chat, launcher: 'claude-new', status: 'unknown' };
  assert.equal(await launcher.open(savedPin, claudeRuntime, { planning: true }), true);
  assert.deepEqual(calls, [['vscode.open', `vscode-insiders://anthropic.claude-code/open?session=${claudeId}&windowId=3`]]);
});

test('the terminal fallback resumes a saved Claude pin in the same named project directory', async t => {
  const { launcher, chat, calls, terminals, config } = await claudeWindow(t, {
    installed: false, projectDirectory: 'planning_history', choice: 'Open in Terminal'
  });
  const savedPin = { ...chat, launcher: 'claude-new', status: 'unknown' };
  assert.equal(await launcher.open(savedPin, claudeRuntime, { planning: true, planningInstructions: 'Use the project plan.' }), true);
  assert.deepEqual(calls[1], ['terminal', chat.cwd, ['--resume', claudeId, '--permission-mode', 'manual']]);
  assert.equal(terminals[0].creationOptions.env.CLAUDE_CONFIG_DIR, config);
  assert.equal(terminals[0].creationOptions.env.CLAUDE_CODE_PROJECT_DIR_NAME, 'planning_history');
});

test('missing extension, missing history and rejected native links offer exact terminal resume', async t => {
  for (const [settings, explanation] of [[{ installed: false }, /Install or enable/], [{ history: false }, /saved history/], [{ failLink: true }, /could not open/]]) {
    const { launcher, chat, calls } = await claudeWindow(t, { ...settings, choice: 'Open in Terminal' });
    assert.equal(await launcher.open(chat, claudeRuntime), true);
    assert.match(calls.find(([type]) => type === 'warning')[1], explanation);
    assert.deepEqual(calls.find(([type]) => type === 'terminal'), ['terminal', chat.cwd, ['--resume', claudeId, '--permission-mode', 'manual']]);
  }
});

test('metadata-only Claude history offers exact terminal resume in the same storage', async t => {
  for (const planning of [false, true]) {
    const { launcher, chat, calls, terminals, config } = await claudeWindow(t, {
      projectDirectory: 'named_history', choice: 'Open in Terminal'
    });
    const metadata = { type: 'system', subtype: 'local_command', content: 'Session renamed', sessionId: chat.id, cwd: chat.cwd };
    const command = { type: 'user', sessionId: chat.id, cwd: chat.cwd, message: { role: 'user',
      content: '<command-name>/rename</command-name>\n<command-message>rename</command-message>\n<command-args>Fixture</command-args>' } };
    const hidden = { ...JSON.parse(claudeMessage(chat.id, chat.cwd)), isMeta: true };
    const child = { ...JSON.parse(claudeMessage(chat.id, chat.cwd)), isSidechain: true };
    const other = claudeMessage('a0244479-438d-43fd-a929-deb36d2d9123', chat.cwd);
    const transcript = path.join(config, 'projects', 'named_history', `${chat.id}.jsonl`);
    const contents = [metadata, command, hidden, child, { type: 'user' }].map(entry => JSON.stringify(entry)).concat(other, '{', '').join('\n');
    await fs.writeFile(transcript, contents);

    const session = { ...chat, launcher: planning ? 'claude-new' : 'claude-interactive', planningGuidePending: planning };
    const planningInstructions = 'Use the registered project plan.';
    assert.equal(await launcher.open(session, claudeRuntime, { planning, planningInstructions }), true);
    assert.deepEqual(calls.map(([kind]) => kind), ['warning', 'terminal', 'show']);
    assert.match(calls[0][1], /saved history/);
    assert.equal(calls[0][2], 'Open in Terminal');
    const args = ['--resume', chat.id, '--permission-mode', 'manual'];
    if (planning) args.push('--append-system-prompt', planningInstructions);
    assert.deepEqual(calls[1], ['terminal', chat.cwd, args]);
    assert.equal(terminals[0].creationOptions.env.CLAUDE_CODE_PROJECT_DIR_NAME, 'named_history');
    assert.equal(await fs.readFile(transcript, 'utf8'), contents);

    if (!planning) {
      terminals[0].exitStatus = { code: 0 };
      calls.length = 0;
      await fs.appendFile(transcript, claudeMessage(chat.id, chat.cwd) + '\n');
      assert.equal(await launcher.open(session, claudeRuntime), true);
      assert.deepEqual(calls, [['vscode.open', `vscode-insiders://anthropic.claude-code/open?session=${chat.id}&windowId=3`]]);
    }
  }
});

test('a Claude voice transcript can open as conversation history', async t => {
  const { launcher, chat, calls, config } = await claudeWindow(t);
  const bucket = chat.cwd.replace(/[^a-zA-Z0-9]/g, '-');
  const record = { type: 'system', subtype: 'voice_call_talk', content: 'Original voice message',
    origin: { kind: 'voice-call' }, sessionId: chat.id, cwd: chat.cwd };
  await fs.writeFile(path.join(config, 'projects', bucket, `${chat.id}.jsonl`), JSON.stringify(record) + '\n');
  assert.equal(await launcher.open(chat, claudeRuntime), true);
  assert.deepEqual(calls, [['vscode.open', `vscode-insiders://anthropic.claude-code/open?session=${chat.id}&windowId=3`]]);
});
