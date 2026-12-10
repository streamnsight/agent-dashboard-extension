// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const { compileFunction } = require('node:vm');

const filename = require.resolve('../../extension/sessions');
const loadSessions = compileFunction(readFileSync(filename, 'utf8'), ['require', 'module'], { filename });

function createLauncher(vscode) {
  const module = { exports: {} };
  loadSessions(name => name === 'vscode' ? vscode : require(name), module);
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

test('the same Claude terminal stays open when inventory reports the full session ID', async () => {
  const launches = [];
  let reveals = 0;
  const vscode = {
    window: {
      onDidCloseTerminal: () => ({ dispose() {} }),
      createTerminal(options) {
        launches.push(options.shellArgs);
        return { show: () => reveals++ };
      }
    },
    workspace: {},
    ViewColumn: { Beside: -2 }
  };
  const launcher = createLauncher(vscode);
  const job = { id: '0b94fdbb', token: '0b94fdbb', agent: 'claude', launcher: 'claude-background', status: 'active' };
  await launcher.open(job, { claude: 'claude' });
  await launcher.open({ ...job, id: 'native-session-uuid' }, { claude: 'claude' });
  assert.deepEqual(launches, [['attach', '0b94fdbb']]);
  assert.equal(reveals, 2);
});

test('Claude live foreground chats open only in their owning editor context', async () => {
  const id = 'f0f95163-c4e9-4d9d-96c6-9de763817689';
  const requests = [];
  const vscode = {
    window: { onDidCloseTerminal: () => ({ dispose() {} }) },
    workspace: { workspaceFolders: [{ uri: { scheme: 'file', fsPath: '/workspace/project' } }] },
    extensions: { getExtension: () => ({ packageJSON: { version: '2.1.337' } }) },
    Uri: { parse: uri => uri },
    env: {
      uriScheme: 'vscode',
      asExternalUri: async uri => uri,
      openExternal: async uri => { requests.push(uri); return true; }
    }
  };
  const launcher = createLauncher(vscode);
  const chat = { id, agent: 'claude', status: 'active', cwd: '/workspace/project' };
  assert.equal(await launcher.open({ ...chat, launcher: 'claude-interactive' }, {}), false);
  assert.equal(await launcher.open({ ...chat, launcher: 'claude-vscode', cwd: '/workspace/other' }, {}), false);
  assert.equal(await launcher.open({ ...chat, launcher: 'claude-vscode' }, {}), true);
  assert.deepEqual(requests, [`vscode://anthropic.claude-code/open?session=${id}`]);
});

test('Claude Planning Chat reuses a live terminal and supplies the guide on each launch', async () => {
  const id = 'f0f95163-c4e9-4d9d-96c6-9de763817689';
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
    workspace: { workspaceFolders: [{ uri: { scheme: 'file', fsPath: '/workspace/project' } }] },
    extensions: { getExtension: () => ({ packageJSON: { version: '2.1.337' } }) },
    ViewColumn: { Beside: -2 }
  };
  const session = { id, agent: 'claude', launcher: 'claude-interactive', cwd: '/workspace/project', status: 'idle', planningGuidePending: true };
  const options = { planning: true, planningInstructions: 'Registered plan and planning guide' };
  const runtime = { claude: 'claude' };
  assert.equal(await createLauncher(vscode).open(session, runtime, options), true);
  assert.equal(await createLauncher(vscode).open(session, runtime, options), true);
  assert.equal(terminals.length, 1);
  terminals[0].exitStatus = { code: 0 };
  assert.equal(await createLauncher(vscode).open(session, runtime, options), true);
  assert.equal(terminals.length, 2);
  const args = ['--resume', id, '--permission-mode', 'manual', '--append-system-prompt', options.planningInstructions];
  for (const terminal of terminals) {
    assert.deepEqual(terminal.creationOptions.shellArgs, args);
    assert.equal(terminal.creationOptions.cwd, session.cwd);
  }
  assert.equal(reveals, 3);
});

test('a saved Claude worktree chat opens beside the board when the native extension supports it', async t => {
  const id = 'f0f95163-c4e9-4d9d-96c6-9de763817689';
  const chat = { id, agent: 'claude', launcher: 'claude-interactive', status: 'idle', cwd: '/runner/project-worktree' };
  for (const { version, projectPath, native } of [
    { version: '2.1.300', projectPath: '/workspace/project', native: true },
    { version: '2.1.299', projectPath: '/workspace/project', native: false },
    { version: '2.1.337', projectPath: '/workspace/other', native: false }
  ]) {
    await t.test(`${version} in ${projectPath}`, async () => {
      const calls = [];
      const vscode = {
        window: {
          tabGroups: { activeTabGroup: { viewColumn: 1 } },
          onDidCloseTerminal: () => ({ dispose() {} }),
          createTerminal(options) {
            calls.push(options.shellArgs);
            return { show() {} };
          }
        },
        workspace: { workspaceFolders: [{ uri: { scheme: 'file', fsPath: '/workspace/project' } }] },
        extensions: { getExtension: () => ({ packageJSON: { version } }) },
        commands: { executeCommand: async command => { calls.push(command); } },
        ViewColumn: { One: 1, Beside: -2 },
        Uri: { parse: uri => uri },
        env: {
          uriScheme: 'vscode',
          asExternalUri: async uri => uri,
          openExternal: async uri => { calls.push(uri); return true; }
        }
      };
      const launcher = createLauncher(vscode);
      assert.equal(await launcher.open(chat, { claude: 'claude' }, { projectPath, boardColumn: 1 }), true);
      assert.deepEqual(calls, native
        ? ['workbench.action.focusSecondEditorGroup', `vscode://anthropic.claude-code/open?session=${id}`]
        : [['--resume', id, '--permission-mode', 'manual']]);
    });
  }
});
