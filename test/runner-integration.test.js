'use strict';

const assert = require('node:assert/strict');
const { execFile, execFileSync } = require('node:child_process');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const test = require('node:test');
const { promisify } = require('node:util');
const { Runner } = require('../extension/runner');
const { executableName } = require('../extension/runner-platform');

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

async function eventually(probe) {
  for (let attempt = 0; attempt < 100; attempt++) {
    const result = await probe().catch(() => null);
    if (result) return result;
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  assert.fail('the configured agent executable did not respond');
}
