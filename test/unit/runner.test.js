'use strict';

const assert = require('node:assert/strict');
const test = require('node:test');
const os = require('node:os');
const path = require('node:path');
const { dataDirectory, socketPath } = require('../../extension/runner-platform');

test('regular private data directories use a socket inside the directory', { skip: process.platform === 'win32' }, () => {
  assert.equal(socketPath('/Users/example/Library/Application Support/Agent Dashboard'),
    '/Users/example/Library/Application Support/Agent Dashboard/runner.sock');
});

test('long Unix paths use a short, stable, per-user socket path', { skip: process.platform === 'win32' }, () => {
  const directory = '/tmp/' + 'projects-with-long-names/'.repeat(5) + 'Dashboard';
  const socket = socketPath(directory);
  assert.ok(Buffer.byteLength(socket) < 100);
  assert.match(socket, /^\/tmp\/agent-dashboard-\d+-[a-f0-9]{20}\/runner\.sock$/);
  assert.equal(socketPath(directory), socket);
  assert.notEqual(socketPath(directory + '2'), socket);
});

test('the default data directory is per-user and preserves the macOS pilot path', t => {
  const saved = process.env.AGENT_DASHBOARD_DATA_DIR;
  delete process.env.AGENT_DASHBOARD_DATA_DIR;
  t.after(() => { if (saved !== undefined) process.env.AGENT_DASHBOARD_DATA_DIR = saved; });
  if (process.platform === 'darwin') {
    assert.equal(dataDirectory(), path.join(os.homedir(), 'Library', 'Application Support', 'Agent Dashboard'));
  } else if (process.platform === 'win32') {
    assert.equal(dataDirectory(), path.join(process.env.LOCALAPPDATA || path.join(os.homedir(), 'AppData', 'Local'), 'Agent Dashboard'));
  } else {
    const previous = process.env.XDG_DATA_HOME;
    t.after(() => {
      if (previous === undefined) delete process.env.XDG_DATA_HOME;
      else process.env.XDG_DATA_HOME = previous;
    });
    process.env.XDG_DATA_HOME = 'relative';
    assert.equal(dataDirectory(), path.join(os.homedir(), '.local', 'share', 'agent-dashboard'));
    process.env.XDG_DATA_HOME = '/home/example/custom data';
    assert.equal(dataDirectory(), '/home/example/custom data/agent-dashboard');
  }
});
