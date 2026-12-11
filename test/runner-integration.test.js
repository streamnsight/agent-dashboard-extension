// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { execFile, execFileSync, spawn } = require('node:child_process');
const { once } = require('node:events');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const { promisify } = require('node:util');
const { Runner } = require('../extension/runner');
const { executableName, processRunning } = require('../extension/runner-platform');

const run = promisify(execFile);
const source = path.resolve(__dirname, '..');
const windows = process.platform === 'win32';

test('independent extension hosts share a private runner and keep history across a restart', { timeout: 60000 }, async t => {
  const root = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'ade-runner-')));
  const dataDir = path.join(root, 'Long folder with spaces and Unicode café'.repeat(3), 'State #100%');
  const projectDir = path.join(root, 'Project with spaces');
  const agentsDir = path.join(root, 'Installed coding agents');
  const codex = path.join(agentsDir, windows ? 'codex fixture.exe' : 'codex fixture');
  const claude = path.join(agentsDir, windows ? 'claude fixture.exe' : 'claude fixture');
  const claudeHome = path.join(root, 'Claude profile');
  const codexArgs = path.join(root, 'Codex args.json');
  const restore = process.env.AGENT_DASHBOARD_DATA_DIR;
  process.env.AGENT_DASHBOARD_DATA_DIR = dataDir;
  const runner = new Runner(source, () => ({ codex, claude }));
  const fixtureEnv = { ...process.env, CLAUDE_CONFIG_DIR: claudeHome, CODEX_HOME: path.join(root, 'Codex profile'),
    AGENT_DASHBOARD_TEST_CODEX_ARGS: codexArgs };
  let socketDir;
  t.after(async () => {
    try {
      await runner.stop();
    } finally {
      if (restore === undefined) delete process.env.AGENT_DASHBOARD_DATA_DIR;
      else process.env.AGENT_DASHBOARD_DATA_DIR = restore;
      if (socketDir) await fs.rmdir(socketDir);
      await fs.rm(root, { recursive: true, force: true });
    }
  });

  await Promise.all([agentsDir, claudeHome, projectDir].map(directory => fs.mkdir(directory)));
  await fs.writeFile(path.join(claudeHome, 'inventory.json'), '[]');
  execFileSync('go', ['build', '-o', codex, './test/fixtures/native-agent'], { cwd: source });
  await fs.copyFile(codex, claude);
  const git = (...args) => execFileSync('git', args, { cwd: projectDir });
  git('init', '-b', 'main');
  git('-c', 'user.name=Dashboard fixture', '-c', 'user.email=dashboard@example.invalid', '-c', 'commit.gpgsign=false',
    'commit', '--allow-empty', '-m', 'Initial commit');

  const startWindow = () => run(process.execPath, ['-e', `
    const { Runner } = require('./extension/runner');
    new Runner(process.cwd(), () => ({ codex: process.argv[1], claude: process.argv[2] })).start()
      .then(runtime => console.log(JSON.stringify(runtime)))
      .catch(error => { console.error(error); process.exitCode = 1; });
  `, codex, claude], { cwd: source, env: fixtureEnv }).then(({ stdout }) => JSON.parse(stdout));
  const [first, second] = await Promise.all([startWindow(), startWindow()]);
  assert.ok(first.pid > 0);
  assert.equal(second.pid, first.pid);
  assert.equal((await runner.health()).pid, first.pid, 'a new window reconnects after both launchers exit');
  assert.equal(first.codex, codex);
  assert.equal(first.claude, claude);

  const endpoint = await runner.endpoint();
  if (windows) {
    assert.ok(endpoint.startsWith('\\\\.\\pipe\\agent-dashboard-'));
  } else {
    socketDir = path.dirname(endpoint);
    const socket = await fs.stat(endpoint);
    assert.ok(socket.isSocket());
    assert.equal(socket.uid, process.getuid());
    assert.equal(socket.mode & 0o777, 0o600);
    assert.equal((await fs.stat(socketDir)).mode & 0o777, 0o700);
  }
  const duplicate = await run(path.join(source, 'dist', executableName), ['serve', '--data-dir', dataDir], { timeout: 3000 })
    .then(() => null, error => error);
  assert.equal(duplicate?.code, 1);
  assert.match(duplicate.stderr, /runner is already using this data directory/);

  const project = await runner.call('register', { path: projectDir, agent: 'claude' });
  assert.equal(project.integrationBranch, 'main', 'the runner found and used Git for the spaced project path');
  const plan = '## Tasks\n\n### TEST-01 Keep history\n\n- Depends on: none\n\nPreserve this published task.\n\n' +
    '#### Acceptance criteria\n\n- The saved card returns after restart.\n';
  await fs.writeFile(path.join(projectDir, 'PLAN.md'), plan);
  const draft = await runner.call('preview', { projectId: project.id });
  await runner.call('publish', { projectId: project.id, revision: draft.revision });
  const { stdout } = await run(path.join(source, 'dist', executableName), ['chat-intake', '--data-dir', dataDir, 'status'], {
    cwd: projectDir, env: { ...fixtureEnv, CODEX_THREAD_ID: 'e0cb2521-9ed1-40f5-9f93-f6ad824a6e35' }
  });
  const status = JSON.parse(stdout);
  assert.equal(status.project.id, project.id);
  assert.equal(status.cards[0].spec.id, 'TEST-01');
  const args = await eventually(async () => JSON.parse(await fs.readFile(codexArgs, 'utf8')).slice(0, 3));
  assert.deepEqual(args, ['app-server', '--listen', `unix://${first.codexSocket}`]);
  const board = await eventually(async () => {
    const state = await runner.call('board');
    return state.providers.claude?.ready && state;
  });
  assert.equal(board.providers.claude.version, '2.1.337 (Claude Code)');
  await runner.call('reviewPolicy', { reviewDefault: true, reviewWorkspace: 'file:///test.code-workspace',
    reviewFolders: [{ path: project.path, folder: false, workspace: true }] });

  await runner.stop();
  assert.equal(await runner.health(), null);
  await assert.rejects(fs.stat(windows ? path.join(dataDir, 'runner.endpoint') : endpoint), { code: 'ENOENT' });
  const restarted = await startWindow();
  assert.notEqual(restarted.pid, first.pid);
  const saved = await runner.call('board', { projectId: project.id });
  assert.equal(saved.projects[project.id].name, 'Project with spaces');
  assert.equal(saved.tasks[`${project.id}:TEST-01`].status, 'todo');
  assert.equal(saved.reviewDefault, true);
  assert.equal(saved.projects[project.id].reviewPolicy.folder, false);
  assert.equal(saved.projects[project.id].reviewPolicy.workspace, true);
  await runner.call('reviewPolicy', { reviewDefault: false, reviewWorkspace: 'file:///test.code-workspace',
    reviewFolders: [{ path: project.path, folder: null, workspace: null }, { path: path.join(root, 'task worktree'), folder: true }] });
  const cleared = await runner.call('board');
  assert.equal(cleared.reviewDefault, false);
  assert.deepEqual(cleared.projects[project.id].reviewPolicy, {});
  assert.equal(await fs.readFile(path.join(dataDir, 'dashboard.sqlite')).then(data => data.toString('ascii', 0, 16)), 'SQLite format 3\0');
});

test('a live upgrade keeps the worktree, run, session and pending question across independent hosts', { timeout: 90000 }, async t => {
  const root = await fs.realpath(await fs.mkdtemp(path.join(windows ? os.tmpdir() : '/tmp', 'ade-upgrade-')));
  const directory = path.join(root, 'state');
  const oldExtension = path.join(root, 'previous');
  const oldRunner = path.join(oldExtension, 'dist', executableName);
  const nativeAgent = path.join(root, windows ? 'native-agent.exe' : 'native-agent');
  const projectPath = path.join(root, 'project');
  const previousVersion = '0.0.99';
  const version = require('../package.json').version;
  const agents = () => ({ codex: nativeAgent, claude: path.join(root, 'no-claude') });
  const host = (extension, bundledVersion, dataDir = directory) => {
    const client = new Runner(extension, agents, bundledVersion);
    client.dataDir = dataDir;
    return client;
  };
  const previous = host(oldExtension, previousVersion);
  const updated = host(source, version);
  const codexHome = process.env.CODEX_HOME;
  process.env.CODEX_HOME = path.join(root, 'codex-home');
  let fixture, fixtureExited;
  t.after(async () => {
    try {
      await updated.stop();
    } finally {
      if (codexHome === undefined) delete process.env.CODEX_HOME;
      else process.env.CODEX_HOME = codexHome;
      if (fixture) {
        fixture.kill();
        await fixtureExited;
      }
      await fs.rm(root, { recursive: true, force: true });
    }
  });
  await fs.mkdir(projectPath);
  const git = (cwd, ...args) => execFileSync('git', args, { cwd, encoding: 'utf8' }).trim();
  git(projectPath, 'init', '-b', 'main');
  git(projectPath, '-c', 'user.name=Dashboard fixture', '-c', 'user.email=dashboard@example.invalid',
    '-c', 'commit.gpgsign=false', 'commit', '--allow-empty', '-m', 'Initial commit');
  execFileSync('go', ['build', '-o', nativeAgent, './test/fixtures/native-agent'], { cwd: source });
  execFileSync('go', ['build', '-trimpath', '-ldflags', `-X=agentdashboard/internal/dashboard.Version=${previousVersion}`,
    '-o', oldRunner, './cmd/agent-dashboard-runner'], { cwd: source });

  const prior = await previous.start();
  const previousBinary = await previous.installBundledRunner(directory);
  await fs.mkdir(path.dirname(prior.codexSocket), { recursive: true });
  fixture = spawn(nativeAgent, ['serve-input-fixture', prior.codexSocket], { stdio: 'inherit' });
  fixtureExited = once(fixture, 'exit');
  await eventually(() => fs.stat(prior.codexSocket));
  const project = await previous.call('register', { path: projectPath, agent: 'codex' });
  const taskKey = `${project.id}:TEST-01`;
  await fs.writeFile(path.join(projectPath, 'PLAN.md'), '## Tasks\n\n### TEST-01 Preserve active work\n\n- Depends on: none\n\n' +
    'Keep the live session attached to the task.\n\n#### Acceptance criteria\n\n- The original session can answer its question.\n');
  const { revision } = await previous.call('preview', { projectId: project.id });
  await previous.call('publish', { projectId: project.id, revision });
  await previous.call('reviewPolicy', { reviewDefault: true, reviewFolders: [{ path: projectPath, folder: false, agentLimitFolder: 2 }] });
  await previous.call('projectRunState', { projectId: project.id, paused: false });
  await previous.call('settings', { settings: { maxConcurrent: 1 } });
  const question = async () => {
    const details = await updated.call('details', { taskKey }, 2500);
    return details.requests?.find(request => request.questions?.[0]?.text === 'Which desktop should the test app use?');
  };
  await eventually(question);
  const saved = await eventually(async () => {
    const board = await previous.call('board');
    const task = board.tasks[taskKey];
    const timing = board.runs[task?.runId]?.activeTime?.worker;
    return task?.reviewKind === 'input' && timing?.intervals.length === 1 && !timing.open && board;
  });
  const runId = saved.tasks[taskKey].runId;
  const active = saved.runs[runId];
  assert.equal(active.sessionId, 'ade-39-fixture-thread');
  const worktreeHead = git(active.worktree, 'rev-parse', 'HEAD');

  await assert.rejects(host(path.join(root, 'missing'), version).reconnect(), { code: 'ENOENT' });
  await assert.rejects(host(oldExtension, version).reconnect(), /bundled runner reported version/);
  const wrongIdentity = await run(path.join(source, 'dist', executableName), ['serve', '--data-dir', directory,
    '--replace-identity', `pid:${prior.pid + 1}`, '--replace-version', previousVersion], { timeout: 5000 }).catch(error => error);
  assert.equal(wrongIdentity.code, 1);
  assert.match(wrongIdentity.stderr, /running process changed before shutdown/);
  assert.equal((await previous.health()).pid, prior.pid, 'failed preflight and stale identity leave the old runner serving');

  const peerObservation = path.join(root, 'peer-observed-pid');
  const stage = updated.installBundledRunner.bind(updated);
  updated.installBundledRunner = async directory => {
    await eventually(() => fs.stat(peerObservation));
    return stage(directory);
  };
  const peerReconnect = () => run(process.execPath, ['-e', `
    const fs = require('node:fs/promises');
    const { Runner } = require('./extension/runner');
    const peer = new Runner(process.cwd(), () => ({}), process.argv[1]);
    const health = peer.health.bind(peer);
    peer.health = async () => {
      const active = await health();
      peer.health = health;
      await fs.writeFile(process.argv[2], String(active?.pid));
      return active;
    };
    peer.reconnect().then(result => console.log(JSON.stringify(result))).catch(error => { console.error(error); process.exitCode = 1; });
  `, version, peerObservation], { cwd: source, env: { ...process.env, AGENT_DASHBOARD_DATA_DIR: directory } })
    .then(({ stdout }) => JSON.parse(stdout));
  const [replacement, peer] = await Promise.all([updated.reconnect(), peerReconnect()]);
  assert.equal(await fs.readFile(peerObservation, 'utf8'), String(prior.pid), 'both clients observed the old runner');
  assert.equal(replacement.version, version);
  assert.notEqual(replacement.pid, prior.pid);
  assert.equal(peer.pid, replacement.pid);
  assert.equal(peer.version, version);
  await eventually(async () => !processRunning(prior.pid));
  assert.equal((await run(previousBinary, ['--version'])).stdout.trim(), previousVersion);
  assert.equal(replacement.codex, prior.codex);
  const pending = await eventually(question);
  const recovered = await updated.call('board');
  assert.equal(recovered.tasks[taskKey].runId, runId);
  assert.equal(recovered.runs[runId].sessionId, active.sessionId);
  assert.equal(recovered.runs[runId].worktree, active.worktree);
  assert.deepEqual(recovered.runs[runId].activeTime.worker, active.activeTime.worker, 'the waiting span stayed closed across runner replacement');
  assert.equal(git(active.worktree, 'rev-parse', 'HEAD'), worktreeHead);
  assert.deepEqual(recovered.projects[project.id], saved.projects[project.id]);
  assert.deepEqual(recovered.settings, saved.settings);
  await updated.call('reply', { taskKey, reply: { requestId: pending.id, answers: { desktop: ['Desktop 2'] } } });
  await eventually(async () => {
    const details = await updated.call('details', { taskKey }, 2500);
    return !details.requests?.length && details.activity?.some(item => item.text.includes('request_user_input_async'));
  });
  const resumed = await eventually(async () => {
    const board = await updated.call('board', { projectId: project.id });
    const timing = board.runs[board.tasks[taskKey]?.runId]?.activeTime?.worker;
    return timing?.open && timing;
  });
  assert.deepEqual(resumed.intervals, active.activeTime.worker.intervals, 'resuming started a fresh interval after the input wait');

  assert.deepEqual(await host(source, version).reconnect(), replacement, 'a same-version reload kept the new runner');
  assert.deepEqual(await previous.start(), replacement, 'the older extension used the newer runner');
  await updated.stop();
  assert.equal(await host(source, version).reconnect(), null, 'activation respects a deliberate stop');
  assert.equal((await updated.start()).version, version, 'explicit start brings the stopped runner back');

  await t.test('a failed SQLite startup leaves the stored state available for an explicit retry',
    { skip: windows || process.getuid?.() === 0 }, async () => {
      const failedState = path.join(root, 'failed-startup');
      const before = host(oldExtension, previousVersion, failedState);
      const retry = host(source, version, failedState);
      try {
        const old = await before.start();
        const expected = { maxConcurrent: 7, tokenLimit: 12345, allowCodexWorkspaceCredits: false };
        await before.call('settings', { settings: expected });
        const database = path.join(failedState, 'dashboard.sqlite');
        await fs.chmod(database, 0o400);
        try {
          await assert.rejects(retry.reconnect(), /Could not switch the runner/);
          assert.equal(await retry.health(), null, 'the replacement failed after the old runner stopped');
          assert.equal(processRunning(old.pid), false);
          assert.match(await fs.readFile(path.join(failedState, 'logs', 'runner.log'), 'utf8'), /readonly database/);
        } finally {
          await fs.chmod(database, 0o600);
          // SQLite can create these files with the database's read-only mode.
          await Promise.all(['-shm', '-wal'].map(suffix => fs.chmod(database + suffix, 0o600).catch(error => {
            if (error.code !== 'ENOENT') throw error;
          })));
        }
        assert.equal((await retry.start()).version, version);
        assert.deepEqual((await retry.call('board')).settings, expected);
      } finally {
        await retry.stop();
      }
    });
});

async function eventually(probe) {
  for (let attempt = 0; attempt < 100; attempt++) {
    const result = await probe().catch(() => null);
    if (result) return result;
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  assert.fail('the runner or agent fixture did not reach the expected state');
}
