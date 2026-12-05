'use strict';

const assert = require('node:assert/strict');
const test = require('node:test');
const { socketPath } = require('../../extension/runner');

test('regular data directories use a private socket inside the directory', () => {
  assert.equal(socketPath('/Users/example/Library/Application Support/Agent Dashboard'),
    '/Users/example/Library/Application Support/Agent Dashboard/runner.sock');
});

test('long macOS paths use a short, stable, per-user socket path', () => {
  const directory = '/tmp/' + 'projects-with-long-names/'.repeat(5) + 'Dashboard';
  const socket = socketPath(directory);
  assert.ok(Buffer.byteLength(socket) < 100);
  assert.match(socket, /^\/tmp\/agent-dashboard-\d+-[a-f0-9]{20}\/runner\.sock$/);
  assert.equal(socketPath(directory), socket);
  assert.notEqual(socketPath(directory + '2'), socket);
});
