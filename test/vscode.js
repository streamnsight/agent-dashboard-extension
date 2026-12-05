'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const path = require('node:path');
const { execFileSync } = require('node:child_process');
const vscode = require('vscode');
const { Runner } = require('../extension/runner');

async function run() {
  const extension = vscode.extensions.getExtension('local-agent-tools.agent-dashboard');
  assert.ok(extension, 'the development extension is available');
  const dashboard = await extension.activate();
  const runner = dashboard?.runner || new Runner(extension.extensionPath, () => ({}));
  const scope = process.env.AGENT_DASHBOARD_TEST_SCOPE;
  const first = process.env.AGENT_DASHBOARD_TEST_FIRST;
  const second = process.env.AGENT_DASHBOARD_TEST_SECOND;
  if (scope === 'master') {
    assert.equal(vscode.workspace.workspaceFolders?.length ?? 0, 0);
    const runtime = await vscode.commands.executeCommand('agentDashboard.startRunner');
    assert.equal(runtime.version, extension.packageJSON.version);
    let firstProject;
    for (const folder of [first, second]) {
      const project = await runner.call('register', { path: folder, agent: folder === first ? 'claude' : 'codex' });
      if (folder === first) firstProject = project;
      await fs.writeFile(path.join(folder, 'PLAN.md'), '# Test project\n\n## Tasks\n\n### TEST-01 Sample task\n\nDraft text.\n\n#### Acceptance criteria\n\n- The test passes.\n');
      const draft = await runner.call('preview', { projectId: project.id });
      assert.equal(draft.issues.length, 0);
      await runner.call('publish', { projectId: project.id, revision: draft.revision });
    }
    await runner.call('settings', { settings: { maxConcurrent: 7, dispatchEnabled: true } });
    const key = `${firstProject.id}:TEST-01`;
    let board;
    await until(async () => {
      board = await runner.call('board');
      return board.tasks[key]?.reviewKind === 'final';
    }, 130);
    const details = await runner.call('details', { taskKey: key });
    assert.match(details.tests[0], /fixture repository check passed/);
    const run = board.runs[board.tasks[key].runId];
    execFileSync('git', ['merge', '--ff-only', run.branch], { cwd: first });
    const commit = execFileSync('git', ['rev-parse', 'HEAD'], { cwd: first, encoding: 'utf8' }).trim();
    await runner.call('accept', { taskKey: key, commit });
    assert.equal((await runner.call('board')).tasks[key].status, 'done');
    await runner.call('settings', { settings: { maxConcurrent: 7, dispatchEnabled: false } });
    const outside = await runner.call('details', { taskKey: 'external:claude:outside-fixture' });
    assert.equal(outside.session.id, 'outside-fixture');
    assert.match(await fs.readFile(path.join(runtime.dataDir, 'GLOBAL_PLAN.md'), 'utf8'), /Outside test session/);
  } else if (process.env.AGENT_DASHBOARD_TEST_UPDATED_VERSION) {
    assert.equal(extension.packageJSON.version, process.env.AGENT_DASHBOARD_TEST_UPDATED_VERSION);
    const runtime = await vscode.commands.executeCommand('agentDashboard.startRunner');
    assert.equal(runtime?.version, extension.packageJSON.version, 'the updated extension starts its bundled runner');
  } else {
    assert.ok(await runner.health(), 'the same runner remains connected after closing VS Code');
  }

  const connection = await vscode.commands.executeCommand('agentDashboard.openBoard');
  assert.ok(connection, 'the command opened a webview');
  await until(() => connection.state?.settings.maxConcurrent === 7 &&
    Object.values(connection.state.tasks).some(task => task.status === 'done' && task.integration));
  assert.equal(connection.state.settings.maxConcurrent, 7);
  assert.ok(Object.values(connection.state.tasks).some(task => task.status === 'done' && task.integration), 'the accepted task remains Done');
  if (scope.startsWith('master')) {
    assert.equal(connection.panel.title, 'Global Board');
    assert.equal(connection.projectId, '');
    assert.equal(Object.keys(connection.state.tasks).length, 3);
    assert.equal(connection.state.tasks['external:claude:outside-fixture'].projectId, '');
    if (scope === 'masterWithFolder') assert.equal(vscode.workspace.workspaceFolders.length, 1);
  } else {
    assert.equal(connection.panel.title, 'site Board');
    assert.equal(Object.keys(connection.state.tasks).length, 1);
    const global = await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    await until(() => Object.keys(global.state?.tasks || {}).length === 3);
    assert.equal(global.panel.title, 'Global Board');
  }
  console.log(`Agent Dashboard ${scope} passed`);
}

async function until(condition, attempts = 50) {
  for (let i = 0; i < attempts; i++) {
    if (await condition()) return;
    await new Promise(resolve => setTimeout(resolve, 120));
  }
  assert.fail('the real VS Code webview did not load the expected board state');
}

module.exports = { run };
