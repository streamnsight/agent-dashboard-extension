'use strict';

const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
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
  assert.equal(await launcher.open(session, runtime, { card: true }), false);
  assert.equal(await launcher.open(session, runtime, { card: true, terminal: true }), true);
  assert.equal(await createLauncher(vscode).open({ ...session, status: 'active' }, runtime), true);
  assert.equal(terminals.length, 1);
  const launch = terminals[0].creationOptions;
  assert.deepEqual(launch.shellArgs, ['resume', '--remote', 'unix:///runner/codex.sock', session.id]);
  assert.equal(launch.shellPath, runtime.codex);
  assert.equal(launch.cwd, session.cwd);
  assert.equal(launch.location.viewColumn, -2);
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
  const session = { id: 'saved-thread', agent: 'codex', launcher: 'codex-cli', status: 'unknown', cwd: '/project/docs' };
  const runtime = { codex: '/bin/codex' };
  const planning = { planning: true };
  assert.equal(await launcher.open({ ...session, status: 'active' }, runtime, planning), false);
  assert.equal(await launcher.open(session, runtime, planning), true);
  assert.deepEqual(launches.map(({ shellArgs, cwd }) => ({ shellArgs, cwd })), [{ shellArgs: ['resume', session.id], cwd: session.cwd }]);
});

test('a runner-owned Codex review falls back to board details while native IDE chats open in the sidebar', async () => {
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
    assert.equal(await launcher.open({ ...session, owned: true, status }, {}, { card: true }), false);
  }
  assert.deepEqual(calls, []);
  assert.equal(await launcher.open({ ...session, launcher: 'codex-vscode', status: 'idle' }, {}, { card: true }), true);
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
  assert.equal(await launcher.open(session, {}, { card: true }), false);
  launcher.sharedCodex = async runtime => runtime.codexSocket === '/shared/codex.sock';
  const watchCodex = async () => calls.push(['watch', session.id]);
  assert.equal(await launcher.open(session, { codexSocket: '/shared/codex.sock' }, { card: true, watchCodex }), true);
  assert.deepEqual(calls, [
    ['watch', 'managed-thread'], ['chatgpt.openSidebar'], ['vscode.open', 'vscode://openai.chatgpt/local/managed-thread?windowId=3']
  ]);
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
