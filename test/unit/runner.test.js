// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const { Runner } = require('../../extension/runner');
const { dataDirectory, executableName, installRunner, socketPath } = require('../../extension/runner-platform');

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

test('runner upgrades retain the prior binaries and concurrent installs share a path', async t => {
  const root = await fs.mkdtemp(path.join(os.tmpdir(), 'dashboard-install-'));
  t.after(() => fs.rm(root, { recursive: true, force: true }));
  const data = path.join(root, 'state');
  const legacy = path.join(data, 'bin', executableName);
  const dist = path.join(root, 'dist');
  await fs.mkdir(path.dirname(legacy), { recursive: true });
  await fs.mkdir(dist);
  await fs.writeFile(legacy, 'legacy runner');
  const bundled = path.join(dist, executableName);
  await fs.writeFile(bundled, 'first runner');
  const [first, peer] = await Promise.all([installRunner(root, data), installRunner(root, data)]);
  assert.equal(first, peer);
  assert.match(path.basename(first), /^agent-dashboard-runner-[a-f0-9]{64}(?:\.exe)?$/);
  await fs.writeFile(bundled, 'second runner');
  const update = await installRunner(root, data);
  assert.notEqual(update, first);
  assert.equal(await fs.readFile(first, 'utf8'), 'first runner');
  assert.equal(await fs.readFile(update, 'utf8'), 'second runner');
  await fs.writeFile(update, 'damaged cache');
  assert.equal(await installRunner(root, data), update);
  assert.equal(await fs.readFile(update, 'utf8'), 'second runner');
  assert.equal(await fs.readFile(legacy, 'utf8'), 'legacy runner');
  assert.equal((await fs.readdir(path.dirname(legacy))).length, 3);
});

test('the matching folder claims each window request independently, once', async t => {
  const runner = new Runner('', () => ({}));
  runner.dataDir = await fs.mkdtemp(path.join(os.tmpdir(), 'dashboard-planning-'));
  t.after(() => fs.rm(runner.dataDir, { recursive: true, force: true }));
  const project = { projectId: 'one' };
  const requests = Object.entries({
    board: project,
    planning: { ...project, selection: { agent: 'codex', sessionId: 'chosen-chat' } },
    'project-settings': { ...project, setting: 'agentDashboard.maximumConcurrentProjectAgents' }
  });
  for (const [kind, request] of requests) await runner.queueWindowOpen(kind, '/projects/one', request);
  for (const [kind, expected] of requests) {
    assert.equal(await runner.takeWindowOpen(kind, '/projects/two'), null);
    const claim = () => runner.takeWindowOpen(kind, '/projects/one');
    const received = (await Promise.all([claim(), claim()])).filter(Boolean);
    assert.equal(received.length, 1);
    const { expires, ...request } = received[0];
    assert.ok(expires > Date.now());
    assert.deepEqual(request, expected);
  }
});
