'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const { Runner, socketPath } = require('../../extension/runner');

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

test('only the matching project window can claim a planning request, once', async t => {
  const runner = new Runner('', () => ({}));
  runner.dataDir = await fs.mkdtemp(path.join(os.tmpdir(), 'dashboard-planning-'));
  t.after(() => fs.rm(runner.dataDir, { recursive: true, force: true }));
  const request = { projectId: 'one', selection: { agent: 'codex', sessionId: 'chosen-chat' } };
  await runner.queuePlanningOpen('/projects/one', request);
  assert.equal(await runner.takePlanningOpen('/projects/two'), null);
  const claims = await Promise.all([runner.takePlanningOpen('/projects/one'), runner.takePlanningOpen('/projects/one')]);
  const received = claims.filter(Boolean);
  assert.equal(received.length, 1);
  assert.equal(received[0].projectId, request.projectId);
  assert.deepEqual(received[0].selection, request.selection);
});
