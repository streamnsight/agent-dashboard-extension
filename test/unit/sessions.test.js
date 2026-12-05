'use strict';

const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const test = require('node:test');
const { compileFunction } = require('node:vm');

const filename = require.resolve('../../extension/sessions');
const loadSessions = compileFunction(readFileSync(filename, 'utf8'), ['require', 'module'], { filename });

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
  const module = { exports: {} };
  loadSessions(name => name === 'vscode' ? vscode : require(name), module);
  const { Sessions } = module.exports;
  const session = { id: 'desktop-thread', agent: 'codex', launcher: 'codex-desktop', status: 'active' };
  assert.equal(await new Sessions({ subscriptions: [] }).open(session, {}), true);
  assert.deepEqual(requests, ['codex://threads/desktop-thread']);
});
