// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { execFileSync, spawn } = require('node:child_process');
const { once } = require('node:events');
const fs = require('node:fs/promises');
const { createRequire } = require('node:module');
const os = require('node:os');
const path = require('node:path');
const { test } = require('node:test');
const { setTimeout: pause } = require('node:timers/promises');
const { compileFunction } = require('node:vm');
const { chromium } = require('playwright-core');
const { Runner } = require('../extension/runner');
const { loadBoard } = require('./fixtures/board-webview');
const { reviewFixtureTurn } = require('./fixtures/review-turn');

const root = path.join(__dirname, '..');
const task = (id, title) => `\n### ${id} ${title}\n\nCheck the published work.\n\n#### Acceptance criteria\n\n- The fixture result is verified.\n`;

test('both boards publish the exact revision and honor the project run state', { timeout: 120_000 }, async t => {
  const temp = process.platform === 'win32' ? os.tmpdir() : '/tmp';
  const directory = await fs.realpath(await fs.mkdtemp(path.join(temp, 'ade-publication-')));
  const environment = {
    AGENT_DASHBOARD_DATA_DIR: path.join(directory, 'state'),
    CODEX_HOME: path.join(directory, 'codex'),
    CLAUDE_CONFIG_DIR: path.join(directory, 'claude')
  };
  const previous = Object.keys(environment).map(key => [key, process.env[key]]);
  Object.assign(process.env, environment);
  const worker = path.join(directory, process.platform === 'win32' ? 'codex-fixture.exe' : 'codex-fixture');
  const runner = new Runner(root, () => ({ codex: worker, claude: path.join(directory, 'unavailable-claude') }));
  let browser, fixture, fixtureExited;
  t.after(async () => {
    try {
      try {
        await browser?.close();
      } finally {
        await runner.stop();
      }
    } finally {
      fixture?.kill();
      await fixtureExited;
      for (const [key, value] of previous) {
        if (value === undefined) delete process.env[key];
        else process.env[key] = value;
      }
      await fs.rm(directory, { recursive: true, force: true });
    }
  });

  browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE_PATH });
  const socket = path.join(runner.dataDir, 'codex.sock');
  await fs.mkdir(runner.dataDir, { mode: 0o700 });
  execFileSync('go', ['build', '-o', worker, './test/fixtures/native-agent'], { cwd: root });
  fixture = spawn(worker, ['serve-review-fixture', socket], { stdio: 'inherit' });
  fixtureExited = once(fixture, 'exit');
  await until(() => fs.stat(socket).then(info => info.isSocket(), () => false), 'the agent fixture did not listen');
  await runner.start();
  await runner.call('settings', { settings: { maxConcurrent: 2 } });

  const repo = path.join(directory, 'project');
  const git = (cwd, ...args) => execFileSync('git', args, { cwd, stdio: 'pipe' });
  await fs.mkdir(repo);
  git(repo, 'init', '-b', 'main');
  git(repo, 'config', 'user.name', 'Dashboard fixture');
  git(repo, 'config', 'user.email', 'dashboard@example.invalid');
  git(repo, 'config', 'commit.gpgsign', 'false');
  git(repo, 'commit', '--allow-empty', '-m', 'Initialize fixture');
  const project = await runner.call('register', { path: repo, agent: 'codex' });
  const filename = path.join(project.path, 'PLAN.md');
  const taskKey = id => `${project.id}:${id}`;
  const getBoard = () => runner.call('board', { projectId: project.id });
  const run = (state, id) => state.runs[state.tasks[taskKey(id)]?.runId];
  const ready = (state, id) => run(state, id)?.phase === 'active';

  // Run the extension's message handler with a browser standing in for VS Code's webview host.
  const extensionFile = require.resolve('../extension/extension');
  const extensionRequire = createRequire(extensionFile);
  const loadDashboard = compileFunction(await fs.readFile(extensionFile, 'utf8') + '\nreturn Dashboard;', ['require', 'module'], { filename: extensionFile });
  const Dashboard = loadDashboard(name => ['vscode', './sessions'].includes(name) ? {} : extensionRequire(name), { exports: {} });
  const dashboard = Object.assign(Object.create(Dashboard.prototype), { runner, panels: new Map() });
  const errors = [];
  const context = await browser.newContext();
  const pages = [];
  for (const projectId of ['', project.id]) {
    const page = await context.newPage();
    const webview = { postMessage: message => page.evaluate(data => window.dispatchEvent(new MessageEvent('message', { data })), message) };
    const connection = { projectId, panel: { webview } };
    dashboard.panels.set(projectId, connection);
    page.on('pageerror', error => errors.push(error));
    await loadBoard(page, undefined, projectId, message => dashboard.onMessage(connection, message).catch(error => errors.push(error)));
    pages.push(page);
  }
  const [global, scoped] = pages;
  const refresh = () => Promise.all([...dashboard.panels.values()].map(connection => dashboard.refresh(connection)));
  const control = (page, name) => page.getByRole('button', { name, exact: true });
  const preview = page => page.getByRole('dialog', { name: 'Plan Preview', exact: true });
  const open = async page => {
    await refresh();
    await control(page, 'Review Plan').click();
    await preview(page).waitFor();
    return preview(page);
  };
  const save = async (page, action, paused) => {
    const { revision } = await runner.call('preview', { projectId: project.id });
    await control(preview(page), action).click();
    await preview(page).waitFor({ state: 'hidden' });
    const state = await getBoard();
    assert.equal(state.plans[project.id].publishedRevision, revision);
    assert.equal(state.projects[project.id].paused, paused);
    for (const board of pages) await control(board, paused ? 'Run' : 'Pause').waitFor();
    return state;
  };

  const draft = '## Tasks\n' + task('FLOW-01', 'Ready for review') + task('FLOW-02', 'Keep the other worker active');
  await fs.writeFile(filename, draft);
  await open(scoped);
  await fs.writeFile(filename, '# Revised before publishing\n\n' + draft);
  await control(preview(scoped), 'Publish and Start Working').click();
  await scoped.locator('#notice.error').filter({ hasText: 'changed since preview' }).waitFor();
  assert.ok(await preview(scoped).isVisible());
  assert.deepEqual((await getBoard()).tasks, {});
  const paused = await save(scoped, 'Publish Plan', true);
  assert.equal(paused.tasks[taskKey('FLOW-01')].status, 'todo');
  assert.deepEqual(paused.runs, {});

  const start = '# Start the reviewed plan\n\n' + draft;
  await fs.writeFile(filename, start);
  await open(global);
  await save(global, 'Publish and Start Working', false);
  const active = await until(async () => {
    const state = await getBoard();
    if (ready(state, 'FLOW-01') && ready(state, 'FLOW-02')) return state;
  }, 'both workers did not start');
  const original = run(active, 'FLOW-01');
  const uninterrupted = run(active, 'FLOW-02');
  await fs.writeFile(path.join(original.worktree, 'checked.txt'), 'Fixture result to review.\n');
  git(original.worktree, 'add', 'checked.txt');
  git(original.worktree, 'commit', '-m', 'Fixture result');
  await runner.call('settings', { settings: { maxConcurrent: 1 } });
  await reviewFixtureTurn(socket, { thread: original.sessionId, finish: 'The fixture result is ready for review.' });
  await until(async () => (await getBoard()).reviewStage[taskKey('FLOW-01')] === 'queued', 'the finished result did not queue');

  await fs.writeFile(filename, start + task('FLOW-03', 'Start after publishing'));
  await open(global);
  const running = await save(global, 'Publish Plan', false);
  assert.equal(running.tasks[taskKey('FLOW-01')].runId, original.id);
  assert.equal(running.reviewStage[taskKey('FLOW-01')], 'queued');
  for (const page of pages) await page.getByText('Waiting for a reviewer slot', { exact: true }).waitFor();

  await runner.call('settings', { settings: { maxConcurrent: 3 } });
  const dispatched = await until(async () => {
    const state = await getBoard();
    if (state.reviewStage[taskKey('FLOW-01')] === 'checking' && ready(state, 'FLOW-03')) return state;
  }, 'the original review and new worker did not start');
  assert.equal(dispatched.projects[project.id].reviewTurn.result.runId, original.id);
  assert.equal(run(dispatched, 'FLOW-02').sessionId, uninterrupted.sessionId);
  assert.ok(ready(dispatched, 'FLOW-02'));
  await refresh();
  for (const page of pages) {
    await page.getByText('Checking result', { exact: true }).waitFor();
    await control(page.locator('.column.in_progress'), 'Start after publishing').waitFor();
  }
  assert.deepEqual(errors, []);
});

async function until(check, failure) {
  for (let attempt = 0; attempt < 180; attempt++) {
    const result = await check();
    if (result) return result;
    await pause(150);
  }
  assert.fail(failure);
}
