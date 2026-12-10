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

test('both boards review task changes and issues and publish the exact revision with the selected run state', { timeout: 120_000 }, async t => {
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

  // Run the extension with a browser standing in for VS Code's webview host.
  const extensionFile = require.resolve('../extension/extension');
  const extensionRequire = createRequire(extensionFile);
  const loadDashboard = compileFunction(await fs.readFile(extensionFile, 'utf8') + '\nreturn Dashboard;', ['require', 'module'], { filename: extensionFile });
  const modules = {
    vscode: { ViewColumn: { One: 1 }, workspace: { workspaceFolders: [{ uri: { scheme: 'file', fsPath: repo } }] } },
    './sessions': {}
  };
  const Dashboard = loadDashboard(name => modules[name] ?? extensionRequire(name), { exports: {} });
  const dashboard = Object.assign(Object.create(Dashboard.prototype), { runner, panels: new Map() });
  const errors = [];
  const context = await browser.newContext();
  const pages = [];
  for (const projectId of ['', project.id]) {
    const page = await context.newPage();
    const webview = { postMessage: message => page.evaluate(data => window.dispatchEvent(new MessageEvent('message', { data })), message) };
    const connection = { projectId, panel: { webview, reveal() {} } };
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
  const checkReview = async (count, scenario) => {
    await refresh();
    for (const [scope, page] of [['Global Board', global], ['Project Board', scoped]]) {
      const review = page.locator('.column.review');
      assert.equal(await control(review, 'Review Plan').count(), count, `${scope} Review Plan cards ${scenario}`);
      assert.equal(await review.locator('.column-count').textContent(), String(count), `${scope} Review count ${scenario}`);
    }
    await control(global, `Collapse ${project.name}`).click();
    assert.equal(await global.locator('.collapsed-counts .review').textContent(), `Review ${count}`, `Collapsed Review count ${scenario}`);
    await control(global, `Expand ${project.name}`).click();
  };
  const checkPublishDisabled = async dialog => {
    for (const action of ['Publish Plan', 'Publish and Start Working']) {
      assert.ok(await control(dialog, action).isDisabled());
    }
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

  const notes = '# Updated planning notes\n\n' + draft;
  await fs.writeFile(filename, notes);
  await checkReview(0, 'after editing planning notes');
  await dashboard.checkPlan();
  const checked = preview(scoped);
  const noChanges = checked.getByText('This draft has no card changes.', { exact: true });
  await noChanges.waitFor();
  await checkPublishDisabled(checked);

  const start = notes.replace('Ready for review', 'Updated task for review');
  await fs.writeFile(filename, start);
  await checkReview(1, 'after editing a task');
  await checked.locator('.plan-changes li').filter({ hasText: 'FLOW-01 Updated task for review' }).getByText('Change', { exact: true }).waitFor();
  await fs.writeFile(filename, notes);
  await checkReview(0, 'after reverting the task edit');
  await noChanges.waitFor();

  await fs.writeFile(filename, notes + '\n## Tasks\n');
  await checkReview(1, 'with a validation issue and no task changes');
  await checked.getByText(/Line \d+ · Use one Tasks section per project\./).waitFor();
  assert.equal(await checked.locator('.plan-changes li').count(), 0);
  assert.ok(await control(checked, 'Repair with Planning Chat').isEnabled());
  await checkPublishDisabled(checked);

  const intake = notes + task('FLOW-00', 'Queued from the saved draft');
  await fs.writeFile(filename, intake);
  await checkReview(1, 'before single-card intake');
  const receipt = execFileSync(process.execPath, [path.join(root, 'scripts/queue-task.js'), 'FLOW-00'], { cwd: repo, encoding: 'utf8' });
  assert.match(receipt, /FLOW-00 is on the board\./);
  await checkReview(0, 'after single-card intake');
  await noChanges.waitFor();
  await checkPublishDisabled(checked);
  await control(checked, 'Close details').click();
  for (const page of pages) await control(page.locator('.column.todo'), 'Queued from the saved draft').waitFor();

  await fs.writeFile(filename, notes);
  await checkReview(1, 'after removing the intake task');
  await fs.writeFile(filename, start);
  const changes = await open(global);
  await changes.locator('.plan-changes li').filter({ hasText: 'FLOW-00 Queued from the saved draft' }).getByText('Remove', { exact: true }).waitFor();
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
