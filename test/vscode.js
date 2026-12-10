// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const path = require('node:path');
const vscode = require('vscode');
const { Runner } = require('../extension/runner');
const {
  verifyBoardRouting, verifyOpenPlanWorkbench, verifyChatIntakeWorkbench, verifyPackageSmoke, verifyWorkerInputWorkbench,
  verifyProjectRunWorkbench, verifyProjectCompletion, verifyProjectAgentLimit, verifyProjectActivityWorkbench,
  verifyPlanReviewWorkbench, verifyWorkbench, verifyPlanningReopen,
  verifyPlanningChatFailure, verifyReviewPolicy, verifyReviewWorktree, verifyReviewRecoveryWorkbench, until, importedFixtureId
} = require('./workbench');

async function run() {
  const workspace = vscode.workspace.workspaceFile || vscode.workspace.workspaceFolders?.[0]?.uri;
  const initial = process.env.AGENT_DASHBOARD_TEST_WINDOW;
  if (workspace && initial && await fs.realpath(workspace.fsPath) !== await fs.realpath(initial)) {
    if (['claudeSessions', 'launcher'].includes(process.env.AGENT_DASHBOARD_TEST_SCOPE)) {
      require('./claude-sessions').watchClaudeTerminalCloses();
    }
    // VS Code inherits the test entrypoint in new folder windows. The original host owns test completion.
    await new Promise(() => {});
    return;
  }
  const extension = vscode.extensions.getExtension('local-agent-tools.agent-dashboard');
  assert.ok(extension, 'the Dashboard extension is available');
  const dashboard = await extension.activate();
  const scope = process.env.AGENT_DASHBOARD_TEST_SCOPE;
  const first = process.env.AGENT_DASHBOARD_TEST_FIRST;
  const second = process.env.AGENT_DASHBOARD_TEST_SECOND;
  const runner = dashboard?.runner || new Runner(extension.extensionPath, () => {
    const config = vscode.workspace.getConfiguration('agentDashboard');
    return { codex: config.get('codexExecutable'), claude: config.get('claudeExecutable') };
  });
  if (scope === 'launcher') {
    await verifyBoardRouting(runner, first, second, process.env.AGENT_DASHBOARD_TEST_WORKTREE);
    console.log('Agent Dashboard board routing passed');
    return;
  }
  if (scope === 'openPlan') {
    await verifyOpenPlanWorkbench(runner, first, second);
    return;
  }
  if (scope === 'workerInput') {
    const runtime = await vscode.commands.executeCommand('agentDashboard.startRunner');
    await verifyWorkerInputWorkbench(runner, first, runtime.codexSocket);
    return;
  }
  if (scope === 'planningChat') {
    const runtime = await vscode.commands.executeCommand('agentDashboard.startRunner');
    await verifyPlanningChatFailure(runner, first, runtime);
    console.log('Both boards reopened the pinned Codex Planning Chat after a terminal launch failure');
    return;
  }
  if (scope === 'claudeSessions') {
    await vscode.commands.executeCommand('agentDashboard.startRunner');
    await require('./claude-sessions').verifyClaudeSessions(runner, first, process.env.AGENT_DASHBOARD_TEST_WORKTREE);
    return;
  }
  if (scope === 'packageSmoke') {
    await verifyPackageSmoke(runner, first, extension.packageJSON.version,
      JSON.parse(process.env.AGENT_DASHBOARD_TEST_PACKAGE_UPGRADE), process.env.AGENT_DASHBOARD_TEST_UPGRADE_STATE);
    console.log('Installed VSIX opened the board with Git and the native agent fixture');
    return;
  }
  if (scope === 'peer1' || scope === 'peer2') {
    const barrier = process.env.AGENT_DASHBOARD_TEST_RUNNER_RACE;
    const peer = scope === 'peer1' ? 'peer2' : 'peer1';
    const ready = window => path.join(barrier, `${window}.ready`);
    await fs.writeFile(ready(scope), '');
    await until(() => fs.access(ready(peer)).then(() => true, () => false), 'the second VS Code window did not start');
    const runtime = await vscode.commands.executeCommand('agentDashboard.startRunner');
    assert.ok(runtime?.pid > 0);
    const pid = window => path.join(barrier, `${window}.pid`);
    await fs.writeFile(pid(scope), String(runtime.pid));
    await until(() => fs.access(pid(peer)).then(() => true, () => false), 'the second VS Code window did not connect to the runner');
    assert.equal(Number(await fs.readFile(pid(peer), 'utf8')), runtime.pid);
    console.log(`Agent Dashboard ${scope} shared the runner`);
    return;
  }
  if (scope === 'projectAgentLimit') {
    await verifyProjectAgentLimit(runner, first, second);
    return;
  }
  if (scope === 'projectActivity') {
    await verifyProjectActivityWorkbench(dashboard, runner, first, second);
    return;
  }
  if (scope === 'projectRun' || scope === 'projectRunReopen') {
    await verifyProjectRunWorkbench(runner, first, second, scope === 'projectRunReopen');
    return;
  }
  if (scope === 'projectComplete') {
    await verifyProjectCompletion(runner, first, second);
    return;
  }
  if (scope === 'planReview') {
    await vscode.commands.executeCommand('agentDashboard.startRunner');
    await verifyPlanReviewWorkbench(runner, first, second);
    return;
  }
  if (scope === 'reviewMaster' || scope === 'reviewWorktree') {
    if (scope === 'reviewMaster') await verifyReviewPolicy(runner, first, second);
    else await verifyReviewWorktree(runner, first);
    console.log(`Agent Dashboard ${scope} passed`);
    return;
  }
  if (scope === 'reviewRecovery') {
    const runtime = await vscode.commands.executeCommand('agentDashboard.startRunner');
    await verifyReviewRecoveryWorkbench(runner, first, second, runtime.codexSocket);
    return;
  }
  if (scope === 'chatIntake') {
    await vscode.commands.executeCommand('agentDashboard.startRunner');
    await verifyChatIntakeWorkbench(runner, first, second);
    return;
  }
  if (scope === 'master') {
    assert.equal(vscode.workspace.workspaceFolders?.length ?? 0, 0);
    const runtime = await vscode.commands.executeCommand('agentDashboard.startRunner');
    assert.equal(runtime.version, extension.packageJSON.version);
    await verifyWorkbench(runner, first, second, extension.packageJSON.version === require('../package.json').version);
    assert.match(await fs.readFile(path.join(runtime.dataDir, 'GLOBAL_PLAN.md'), 'utf8'), /Outside test session/);
  } else if (process.env.AGENT_DASHBOARD_TEST_UPDATED_VERSION) {
    assert.equal(extension.packageJSON.version, process.env.AGENT_DASHBOARD_TEST_UPDATED_VERSION);
    await until(async () => {
      const runtime = await runner.health();
      return runtime?.version === extension.packageJSON.version && runtime.pid > 0 &&
        runtime.pid !== Number(process.env.AGENT_DASHBOARD_TEST_PREVIOUS_PID);
    }, 'activation replaced the live runner with the exact VSIX version');
  } else {
    assert.ok(await runner.health(), 'the same runner remains connected after closing VS Code');
  }

  const connection = await vscode.commands.executeCommand('agentDashboard.openBoard');
  assert.ok(connection, 'the command opened a webview');
  await until(() => connection.state?.settings.maxConcurrent === 7 &&
    Object.values(connection.state.tasks).some(task => task.status === 'done' && task.integration));
  assert.equal(connection.state.settings.maxConcurrent, 7);
  assert.ok(Object.values(connection.state.tasks).some(task => task.status === 'done' && task.integration), 'the accepted task remains Done');
  const inventory = JSON.parse(await fs.readFile(process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE, 'utf8'));
  const totalCards = inventory.some(session => session.sessionId === importedFixtureId) ? 4 : 3;
  if (scope.startsWith('master')) {
    assert.equal(connection.panel.title, 'Global Board');
    assert.equal(connection.projectId, '');
    assert.equal(Object.keys(connection.state.tasks).length, totalCards);
    assert.equal(connection.state.tasks['external:claude:outside-fixture'].projectId, '');
    if (scope === 'masterWithFolder') {
      assert.equal(vscode.workspace.workspaceFolders.length, 1);
      if (extension.packageJSON.version === require('../package.json').version) await verifyPlanningReopen(runner, first);
    }
  } else {
    assert.equal(connection.panel.title, 'site Board');
    assert.equal(Object.keys(connection.state.tasks).length, 1);
    if (scope === 'project') await verifyPlanningReopen(runner, first);
    const global = await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    await until(() => Object.keys(global.state?.tasks || {}).length === totalCards);
    assert.equal(global.panel.title, 'Global Board');
  }
  console.log(`Agent Dashboard ${scope} passed`);
}

module.exports = { run };
