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
