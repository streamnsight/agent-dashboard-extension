// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const http = require('node:http');
const path = require('node:path');
const { execFile, execFileSync } = require('node:child_process');
const { isDeepStrictEqual, promisify } = require('node:util');
const { chromium } = require('playwright-core');
const vscode = process.versions.electron ? require('vscode') : undefined;
const { reviewFixtureTurn } = require('./fixtures/review-turn');

const draft = '# Test project\n\n## Tasks\n\n### TEST-01 Sample task\n\nDraft text.\n\n#### Acceptance criteria\n\n- The test passes.\n';
const importedFixtureId = '2b31aad7-18c5-41aa-a7f8-6b64c8a61c24';
const originatingCodexChat = 'ae6fd129-c8ca-418b-b1cd-32e0c9008792';
const reviewSetting = 'agentDashboard.requireReviewOfFinishedWork';
const reviewShortcut = 'Require Review of Finished Work';
const agentLimitSetting = 'agentDashboard.maximumConcurrentProjectAgents';
const agentLimitShortcut = 'Maximum Concurrent Project Agents';
const planningStartupTimeout = 90_000;
const pollInterval = 120;

function reviewSettingControl(page) {
  return page.locator(`.settings-editor [data-key="${reviewSetting}"]`).getByRole('checkbox');
}

function projectSettingsGear(frame, project) {
  return lane(frame, project.name).getByRole('button', { name: 'Project Settings', exact: true });
}

async function openBoardPreference(frame, project, setting) {
  await projectSettingsGear(frame, project).click();
  const settings = frame.getByRole('dialog', { name: 'Project Settings', exact: true });
  await settings.getByText(project.name, { exact: true }).waitFor();
  await settings.getByRole('button', { name: setting, exact: true }).click();
}

async function verifyProjectCompletion(runner, first, second) {
  const browser = await connectWorkbench();
  try {
    await vscode.commands.executeCommand('agentDashboard.startRunner');
    const site = await runner.call('register', { path: first, agent: 'claude' });
    const tool = await runner.call('register', { path: second, agent: 'claude' });
    const { id: projectId } = site;
    const choices = await runner.call('planningChoices', { projectId });
    const chat = choices.find(session => session.title === 'Existing planning chat');
    assert.ok(chat);
    await runner.call('planning', { projectId, agent: chat.agent, sessionId: chat.id });
    await runner.call('projectCodexApprovals', { projectId, codexApprovalReviewer: 'user' });
    const plan = path.join(site.path, 'PLAN.md');
    await fs.writeFile(plan, draft);
    const { revision } = await runner.call('preview', { projectId });
    await runner.call('publish', { projectId, revision, start: true });
    const key = `${projectId}:TEST-01`;
    const getBoard = () => runner.call('board');
    await until(async () => {
      const board = await getBoard();
      return board.runs[board.tasks[key]?.runId]?.projectReviews?.at(-1)?.status === 'manual';
    }, 'the completed fixture run did not have a checked result ready for approval');
    const runId = (await getBoard()).tasks[key].runId;
    const handoff = 'Accepted the fixture result and saved its history.';
    await runner.call('accept', { taskKey: key, runId, handoff, approve: true });
    const saved = await getBoard();
    assert.equal(saved.tasks[key].status, 'done');
    assert.ok(saved.runs[runId].integration);

    const inventoryFile = process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE;
    const inventory = JSON.parse(await fs.readFile(inventoryFile, 'utf8'));
    const activeSession = (id, name, cwd) => ({ id, name, cwd, kind: 'background', state: 'working', startedAt: Date.now() });
    inventory.push(activeSession('tool-active', 'Tool active session', tool.path));
    await fs.writeFile(inventoryFile, JSON.stringify(inventory));
    await runner.call('projectRunState', { projectId: tool.id, paused: false });

    const connection = await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    let { page, frame } = await findBoard(browser, undefined, '');
    const siteLane = () => lane(frame, site.name);
    const toolCard = () => lane(frame, tool.name).locator('.column.in_progress').getByRole('button', { name: 'Tool active session', exact: true });
    const complete = async () => {
      await siteLane().getByText('More', { exact: true }).click();
      await siteLane().getByRole('button', { name: 'Mark Project Complete', exact: true }).click();
      const dialog = frame.getByRole('dialog', { name: `Mark "${site.name}" complete?`, exact: true });
      await dialog.getByText(/hide it from the Global Board/).waitFor();
      await dialog.getByText(/restore its cards and history, choose Adopt Existing Project and select the same folder/).waitFor();
      return dialog;
    };
    await toolCard().waitFor();
    let confirmation = await complete();
    await confirmation.getByRole('button', { name: 'Cancel', exact: true }).click();
    await confirmation.waitFor({ state: 'hidden' });
    await siteLane().locator('.column.done').getByRole('button', { name: 'Sample task', exact: true }).waitFor();
    assert.deepEqual((await getBoard()).projects[projectId], saved.projects[projectId]);

    confirmation = await complete();
    await confirmation.getByRole('button', { name: 'Mark Project Complete', exact: true }).click();
    await siteLane().waitFor({ state: 'detached' });
    await toolCard().waitFor();
    connection.panel.dispose();
    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    ({ frame } = await findBoard(browser, page, ''));
    await toolCard().waitFor();
    assert.equal(await siteLane().count(), 0, 'reopening the board kept the lane hidden');

    const previous = await runner.health();
    await runner.stop();
    inventory.push(activeSession('site-rediscovered', 'Session in completed folder', site.path));
    await fs.writeFile(inventoryFile, JSON.stringify(inventory));
    await frame.getByRole('button', { name: 'Start Runner', exact: true }).click();
    await until(async () => await runner.health() && (await getBoard()).sessions['claude:site-rediscovered'], 'discovery did not run after restart');
    assert.notEqual((await runner.health()).pid, previous.pid);
    await toolCard().waitFor();
    assert.equal(await siteLane().count(), 0);
    assert.equal(await frame.getByRole('button', { name: 'Session in completed folder', exact: true }).count(), 0);

    await page.bringToFront();
    await frame.getByRole('button', { name: 'Adopt Existing Project', exact: true }).click();
    const folderPicker = page.locator('.quick-input-widget');
    await folderPicker.locator('input:visible').fill(site.path + path.sep);
    await folderPicker.getByText('docs', { exact: true }).waitFor();
    await folderPicker.getByRole('button', { name: 'Select Project Folder', exact: true }).click();
    await folderPicker.waitFor({ state: 'hidden' });
    await siteLane().getByRole('button', { name: 'Run', exact: true }).waitFor();
    assert.equal(await siteLane().count(), 1);
    await toolCard().waitFor();
    await siteLane().locator('.column.done').getByRole('button', { name: 'Details', exact: true }).click();
    const details = (await findProjectBoard(browser, site)).frame.getByRole('dialog', { name: 'Sample task', exact: true });
    await details.getByText(handoff, { exact: true }).waitFor();
    await details.getByText(`Integrated at ${saved.runs[runId].integration}`, { exact: true }).waitFor();
    const restored = await getBoard();
    assert.deepEqual(restored.projects[projectId], { ...saved.projects[projectId], paused: true });
    assert.equal(restored.projects[tool.id].paused, false);
    assert.deepEqual(restored.tasks[key], saved.tasks[key]);
    assert.deepEqual(restored.runs[runId], saved.runs[runId]);
    assert.equal(await fs.readFile(plan, 'utf8'), draft);
    console.log('Project completion confirmation, cancellation, board reopening, runner restart, discovery, and paused re-adoption passed with both projects.');
  } finally {
    await browser.close();
  }
}

async function verifyProjectAgentLimit(runner, first, second) {
  const browser = await connectWorkbench();
  try {
    await vscode.commands.executeCommand('agentDashboard.startRunner');
    const site = await runner.call('register', { path: first, agent: 'claude' });
    const tool = await runner.call('register', { path: second, agent: 'claude' });
    const [siteFolder] = vscode.workspace.workspaceFolders;
    const config = () => vscode.workspace.getConfiguration(undefined, siteFolder.uri);
    const haveLimits = async (user, workspace, folder) => {
      const board = await runner.call('board');
      return board.projectAgentLimitDefault === user && board.projects[site.id].agentLimit.folder === folder &&
        board.projects[site.id].agentLimit.workspace === workspace && board.projects[tool.id].agentLimit.workspace === workspace &&
        board.projects[tool.id].agentLimit.folder === undefined;
    };

    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const { page } = await findBoard(browser);
    const limitRow = window => window.locator(`.settings-editor [data-key="${agentLimitSetting}"]`);
    const input = limitRow(page).locator('input');
    const byExtension = { query: '@ext:local-agent-tools.agent-dashboard' };
    const bySetting = { query: `@id:${agentLimitSetting}` };
    const setLimit = async (control, value) => {
      await control.fill(String(value));
      await control.press('Tab');
    };

    await vscode.commands.executeCommand('workbench.action.openSettings2', byExtension);
    await limitRow(page).getByText(agentLimitShortcut, { exact: true }).waitFor();
    assert.equal(await input.inputValue(), '0');
    await setLimit(input, 3);
    await until(() => haveLimits(3, undefined, undefined), 'the native User limit did not synchronize');

    await vscode.commands.executeCommand('workbench.action.openWorkspaceSettings', bySetting);
    await page.locator('.settings-tabs-widget').getByRole('tab', { name: /Workspace|Dashboard/, selected: true }).waitFor();
    await setLimit(input, 2);
    await until(() => haveLimits(3, 2, undefined), 'the native Workspace limit did not apply to both projects');

    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const globalBoard = async () => (await findBoard(browser, page, '')).frame;
    await openBoardPreference(await globalBoard(), site, agentLimitShortcut);
    await page.locator('.settings-tabs-widget .folder-settings.checked').getByText(siteFolder.name, { exact: true }).waitFor();
    await setLimit(input, 4);
    await until(() => haveLimits(3, 2, 4), 'the Global Board did not open the native folder limit');

    await config().update(agentLimitSetting, undefined, vscode.ConfigurationTarget.Workspace);
    await until(() => haveLimits(3, undefined, 4), 'clearing the Workspace limit did not restore the User setting');
    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    await lane(await globalBoard(), site.name).getByRole('button', { name: site.name, exact: true }).click();
    const projectPage = await projectWindow(browser, site.path, page);
    const { frame } = await findBoard(browser, projectPage, site.id);
    await openBoardPreference(frame, site, agentLimitShortcut);
    await projectPage.locator('.settings-tabs-widget').getByRole('tab', { name: /^(Workspace|site)\b/, selected: true }).waitFor();
    const projectLimit = limitRow(projectPage).locator('input');
    assert.equal(await projectLimit.inputValue(), '4');
    await setLimit(projectLimit, 1);
    await until(async () => config().get(agentLimitSetting) === 1 && await haveLimits(3, undefined, 1),
      'the native Workspace limit did not reach the runner and the multi-root window');
    assert.equal(vscode.workspace.getConfiguration(undefined, vscode.workspace.workspaceFolders[1].uri).get(agentLimitSetting), 3);
    console.log('The Global Board opened the native Folder limit and the Project Board opened the native Workspace limit. The other project kept its User default.');
  } finally {
    await browser.close();
  }
}

async function verifyReviewPolicy(runner, first, second) {
  const browser = await connectWorkbench();
  try {
    const runtime = await vscode.commands.executeCommand('agentDashboard.startRunner');
    const site = await runner.call('register', { path: first, agent: 'claude' });
    const tool = await runner.call('register', { path: second, agent: 'claude' });
    const [siteFolder] = vscode.workspace.workspaceFolders;
    assert.equal(await fs.realpath(siteFolder.uri.fsPath), site.path);
    const config = () => vscode.workspace.getConfiguration(undefined, siteFolder.uri);
    const policy = async (user, folder, workspace) => {
      const board = await runner.call('board');
      return board.reviewDefault === user && board.projects[site.id].reviewPolicy.folder === folder &&
        board.projects[site.id].reviewPolicy.workspace === workspace && board.projects[tool.id].reviewPolicy.workspace === workspace &&
        board.projects[tool.id].reviewPolicy.folder === undefined;
    };
    assert.equal(config().inspect(reviewSetting).defaultValue, true);
    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const { page, frame } = await findBoard(browser);
    await frame.getByRole('button', { name: 'Settings', exact: true }).click();
    const runnerSettings = frame.getByRole('dialog', { name: 'Runner Settings' });
    assert.equal(await runnerSettings.getByRole('checkbox').count(), 0);
    assert.equal(await runnerSettings.getByRole('button', { name: reviewShortcut }).count(), 0);
    await runnerSettings.getByRole('button', { name: 'Close details' }).click();
    const openUserReviewSetting = () => vscode.commands.executeCommand('workbench.action.openSettings2', { query: `@id:${reviewSetting}` });
    await openUserReviewSetting();
    const toggle = reviewSettingControl(page);
    const settingsTabs = page.locator('.settings-tabs-widget');
    await settingsTabs.getByRole('tab', { name: /^User\b/, selected: true }).waitFor();
    assert.equal(await toggle.getAttribute('aria-checked'), 'true');
    await toggle.click();
    await until(() => policy(false, undefined, undefined), 'the native User setting did not synchronize');

    await config().update(reviewSetting, false, vscode.ConfigurationTarget.WorkspaceFolder);
    await until(() => policy(false, false, undefined), 'the runner did not receive the folder setting');
    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const globalFrame = (await findBoard(browser, page, '')).frame;
    const gear = projectSettingsGear(globalFrame, site);
    await lane(globalFrame, site.name).getByRole('button', { name: 'Run', exact: true }).press('Tab');
    assert.equal(await gear.evaluate(element => element === document.activeElement), true, 'the gear follows Run in the tab order');
    await gear.press('Enter');
    const projectSettings = globalFrame.getByRole('dialog', { name: 'Project Settings', exact: true });
    await projectSettings.getByText(site.name, { exact: true }).waitFor();
    await projectSettings.getByRole('button', { name: 'Default Agent and Integration Branch', exact: true }).waitFor();
    await projectSettings.getByRole('button', { name: 'Codex Approvals', exact: true }).waitFor();
    await projectSettings.getByRole('button', { name: 'Close details' }).press('Escape');
    assert.equal(await gear.evaluate(element => element === document.activeElement), true, 'closing settings returns keyboard focus to the gear');
    await openBoardPreference(globalFrame, site, reviewShortcut);
    await page.locator('.settings-tabs-widget .folder-settings.checked').getByText(siteFolder.name, { exact: true }).waitFor();
    await toggle.waitFor();
    assert.equal(await toggle.getAttribute('aria-checked'), 'false');
    await toggle.click();
    await until(() => policy(false, true, undefined), 'the project override did not take precedence over User settings');
    assert.equal(config().inspect(reviewSetting).workspaceFolderValue, true);
    console.log('The Global Board gear worked by keyboard and opened native review settings for the selected folder');

    await config().update(reviewSetting, false, vscode.ConfigurationTarget.Workspace);
    await until(() => policy(false, true, false), 'the Workspace setting did not apply to both folders');
    assert.equal(config().get(reviewSetting), true, 'the project folder takes precedence over Workspace settings');
    await config().update(reviewSetting, undefined, vscode.ConfigurationTarget.WorkspaceFolder);
    await config().update(reviewSetting, undefined, vscode.ConfigurationTarget.Workspace);
    await until(() => policy(false, undefined, undefined), 'clearing project overrides did not restore the User default');

    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const global = (await findBoard(browser, page, '')).frame;
    await lane(global, site.name).getByRole('button', { name: site.name, exact: true }).click();
    const projectPage = await projectWindow(browser, site.path, page);
    const projectBoard = async () => {
      await projectPage.getByRole('tab', { name: new RegExp(`^${site.name} Board`) }).click();
      return (await findBoard(browser, projectPage, site.id)).frame;
    };
    await findBoard(browser, projectPage, site.id);
    const setProjectReview = async (required, user) => {
      await openBoardPreference(await projectBoard(), site, reviewShortcut);
      await projectPage.locator('.settings-tabs-widget').getByRole('tab', { name: /^(Workspace|site)\b/, selected: true }).waitFor();
      const checkbox = reviewSettingControl(projectPage);
      assert.equal(await checkbox.getAttribute('aria-checked'), String(!required));
      await checkbox.click();
      await until(() => policy(user, required, undefined), 'the native single-folder Workspace setting did not synchronize');
    };
    await setProjectReview(false, false);
    await setProjectReview(true, false);
    await until(() => config().inspect(reviewSetting).workspaceFolderValue === true, 'the multi-root window did not see the project setting');
    console.log('Project Board opened native Workspace Settings and both windows observed the project override');

    // A second open window sees the User change and the same file-backed folder override.
    await runner.stop();
    await config().update(reviewSetting, true, vscode.ConfigurationTarget.Global);
    const restarted = await runner.start();
    assert.notEqual(restarted.pid, runtime.pid);
    await until(() => policy(true, true, undefined), 'the connected windows did not synchronize changes on runner reconnect');
    await openUserReviewSetting();
    await settingsTabs.getByRole('tab', { name: /^User\b/, selected: true }).waitFor();
    await toggle.click();
    await until(() => policy(false, true, undefined), 'the User change did not preserve the connected project override');
    await toggle.click();
    await until(() => policy(true, true, undefined), 'the User default did not return to required review');
    await setProjectReview(false, true);
    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const { frame: globalBoard } = await findBoard(browser, page, '');
    await verifyReviewCompletion(browser, globalBoard, runner, site, tool, setProjectReview, projectBoard);
  } finally {
    await browser.close();
  }
}

async function verifyReviewCompletion(browser, frame, runner, site, tool, setProjectReview, projectBoard) {
  const git = (repo, ...args) => execFileSync('git', args, { cwd: repo, encoding: 'utf8' }).trim();
  const gitHead = repo => git(repo, 'rev-parse', 'HEAD');
  const autoBase = gitHead(site.path);
  const manualBase = gitHead(tool.path);
  git(site.path, 'switch', '-c', 'pilot');
  await runner.call('projectSettings', { projectId: site.id, agent: 'claude', branch: 'pilot' });
  const key = `${site.id}:AUTO-01`;
  const successor = `${site.id}:AUTO-02`;
  const manual = `${tool.id}:MAN-01`;
  const task = (id, title, depends = 'none') => `\n### ${id} ${title}\n\n- Depends on: ${depends}\n\nVerify the fixture.\n\n#### Acceptance criteria\n- The expected contents of verified.txt were checked.\n`;
  const runControl = (project, name) => lane(frame, project.name).getByRole('button', { name, exact: true });
  await fs.writeFile(path.join(site.path, 'PLAN.md'), '## Tasks\n' + task('AUTO-01', 'Automatic fixture') +
    task('AUTO-02', 'Verify the prerequisite', 'AUTO-01') + task('HUM-01', 'Needs a decision'));
  await publishPlan(frame, site.name);
  // The workflow fixture keeps one outside session active.
  await runner.call('settings', { settings: { maxConcurrent: 2 } });
  await runControl(site, 'Run').click();
  const card = (project, column, title, view = frame) => lane(view, project.name).locator(`.column.${column} article.card`)
    .filter({ has: view.getByRole('button', { name: title, exact: true }) });
  const openDrawer = async (project, column, title, view = frame) => {
    await card(project, column, title, view).getByRole('button', { name: column === 'done' ? 'Details' : 'Review', exact: true }).click();
    return (await findProjectBoard(browser, project)).frame.getByRole('dialog', { name: title, exact: true });
  };
  const autoCard = card(site, 'review', 'Automatic fixture');
  let review = await openDrawer(site, 'review', 'Automatic fixture');
  await review.getByText('Which fixture result should be integrated?', { exact: true }).waitFor();
  assert.equal(await review.getByRole('button', { name: 'Approve', exact: true }).count(), 0);
  let board = await runner.call('board');
  assert.equal(board.tasks[key].reviewKind, 'input');
  assert.equal(board.tasks[successor].runId, undefined);
  assert.equal(gitHead(site.path), autoBase);
  const run = board.runs[board.tasks[key].runId];
  await card(site, 'review', 'Needs a decision').waitFor();

  await fs.writeFile(path.join(tool.path, 'PLAN.md'), '## Tasks\n' + task('MAN-01', 'Manual fixture'));
  await review.getByRole('button', { name: 'Close details' }).click();
  await publishPlan(frame, tool.name);
  board = await runner.call('board');
  assert.equal(board.projects[site.id].paused, false);
  assert.equal(board.projects[tool.id].paused, true);
  assert.equal(board.tasks[manual].runId, undefined);
  await runControl(tool, 'Run').click();
  const manualReview = await openDrawer(tool, 'review', 'Manual fixture');
  const approve = manualReview.getByRole('button', { name: 'Approve', exact: true });
  await approve.waitFor();
  await manualReview.getByText('Final review is required by the VS Code setting', { exact: true }).waitFor();
  assert.equal(gitHead(tool.path), manualBase);
  await approve.click();
  await card(tool, 'done', 'Manual fixture').waitFor();

  const inventoryFile = process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE;
  const updateWorker = async (state, response) => {
    const inventory = JSON.parse(await fs.readFile(inventoryFile, 'utf8'));
    const session = inventory.find(item => item.sessionId === run.sessionId);
    assert.ok(session);
    if (response) {
      const transcript = path.join(process.env.CLAUDE_CONFIG_DIR, 'projects', run.worktree.replace(/[^A-Za-z0-9]/g, '-'), `${run.sessionId}.jsonl`);
      const entries = response(session.completion).map(([type, content]) => JSON.stringify({ type, sessionId: run.sessionId, message: { content } }));
      await fs.appendFile(transcript, entries.join('\n') + '\n');
    }
    Object.assign(session, { state, updatedAt: Date.now() });
    const temporary = `${inventoryFile}.review-policy`;
    await fs.writeFile(temporary, JSON.stringify(inventory));
    await fs.rename(temporary, inventoryFile);
  };
  const final = evidence => `## Handoff\nVerified the fixture file.\n\nDashboard verification: ${JSON.stringify(evidence)}`;
  const workerFile = path.join(run.worktree, 'verified.txt');
  await fs.writeFile(workerFile, 'Incorrect fixture content.\n');
  git(run.worktree, 'commit', '-am', 'Submit incorrect fixture content');
  await updateWorker('done', evidence => [['user', 'Integrate the fixture file.'], ['assistant', final({ ...evidence, commit: autoBase })]]);
  review = await openDrawer(site, 'review', 'Automatic fixture');
  const repair = review.locator('.approval-repair');
  await repair.getByText('Changes requested', { exact: true }).waitFor();
  await repair.getByText(/does not contain the expected fixture result/).waitFor();
  assert.equal(gitHead(site.path), autoBase);

  const clipboard = await vscode.env.clipboard.readText();
  let prompt;
  try {
    await clearPlanningReceipt('resumed');
    await review.getByRole('button', { name: 'Open Original Session with Repair' }).click();
    await verifyClaudeJobResume(review.page(), run);
    prompt = await vscode.env.clipboard.readText();
    assert.match(prompt, /does not contain the expected fixture result/);
  } finally {
    await vscode.env.clipboard.writeText(clipboard);
  }
  await updateWorker('working', () => [['user', prompt]]);
  await card(site, 'in_progress', 'Automatic fixture').waitFor();
  await review.getByRole('button', { name: 'Close details' }).click();
  await runControl(site, 'Pause').click();
  await until(async () => (await runner.call('board')).projects[site.id].paused, 'the project did not pause');
  assert.equal((await runner.call('board')).projects[tool.id].paused, false);
  await fs.writeFile(workerFile, 'completed by the Claude fixture\n');
  git(run.worktree, 'commit', '-am', 'Correct fixture content');
  await updateWorker('done', evidence => [['assistant', final({ ...evidence, commit: gitHead(run.worktree) })]]);
  await autoCard.waitFor();
  assert.equal(gitHead(site.path), autoBase);
  assert.equal((await runner.call('board')).tasks[successor].runId, undefined);
  review = await openDrawer(site, 'review', 'Automatic fixture');
  await review.getByText('Project paused', { exact: true }).waitFor();
  await review.getByRole('button', { name: 'Close details' }).click();
  await setProjectReview(true, true);
  await runControl(site, 'Run').click();
  await autoCard.getByText('Final review is required by the VS Code setting', { exact: true }).waitFor();
  assert.equal(gitHead(site.path), autoBase);
  const resultCommit = gitHead(run.worktree);
  git(site.path, 'update-ref', 'refs/heads/main', resultCommit, autoBase);
  const draft = 'Overlapping draft in the integration checkout.\n';
  const draftPath = path.join(site.path, 'verified.txt');
  await fs.writeFile(draftPath, draft);
  await setProjectReview(false, true);
  await autoCard.getByText(/would be overwritten by merge/).waitFor();
  assert.equal(git(site.path, 'rev-parse', 'main'), resultCommit);
  assert.equal(git(site.path, 'rev-parse', 'pilot'), autoBase);
  assert.equal((await runner.call('board')).tasks[successor].runId, undefined);
  review = await openDrawer(site, 'review', 'Automatic fixture');
  await review.getByText(/would be overwritten by merge/).waitFor();
  assert.equal(await review.getByRole('button', { name: 'Approve', exact: true }).count(), 0);
  const beforeRestart = await runner.health();
  await runner.stop();
  assert.notEqual((await runner.start()).pid, beforeRestart.pid);
  await until(async () => (await runner.call('board')).blocked[key]?.includes('would be overwritten by merge'),
    'the restarted runner did not recheck the blocked integration into pilot');
  assert.equal(await fs.readFile(draftPath, 'utf8'), draft);
  await fs.rename(draftPath, path.join(site.path, 'kept-draft.txt'));
  await review.getByRole('button', { name: 'Close details' }).click();
  const autoDone = card(site, 'done', 'Automatic fixture');
  await autoDone.waitFor();
  await card(site, 'done', 'Verify the prerequisite').waitFor();
  board = await runner.call('board');
  const accepted = board.runs[run.id];
  const next = board.runs[board.tasks[successor].runId];
  assert.equal(board.tasks[manual].status, 'done');
  assert.equal(accepted.integration, git(site.path, 'rev-parse', 'pilot'));
  assert.equal(accepted.projectReviews.at(-1).report.commit, accepted.integration);
  assert.equal(accepted.handoff, 'Added verified.txt. The repository check passed.');
  assert.equal(next.prerequisites[0].handoff, accepted.handoff);
  assert.equal(next.deliverable, 'Verified the prerequisite file in the successor checkout.');
  assert.equal(next.integration, undefined);
  review = await openDrawer(site, 'done', 'Automatic fixture');
  await review.getByText(`Reviewed commit ${accepted.integration}`, { exact: false }).waitFor();
  await review.getByRole('button', { name: 'Close details' }).click();
  const humanReview = await openDrawer(site, 'review', 'Needs a decision');
  await humanReview.getByText('Which fixture result should be integrated?', { exact: true }).waitFor();
  assert.equal(await humanReview.getByRole('button', { name: 'Approve', exact: true }).count(), 0);
  assert.equal(board.tasks[`${site.id}:HUM-01`].reviewKind, 'input');
  await humanReview.getByRole('button', { name: 'Close details' }).click();

  const discoveredTitle = 'Discovered session without evidence';
  const discoveredId = '34ff4f1f-98fb-42dc-8add-1190a4facf53';
  const transcriptDir = path.join(process.env.CLAUDE_CONFIG_DIR, 'projects', site.path.replace(/[^A-Za-z0-9]/g, '-'));
  await fs.mkdir(transcriptDir, { recursive: true });
  await fs.writeFile(path.join(transcriptDir, `${discoveredId}.jsonl`), JSON.stringify({
    type: 'assistant', sessionId: discoveredId, message: { content: 'The session has ended.' }
  }) + '\n');
  const inventory = JSON.parse(await fs.readFile(inventoryFile, 'utf8'));
  const discovered = { id: discoveredId.slice(0, 8), sessionId: discoveredId, name: discoveredTitle,
    cwd: site.path, kind: 'background', state: 'working', startedAt: Date.now() };
  inventory.push(discovered);
  const saveDiscovered = async () => {
    const updatedInventory = `${inventoryFile}.discovered`;
    await fs.writeFile(updatedInventory, JSON.stringify(inventory));
    await fs.rename(updatedInventory, inventoryFile);
  };
  await saveDiscovered();
  await card(site, 'in_progress', discoveredTitle).waitFor();
  Object.assign(discovered, { state: 'done', updatedAt: Date.now() });
  await saveDiscovered();
  for (const openBoard of [() => frame, projectBoard]) {
    const view = await openBoard();
    const discoveredCard = card(site, 'review', discoveredTitle, view);
    await discoveredCard.getByText('Check the latest result from the original session', { exact: true }).waitFor();
    const dialog = await openDrawer(site, 'review', discoveredTitle, view);
    await dialog.getByText(/identifies no verified result/).waitFor();
    await dialog.getByRole('button', { name: 'Ask Original Session', exact: true }).waitFor();
    assert.equal(await dialog.getByRole('button', { name: /^Approve/ }).count(), 0);
    await dialog.getByRole('button', { name: 'Close details' }).click();
  }
  console.log('The held result integrated into pilot after restart and released its dependent. The other project used Approve. Both boards kept the unverified discovered card actionable.');
}

async function verifyReviewRecoveryWorkbench(runner, first, second, socket) {
  const { DatabaseSync } = require('node:sqlite');
  const browser = await connectWorkbench();
  const git = (directory, ...args) => execFileSync('git', ['-c', 'commit.gpgsign=false', ...args], { cwd: directory, encoding: 'utf8' }).trim();
  const head = directory => git(directory, 'rev-parse', 'HEAD');
  const commit = async (directory, content) => {
    await fs.writeFile(path.join(directory, 'tracked.txt'), content);
    git(directory, 'add', 'tracked.txt');
    git(directory, 'commit', '-m', 'Fixture result');
    return head(directory);
  };
  const getBoard = project => runner.call('board', { projectId: project?.id });
  const waitFor = (condition, message) => until(condition, message, 225);
  const taskTitle = 'Recover the checked result';
  const approvalTitle = 'Approve the checked result';
  const native = (thread, operation) => reviewFixtureTurn(socket, { thread, ...operation });
  const submit = (ticket, report) => native(ticket.turn.SessionID, { finish: `Dashboard review: ${JSON.stringify(report)}` });
  const reviewTicket = async project => {
    let ticket;
    await waitFor(async () => {
      ticket = (await getBoard()).projects[project.id].reviewTurn;
      return ticket?.turn.Phase === 'submitted';
    }, `the reviewer did not start for ${project.name}`);
    return ticket;
  };
  const restart = async () => {
    const { pid } = await runner.health();
    await runner.stop();
    assert.notEqual((await runner.start()).pid, pid);
  };
  try {
    await Promise.all([commit(first, 'starting value\n'), commit(second, 'starting value\n')]);
    const site = await runner.call('register', { path: first, agent: 'codex' });
    const tool = await runner.call('register', { path: second, agent: 'codex' });
    await runner.call('projectCodexApprovals', { projectId: site.id, codexApprovalReviewer: 'auto_review' });
    await runner.call('projectCodexApprovals', { projectId: tool.id, codexApprovalReviewer: 'user' });
    await waitFor(async () => {
      const board = await getBoard();
      return board.reviewDefault === false && board.projects[tool.id].codexApprovalReviewer === 'user';
    }, 'project settings did not synchronize');
    const publish = async (project, title) => {
      await fs.writeFile(path.join(project.path, 'PLAN.md'), `## Tasks\n\n### FLOW-01 ${title}\n\nVerify the fixture.\n\n#### Acceptance criteria\n- The fixture content is verified.\n`);
      const { revision } = await runner.call('preview', { projectId: project.id });
      await runner.call('publish', { projectId: project.id, revision, start: true });
      return `${project.id}:FLOW-01`;
    };
    await runner.call('settings', { settings: { maxConcurrent: 2 } });
    const key = await publish(site, taskTitle);
    const approvalKey = await publish(tool, approvalTitle);
    const worker = key => getBoard().then(board => board.runs[board.tasks[key].runId]);
    await waitFor(async () => (await worker(key))?.phase === 'active' && (await worker(approvalKey))?.phase === 'active', 'both workers did not start');
    const run = await worker(key), other = await worker(approvalKey);
    const target = await commit(site.path, 'parallel target change\n');
    const source = await commit(run.worktree, 'incorrect worker result\n');
    await commit(other.worktree, 'verified second result\n');

    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const { frame: global } = await findBoard(browser, undefined, '');
    const card = (view, project, column, title) => lane(view, project.name).locator(`.column.${column} article.card`)
      .filter({ has: view.getByRole('button', { name: title, exact: true }) });
    const control = (view, project, name) => lane(view, project.name).getByRole('button', { name, exact: true });
    await runner.call('settings', { settings: { maxConcurrent: 1 } });
    await native(run.sessionId, { finish: 'Submitted the original worker result.' });
    const reviewCard = card(global, site, 'review', taskTitle);
    await reviewCard.getByText('Waiting for reviewer', { exact: true }).waitFor();
    await reviewCard.getByRole('button', { name: 'Review', exact: true }).click();
    const { frame: project } = await findProjectBoard(browser, site);
    const drawer = project.getByRole('dialog', { name: taskTitle, exact: true });
    await drawer.getByText('Waiting for a reviewer slot', { exact: true }).waitFor();
    await drawer.getByRole('button', { name: 'Close details' }).click();
    const showOnBoth = async (column, label, reason) => {
      for (const view of [global, project]) {
        const visible = card(view, site, column, taskTitle);
        await visible.getByText(label, { exact: true }).waitFor();
        if (reason) await visible.getByText(reason).waitFor();
      }
    };
    await control(global, site, 'Pause').click();
    await showOnBoth('review', 'Waiting for reviewer', /Project paused/);
    await runner.call('settings', { settings: { maxConcurrent: 2 } });
    assert.equal((await getBoard()).projects[site.id].reviewTurn, undefined);
    await runner.call('settings', { settings: { maxConcurrent: 1 } });
    await control(project, site, 'Run').click();
    await showOnBoth('review', 'Waiting for reviewer', 'Waiting for a reviewer slot');
    const plan = path.join(site.path, 'PLAN.md');
    const heldTaskID = 'HOLD-01';
    const heldTitle = 'Review the follow-up separately';
    const holdReason = 'Wait for follow-up approval.';
    await fs.appendFile(plan, `\n### ${heldTaskID} ${heldTitle}\n\n- Hold: ${holdReason}\n`);
    const { revision } = await runner.call('preview', { projectId: site.id });
    const preview = await checkPlan(global, site.name);
    const addition = preview.locator('.plan-changes li').filter({ hasText: `${heldTaskID} ${heldTitle}` });
    await addition.getByText('Add', { exact: true }).waitFor();
    await addition.getByText(holdReason, { exact: true }).waitFor();
    await preview.getByRole('button', { name: 'Publish Plan', exact: true }).click();
    await preview.waitFor({ state: 'hidden' });
    for (const view of [global, project]) await control(view, site, 'Pause').waitFor();
    const published = await getBoard(site);
    assert.equal(published.projects[site.id].paused, false);
    assert.equal(published.plans[site.id].publishedRevision, revision);
    assert.equal(published.tasks[key].runId, run.id);
    const held = published.tasks[`${site.id}:${heldTaskID}`];
    assert.equal(held.status, 'todo');
    assert.equal(held.runId, undefined);
    assert.equal(published.blocked[held.key], holdReason);
    await showOnBoth('review', 'Waiting for reviewer', 'Waiting for a reviewer slot');
    await runner.call('settings', { settings: { maxConcurrent: 2 } });
    await showOnBoth('review', 'Repairing merge conflict', /tracked\.txt/);
    let ticket = await reviewTicket(site);
    const originalTicket = ticket;
    assert.equal(ticket.result.runId, run.id);
    assert.equal(ticket.result.commit, source);
    assert.equal(ticket.result.targetCommit, target);
    console.log('Publish Plan kept both boards running and the queued result reached its reviewer when a slot opened.');
    assert.equal((await getBoard(site)).running, 1);
    assert.equal((await getBoard(tool)).running, 1);
    assert.equal((await getBoard()).running, 2);
    await restart();
    await showOnBoth('review', 'Repairing merge conflict', /tracked\.txt/);
    ticket = await reviewTicket(site);
    assert.equal(ticket.turn.SessionID, originalTicket.turn.SessionID);
    assert.equal(ticket.turn.NativeID, originalTicket.turn.NativeID);
    assert.equal((await native(ticket.turn.SessionID)).length, 1);
    const wrong = await commit(ticket.turn.Directory, 'parallel target change\nincorrect worker result\n');
    const finding = 'The merged result contains the incorrect worker value.';
    const check = "git grep -q '^corrected$' -- tracked.txt";
    assert.throws(() => git(ticket.turn.Directory, 'grep', '-q', '^corrected$', wrong, '--', 'tracked.txt'), { status: 1 });
    await runner.call('settings', { settings: { maxConcurrent: 1 } });
    await submit(ticket, { decision: 'revise', commit: wrong, summary: finding,
      checks: [{ command: check, status: 'failed', detail: 'Expected the corrected worker value.' }] });
    await showOnBoth('in_progress', 'Changes requested', /Waiting for an agent slot/);
    for (const view of [global, project]) {
      const repairCard = card(view, site, 'in_progress', taskTitle);
      await repairCard.getByText(finding, { exact: false }).waitFor();
      await repairCard.getByRole('button', { name: 'Open Worker Session' }).waitFor();
    }
    await card(project, site, 'in_progress', taskTitle).getByRole('button', { name: 'Details' }).click();
    await drawer.locator('.approval-repair').getByText(check, { exact: false }).waitFor();
    await drawer.getByRole('button', { name: 'Close details' }).click();
    assert.equal((await native(run.sessionId)).length, 1);
    await restart();
    await showOnBoth('in_progress', 'Changes requested', /Waiting for an agent slot/);
    assert.equal((await native(run.sessionId)).length, 1);
    await native(other.sessionId, { question: 'Can the second worker use the proposed result?' });
    await showOnBoth('in_progress', 'Changes requested', /Repairing in the original session/);
    assert.equal((await getBoard(site)).running, 1);
    assert.equal((await getBoard(tool)).waiting, 1);
    const current = await worker(key);
    assert.deepEqual([current.id, current.sessionId, current.worktree], [run.id, run.sessionId, run.worktree]);
    const prompts = await native(run.sessionId);
    assert.equal(prompts.length, 2);
    assert.ok(prompts[1].items[0].content[0].text.includes(check));
    const corrected = await commit(run.worktree, 'corrected\n');
    await native(run.sessionId, { finish: 'The corrected worker result is ready.' });
    await showOnBoth('review', 'Repairing merge conflict', /tracked\.txt/);
    ticket = await reviewTicket(site);
    assert.notEqual(ticket.turn.ID, originalTicket.turn.ID);
    assert.equal(ticket.result.commit, corrected);
    const merge = await commit(ticket.turn.Directory, 'parallel target change\ncorrected\n');
    git(ticket.turn.Directory, 'diff', '--check', target, merge, '--');
    git(ticket.turn.Directory, 'grep', '-q', '^corrected$', merge, '--', 'tracked.txt');
    assert.deepEqual(git(ticket.turn.Directory, 'show', '-s', '--format=%P', merge).split(' '), [target, corrected]);
    await control(project, site, 'Pause').click();
    await waitFor(async () => (await getBoard()).projects[site.id].paused, 'Pause did not hold integration');
    const handoff = 'Keep the accepted workbench handoff.';
    await runner.call('reviewDraft', { taskKey: key, runId: run.id, handoff });
    await submit(ticket, verifiedReviewFixture(merge, 'Checked the worker and target together.'));
    await showOnBoth('review', 'Verified result', /Project paused/);
    await card(global, site, 'review', taskTitle).getByRole('button', { name: 'Open Review Session' }).waitFor();
    assert.equal(head(site.path), target);
    const db = new DatabaseSync(path.join(process.env.AGENT_DASHBOARD_DATA_DIR, 'dashboard.sqlite'));
    try {
      assert.match(run.id, /^[\da-f-]+$/);
      db.exec(`PRAGMA busy_timeout = 5000;
        CREATE TRIGGER interrupt_accept BEFORE UPDATE ON dashboard_state
        WHEN json_extract(new.payload, '$.runs."${run.id}".phase') = 'done' BEGIN SELECT RAISE(ABORT, 'interrupted acceptance'); END;`);
      await control(global, site, 'Run').click();
      await waitFor(() => head(site.path) === merge, 'Git did not reach the tested merge before the interrupted write');
      assert.equal((await getBoard()).tasks[key].status, 'review');
      await runner.stop();
      db.exec('DROP TRIGGER interrupt_accept');
      await runner.start();
    } finally {
      db.close();
    }
    for (const view of [global, project]) await card(view, site, 'done', taskTitle).waitFor();
    const accepted = await worker(key);
    assert.equal(accepted.handoff, handoff);
    assert.equal(accepted.integration, merge);
    assert.equal(accepted.projectReviews.length, 2);
    assert.equal((await native(run.sessionId)).length, 2);
    assert.equal(head(run.worktree), corrected);
    console.log('Both boards recovered the same review, displayed the capacity-held repair immediately, and settled the checked merge after restart.');

    const approveCard = card(global, tool, 'review', approvalTitle);
    await approveCard.getByRole('button', { name: 'Review', exact: true }).click();
    const { page: toolPage, frame: toolBoard } = await findProjectBoard(browser, tool);
    const approval = toolBoard.getByRole('dialog', { name: approvalTitle, exact: true });
    await answerReviewOption(approval, 'Can the second worker use the proposed result?');
    await native(other.sessionId, { finish: 'The second worker verified its result.' });
    const toolReview = await reviewTicket(tool);
    const question = reviewerQuestion;
    await native(toolReview.turn.SessionID, { question });
    await approveCard.getByText('Needs a decision', { exact: true }).waitFor();
    await approveCard.getByRole('button', { name: 'Review', exact: true }).click();
    await approval.locator('.request').filter({ hasText: question }).getByRole('combobox').waitFor();
    const reviewer = { id: toolReview.turn.SessionID, cwd: toolReview.turn.Directory, question };
    await assert.rejects(runner.call('watchCodex', { taskKey: approvalKey, sessionId: other.sessionId }), /requested reviewer session/);
    await openReviewer(approval);
    await verifySidebarThread(toolPage, reviewer, 1);
    await openReviewer(approveCard);
    await verifySidebarThread(toolPage, reviewer, 2);
    console.log('Both boards opened the exact reviewer thread, worktree, and pending question in the project window.');
  } finally {
    await browser.close();
  }
}

const reviewerQuestion = 'Should the reviewer accept the selected fixture result?';
const openReviewer = view => view.getByRole('button', { name: 'Open Review Session', exact: true }).click();

function verifiedReviewFixture(commit, handoff) {
  return { decision: 'integrate', commit, handoff, summary: 'Verified the fixture result.',
    checks: [{ command: 'git diff --check', status: 'passed', detail: 'No whitespace errors.' }],
    criteria: [{ status: 'passed', detail: 'Checked the fixture content.' }] };
}

async function answerReviewOption(dialog, question) {
  const request = dialog.locator('.request').filter({ hasText: question });
  await request.getByRole('combobox').selectOption('Use the proposed result');
  await request.getByRole('button', { name: 'Send Answers' }).click();
  await dialog.waitFor({ state: 'hidden' });
}

async function verifyReviewerWindowReopen(runner, first, second, socket, port, receipt) {
  const browser = await connectWorkbench(port);
  try {
    const state = await runner.call('board');
    const [site, tool] = await Promise.all([first, second].map(directory => runner.call('resolveProject', { path: directory })));
    const siteRunId = state.tasks[`${site.id}:FLOW-01`].runId;
    const key = `${tool.id}:FLOW-01`;
    const run = state.runs[state.tasks[key].runId];
    const title = state.tasks[key].spec.title;
    const id = state.reviewerSessions[key];
    const reviewer = { id, cwd: state.sessions[`codex:${id}`].cwd, question: reviewerQuestion };
    assert.equal(state.reviewStage[key], 'decision');
    const { page: master, frame: global } = await findBoard(browser, undefined, '');
    assert.equal(browser.contexts().flatMap(context => context.pages()).filter(page => page.url().startsWith('vscode-file:')).length, 1);
    const reviewCard = frame => lane(frame, tool.name).locator('.column.review article.card')
      .filter({ has: frame.getByRole('button', { name: title, exact: true }) });
    const approveCard = reviewCard(global);
    await openReviewer(approveCard);
    const reopened = await projectWindow(browser, tool.path, master);
    await verifySidebarThread(reopened, reviewer, 1);
    console.log('Reopened the project window and recovered the same reviewer.');
    const { frame: reopenedBoard } = await findBoard(browser, reopened, tool.id);

    const dataDir = path.dirname(socket);
    const unavailable = path.join(dataDir, 'codex-sidebar-unavailable');
    await fs.writeFile(unavailable, '');
    for (const name of await fs.readdir(dataDir)) {
      if (/^codex-sidebar-\d+$/.test(name)) await fs.rm(path.join(dataDir, name));
    }
    const warning = reopened.getByRole('dialog').filter({ hasText: 'This window’s Codex sidebar is separate from the runner.' });
    await openReviewer(reviewCard(reopenedBoard));
    await warning.getByText(/Connect the sidebar to the runner’s Codex App Server to open the Review Session here/).waitFor();
    await warning.getByRole('button', { name: 'Reload Window', exact: true }).waitFor();
    await assert.rejects(fs.access(receipt), { code: 'ENOENT' });
    await warning.getByRole('button', { name: 'Open in Terminal', exact: true }).click();
    let terminal;
    await until(async () => {
      terminal = await fs.readFile(receipt, 'utf8').catch(() => '');
      return terminal.endsWith('\n');
    }, 'the reviewer terminal did not launch');
    assert.deepEqual(JSON.parse(terminal), { args: ['resume', '--remote', `unix://${socket}`, reviewer.id], cwd: reviewer.cwd });
    console.log('An unavailable sidebar explained how to reconnect and resumed the reviewer after an explicit terminal choice.');

    await openReviewer(reviewCard(reopenedBoard));
    const reload = warning.getByRole('button', { name: 'Reload Window', exact: true });
    await reload.waitFor();
    await fs.rm(unavailable);
    await reload.click();
    await until(async () => (await fs.readdir(dataDir)).some(name => /^codex-sidebar-\d+$/.test(name)),
      'the reloaded window did not reconnect its sidebar');
    const { page: reloaded, frame: reloadedBoard } = await findProjectBoard(browser, tool);
    await verifySidebarThread(reloaded, reviewer, 1);
    console.log('Reload Window reconnected the sidebar and reopened the same reviewer.');

    await reviewCard(reloadedBoard).getByRole('button', { name: 'Review', exact: true }).click();
    const approval = reloadedBoard.getByRole('dialog', { name: title, exact: true });
    const { pid } = await runner.health();
    await runner.stop();
    assert.notEqual((await runner.start()).pid, pid);
    await approveCard.getByText('Needs a decision', { exact: true }).waitFor();
    await answerReviewOption(approval, reviewer.question);
    assert.equal((await reviewFixtureTurn(socket, { thread: id })).length, 1);
    const git = (cwd, ...args) => execFileSync('git', args, { cwd, encoding: 'utf8' }).trim();
    const commit = git(run.worktree, 'rev-parse', 'HEAD');
    assert.equal(git(reviewer.cwd, 'rev-parse', 'HEAD'), commit);
    git(reviewer.cwd, 'diff', '--check', run.base, commit, '--');
    const report = { ...verifiedReviewFixture(commit, 'Independent reviewer checked the second project.'),
      approvalReason: 'The repository requires owner sign-off.' };
    await reviewFixtureTurn(socket, { thread: id, finish: `Dashboard review: ${JSON.stringify(report)}` });
    await reviewCard(reloadedBoard).getByRole('button', { name: 'Review', exact: true }).click();
    await approval.getByText('The repository requires owner sign-off.', { exact: true }).waitFor();
    assert.equal(git(tool.path, 'rev-parse', 'HEAD'), run.base);
    await approval.getByRole('button', { name: 'Approve', exact: true }).click();
    await lane(global, tool.name).locator('.column.done').getByRole('button', { name: title, exact: true }).waitFor();
    assert.equal(git(tool.path, 'rev-parse', 'HEAD'), commit);
    assert.equal((await runner.call('board')).runs[siteRunId].acceptedAt, state.runs[siteRunId].acceptedAt);
    console.log('The native reviewer request survived restart and the second project waited for owner sign-off.');
  } finally {
    await browser.close();
  }
}

async function verifyReviewWorktree(runner, projectPath) {
  const browser = await connectWorkbench();
  try {
    const project = await runner.call('resolveProject', { path: projectPath });
    const board = await vscode.commands.executeCommand('agentDashboard.openBoard');
    assert.equal(board.projectId, project.id, 'the worktree opens the registered Project Board');
    assert.equal(vscode.workspace.getConfiguration().get(reviewSetting), true, 'the test worktree carries a different local setting');
    const { frame } = await findBoard(browser);
    await openBoardPreference(frame, project, reviewShortcut);
    let projectPage;
    await until(async () => {
      for (const page of browser.contexts().flatMap(context => context.pages())) {
        if (await reviewSettingControl(page).isVisible()) {
          projectPage = page;
          return true;
        }
      }
      return false;
    }, 'the Project Board did not open the registered project’s native settings');
    assert.match(await projectPage.title(), /\/site$/);
    await projectPage.locator('.settings-tabs-widget').getByRole('tab', { name: /^(Workspace|site)\b/, selected: true }).waitFor();
    assert.equal(await reviewSettingControl(projectPage).getAttribute('aria-checked'), 'false');
    const state = await runner.call('board');
    assert.equal(state.projects[project.id].reviewPolicy.folder, false);
    assert.equal(state.tasks[`${project.id}:AUTO-01`].status, 'done');
  } finally {
    await browser.close();
  }
}

async function verifyOpenPlanWorkbench(runner, first, second) {
  const browser = await connectWorkbench();
  try {
    await vscode.commands.executeCommand('agentDashboard.startRunner');
    const site = await runner.call('register', { path: first, agent: 'codex' });
    const tool = await runner.call('register', { path: second, agent: 'codex' });
    const heading = project => `${project.name} fixture plan`;
    const planFile = project => path.join(project.path, 'PLAN.md');
    for (const project of [site, tool]) {
      await fs.writeFile(planFile(project), `# ${heading(project)}\n\n## Tasks\n`);
    }

    const planAction = async (page, scope, project, action) => {
      await page.bringToFront();
      const title = scope ? `${project.name} Board` : 'Global Board';
      await page.getByRole('tab', { name: new RegExp(`^${title}\\b`) }).click();
      const { frame } = await findBoard(browser, page, scope);
      const projectLane = lane(frame, project.name);
      await projectLane.getByText('More', { exact: true }).click();
      // A runner refresh can rebuild the lane and close More between actions.
      await projectLane.getByRole('button', { name: action, exact: true, includeHidden: true }).evaluate(button => button.click());
      return frame;
    };
    const verifyPlan = async (page, scope, project) => {
      const filename = planFile(project);
      const original = await fs.readFile(filename, 'utf8');
      await planAction(page, scope, project, 'Open Plan');
      await page.getByRole('tab', { name: /^Preview PLAN\.md\b/, selected: true }).waitFor();
      await until(async () => {
        for (const frame of page.frames()) {
          if (await frame.getByRole('heading', { name: heading(project), level: 1, exact: true }).isVisible().catch(() => false)) return true;
        }
        return false;
      }, `Markdown preview did not render the plan for ${project.name}`);

      await planAction(page, scope, project, 'Edit Plan');
      await page.getByRole('tab', { name: /^PLAN\.md\b/, selected: true }).waitFor();
      await page.locator('.view-lines:visible').getByText(`# ${heading(project)}`, { exact: true }).click();
      await page.keyboard.insertText(' (edited in the workbench)');
      await page.keyboard.press('ControlOrMeta+s');
      await until(async () => (await fs.readFile(filename, 'utf8')).includes(' (edited in the workbench)'),
        `Edit Plan did not save to ${filename}`);
      await fs.writeFile(filename, original);
    };

    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const { page: sitePage } = await findBoard(browser, undefined, '');
    await verifyPlan(sitePage, '', site);
    await verifyPlan(sitePage, '', tool);
    await vscode.commands.executeCommand('agentDashboard.openBoard');
    await verifyPlan(sitePage, site.id, site);

    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const { frame: global } = await findBoard(browser, sitePage, '');
    await lane(global, tool.name).getByRole('button', { name: tool.name, exact: true }).click();
    const { page: toolPage } = await findProjectBoard(browser, tool);
    await verifyPlan(toolPage, tool.id, tool);

    await fs.unlink(planFile(tool));
    for (const [page, scope, action] of [[sitePage, '', 'Open Plan'], [toolPage, tool.id, 'Edit Plan']]) {
      const frame = await planAction(page, scope, tool, action);
      await frame.locator('#notice.error').filter({ hasText: `No PLAN.md found for ${tool.name}.` }).waitFor();
      await assert.rejects(fs.access(planFile(tool)), { code: 'ENOENT' });
    }
    console.log('Both boards rendered the built-in Markdown preview and saved edits for two registered projects. Missing plans showed a board error.');
  } finally {
    await browser.close();
  }
}

async function verifyBoardRouting(runner, first, second, worktree) {
  const browser = await connectWorkbench();
  try {
    const master = browser.contexts().flatMap(context => context.pages()).find(page => page.url().startsWith('vscode-file:'));
    assert.ok(master, 'the VS Code workbench is available');
    const document = await vscode.workspace.openTextDocument(path.join(first, 'PLAN.md'));
    await verifyBoardLaunchers(master, document);
    const { frame: global } = await findBoard(browser, master, '');
    await global.getByRole('button', { name: 'Start Runner', exact: true }).click();
    await until(() => runner.health(), 'the runner did not start from the Global Board');
    const site = await runner.call('register', { path: first, agent: 'codex' });
    const empty = await runner.call('register', { path: second, agent: 'codex' });
    const pinned = await runner.call('planning', { projectId: site.id });
    assert.ok(pinned.id, 'the fixture has an existing pinned Codex chat');
    await fs.writeFile(document.uri.fsPath, draft);
    const { revision } = await runner.call('preview', { projectId: site.id });
    await runner.call('publish', { projectId: site.id, revision });

    const siteLane = lane(global, site.name);
    await siteLane.getByRole('button', { name: 'Sample task', exact: true }).waitFor();
    await capture(master, 'board-routing-global.png');
    assert.equal(await siteLane.getByRole('button', { name: 'Open Project Window', exact: true }).count(), 0);
    assert.deepEqual(await siteLane.locator('.more-options button').allTextContents(),
      ['Open Plan', 'Edit Plan', 'Planning Instructions', 'Mark Project Complete']);

    await siteLane.getByText('More', { exact: true }).click();
    // A runner refresh can rebuild the lane and close More between actions.
    await siteLane.getByRole('button', { name: 'Edit Plan', exact: true, includeHidden: true }).evaluate(button => button.click());
    await until(async () => {
      const opened = vscode.window.activeTextEditor?.document.uri;
      return opened?.scheme === 'file' && await fs.realpath(opened.fsPath) === path.join(site.path, 'PLAN.md');
    }, 'Edit Plan did not open the registered project plan source');
    await verifyBoardLaunchers(master, document);

    const showProject = async (page, project) => {
      const { frame } = await findBoard(browser, page, project.id);
      await frame.getByRole('heading', { name: project.name, level: 1, exact: true }).waitFor();
      assert.equal(await frame.locator('body').getAttribute('data-project-id'), project.id);
      const tabName = new RegExp(`^${project.name} Board\\b`);
      await page.locator('.editor-group-container').first().getByRole('tab', { name: tabName, selected: true }).waitFor();
      assert.equal(await page.getByRole('tab', { name: tabName }).count(), 1);
      return frame;
    };
    const clickTitle = async (source, project, expected) => {
      await source.bringToFront();
      const { frame } = await findBoard(browser, source, '');
      await lane(frame, project.name).getByRole('button', { name: project.name, exact: true }).click();
      const page = await projectWindow(browser, project.path, source);
      if (expected) assert.equal(page, expected, 'the existing folder window was reused');
      await until(() => page.evaluate(() => document.hasFocus()), `VS Code did not focus ${project.name}`);
      return { page, frame: await showProject(page, project) };
    };
    const verifyPinnedChat = (page, opens) => verifySidebarThread(page, pinned, opens);
    const taskCard = (frame, project) => lane(frame, project.name).locator('article.card').filter({ hasText: 'TEST-01' });
    const taskDrawer = frame => frame.getByRole('dialog', { name: 'Sample task', exact: true });
    const navigateTask = async (project, activate, status, description, existingPage) => {
      await master.bringToFront();
      const { frame } = await findBoard(browser, master, '');
      await activate(taskCard(frame, project));
      const page = await projectWindow(browser, project.path, master);
      if (existingPage) assert.equal(page, existingPage, 'the task route reused the existing project window');
      await until(() => page.evaluate(() => document.hasFocus()), `VS Code did not focus ${project.name}`);
      const board = await showProject(page, project);
      const drawer = taskDrawer(board);
      await drawer.getByText(`TEST-01 · ${status}`, { exact: true }).waitFor();
      await drawer.getByText(description, { exact: true }).waitFor();
      assert.equal(await taskDrawer(frame).isVisible(), false, 'the Global Board leaves the task drawer in its project window');
      return { page, board, drawer };
    };

    const { page: sitePage, drawer: siteDrawer } = await navigateTask(site,
      card => card.getByRole('button', { name: 'Sample task', exact: true }).click(), 'TODO', 'Draft text.');
    await siteDrawer.getByRole('button', { name: 'Close details' }).press('Escape');
    await siteDrawer.waitFor({ state: 'hidden' });
    await clickTitle(master, site, sitePage);
    await verifyPinnedChat(sitePage, 1);
    await master.bringToFront();
    const { frame: masterBoard } = await findBoard(browser, master, '');
    await lane(masterBoard, site.name).getByRole('button', { name: 'Planning Chat', exact: true }).click();
    await verifyPinnedChat(sitePage, 2);
    await sitePage.keyboard.press('F1');
    const picker = sitePage.locator('.quick-input-widget');
    await picker.locator('input:visible').fill('>Agent Dashboard: View All Projects');
    await picker.getByText('Agent Dashboard: View All Projects', { exact: true }).click();
    const siteGlobal = (await findBoard(browser, sitePage, '')).frame;
    await siteGlobal.getByRole('heading', { name: 'Global Board', level: 1, exact: true }).waitFor();
    await lane(siteGlobal, empty.name).getByRole('button', { name: empty.name, exact: true }).waitFor();

    const { frame: siteBoard } = await clickTitle(master, site, sitePage);
    await verifyPinnedChat(sitePage, 3);
    const projectLane = lane(siteBoard, site.name);
    assert.deepEqual(await projectLane.locator('.more-options button').allTextContents(), ['Open Plan', 'Edit Plan', 'Planning Instructions']);
    await projectLane.getByRole('button', { name: 'Planning Chat', exact: true }).click();
    await verifyPinnedChat(sitePage, 4);
    await siteBoard.getByRole('button', { name: 'Sample task', exact: true }).waitFor();
    await capture(sitePage, 'board-routing-project.png');
    await siteBoard.getByRole('button', { name: 'View All Projects', exact: true }).click();
    const { page: emptyPage, frame: emptyBoard } = await clickTitle(sitePage, empty);
    assert.equal(await emptyBoard.locator('article.card').count(), 0);
    await emptyBoard.getByRole('button', { name: 'Planning Chat', exact: true }).waitFor();
    await emptyBoard.getByRole('button', { name: 'View All Projects', exact: true }).click();
    await emptyPage.getByRole('tab', { name: /^Global Board\b/, selected: true }).waitFor();
    await boardLauncher(emptyPage).click();
    const reopened = await showProject(emptyPage, empty);
    await capture(emptyPage, 'board-routing-empty.png');
    await reopened.getByRole('button', { name: 'View All Projects', exact: true }).click();
    await clickTitle(emptyPage, site, sitePage);
    await clickTitle(master, empty, emptyPage);
    assert.equal((await runner.call('resolveProject', { path: site.path })).planningSession, pinned.id);
    assert.equal((await runner.call('resolveProject', { path: empty.path })).planningSession || '', '');

    const toolDescription = 'Review the matching task ID in the tool project.';
    await fs.writeFile(path.join(empty.path, 'PLAN.md'), draft.replace('Draft text.', toolDescription));
    await runner.call('projectSettings', { projectId: empty.id, agent: 'claude', branch: 'main' });
    const toolPlan = await runner.call('preview', { projectId: empty.id });
    await runner.call('publish', { projectId: empty.id, revision: toolPlan.revision, start: true });
    const { drawer: details } = await navigateTask(site,
      card => card.getByRole('button', { name: 'Details', exact: true }).press('Enter'), 'TODO', 'Draft text.', sitePage);
    await details.getByRole('button', { name: 'Close details' }).click();

    // Hide the target Project Board so the route also has to restore its webview.
    await (await showProject(emptyPage, empty)).getByRole('button', { name: 'View All Projects' }).click();
    await findBoard(browser, emptyPage, '');
    const { board: toolBoard, drawer: review } = await navigateTask(empty, async card => {
      const button = card.getByRole('button', { name: 'Review', exact: true });
      await button.waitFor();
      await card.getByRole('button', { name: 'Open Session', exact: true }).press('Tab');
      assert.equal(await button.evaluate(element => element === document.activeElement), true);
      await button.press('Space');
    }, 'Review', toolDescription, emptyPage);
    await review.getByRole('button', { name: 'Approve', exact: true }).waitFor();
    await capture(emptyPage, 'board-routing-task-review.png');
    await review.getByRole('button', { name: 'Close details' }).click();
    await taskCard(toolBoard, empty).getByRole('button', { name: 'Review', exact: true }).click();
    await review.getByText(toolDescription, { exact: true }).waitFor();
    await review.getByRole('button', { name: 'Close details' }).click();

    const state = await runner.call('board');
    const run = state.runs[state.tasks[`${empty.id}:TEST-01`].runId];
    const closed = planningReceiptFile('resumed.closed');
    for (const [page, control] of [
      [master, taskCard((await findBoard(browser, master, '')).frame, empty).getByRole('button', { name: 'Open Session', exact: true })],
      [emptyPage, taskCard(toolBoard, empty).getByRole('button', { name: 'Sample task', exact: true })]
    ]) {
      await clearPlanningReceipt('resumed');
      await fs.rm(closed, { force: true });
      await page.bringToFront();
      await control.click();
      await verifyClaudeJobResume(page, run);
      let terminal;
      await until(async () => (terminal = await fs.readFile(closed, 'utf8').catch(() => '')), 'the Claude resume terminal did not close');
      assert.deepEqual(JSON.parse(terminal), { id: run.sessionId, code: 0 });
    }
    console.log('Global task title, Details and Review opened the matching project drawer. Native session and Planning Chat actions remained available.');

    await vscode.commands.executeCommand('vscode.openFolder', vscode.Uri.file(await fs.realpath(worktree)), { forceNewWindow: true });
    const worker = await projectWindow(browser, worktree);
    await boardLauncher(worker).click();
    await showProject(worker, site);
    await capture(worker, 'board-routing-worktree.png');
  } finally {
    await browser.close();
  }
}

async function verifyPackageSmoke(runner, directory, version, upgrade, upgradeState) {
  let runtime;
  if (upgrade) {
    const { previous, expected, stale, output } = upgrade;
    if (stale) assert.equal(version, previous.version, 'the stale host loaded the previous VSIX');
    else assert.notEqual(version, previous.version, 'the upgraded host loaded a different VSIX');
    if (expected && !stale) assert.equal(version, expected.version, 'the reload used the updated VSIX');
    await until(async () => {
      runtime = await runner.health();
      return runtime?.version === (expected?.version || version) && runtime.pid > 0 && runtime.pid !== previous.pid;
    }, 'extension activation alone did not connect to the exact updated runner version');
    if (expected) assert.equal(runtime.pid, expected.pid, 'the window reconnected without replacing the runner');
    if (output) await fs.writeFile(output, JSON.stringify({ pid: runtime.pid, version: runtime.version }));
  } else {
    assert.equal(await runner.health(), null, 'there is no runner before opening the board');
  }
  const board = await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
  assert.ok(board, 'the installed extension opened its webview');
  await until(() => board.panel.visible && vscode.window.tabGroups.activeTabGroup.activeTab?.label === 'Global Board',
    'the Global Board did not become visible');
  if (!upgrade) {
    runtime = await vscode.commands.executeCommand('agentDashboard.startRunner');
    assert.ok(runtime, 'the installed runner started');
    assert.equal(runtime.version, version);
  }
  assert.equal(runtime.claude, vscode.workspace.getConfiguration('agentDashboard').get('claudeExecutable'));
  const project = upgrade
    ? await runner.call('resolveProject', { path: directory })
    : await runner.call('register', { path: directory, agent: 'claude' });
  assert.ok(project, 'the board has the test project');
  assert.equal(project.integrationBranch, 'main', 'the runner used Git to register the test project');
  const key = `${project.id}:TEST-01`;
  const completedKey = `${project.id}:TEST-02`;
  const retainedSettings = { maxConcurrent: 7, tokenLimit: 12345, allowCodexWorkspaceCredits: false };
  const evidence = 'Verified the initial project commit.';
  const commit = upgradeState && execFileSync('git', ['rev-parse', 'HEAD'], { cwd: directory, encoding: 'utf8' }).trim();
  if (!upgrade) {
    const history = '\n### TEST-02 Earlier task\n\nRecorded before upgrading.\n\n#### Acceptance criteria\n- The initial project commit is on main.\n';
    await fs.writeFile(path.join(directory, 'PLAN.md'), upgradeState ? draft + history : draft);
    const { revision } = await runner.call('preview', { projectId: project.id });
    await runner.call('publish', { projectId: project.id, revision });
    if (upgradeState) {
      await runner.call('recordCompleted', { taskKey: completedKey, revision, commit, deliverable: evidence });
      const { settings } = await runner.call('board');
      const legacy = Object.hasOwn(settings, 'dispatchEnabled');
      await runner.call('settings', { settings: legacy ? { ...retainedSettings, dispatchEnabled: false } : retainedSettings });
      if (legacy && project.paused) await runner.call('projectRunState', { projectId: project.id, paused: false });
    }
  }
  await until(() => board.state?.providers?.claude?.ready && board.state.tasks?.[key]?.status === 'todo',
    'the board did not load the native agent status and published task');
  if (upgradeState) {
    const { settings: { dispatchEnabled, ...settings }, projects, tasks } = await runner.call('board');
    const database = path.join(runtime.dataDir, 'dashboard.sqlite');
    assert.ok((await fs.stat(database)).isFile(), 'the runner has a SQLite database');
    assert.equal(tasks[completedKey]?.status, 'done');
    assert.equal(tasks[completedKey].integration, commit);
    assert.equal(tasks[completedKey].deliverable, evidence);
    assert.deepEqual(settings, retainedSettings);
    const registered = { paused: false, ...projects[project.id] };
    // Earlier VSIXs omit empty project overrides and project run state.
    for (const setting of ['reviewPolicy', 'agentLimit']) {
      if (registered[setting] && Object.keys(registered[setting]).length === 0) delete registered[setting];
    }
    const state = { database, project: registered, queued: tasks[key], completed: tasks[completedKey], settings, claude: runtime.claude };
    if (dispatchEnabled !== undefined) state.dispatchEnabled = dispatchEnabled;
    if (upgrade) {
      const previous = JSON.parse(await fs.readFile(upgradeState, 'utf8'));
      if (previous.dispatchEnabled === false && dispatchEnabled === undefined) {
        assert.equal(previous.project.paused, false, 'the legacy switch held a running project');
        previous.project.paused = true;
        delete previous.dispatchEnabled;
      }
      assert.deepEqual(state, previous, 'the upgrade preserved stored board data, settings, and dispatch holds');
      console.log(`VSIX ${version} connected to runner ${runtime.version} (PID ${runtime.pid}) with the saved history and settings`);
    } else {
      await fs.writeFile(upgradeState, JSON.stringify(state));
    }
  }
}

function boardLauncher(page) {
  return page.locator('[id="workbench.parts.activitybar"]').getByRole('tab', { name: /^Agent Dashboard\b/ });
}

async function verifyBoardLaunchers(page, document) {
  const icon = boardLauncher(page);
  await icon.waitFor();
  assert.equal(await icon.count(), 1);
  for (let click = 0; click < 2; click++) {
    await vscode.window.showTextDocument(document);
    await icon.click();
    await until(() => vscode.window.tabGroups.activeTabGroup.activeTab?.label === 'Global Board',
      'one Activity Bar click should focus the Global Board');
    // VS Code ignores repeat Activity Bar clicks within 300 ms.
    if (click === 0) await new Promise(resolve => setTimeout(resolve, 350));
  }
  const boardTabs = vscode.window.tabGroups.all.flatMap(group => group.tabs).filter(tab => tab.label === 'Global Board');
  assert.equal(boardTabs.length, 1);
  assert.equal(vscode.window.tabGroups.activeTabGroup.viewColumn, vscode.ViewColumn.One);
  const sidebar = page.locator('[id="workbench.parts.sidebar"]');
  assert.equal(await sidebar.getByRole('button', { name: 'Open Board', exact: true }).count(), 0);
  const statusBar = page.locator('[id="workbench.parts.statusbar"]');
  assert.equal(await statusBar.getByText('Agent Dashboard', { exact: true }).count(), 0);
}

async function verifyChatIntakeWorkbench(runner, first, second) {
  const browser = await connectWorkbench();
  try {
    await fs.writeFile(path.join(first, 'PLAN.md'), draft);
    const project = await runner.call('register', { path: first, agent: 'codex' });
    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const { page, frame } = await findBoard(browser);
    await publishPlan(frame, project.name);
    const launch = await verifyCodexChatIntake(runner, browser, page, frame, project);
    console.log('Packaged Codex chat intake and skill lifecycle passed');

    const { adoptionUrl } = chatIntake(launch, second, 'status');
    assert.ok(adoptionUrl?.startsWith('vscode://local-agent-tools.agent-dashboard/adopt?'));
    await verifyAdoptionLink(browser, adoptionUrl, 'Tool planning chat');
    await assert.rejects(fs.access(path.join(second, 'PLAN.md')), { code: 'ENOENT' });
    console.log('Packaged chat adoption link passed');
  } finally {
    await browser.close();
  }
}

async function verifyWorkerInputWorkbench(runner, directory, socket) {
  await fs.writeFile(path.join(directory, 'PLAN.md'), draft);
  const project = await runner.call('register', { path: directory, agent: 'codex' });
  const { revision } = await runner.call('preview', { projectId: project.id });
  await runner.call('publish', { projectId: project.id, revision });
  await runner.call('projectRunState', { projectId: project.id, paused: false });
  await runner.call('settings', { settings: { maxConcurrent: 1 } });
  const key = `${project.id}:TEST-01`;
  const browser = await connectWorkbench();
  try {
    const show = async scope => {
      await vscode.commands.executeCommand(scope === 'global' ? 'agentDashboard.openGlobalBoard' : 'agentDashboard.openBoard');
      let view;
      const id = scope === 'global' ? '' : project.id;
      await until(async () => {
        view = await findBoard(browser);
        return view.frame.locator(`body[data-project-id="${id}"]`).isVisible();
      }, `the ${scope} board did not open`);
      return view;
    };
    const checkQuestion = async (scope, column, question, screenshot) => {
      const { frame, page } = await show(scope);
      const card = lane(frame, project.name).locator(`.column.${column} article.card`);
      await card.getByText(question, { exact: false }).waitFor();
      if (column === 'in_progress') await card.getByText('Needs input', { exact: true }).waitFor();
      await card.getByRole('button', { name: column === 'review' ? 'Review' : 'Details', exact: true }).click();
      const projectBoard = scope === 'global' ? (await findBoard(browser, page, project.id)).frame : frame;
      const dialog = projectBoard.getByRole('dialog', { name: 'Sample task' });
      await dialog.getByRole('heading', { name: 'Pending requests' }).waitFor();
      await dialog.locator('.request').getByText(question).waitFor();
      assert.equal(await dialog.getByRole('button', { name: 'Approve', exact: true }).count(), 0);
      if (screenshot) await capture(page, screenshot);
      return dialog;
    };
    const close = dialog => dialog.getByRole('button', { name: 'Close details' }).click();
    const native = 'Which desktop should the test app use?';
    const second = 'Which board should retain this request?';
    await close(await checkQuestion('global', 'review', native, 'worker-input-native.png'));
    let dialog = await checkQuestion('project', 'review', native);
    const initial = await runner.call('board');
    await advanceInputFixture(socket);
    await dialog.locator('.request').filter({ hasText: second }).waitFor();
    const nativeRequest = dialog.locator('.request').filter({ hasText: native });
    await nativeRequest.getByRole('combobox').selectOption('Desktop 2');
    await nativeRequest.getByRole('button', { name: 'Send Answers' }).click();
    await dialog.waitFor({ state: 'hidden' });
    dialog = await checkQuestion('project', 'review', second);
    assert.equal(await dialog.locator('.request').filter({ hasText: native }).count(), 0);
    await dialog.getByText('functions request_user_input_async', { exact: true }).waitFor();

    const call = runner.call;
    // Resolve the question from another client just before the board's answer arrives.
    runner.call = async (method, params, ...args) => {
      if (method === 'reply' && params.reply.answers?.board?.[0] === 'Project Board') {
        await call.call(runner, method, { ...params, reply: { ...params.reply, answers: { board: ['Global Board'] } } }, ...args);
      }
      return call.call(runner, method, params, ...args);
    };
    try {
      await dialog.getByRole('combobox').selectOption('Project Board');
      await dialog.getByRole('button', { name: 'Send Answers' }).click();
      const error = dialog.getByRole('alert');
      await error.getByText('the Codex request is no longer pending', { exact: true }).waitFor();
      await error.getByText('Project Board', { exact: true }).waitFor();
    } finally {
      runner.call = call;
    }
    await dialog.getByRole('heading', { name: 'Pending requests' }).waitFor({ state: 'hidden' });
    await close(dialog);

    await advanceInputFixture(socket);
    const fallback = 'Can you confirm the test app is assigned to Desktop 2 in the Dock?';
    await close(await checkQuestion('project', 'review', fallback));
    dialog = await checkQuestion('global', 'review', fallback, 'worker-input-fallback.png');
    const field = dialog.getByRole('textbox', { name: 'Answer' });
    const send = dialog.getByRole('button', { name: 'Send Reply', exact: true });
    const rejected = 'Please recheck the Dock.';
    await field.fill(rejected);
    await send.click();
    await dialog.getByRole('alert').getByText(/unexpected new turn or an incorrect reply to the fallback/).waitFor();
    assert.equal(await field.inputValue(), rejected);
    await field.fill('Desktop 2 is assigned.');
    await send.click();
    await dialog.waitFor({ state: 'hidden' });
    await advanceInputFixture(socket);

    const active = 'Which board should I check first?';
    await close(await checkQuestion('global', 'in_progress', active));
    dialog = await checkQuestion('project', 'in_progress', active, 'worker-input-active.png');
    const state = await runner.call('board');
    assert.equal(state.tasks[key].runId, initial.tasks[key].runId);
    assert.equal(state.runs[state.tasks[key].runId].sessionId, 'ade-39-fixture-thread');
    assert.equal(state.running, 1);
    assert.equal(state.available, 0);
    const { panel: { webview } } = await vscode.commands.executeCommand('agentDashboard.openBoard');
    const { frame: projectBoard } = await show('project');
    const postMessage = webview.postMessage;
    let delayed;
    webview.postMessage = async message => {
      if (message.type !== 'replyResult' || message.error) return postMessage.call(webview, message);
      delayed = message;
      return true;
    };
    try {
      await dialog.getByRole('textbox', { name: 'Answer' }).fill('Global first.');
      await dialog.getByRole('button', { name: 'Send Reply', exact: true }).click();
      await until(() => delayed, 'the extension did not acknowledge the worker reply');
      assert.ok(await dialog.isVisible(), 'the drawer waits for acknowledgement');
      await close(dialog);
      await lane(projectBoard, project.name).locator('.column.in_progress article.card')
        .getByRole('button', { name: 'Details', exact: true }).click();
      await dialog.getByText('The checks are running. Could they finish before lunch?', { exact: true }).waitFor();
      const deliver = () => projectBoard.evaluate(message => window.dispatchEvent(new MessageEvent('message', { data: message })), delayed);
      await deliver();
      assert.ok(await dialog.isVisible(), 'a delayed acknowledgement leaves reopened details visible');
      await close(dialog);
      await projectSettingsGear(projectBoard, project).click();
      const settings = projectBoard.getByRole('dialog', { name: 'Project Settings', exact: true });
      await settings.waitFor();
      await deliver();
      assert.ok(await settings.isVisible(), 'a delayed acknowledgement leaves Project Settings visible');
      await close(settings);
    } finally {
      webview.postMessage = postMessage;
    }
    const { frame } = await show('global');
    const card = lane(frame, project.name).locator('.column.in_progress article.card');
    await card.getByRole('button', { name: 'Details', exact: true }).waitFor();
    assert.equal(await card.getByText('Needs input', { exact: true }).count(), 0);

    await advanceInputFixture(socket);
    dialog = await checkQuestion('global', 'in_progress', 'Should I capture a second screenshot?');
    await dialog.getByRole('button', { name: 'Cancel Question', exact: true }).click();
    await dialog.getByText('The user canceled this question without giving an answer.', { exact: false }).waitFor();
    await dialog.getByRole('heading', { name: 'Pending requests' }).waitFor({ state: 'hidden' });
    await close(dialog);
    const projectView = await show('project');
    await lane(projectView.frame, project.name).locator('.column.review article.card')
      .getByRole('button', { name: 'Sample task', exact: true }).waitFor();
    console.log('Worker replies closed after delivery, retained another request, and preserved rejected or stale answers. Delayed acknowledgement left newer drawers open.');
  } finally {
    await browser.close();
  }
}

async function verifyProjectRunWorkbench(runner, first, second, reopened) {
  const theme = reopened ? 'light' : 'dark';
  await vscode.workspace.getConfiguration('workbench').update('colorTheme', reopened ? 'Light Modern' : 'Dark Modern',
    vscode.ConfigurationTarget.Global);
  const runtime = await vscode.commands.executeCommand('agentDashboard.startRunner');
  const projects = [];
  for (const directory of [first, second]) {
    const project = reopened
      ? await runner.call('resolveProject', { path: directory })
      : await runner.call('register', { path: directory, agent: 'claude' });
    projects.push(project);
    if (!reopened) {
      assert.equal(project.paused, true);
      await fs.writeFile(path.join(directory, 'PLAN.md'), draft);
      const { revision } = await runner.call('preview', { projectId: project.id });
      await runner.call('publish', { projectId: project.id, revision });
    }
  }
  const [site, tool] = projects;
  const siteKey = `${site.id}:TEST-01`;
  const toolKey = `${tool.id}:TEST-01`;
  const browser = await connectWorkbench();
  try {
    async function show(global) {
      await vscode.commands.executeCommand(global ? 'agentDashboard.openGlobalBoard' : 'agentDashboard.openBoard');
      let view;
      await until(async () => {
        view = await findBoard(browser);
        return view.frame.locator(`body[data-project-id="${global ? '' : site.id}"]`).isVisible();
      }, 'the expected board did not open');
      await view.frame.locator(`body.vscode-${theme}`).waitFor();
      return view;
    }
    async function checkAction(view, project, paused) {
      const projectLane = lane(view.frame, project.name);
      const label = paused ? 'Run' : 'Pause';
      const control = projectLane.getByRole('button', { name: label, exact: true });
      await control.waitFor();
      assert.equal(await projectLane.getByRole('button', { name: /^(Run|Pause)$/ }).count(), 1);
      assert.equal(await control.textContent(), label);
      assert.equal(await control.getAttribute('title'), paused ? 'Start running the plan for this project' : 'Pause this project');
      const appearance = await control.evaluate(element => {
        const button = getComputedStyle(element);
        const icon = getComputedStyle(element, '::before');
        return {
          labelColor: button.color,
          surface: button.backgroundColor,
          playFill: icon.backgroundColor,
          pauseFill: icon.borderLeftColor,
          triangle: icon.clipPath.startsWith('polygon('),
          bars: icon.borderLeftWidth === '3px' && icon.borderRightWidth === '3px'
        };
      });
      assert.equal(appearance.labelColor, 'rgb(0, 0, 0)');
      assert.equal(paused ? appearance.playFill : appearance.pauseFill, 'rgb(0, 0, 0)');
      assert.equal(appearance.triangle, paused);
      assert.equal(appearance.bars, !paused);
      assert.match(appearance.surface, /^rgb\(/, 'the button has an opaque surface');
      const [red, green, blue] = appearance.surface.match(/\d+/g).map(value => {
        const channel = Number(value) / 255;
        return channel <= 0.04045 ? channel / 12.92 : ((channel + 0.055) / 1.055) ** 2.4;
      });
      const luminance = 0.2126 * red + 0.7152 * green + 0.0722 * blue;
      assert.ok((luminance + 0.05) / 0.05 >= 4.5, 'black text contrasts with the button surface');
      return control;
    }
    async function activateWithKey(view, project, control, key) {
      await projectSettingsGear(view.frame, project).press('Shift+Tab');
      assert.equal(await control.evaluate(element => element === document.activeElement), true, 'the action is reachable by Tab');
      await view.page.keyboard.press(key);
    }
    const status = (view, project, name) => lane(view.frame, project.name).locator('.project-run-state').filter({ hasText: name });
    const board = () => runner.call('board');
    let projectView = await show(false);
    await status(projectView, site, 'Paused').waitFor();
    const start = await checkAction(projectView, site, true);
    if (reopened) {
      await start.click();
      await status(projectView, site, 'Running').waitFor();
      await (await checkAction(projectView, site, false)).click();
      await status(projectView, site, 'Paused').waitFor();
      const global = await show(true);
      await status(global, site, 'Paused').waitFor();
      await status(global, tool, 'Running').waitFor();
      await checkAction(global, site, true);
      await checkAction(global, tool, false);
      assert.equal((await board()).tasks[siteKey].status, 'review');
      console.log('Run and Pause appearance passed in the light theme on both boards after VS Code restart');
      return;
    }

    await runner.call('settings', { settings: { maxConcurrent: 1 } });
    await activateWithKey(projectView, site, start, 'Enter');
    await status(projectView, site, 'Running').waitFor();
    const projectPause = await checkAction(projectView, site, false);
    assert.equal(await projectPause.evaluate(element => element === document.activeElement), true, 'focus stays on the project control');
    await until(async () => (await board()).tasks[siteKey].status === 'in_progress');
    const running = await board();
    assert.equal(running.projects[site.id].paused, false);
    const original = running.tasks[siteKey].runId;
    await capture(projectView.page, 'project-running.png');

    let global = await show(true);
    await (await checkAction(global, tool, true)).click();
    await lane(global.frame, tool.name).getByText('Ready · waiting for a slot', { exact: true }).waitFor();
    const globalPause = await checkAction(global, site, false);
    await activateWithKey(global, site, globalPause, 'Space');
    await status(global, site, /Pausing.*finishing its current turn/).waitFor();
    const globalStart = await checkAction(global, site, true);
    assert.equal(await globalStart.evaluate(element => element === document.activeElement), true, 'focus stays on the global control');
    const pausing = await board();
    assert.equal(pausing.projects[site.id].paused, true);
    assert.equal(pausing.projects[tool.id].paused, false);
    assert.equal(pausing.available, 0);
    await capture(global.page, 'project-pausing-global.png');

    projectView = await show(false);
    await status(projectView, site, /Pausing.*finishing its current turn/).waitFor();
    await (await checkAction(projectView, site, true)).click();
    await status(projectView, site, 'Running').waitFor();
    await (await checkAction(projectView, site, false)).click();
    await status(projectView, site, /Pausing.*finishing its current turn/).waitFor();
    await checkAction(projectView, site, true);
    assert.equal((await board()).projects[site.id].paused, true);
    const inventory = process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE;
    const workers = JSON.parse(await fs.readFile(inventory, 'utf8'));
    assert.equal(workers.length, 1);
    workers[0].state = 'done';
    workers[0].updatedAt = Date.now();
    await fs.writeFile(inventory, JSON.stringify(workers));
    await until(async () => (await board()).tasks[toolKey].status === 'in_progress', 'the second project did not get the released slot');
    await status(projectView, site, 'Paused').waitFor();

    await runner.stop();
    await projectView.frame.getByRole('button', { name: 'Start Runner', exact: true }).click();
    await status(projectView, site, 'Paused').waitFor();
    assert.notEqual((await runner.health()).pid, runtime.pid);
    global = await show(true);
    await status(global, site, 'Paused').waitFor();
    await status(global, tool, 'Running').waitFor();
    const restored = await board();
    assert.equal(restored.tasks[siteKey].runId, original);
    assert.equal(restored.tasks[siteKey].status, 'review');
    assert.equal(restored.tasks[toolKey].status, 'in_progress');
    assert.equal(restored.settings.maxConcurrent, 1);
    await capture(global.page, 'project-paused-global.png');
    console.log('Run and Pause appearance passed in the dark theme on both boards, with tooltips, click and keyboard activation, and runner restart');
  } finally {
    await browser.close();
  }
}

async function verifyProjectActivityWorkbench(dashboard, runner, first, second) {
  await vscode.commands.executeCommand('agentDashboard.startRunner');
  const site = await runner.call('register', { path: first, agent: 'claude' });
  const tool = await runner.call('register', { path: second, agent: 'claude' });
  for (const project of [site, tool]) {
    await fs.writeFile(path.join(project.path, 'PLAN.md'), draft);
    const { revision } = await runner.call('preview', { projectId: project.id });
    await runner.call('publish', { projectId: project.id, revision });
  }
  const planning = (await runner.call('planningChoices', { projectId: tool.id })).find(chat => chat.title === 'Tool planning chat');
  assert.ok(planning, 'the second project has a Planning Chat fixture');
  await runner.call('planning', { projectId: tool.id, agent: planning.agent, sessionId: planning.id });
  const inventory = process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE;
  const update = async changes => {
    const sessions = JSON.parse(await fs.readFile(inventory, 'utf8'));
    for (const [id, state] of Object.entries(changes)) {
      const session = sessions.find(session => session.sessionId === id || session.id === id);
      assert.ok(session, `fixture session ${id} exists`);
      session.state = state;
      session.updatedAt = Date.now();
    }
    await fs.writeFile(`${inventory}.update`, JSON.stringify(sessions));
    await fs.rename(`${inventory}.update`, inventory);
  };

  const browser = await connectWorkbench();
  try {
    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const { page, frame: global } = await findBoard(browser, undefined, '');
    const settings = { maxConcurrent: 2 };
    await runner.call('settings', { settings });
    await until(async () => (await runner.call('board')).sessions['claude:outside-fixture']?.status === 'active');
    await lane(global, site.name).getByRole('button', { name: 'Run', exact: true }).click();
    const siteKey = `${site.id}:TEST-01`;
    const toolKey = `${tool.id}:TEST-01`;
    const board = () => runner.call('board');
    await until(async () => (await board()).tasks[siteKey].status === 'in_progress');
    const current = await board();
    const worker = current.runs[current.tasks[siteKey].runId];
    assert.ok(worker.worktree.includes(`${path.sep}worktrees${path.sep}`));
    await update({ [planning.id]: 'blocked' });
    await lane(global, tool.name).getByRole('button', { name: 'Run', exact: true }).click();
    await lane(global, tool.name).getByText('Ready · waiting for a slot', { exact: true }).waitFor();
    assert.equal((await board()).tasks[toolKey].runId, undefined);

    async function check(project, [active, waiting, ready], available, stage, budget) {
      const scope = project?.id || '';
      if (!project) await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
      else if (project === site) await vscode.commands.executeCommand('agentDashboard.openBoard');
      else await dashboard.open(project.id);
      const { frame } = await findBoard(browser, page, scope);
      const section = frame.getByRole('region', { name: project ? 'Agent activity for this project' : 'Agent activity across projects' });
      const readStats = () => section.locator('.stat').evaluateAll(elements => Object.fromEntries(elements.map(element => [
        element.querySelector('.stat-label').textContent, element.querySelector('.stat-value').textContent
      ])));
      const expected = { 'Agents active': String(active), 'Waiting for input': String(waiting), 'Ready to start': String(ready),
        [project ? 'Shared slots available' : 'Slots available']: `${available} / 2` };
      if (budget) expected[project ? 'Shared budget tokens used' : 'Budget tokens used'] = budget;
      await until(async () => isDeepStrictEqual(await readStats(), expected),
        `${stage} on the ${project?.name || 'global'} board did not reach ${JSON.stringify(expected)}`);
      if (stage === 'mixed') await capture(page, `project-activity-${project?.name || 'global'}.png`);
    }

    await until(async () => (await board()).waiting === 1);
    await check(site, [1, 0, 0], 0, 'mixed');
    await check(tool, [0, 1, 1], 0, 'mixed');
    await check(null, [2, 1, 1], 0, 'mixed');

    await update({ [worker.sessionId]: 'blocked', [planning.id]: 'working' });
    await until(async () => (await board()).tasks[siteKey].reviewKind === 'input');
    await check(site, [0, 1, 0], 0, 'worker waiting');
    await check(tool, [1, 0, 1], 0, 'planning resumed');
    await check(null, [2, 1, 1], 0, 'planning resumed');

    const { frame: currentGlobal } = await findBoard(browser, page, '');
    await lane(currentGlobal, tool.name).getByRole('button', { name: 'Pause', exact: true }).click();
    await until(async () => (await board()).projects[tool.id].paused);
    await update({ [worker.sessionId]: 'working', [planning.id]: 'done', 'outside-fixture': 'done' });
    await until(async () => (await board()).running === 1);
    await check(site, [1, 0, 0], 1, 'worker resumed');
    await check(tool, [0, 0, 0], 1, 'planning finished');
    await check(null, [1, 0, 0], 1, 'unassigned session finished');

    await runner.call('settings', { settings: { ...settings, tokenLimit: 100 } });
    await update({ [worker.sessionId]: 'done' });
    await until(async () => (await board()).running === 0);
    for (const project of [site, tool, null]) await check(project, [0, 0, 0], 2, 'all finished', '0 / 100');
    console.log('Project and Global Board headers passed start, input, resume and finish with shared slots and token budget');
  } finally {
    await browser.close();
  }
}

function advanceInputFixture(socketPath) {
  return new Promise((resolve, reject) => {
    const request = http.request({ socketPath, path: '/advance', method: 'POST', timeout: 3000 }, response => {
      response.resume();
      if (response.statusCode === 200) resolve();
      else reject(new Error(`Codex fixture advance failed with HTTP ${response.statusCode}`));
    });
    request.on('error', reject);
    request.on('timeout', () => request.destroy(new Error('Codex fixture advance timed out')));
    request.end();
  });
}

async function verifyPlanReviewWorkbench(runner, first, second) {
  const browser = await connectWorkbench();
  try {
    const { page, frame: global } = await findBoard(browser, undefined, '');
    const { site, projectPage, guide } = await verifyNewProjectPlanning(runner, browser, page, global, first);
    const column = (frame, project) => lane(frame, project.name).locator('.column.review');
    const card = (frame, project) => column(frame, project).getByRole('button', { name: 'Review Plan', exact: true });
    const control = (frame, project, name) => lane(frame, project.name).getByRole('button', { name, exact: true });
    const openProject = async (project, owner) => {
      owner ??= await projectWindow(browser, project.path, page);
      await owner.bringToFront();
      await owner.keyboard.press('F1');
      const palette = owner.locator('.quick-input-widget');
      await palette.locator('input:visible').fill('>Agent Dashboard: Open Board');
      await palette.getByText('Agent Dashboard: Open Board', { exact: true }).click();
      return findBoard(browser, owner, project.id);
    };
    const verifyCard = async (frame, project, count) => {
      await card(frame, project).waitFor();
      assert.equal(await card(frame, project).count(), 1);
      const top = column(frame, project).locator('.card-list > article').first();
      assert.ok(await top.getByRole('button', { name: 'Review Plan', exact: true }).isVisible());
      assert.equal(await column(frame, project).locator('.column-count').textContent(), String(count));
      assert.equal(await control(frame, project, 'Check Plan').count(), 0);
    };
    const close = dialog => dialog.getByRole('button', { name: 'Close details' }).click();
    const expectedRevision = async project => (await runner.call('preview', { projectId: project.id })).revision;
    const verifyPublication = async (project, revision, paused) => {
      for (const projectId of ['', project.id]) {
        const board = await runner.call('board', { projectId });
        assert.equal(board.projects[project.id].paused, paused);
        assert.equal(board.plans[project.id].publishedRevision, revision);
        assert.equal(board.plans[project.id].needsReview, false);
      }
    };
    const requireHeld = async (project, id) => {
      // Allow a scheduler poll with the provider ready and capacity available.
      await new Promise(resolve => setTimeout(resolve, 4200));
      const board = await runner.call('board', { projectId: project.id });
      assert.ok(board.providers.claude.ready && board.available > 0);
      assert.equal(board.projects[project.id].paused, true);
      assert.equal(board.tasks[`${project.id}:${id}`].status, 'todo');
      assert.equal(board.tasks[`${project.id}:${id}`].runId, undefined);
      const inventory = JSON.parse(await fs.readFile(process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE, 'utf8'));
      assert.equal(inventory.filter(session => session.name?.startsWith(`${id} `)).length, 0);
    };

    await runner.call('settings', { settings: { maxConcurrent: 7 } });
    const sitePlan = path.join(first, 'PLAN.md');
    const { frame: projectBoard } = await openProject(site, projectPage);
    assert.equal(await card(global, site).count(), 0, 'the starter plan does not need review');
    for (const frame of [global, projectBoard]) assert.match(await control(frame, site, 'Planning Chat').getAttribute('class'), /\bprimary\b/);
    const brief = 'Plan a sample task for this test project.';
    const fixture = path.join(path.dirname(planningReceiptFile('resumed')), 'claude-fixture');
    execFileSync(fixture, ['--resume', site.planningSession, '--append-system-prompt', guide, '--print'], { cwd: site.path, input: brief });
    assert.equal(await fs.readFile(sitePlan, 'utf8'), draft);
    await verifyCard(global, site, 1);
    await verifyCard(projectBoard, site, 1);
    const continued = await verifyPlanningButton(projectBoard, runner, site, site.path, 'resumed', projectPage);
    assert.equal(continued.instructions, guide, 'an established chat should keep the guide when Claude rebuilds its prompt');
    const inventory = JSON.parse(await fs.readFile(process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE, 'utf8'));
    const planning = inventory.filter(session => session.sessionId === site.planningSession);
    assert.deepEqual(planning.map(session => session.brief), [brief]);
    await control(global, site, `Collapse ${site.name}`).click();
    await lane(global, site.name).locator('.collapsed-counts').getByText('Review 1', { exact: true }).waitFor();
    await control(global, site, `Expand ${site.name}`).click();

    await page.bringToFront();
    const command = vscode.commands.executeCommand('agentDashboard.checkPlan');
    await page.locator('.quick-input-widget').getByText(site.name, { exact: true }).click();
    await command;
    const globalPreview = global.getByRole('dialog', { name: 'Plan Preview' });
    await globalPreview.getByText('TEST-01 Sample task', { exact: true }).waitFor();
    const projectPreview = await checkPlan(projectBoard, site.name);
    const stale = await projectPreview.getByRole('button', { name: 'Publish and Start Working', exact: true }).elementHandle();
    const problem = draft.replace('Draft text.', '- Depends on: TEST-99\n\nDraft text.');
    await fs.writeFile(sitePlan, problem);
    await stale.evaluate(button => button.click());
    await stale.dispose();
    await projectBoard.locator('#notice.error').filter({ hasText: 'Review the current draft before publishing' }).waitFor();
    for (const preview of [globalPreview, projectPreview]) {
      await preview.getByText(/Prerequisite TEST-99 is missing/).waitFor();
      for (const name of ['Publish Plan', 'Publish and Start Working']) {
        assert.ok(await preview.getByRole('button', { name, exact: true }).isDisabled());
      }
      await preview.getByRole('button', { name: 'Repair with Planning Chat' }).waitFor();
    }
    assert.equal((await runner.call('board')).tasks[`${site.id}:TEST-01`], undefined);
    const reviewed = draft.replace('Sample task', 'Reviewed task');
    await fs.writeFile(sitePlan, reviewed);
    const firstRevision = await expectedRevision(site);
    for (const preview of [globalPreview, projectPreview]) await preview.getByText('TEST-01 Reviewed task', { exact: true }).waitFor();
    await capture(projectPage, 'new-plan-preview.png');
    const publish = projectPreview.getByRole('button', { name: 'Publish Plan', exact: true });
    assert.match(await publish.getAttribute('title'), /keep the project’s current Run or Pause state/);
    await fs.rename(sitePlan, `${sitePlan}.saved`);
    try {
      await publish.click();
      await projectBoard.locator('#notice.error').filter({ hasText: /PLAN\.md.*no such file/i }).waitFor();
      await projectPreview.getByText('TEST-01 Reviewed task', { exact: true }).waitFor();
      assert.ok(await publish.isEnabled(), 'a failed publication allows a retry in the same preview');
    } finally {
      await fs.rename(`${sitePlan}.saved`, sitePlan);
    }
    await publish.click();
    await projectPreview.waitFor({ state: 'hidden' });
    await globalPreview.getByText('This saved revision is published.', { exact: true }).waitFor();
    await verifyPublication(site, firstRevision, true);
    await close(globalPreview);
    for (const frame of [global, projectBoard]) {
      await card(frame, site).waitFor({ state: 'detached' });
      await control(frame, site, 'Run').waitFor();
      await lane(frame, site.name).locator('.column.todo').getByRole('button', { name: 'Reviewed task', exact: true }).waitFor();
    }
    await capture(projectPage, 'published-plan-held.png');
    await requireHeld(site, 'TEST-01');
    await control(projectBoard, site, 'Run').click();
    await column(global, site).getByRole('button', { name: 'Reviewed task', exact: true }).waitFor();

    const tool = await verifyAdoptionImport(runner, browser, page, second);
    const { frame: toolBoard } = await openProject(tool);
    const adoptedRevision = await expectedRevision(tool);
    await verifyCard(global, tool, 1);
    await verifyCard(toolBoard, tool, 1);
    await publishPlan(global, tool.name);
    await card(toolBoard, tool).waitFor({ state: 'detached' });
    await verifyPublication(tool, adoptedRevision, true);
    await requireHeld(tool, 'TOOL-25');
    await control(global, tool, 'Run').click();
    await column(toolBoard, tool).getByRole('button', { name: 'Export a CSV report', exact: true }).waitFor();

    await control(global, site, 'Pause').click();
    await control(global, site, 'Run').waitFor();
    const next = draft.slice(draft.indexOf('### TEST-01')).replace('TEST-01 Sample task', 'TEST-02 Start directly');
    await fs.writeFile(sitePlan, reviewed + '\n' + next);
    const immediateRevision = await expectedRevision(site);
    await verifyCard(global, site, 2);
    await verifyCard(projectBoard, site, 2);
    const immediate = await checkPlan(global, site.name);
    const publishAndStart = immediate.getByRole('button', { name: 'Publish and Start Working', exact: true });
    assert.match(await publishAndStart.getAttribute('title'), /set the project to Run/);
    await publishAndStart.click();
    await immediate.waitFor({ state: 'hidden' });
    await verifyPublication(site, immediateRevision, false);
    for (const frame of [global, projectBoard]) {
      await card(frame, site).waitFor({ state: 'detached' });
      await control(frame, site, 'Pause').waitFor();
      await column(frame, site).getByRole('button', { name: 'Start directly', exact: true }).waitFor();
    }
    console.log('Both publish actions closed the submitting preview and updated both boards. Stale and failed publications kept the preview open.');

    const last = next.replace('TEST-02 Start directly', 'TEST-03 Delayed publication');
    await fs.writeFile(sitePlan, `${reviewed}\n${next}\n${last}`);
    const delayedRevision = await expectedRevision(site);
    const submitting = await checkPlan(global, site.name);
    await submitting.getByText('TEST-03 Delayed publication', { exact: true }).waitFor();
    const { panel: { webview } } = await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const postMessage = webview.postMessage;
    let delayed;
    // Deliver the real success reply after the owner opens another drawer.
    webview.postMessage = async message => {
      if (message.type !== 'publication' || message.error) return postMessage.call(webview, message);
      delayed = message;
      return true;
    };
    try {
      await submitting.getByRole('button', { name: 'Publish Plan', exact: true }).click();
      await until(() => delayed, 'the extension did not send the publication reply');
      await verifyPublication(site, delayedRevision, false);
      assert.ok(await submitting.isVisible(), 'the preview waits for the publication reply');
      await close(submitting);
      const check = vscode.commands.executeCommand('agentDashboard.checkPlan');
      await page.locator('.quick-input-widget').getByText(site.name, { exact: true }).click();
      await check;
      await submitting.getByText('This saved revision is published.', { exact: true }).waitFor();
      const deliver = () => global.evaluate(message => window.dispatchEvent(new MessageEvent('message', { data: message })), delayed);
      await deliver();
      assert.ok(await submitting.isVisible(), 'a delayed success leaves the reopened preview visible');
      await close(submitting);
      await control(global, site, 'Pause').waitFor();
      await column(global, site).getByRole('button', { name: 'Delayed publication', exact: true }).waitFor();
      const outside = lane(global, 'Unassigned').locator('article.card').filter({ hasText: 'Outside test session' });
      await outside.getByRole('button', { name: 'Details', exact: true }).click();
      const details = global.getByRole('dialog', { name: 'Outside test session', exact: true });
      await details.waitFor();
      await deliver();
      assert.ok(await details.isVisible(), 'a delayed success leaves task details visible');
      await close(details);
      console.log('A delayed publication reply left a reopened preview and task details visible');
    } finally {
      webview.postMessage = postMessage;
    }

    await fs.writeFile(path.join(second, 'PLAN.md'), '# Tool plan\n\n## Tasks\n');
    const importPreview = await checkPlan(global, tool.name);
    const failResume = planningReceiptFile('fail-resume');
    await fs.writeFile(failResume, '');
    try {
      await assert.rejects(draftInSelectedChat(browser, page, tool, importPreview, 'Import with Planning Chat'), error => {
        assert.match(error.message, /Planning Chat launch failed/);
        assert.ok(error.message.includes(tool.path));
        assert.match(error.message, /exit code:? 23/);
        return true;
      });
      console.log('The adopted project window reported the Planning Chat terminal exit code');
    } finally {
      await fs.rm(failResume, { force: true });
    }
  } finally {
    await browser.close();
  }
}

async function verifyWorkbench(runner, first, second, currentVersion) {
  const firstPlan = path.join(first, 'PLAN.md');
  const invalidDraft = draft.replace('Draft text.', '- Depends on: TEST-99\n\nDraft text.');
  const projectInstructions = 'Keep the instructions for this project.\n';
  await fs.writeFile(firstPlan, invalidDraft);
  for (const filename of ['AGENTS.md', 'CLAUDE.md']) await fs.writeFile(path.join(first, filename), projectInstructions);
  const browser = await connectWorkbench();
  try {
    let site, tool;
    if (currentVersion) {
      const { page } = await findBoard(browser);
      await verifyBoardLaunchers(page, await vscode.workspace.openTextDocument(firstPlan));
      const { frame } = await findBoard(browser);
      const { site: enrolled, guide } = await verifyNewProjectPlanning(runner, browser, page, frame, first);
      assert.equal(await fs.readFile(firstPlan, 'utf8'), invalidDraft);
      for (const filename of ['AGENTS.md', 'CLAUDE.md']) {
        assert.equal(await fs.readFile(path.join(first, filename), 'utf8'), projectInstructions);
      }
      tool = await verifyAdoptionImport(runner, browser, page, second);
      await runner.call('projectSettings', { projectId: tool.id, agent: 'codex', branch: 'main' });
      await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
      const existing = 'Existing planning chat';
      const adopted = await adoptFolder(browser, page, first, existing, true);
      await adopted.getByRole('button', { name: 'Close details' }).click();
      const { projects, sessions } = await runner.call('board');
      site = projects[enrolled.id];
      assert.equal(sessions[`claude:${site.planningSession}`].title, existing);
      const project = lane((await findBoard(browser, page, '')).frame, site.name);
      await project.getByText('More', { exact: true }).click();
      await project.getByRole('button', { name: 'Planning Instructions', exact: true }).click();
      assert.equal(await visiblePlanningGuide(), guide);
    } else {
      site = await runner.call('register', { path: first, agent: 'claude' });
      tool = await runner.call('register', { path: second, agent: 'codex' });
    }
    await fs.writeFile(path.join(second, 'PLAN.md'), draft.replaceAll('TEST-01', 'TOOL-01'));
    await vscode.commands.executeCommand('agentDashboard.openBoard');
    const global = await findBoard(browser, undefined, '');
    let { page, frame } = global;
    if (currentVersion) await verifyDispatchWaiting(frame, await runner.call('board'), tool.id);
    let preview = await checkPlan(frame, site.name);
    await preview.getByText(/TEST-01 · Prerequisite TEST-99 is missing from this plan\./).waitFor();
    assert.ok(await preview.getByRole('button', { name: 'Publish Plan' }).isDisabled());
    if (currentVersion) {
      preview = await draftInSelectedChat(browser, page, site, preview, 'Repair with Planning Chat', path.join(site.path, 'docs'));
      assert.equal(await fs.readFile(firstPlan, 'utf8'), draft, 'repair preserves the existing task ID and prose');
      await preview.getByRole('button', { name: 'Refresh Preview' }).click();
      await until(() => preview.getByRole('button', { name: 'Publish Plan' }).isEnabled(), 'the repaired draft did not validate');
      await preview.getByText('TEST-01 Sample task', { exact: true }).waitFor();
      ({ page, frame } = await findBoard(browser));
    }
    await preview.getByRole('button', { name: 'Close details' }).click();

    await fs.writeFile(firstPlan, draft);
    preview = await checkPlan(frame, site.name);
    await preview.getByText('TEST-01 Sample task', { exact: true }).waitFor();
    assert.equal(await preview.getByText('TOOL-01 Sample task', { exact: true }).count(), 0);
    assert.equal((await runner.call('board')).projects[site.id].revision || '', '');
    assert.ok(!(await runner.call('board')).tasks[`${site.id}:TEST-01`]);
    const stalePublish = await preview.getByRole('button', { name: 'Publish Plan', exact: true }).elementHandle();
    await fs.writeFile(firstPlan, draft.replace('Draft text.', 'Saved after opening the preview.'));
    await stalePublish.evaluate(button => button.click());
    await stalePublish.dispose();
    await frame.locator('#notice').filter({ hasText: 'the saved plan changed since preview' }).waitFor();
    assert.ok(!(await runner.call('board')).tasks[`${site.id}:TEST-01`]);
    await preview.getByRole('button', { name: 'Close details' }).click();

    await publishPlan(frame, site.name, !currentVersion);
    await publishPlan(frame, tool.name, !currentVersion);
    if (currentVersion) await verifyTaskIntake(frame, site.name, firstPlan);
    for (const project of [site, tool]) {
      if (project.paused) await runner.call('projectRunState', { projectId: project.id, paused: false });
    }
    await runner.call('settings', { settings: { maxConcurrent: 7, ...(!currentVersion && { dispatchEnabled: true }) } });
    const key = `${site.id}:TEST-01`;
    const reviewCard = lane(frame, site.name).locator('.column.review article.card');
    await reviewCard.getByRole('button', { name: 'Review', exact: true }).click({ timeout: 20000 });
    if (currentVersion) ({ page, frame } = await findProjectBoard(browser, site));
    let review = frame.getByRole('dialog', { name: 'Sample task' });
    await review.getByText('fixture repository check passed.', { exact: false }).first().waitFor();
    await capture(page, 'review.png');

    const state = await runner.call('board');
    const run = state.runs[state.tasks[key].runId];
    if (currentVersion) {
      assert.match(run.sessionId, /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/);
      assert.equal(run.sessionId.slice(0, 8), state.sessions[`claude:${run.sessionId}`].token);
      assert.notEqual(run.sessionId, run.token, 'the managed run keeps the session that Claude assigned');
    }
    await review.getByRole('button', { name: 'View Changes' }).click();
    const picker = page.locator('.quick-input-widget');
    await picker.getByText('verified.txt', { exact: true }).click();
    if (currentVersion) {
      await page.locator('.monaco-diff-editor .modified .view-lines').getByText('completed by the Claude fixture', { exact: true }).waitFor();
      await page.getByRole('tab', { name: new RegExp(`^${site.name} Board\\b`) }).click();
      ({ page, frame } = await findProjectBoard(browser, site));
    } else {
      const checkoutFile = path.join(run.worktree, 'verified.txt');
      await until(() => vscode.window.tabGroups.activeTabGroup.activeTab?.input?.modified?.fsPath === checkoutFile);
      const diff = vscode.window.tabGroups.activeTabGroup.activeTab.input;
      assert.equal(diff.original.scheme, 'agent-dashboard-base');
      assert.equal((await vscode.workspace.openTextDocument(diff.original)).getText(), '');
      assert.equal((await vscode.workspace.openTextDocument(diff.modified)).getText(), 'completed by the Claude fixture\n');
      await vscode.commands.executeCommand('agentDashboard.openBoard');
      await until(() => vscode.window.tabGroups.activeTabGroup.activeTab?.label === 'Global Board');
      ({ page, frame } = await findBoard(browser, global.page, ''));
    }

    let commit = execFileSync('git', ['rev-parse', 'HEAD'], { cwd: run.worktree, encoding: 'utf8' }).trim();
    if (!currentVersion) execFileSync('git', ['merge', '--ff-only', run.branch], { cwd: first });
    review = frame.getByRole('dialog', { name: 'Sample task' });
    if (!(await review.isVisible())) {
      await lane(frame, site.name).locator('.column.review article.card').getByRole('button', { name: 'Review', exact: true }).click();
    }
    await review.getByRole('heading', { name: 'Test evidence' }).waitFor();
    const handoff = 'Kept the plain-text fixture.\nVerified verified.txt in the diff and confirmed the repository check passed.\nNo open caveats.';
    if (currentVersion) {
      const editor = review.getByRole('textbox', { name: 'Handoff', exact: true });
      await until(async () => (await editor.inputValue()) === 'Added verified.txt. The repository check passed.', 'the handoff draft was missing');
      await editor.fill(handoff);
      commit = await verifyApprovalRepair(frame, runner, first, review, run, commit, handoff);
      await review.getByRole('textbox', { name: 'Handoff', exact: true }).fill(handoff);
    }
    await review.getByRole('button', { name: currentVersion ? 'Approve' : 'Accept & Mark Done', exact: true }).click();
    if (!currentVersion) {
      await page.locator('.quick-input-widget').getByText('Record an integration commit', { exact: true }).click();
      const input = page.locator('.quick-input-widget input:visible');
      await input.fill(commit);
      await input.press('Enter');
    }
    await until(async () => {
      const error = frame.locator('#notice.error');
      if (await error.count()) throw new Error(await error.textContent());
      return (await runner.call('board')).tasks[key]?.status === 'done';
    }, 'the task did not move to Done after approval');
    assert.equal(execFileSync('git', ['rev-parse', 'HEAD'], { cwd: first, encoding: 'utf8' }).trim(), commit);
    assert.equal(await page.locator('.quick-input-widget:visible').count(), 0);
    if (currentVersion) await review.waitFor({ state: 'hidden' });
    else await review.getByRole('button', { name: 'Close details' }).click();
    ({ page, frame } = await findBoard(browser, global.page, ''));
    const siteLane = lane(frame, site.name);
    await siteLane.locator('.column.done').getByRole('button', { name: 'Sample task' }).waitFor();
    await siteLane.getByRole('button', { name: `Collapse ${site.name}` }).click();
    await siteLane.locator('.collapsed-counts').getByText('Done 1', { exact: true }).waitFor();
    await siteLane.getByRole('button', { name: `Expand ${site.name}` }).click();
    await siteLane.locator('.column.done').getByRole('button', { name: 'Sample task' }).waitFor();
    if (currentVersion) {
      for (const project of [site, tool]) await runner.call('projectRunState', { projectId: project.id, paused: true });
      await runner.call('stop');
      await frame.getByRole('button', { name: 'Start Runner', exact: true }).click();
      await siteLane.locator('.column.done').getByRole('button', { name: 'Details', exact: true }).click();
      const completed = (await findProjectBoard(browser, site)).frame.getByRole('dialog', { name: 'Sample task' });
      await completed.getByRole('heading', { name: 'Accepted handoff' }).waitFor();
      assert.ok((await completed.locator('p.preserve').allTextContents()).includes(handoff));
      await completed.getByText(`Integrated at ${commit}`, { exact: true }).waitFor();
      await completed.getByText(`Source run ${run.id}`, { exact: false }).waitFor();
      await completed.getByRole('button', { name: 'Close details' }).click();
    } else {
      await runner.call('settings', { settings: { maxConcurrent: 7, dispatchEnabled: false } });
    }

    const outside = lane(frame, 'Unassigned').locator('article.card').filter({ hasText: 'Outside test session' });
    await outside.getByRole('button', { name: 'Details', exact: true }).click();
    const history = frame.getByRole('dialog', { name: 'Outside test session' });
    await history.getByRole('heading', { name: 'Session activity' }).waitFor();
    await history.getByText('fixture repository check passed.', { exact: false }).first().waitFor();
    await history.getByRole('button', { name: 'Close details' }).click();
    if (currentVersion) {
      const current = await runner.call('board');
      const task = current.tasks['external:claude:outside-fixture'];
      await frame.evaluate(task => new Promise(resolve => {
        const receive = event => {
          if (event.data?.testRefresh) {
            window.removeEventListener('message', receive);
            resolve();
          }
        };
        window.addEventListener('message', receive);
        window.postMessage({ type: 'details', key: task.key, task, details: {}, testRefresh: true }, '*');
      }), task);
      assert.equal(await history.isVisible(), false, 'a late details refresh leaves the dismissed drawer closed');
    }
    await capture(page, 'global-done.png');
    if (!currentVersion) await verifyPlanningButton(frame, runner, site, first, 'started');
    await outside.getByRole('button', { name: 'Outside test session', exact: true }).click();
    const receipt = process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE + '.attached';
    await acceptClaudeFallback(page, receipt);
    await until(() => fs.access(receipt).then(() => true, () => false), 'the imported card did not launch Claude attach');
    const attached = JSON.parse(await fs.readFile(receipt, 'utf8'));
    assert.equal(attached.id, 'outside');
    assert.equal(attached.cwd, await fs.realpath(path.join(path.dirname(receipt), 'unassigned')));
    if (currentVersion) {
      await verifyImportedApproval(frame, runner, browser, tool);
      await verifyForeignPlanningRoute(runner, browser, tool, page);
    }
    console.log('Workbench actions passed through the VS Code webview');
  } finally {
    await browser.close();
  }
}

async function verifyApprovalRepair(frame, runner, repo, review, run, source, handoff) {
  const git = (cwd, ...args) => execFileSync('git', args, { cwd, encoding: 'utf8', stdio: 'pipe' }).trim();
  await fs.writeFile(path.join(repo, 'verified.txt'), 'parallel integration change\n');
  git(repo, 'add', 'verified.txt');
  git(repo, 'commit', '-m', 'Conflict with fixture task');
  const target = git(repo, 'rev-parse', 'HEAD');
  const savedPlan = await fs.readFile(path.join(repo, 'PLAN.md'), 'utf8');
  await review.getByRole('button', { name: 'Approve', exact: true }).click();
  const recovery = review.getByText('Git approval repair', { exact: true }).locator('..');
  await recovery.getByText('merge conflict in verified.txt', { exact: false }).waitFor();
  await recovery.getByText(`Task branch ${run.branch} at ${source}`, { exact: false }).waitFor();
  await recovery.getByText(`Integration target main at ${target}`, { exact: false }).waitFor();
  await recovery.getByText(handoff, { exact: true }).waitFor();
  const fixtureState = process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE;
  const clipboard = await vscode.env.clipboard.readText();
  try {
    await clearPlanningReceipt('resumed');
    await review.getByRole('button', { name: 'Open Original Session with Repair' }).click();
    await verifyClaudeJobResume(review.page(), run);
    const prompt = await vscode.env.clipboard.readText();
    for (const text of ['CONFLICT (add/add)', 'verified.txt', run.branch, source, target]) assert.ok(prompt.includes(text), text);
  } finally {
    await vscode.env.clipboard.writeText(clipboard);
    await clearPlanningReceipt('resumed');
  }
  assert.equal(git(repo, 'rev-parse', 'HEAD'), target);
  assert.equal(await fs.readFile(path.join(repo, 'PLAN.md'), 'utf8'), savedPlan);

  async function fixtureStatus(state) {
    const inventory = JSON.parse(await fs.readFile(fixtureState, 'utf8'));
    const session = inventory.find(entry => entry.sessionId === run.sessionId);
    assert.ok(session);
    Object.assign(session, { state, updatedAt: Date.now() });
    const temporary = `${fixtureState}.repair`;
    await fs.writeFile(temporary, JSON.stringify(inventory));
    await fs.rename(temporary, fixtureState);
  }
  const taskKey = run.taskKey;
  await fixtureStatus('working');
  await until(async () => (await runner.call('board')).tasks[taskKey].status === 'in_progress',
    'the original fixture card did not return to In Progress');
  await frame.locator('.column.in_progress').getByText('Sample task', { exact: true }).waitFor();
  await review.getByText('TEST-01 · In Progress', { exact: true }).waitFor();
  assert.throws(() => git(run.worktree, 'merge', '--no-edit', target));
  await fs.writeFile(path.join(run.worktree, 'verified.txt'), 'resolved and verified by the fixture\n');
  git(run.worktree, 'add', 'verified.txt');
  git(run.worktree, 'diff', '--cached', '--check');
  git(run.worktree, 'commit', '-m', 'Repair fixture merge');
  await fixtureStatus('done');
  await review.getByRole('button', { name: 'Approve', exact: true }).waitFor();
  const state = await runner.call('board');
  assert.equal(state.tasks[taskKey].runId, run.id);
  assert.equal(state.runs[run.id].sessionId, run.sessionId);
  assert.equal(state.runs[run.id].approvalRepairs.length, 1);
  return git(run.worktree, 'rev-parse', 'HEAD');
}

async function verifyImportedApproval(frame, runner, browser, project) {
  const stateFile = process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE;
  const cwd = project.path;
  const key = `external:claude:${importedFixtureId}`;
  const title = 'Imported review fixture';
  const git = (...args) => execFileSync('git', args, { cwd, encoding: 'utf8' }).trim();
  const head = git('rev-parse', 'HEAD');
  await fs.writeFile(path.join(cwd, 'staged.txt'), 'staged draft\n');
  git('add', 'staged.txt');
  await fs.writeFile(path.join(cwd, 'staged.txt'), 'draft after staging\n');
  await fs.writeFile(path.join(cwd, 'draft.txt'), 'untracked draft\n');
  const status = git('status', '--porcelain');
  const staged = git('diff', '--cached');
  const transcriptDir = path.join(process.env.CLAUDE_CONFIG_DIR, 'projects', cwd.replace(/[^A-Za-z0-9]/g, '-'));
  await fs.mkdir(transcriptDir, { recursive: true });
  const transcript = path.join(transcriptDir, importedFixtureId + '.jsonl');
  const inventory = JSON.parse(await fs.readFile(stateFile, 'utf8'));
  const session = { id: importedFixtureId.slice(0, 8), sessionId: importedFixtureId, name: title, cwd, kind: 'background', startedAt: Date.now() };
  const observe = async (state, expected) => {
    await fs.writeFile(stateFile, JSON.stringify([...inventory, { ...session, state, updatedAt: Date.now() }]));
    await until(async () => (await runner.call('board')).tasks[key]?.status === expected, `imported card did not reach ${expected}`);
  };
  const respond = text => fs.writeFile(transcript, [
    { type: 'user', sessionId: importedFixtureId, message: { content: 'Check the original task result.' } },
    { type: 'assistant', sessionId: importedFixtureId, message: { content: text } }
  ].map(entry => JSON.stringify(entry)).join('\n') + '\n');
  const drawerBoard = async board => board === frame ? (await findProjectBoard(browser, project)).frame : board;
  const openReview = async board => {
    const card = lane(board, project.name).locator('.column.review article.card').filter({ hasText: title });
    await card.getByRole('button', { name: 'Review', exact: true }).click();
    return (await drawerBoard(board)).getByRole('dialog', { name: title });
  };
  const openAccepted = async (board, handoff, commit) => {
    const card = lane(board, project.name).locator('.column.done article.card').filter({ hasText: title });
    await card.getByRole('button', { name: 'Details', exact: true }).click();
    const completed = (await drawerBoard(board)).getByRole('dialog', { name: title });
    await completed.getByRole('heading', { name: 'Accepted handoff' }).waitFor();
    await completed.getByText(handoff, { exact: true }).first().waitFor();
    if (commit) await completed.getByText(`Integrated at ${commit}`, { exact: true }).waitFor();
    return completed;
  };

  await observe('working', 'in_progress');
  await respond('Result: pending\nI need to identify the owner of the staged edits.');
  await observe('done', 'review');
  const originalRun = (await runner.call('board')).tasks[key].runId;
  let review = await openReview(frame);
  await review.getByText('The original session reported that the result still needs work.').waitFor();
  assert.equal(await review.getByRole('button', { name: 'Approve', exact: true }).count(), 0);
  const clipboard = await vscode.env.clipboard.readText();
  try {
    await review.getByRole('button', { name: 'Ask Original Session', exact: true }).click();
    const resumed = await planningReceipt('resumed', await projectWindow(browser, cwd));
    assert.equal(resumed.sessionId, importedFixtureId);
    assert.equal(resumed.cwd, cwd);
    assert.match(await vscode.env.clipboard.readText(), /Keep the shared checkout/);
  } finally {
    await vscode.env.clipboard.writeText(clipboard);
    await fs.rm(planningReceiptFile('resumed'), { force: true });
  }
  assert.equal((await runner.call('board')).tasks[key].status, 'review');

  const evidence = 'Both boards kept the same session after the runner restarted.';
  await respond(`Verification completed.\n\n## Handoff\n${evidence}`);
  await review.getByRole('button', { name: 'Approve Verification', exact: true }).click();
  await review.waitFor({ state: 'hidden' });
  await (await openAccepted(frame, evidence)).getByRole('button', { name: 'Close details' }).click();
  const verified = await runner.call('board');
  assert.equal(verified.tasks[key].runId, originalRun);
  assert.equal(verified.runs[originalRun].sessionId, importedFixtureId);
  assert.equal(verified.runs[originalRun].deliverable, evidence);
  assert.equal(git('rev-parse', 'HEAD'), head);
  assert.equal(git('status', '--porcelain'), status);
  assert.equal(git('diff', '--cached'), staged);
  assert.equal(await fs.readFile(path.join(cwd, 'staged.txt'), 'utf8'), 'draft after staging\n');

  const openVerificationReview = async board => {
    await observe('working', 'in_progress');
    await respond(`Verification completed.\n\n## Handoff\n${evidence}`);
    await observe('done', 'review');
    return openReview(board);
  };

  review = await openVerificationReview(frame);
  const { frame: destination } = await findProjectBoard(browser, project);
  await destination.evaluate(() => {
    const captureApproval = event => {
      if (event.data?.type !== 'approved') return;
      window.approvalReply = event.data;
      window.removeEventListener('message', captureApproval);
    };
    window.addEventListener('message', captureApproval);
  });
  await review.getByRole('button', { name: 'Approve Verification', exact: true }).click();
  await review.waitFor({ state: 'hidden' });
  const delayedApproval = await destination.evaluate(() => window.approvalReply);
  assert.ok(delayedApproval, 'the project window received the approval reply');
  const reopened = await openAccepted(frame, evidence);
  // Replay the real approval reply after reopening the same card from Done.
  await reopened.evaluate((_, message) => window.dispatchEvent(new MessageEvent('message', { data: message })), delayedApproval);
  assert.ok(await reopened.isVisible(), 'a delayed approval leaves the reopened drawer visible');
  await reopened.getByRole('button', { name: 'Close details' }).click();

  await lane(frame, project.name).getByRole('button', { name: project.name, exact: true }).click();
  const { page: projectPage, frame: projectBoard } = await findProjectBoard(browser, project);
  await projectBoard.getByRole('button', { name: 'View All Projects', exact: true }).waitFor();

  review = await openVerificationReview(projectBoard);
  await review.getByRole('button', { name: 'Approve Verification', exact: true }).click();
  await review.waitFor({ state: 'hidden' });
  await (await openAccepted(projectBoard, evidence)).getByRole('button', { name: 'Close details' }).click();

  const isolated = path.join(path.dirname(cwd), 'imported-result');
  git('worktree', 'add', '-b', 'fixture/imported-result', isolated, head);
  await fs.writeFile(path.join(isolated, 'result.txt'), 'reviewed result\n');
  execFileSync('git', ['add', 'result.txt'], { cwd: isolated });
  execFileSync('git', ['-c', 'commit.gpgsign=false', 'commit', '-m', 'Reviewed Git result'], { cwd: isolated });
  const commit = git('rev-parse', 'fixture/imported-result');
  const handoff = 'Reviewed result.txt and verified the fixture checks.';
  await observe('working', 'in_progress');
  await respond(`Commit: ${commit}\nTests: fixture checks passed.\n\n## Handoff\n${handoff}`);
  await observe('done', 'review');
  review = await openReview(projectBoard);
  await review.getByText(`Commit ${commit}`, { exact: false }).first().waitFor();
  await review.getByRole('button', { name: 'View Reviewed Commit', exact: true }).click();
  await projectPage.locator('.view-lines').getByText('+reviewed result', { exact: true }).waitFor();

  const obstruction = path.join(cwd, 'result.txt');
  await fs.writeFile(obstruction, 'untracked work in the integration checkout\n');
  try {
    await review.getByRole('button', { name: 'Approve', exact: true }).click();
    await projectBoard.locator('#notice.error').filter({ hasText: 'would be overwritten by merge' }).waitFor();
    assert.equal(await review.getByRole('textbox', { name: 'Handoff', exact: true }).inputValue(), handoff);
    assert.equal((await runner.call('board')).tasks[key].status, 'review');
  } finally {
    await fs.rm(obstruction);
  }
  await review.getByRole('button', { name: 'Approve', exact: true }).click();
  await review.waitFor({ state: 'hidden' });
  await (await openAccepted(projectBoard, handoff, commit)).getByRole('button', { name: 'Close details' }).click();
  const accepted = await runner.call('board');
  assert.equal(accepted.tasks[key].integration, commit);
  assert.equal(accepted.runs[originalRun].deliverable, evidence);
  assert.equal(git('rev-parse', 'HEAD'), commit);
  assert.equal(git('status', '--porcelain'), status);
  assert.equal(git('diff', '--cached'), staged);
}

async function verifyDispatchWaiting(frame, board, projectId) {
  const reason = "You're signed in with ChatGPT. New runs may use shared workspace credits. Set a positive Runner token limit in Settings to start them.";
  const empty = { ...board, tasks: {}, blocked: {}, providers: { codex: { ready: false, reason } } };
  const readyKey = `${projectId}:TEST-01`;
  const blockedKey = `${projectId}:TEST-02`;
  const queued = { ...empty,
    tasks: {
      [readyKey]: { key: readyKey, projectId, status: 'todo', spec: { id: 'TEST-01', title: 'Ready task' } },
      [blockedKey]: { key: blockedKey, projectId, status: 'todo', spec: { id: 'TEST-02', title: 'Blocked task', dependencies: ['TEST-01'] } }
    },
    blocked: { [readyKey]: 'Project paused', [blockedKey]: 'Waiting for TEST-01' }
  };
  const budgetReached = { ...empty, settings: { ...empty.settings, tokenLimit: 100 }, budgetTokensUsed: 100 };
  const displays = await frame.evaluate(({ board, fixtures }) => {
    const render = state => window.dispatchEvent(new MessageEvent('message', { data: { type: 'board', state } }));
    try {
      return fixtures.map(state => {
        render(state);
        const hold = document.querySelector('.providers p');
        return {
          budgetHold: document.querySelector('.budget-hold')?.innerText,
          hold: hold?.checkVisibility() ? hold.innerText : '',
          cardNotes: Array.from(document.querySelectorAll('.todo .card-note'), note => note.innerText)
        };
      });
    } finally {
      render(board);
    }
  }, { board, fixtures: [empty, queued, budgetReached] });
  for (const display of displays) {
    assert.ok(display.hold.includes(reason), 'the Codex usage hold is visible without opening a disclosure');
  }
  assert.deepEqual(displays[0].cardNotes, []);
  assert.deepEqual(displays[1].cardNotes, ['Project paused', 'Waiting for TEST-01']);
  assert.equal(displays[0].budgetHold, undefined);
  assert.match(displays[2].budgetHold, /Token limit reached/);
}

function titledQuickPick(page, title) {
  return page.locator('.quick-input-widget').filter({
    has: page.locator('.quick-input-title').getByText(title, { exact: true })
  });
}

async function acceptQuickPick(picker, label) {
  // Quick Input reuses its DOM between prompts. Confirm the focused choice before pressing Enter.
  const field = picker.locator('input:visible');
  await picker.getByText(label, { exact: true }).waitFor();
  await field.fill(label);
  await picker.locator('.monaco-list-row.focused').getByText(label, { exact: true }).waitFor();
  await field.press('Enter');
}

async function verifyNewProjectPlanning(runner, browser, page, frame, folder) {
  await page.bringToFront();
  await frame.getByRole('button', { name: 'New Project Plan' }).click();
  const picker = page.locator('.quick-input-widget');
  await picker.getByText('Use an existing folder', { exact: true }).click();
  const input = picker.locator('input:visible');
  await input.fill(folder + path.sep);
  await input.press('Enter');
  await picker.getByText('Claude Code', { exact: true }).click();
  await acceptQuickPick(titledQuickPick(page, 'Project folder in the master workspace'), 'Show on Board');
  const planningPicker = titledQuickPick(page, `Choose a planning chat for ${path.basename(folder)}`);
  await planningPicker.getByText('Existing planning chat', { exact: true }).waitFor();
  assert.equal(await planningPicker.getByText('Tool planning chat', { exact: true }).count(), 0);
  await acceptQuickPick(planningPicker, 'Start a new planning chat');

  const projectPage = await projectWindow(browser, folder, page, planningStartupTimeout);
  // The extension opens the plan and instructions before it launches the terminal.
  const planning = await planningReceipt('started', projectPage);
  await projectPage.getByRole('tab', { name: /^PLAN\.md\b/ }).waitFor();
  await projectPage.getByRole('tab', { name: /^Planning Instructions\.md\b/ }).waitFor();
  const site = await runner.call('resolveProject', { path: folder });
  assert.equal(planning.sessionId, site.planningSession);
  assert.equal(planning.cwd, await fs.realpath(folder));
  const guide = planning.instructions;
  assert.ok(guide.includes(JSON.stringify(site.path)));
  assert.ok(guide.includes(JSON.stringify(path.join(site.path, 'PLAN.md'))));
  for (const text of ['What would you like this project to accomplish?', '## Tasks', 'Depends on: TASK-01',
    '#### Acceptance criteria', 'Review Plan', 'Publish Plan', 'Publish and Start Working']) {
    assert.ok(guide.includes(text), `the planning guide includes ${text}`);
  }
  await page.bringToFront();
  const prebrief = await verifyPlanningButton(frame, runner, site, folder, 'resumed', projectPage);
  assert.equal(prebrief.instructions, guide, 'the local-only transcript should resume with the planning guide');
  assert.equal(await projectWindow(browser, site.path), projectPage);
  const inventory = JSON.parse(await fs.readFile(process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE, 'utf8'));
  assert.equal(inventory.filter(session => session.cwd === site.path && session.name === 'Test planning chat').length, 1);
  return { site, guide, projectPage };
}

async function verifyAdoptionImport(runner, browser, page, folder) {
  const filename = path.join(folder, 'PLAN.md');
  const docs = path.join(folder, 'docs');
  const roadmap = '### TOOL-25 Export a CSV report\nExport balances for offline review.\n### TOOL-26 Schedule the export\n';
  await fs.mkdir(docs);
  await fs.writeFile(path.join(docs, 'ROADMAP.md'), roadmap);
  await assert.rejects(fs.access(filename), { code: 'ENOENT' });

  let preview = await adoptFolder(browser, page, folder, 'Tool planning chat');
  const project = await runner.call('resolveProject', { path: folder });
  assert.equal(project.planningSession, '6d7a1ef8-f05a-481a-aa30-7f81180bf57a');
  await clearPlanningReceipt('resumed');
  await preview.getByRole('button', { name: 'Planning Chat', exact: true }).click();
  const owner = await projectWindow(browser, folder, page, planningStartupTimeout);
  const opened = await planningReceipt('resumed', owner);
  assert.deepEqual(opened, { sessionId: project.planningSession, cwd: project.path });
  await page.bringToFront();
  const retry = await preview.getByRole('button', { name: 'Import with Planning Chat' }).elementHandle();
  preview = await draftInSelectedChat(browser, page, project, preview, 'Import with Planning Chat');
  const { frame } = await findBoard(browser, page, '');
  await retry.evaluate(button => button.click());
  await retry.dispose();
  await frame.locator('#notice').filter({ hasText: 'The saved plan changed. Review the refreshed preview.' }).waitFor();
  await assert.rejects(fs.access(planningReceiptFile('resumed')), { code: 'ENOENT' });
  await preview.getByText('TOOL-25 Export a CSV report', { exact: true }).waitFor();
  await preview.getByText('Confirm the delivery time zone with operations.', { exact: true }).waitFor();
  const imported = await fs.readFile(filename, 'utf8');
  assert.match(imported, /The CSV includes the agreed account and balance columns\./);
  await preview.getByRole('button', { name: 'Close details' }).click();

  preview = await adoptFolder(browser, page, folder, 'Use the pinned planning chat', true);
  await preview.getByText('TOOL-25 Export a CSV report', { exact: true }).waitFor();
  assert.equal(await preview.getByRole('button', { name: 'Import with Planning Chat' }).count(), 0);
  assert.equal(await fs.readFile(filename, 'utf8'), imported);
  await preview.getByRole('button', { name: 'Close details' }).click();

  const empty = '# Tool plan\n\nKeep the report compatible with our spreadsheet.\n\n## Tasks\n';
  await fs.writeFile(filename, empty);
  preview = await adoptFolder(browser, page, folder, 'Use the pinned planning chat');
  assert.equal(await fs.readFile(filename, 'utf8'), empty);
  preview = await draftInSelectedChat(browser, page, project, preview, 'Import with Planning Chat');
  await preview.getByText('TOOL-25 Export a CSV report', { exact: true }).waitFor();
  assert.ok((await fs.readFile(filename, 'utf8')).startsWith(empty), 'import keeps the existing prose in place');
  assert.equal(await fs.readFile(path.join(docs, 'ROADMAP.md'), 'utf8'), roadmap);
  const state = await runner.call('board', { projectId: project.id });
  assert.equal(state.projects[project.id].planningSession, project.planningSession);
  assert.equal(state.projects[project.id].revision || '', '');
  assert.ok(!state.tasks[`${project.id}:TOOL-25`]);
  await preview.getByRole('button', { name: 'Close details' }).click();
  return project;
}

async function verifyAdoptionLink(browser, adoptionUrl, chat) {
  await promisify(execFile)(path.join(vscode.env.appRoot, 'bin', 'code'), [
    '--user-data-dir', process.env.AGENT_DASHBOARD_TEST_PROFILE, '--open-url', adoptionUrl
  ], { timeout: 20000 });

  // VS Code can send the external URI to the project window that last had native focus.
  let picker;
  await until(async () => {
    for (const page of browser.contexts().flatMap(context => context.pages())) {
      const current = page.locator('.quick-input-widget');
      if (await current.getByText(chat, { exact: true }).isVisible()) {
        picker = current;
        return true;
      }
    }
    return false;
  }, 'the chat adoption link did not offer the matching planning chat');
  await picker.locator('input:visible').press('Escape');
  await picker.waitFor({ state: 'hidden' });
}

async function adoptFolder(browser, page, folder, chat, review = false) {
  await page.bringToFront();
  const { frame } = await findBoard(browser, page, '');
  await frame.getByRole('button', { name: 'Adopt Existing Project', exact: true }).click();
  const picker = page.locator('.quick-input-widget');
  const input = picker.locator('input:visible');
  await input.fill(folder + path.sep);
  await input.press('Enter');
  const planningPicker = titledQuickPick(page, `Confirm a planning chat for ${path.basename(folder)}`);
  await planningPicker.getByText(chat, { exact: true }).waitFor();
  const otherChat = chat === 'Existing planning chat' ? 'Tool planning chat' : 'Existing planning chat';
  assert.equal(await planningPicker.getByText(otherChat, { exact: true }).count(), 0);
  await acceptQuickPick(planningPicker, chat);
  await acceptQuickPick(titledQuickPick(page, 'Project folder in the master workspace'), 'Show on Board');
  if (review) return checkPlan(frame, path.basename(folder));
  const preview = frame.getByRole('dialog', { name: 'Plan Preview' });
  await preview.getByText(path.basename(folder), { exact: true }).waitFor();
  return preview;
}

async function draftInSelectedChat(browser, page, project, preview, action, workingDirectory = project.path) {
  const clipboard = await vscode.env.clipboard.readText();
  await clearPlanningReceipt('resumed');
  try {
    await preview.getByRole('button', { name: action, exact: true }).click();
    const owner = await projectWindow(browser, workingDirectory, undefined, planningStartupTimeout);
    const opened = await planningReceipt('resumed', owner);
    assert.equal(opened.sessionId, project.planningSession);
    assert.equal(opened.cwd, workingDirectory);
    // Simulate submitting the copied request at the native agent prompt.
    const request = await vscode.env.clipboard.readText();
    const fixture = path.join(path.dirname(planningReceiptFile('resumed')), 'claude-fixture');
    execFileSync(fixture, ['--resume', opened.sessionId, '--print'], { cwd: opened.cwd, input: request });
  } finally {
    await vscode.env.clipboard.writeText(clipboard);
    await fs.rm(planningReceiptFile('resumed'), { force: true });
  }
  await page.bringToFront();
  await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
  return (await findBoard(browser, page, '')).frame.getByRole('dialog', { name: 'Plan Preview' });
}

async function verifyForeignPlanningRoute(runner, browser, project, page) {
  await vscode.commands.executeCommand('agentDashboard.openBoard');
  const { frame } = await findBoard(browser, page);
  await page.bringToFront();
  const stateFile = process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE;
  const inventory = JSON.parse(await fs.readFile(stateFile, 'utf8'));
  const other = inventory.find(session => session.sessionId === project.planningSession);
  assert.ok(other);
  other.status = 'busy';
  other.updatedAt = Date.now();
  await fs.writeFile(stateFile, JSON.stringify(inventory));
  await fs.rm(planningReceiptFile('resumed'), { force: true });
  await until(async () => (await runner.call('board')).sessions[`claude:${other.sessionId}`]?.status === 'active',
    'the runner did not observe the original live planning chat');
  await lane(frame, project.name).getByRole('button', { name: 'Planning Chat', exact: true }).click();
  const target = await projectWindow(browser, project.path);
  await target.locator('.notifications-toasts').getByText(/Continue .*original Claude Code terminal/).waitFor();
  assert.equal((await runner.call('board')).projects[project.id].planningSession, other.sessionId);
  await assert.rejects(fs.access(planningReceiptFile('resumed')), { code: 'ENOENT' });
}

async function visiblePlanningGuide() {
  const find = () => vscode.window.visibleTextEditors.find(editor => editor.document.uri.scheme === 'agent-dashboard-planning');
  await until(find, 'the planning instructions did not open beside the chat');
  return find().document.getText();
}

async function verifyPlanningReopen(runner, first) {
  const project = await runner.call('resolveProject', { path: first });
  const { sessions } = await runner.call('board');
  assert.ok(project?.planningSession, 'the master board pinned a planning session');
  assert.equal(await fs.realpath(vscode.workspace.workspaceFolders[0].uri.fsPath), project.path);
  const browser = await connectWorkbench();
  try {
    const { page, frame } = await findBoard(browser);
    const saved = sessions[`${project.planningAgent}:${project.planningSession}`];
    if (vscode.workspace.workspaceFile) {
      const windows = browser.contexts().flatMap(context => context.pages()).filter(window => window.url().startsWith('vscode-file:'));
      assert.equal(windows.length, 1, 'only the master window is open before reopening the project');
    }
    await verifyPlanningButton(frame, runner, project, saved?.cwd || first, 'resumed');
    if (vscode.workspace.workspaceFile) await projectWindow(browser, project.path, page);
  } finally {
    await browser.close();
  }
}

async function verifyPlanningChatFailure(runner, first, runtime) {
  const plan = path.join(first, 'PLAN.md');
  await fs.writeFile(plan, '');
  const project = await runner.call('register', { path: first, agent: 'codex' });
  const browser = await connectWorkbench();
  const plans = frame => lane(frame, project.name).getByRole('button', { name: 'Planning Chat', exact: true });
  const receipt = process.env.AGENT_DASHBOARD_TEST_PLANNING_RESUME;
  const launches = async () => (await fs.readFile(receipt, 'utf8')).trim().split('\n').map(line => JSON.parse(line));
  try {
    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const { page, frame } = await findBoard(browser);
    assert.match(await plans(frame).getAttribute('class'), /\bprimary\b/);
    assert.equal(await lane(frame, project.name).getByRole('button', { name: 'Review Plan', exact: true }).count(), 0);
    await plans(frame).click();
    const target = await projectWindow(browser, project.path, page);
    await target.getByRole('tab', { name: /^Planning Instructions\.md\b/ }).waitFor();
    const failure = target.getByRole('dialog').filter({ hasText: 'Could not open Planning Chat.' });
    await failure.getByText('The Codex terminal exited during startup (exit code 1).', { exact: true }).waitFor();
    const board = await runner.call('board', { projectId: project.id });
    const pinned = board.sessions[`codex:${board.projects[project.id].planningSession}`];
    assert.ok(pinned?.owned);
    await failure.getByRole('button', { name: 'Retry', exact: true }).click();
    await until(async () => (await launches()).length === 2, 'retry did not start the same Planning Chat');
    const resume = { args: ['resume', '--remote', `unix://${runtime.codexSocket}`, pinned.id], cwd: project.path };
    assert.deepEqual(await launches(), [resume, resume]);

    await target.keyboard.press('F1');
    const picker = target.locator('.quick-input-widget');
    await picker.locator('input:visible').fill('>Agent Dashboard: Open Board');
    await picker.getByText('Agent Dashboard: Open Board', { exact: true }).click();
    const { frame: projectBoard } = await findBoard(browser, target);
    await projectBoard.getByRole('button', { name: 'View All Projects', exact: true }).waitFor();
    await plans(projectBoard).click();
    await target.locator('.editor-group-container.active .tab.active').getByText(pinned.title, { exact: true }).waitFor();
    assert.deepEqual(await launches(), [resume, resume]);
    assert.equal((await runner.call('resolveProject', { path: first })).planningSession, pinned.id);
    assert.equal(await fs.readFile(plan, 'utf8'), '');
  } finally {
    await browser.close();
  }
}

async function projectWindow(browser, directory, source, timeout) {
  let target;
  const root = await fs.realpath(directory);
  await until(async () => {
    for (const page of browser.contexts().flatMap(context => context.pages())) {
      if (page === source || !page.url().startsWith('vscode-file:')) continue;
      const title = await page.title().catch(() => '');
      if (title.replace(/^\[Extension Development Host\] /, '').replace(/ \[Superuser\]$/, '') === root) {
        target = page;
        return true;
      }
    }
  }, `VS Code did not open a folder window rooted at ${root}`, timeout && Math.ceil(timeout / pollInterval));
  if (await fs.access(path.join(root, 'PLAN.md')).then(() => true, () => false)) {
    await target.locator('.explorer-folders-view').getByText('PLAN.md', { exact: true }).waitFor({ timeout });
  }
  return target;
}

async function findProjectBoard(browser, project) {
  return findBoard(browser, await projectWindow(browser, project.path), project.id);
}

async function verifySidebarThread(page, { id, cwd, question }, opens) {
  await page.locator('[id="workbench.parts.auxiliarybar"]').waitFor();
  const expected = [id, cwd, question].filter(Boolean);
  await until(async () => {
    for (const frame of page.frames()) {
      const body = frame.locator(`body[data-opens="${opens}"]`);
      const visible = await Promise.all(expected.map(text => body.getByText(text, { exact: true }).isVisible().catch(() => false)));
      if (visible.every(Boolean)) return true;
    }
    return false;
  }, `the destination Codex sidebar did not open thread ${id} with its expected context on attempt ${opens}`);
}

function connectWorkbench(port = process.env.AGENT_DASHBOARD_TEST_UI_PORT) {
  assert.match(port, /^\d+$/, 'expect a disposable VS Code debug port');
  return chromium.connectOverCDP(`http://127.0.0.1:${port}`, { timeout: 15000 });
}

function planningReceiptFile(action) {
  return `${process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE}.planning-${action}`;
}

async function clearPlanningReceipt(action) {
  await Promise.all([
    fs.rm(planningReceiptFile(action), { force: true }),
    fs.rm(planningReceiptFile(`${action}-error`), { force: true })
  ]);
}

async function planningReceipt(action, owner) {
  const receipt = planningReceiptFile(action);
  if (owner) await acceptClaudeFallback(owner, receipt, `${receipt}-error`);
  const launchError = owner?.locator('.monaco-dialog-box:visible, .notification-toast:visible').filter({
    hasText: /Could not open Planning Chat\.|The terminal process[^\n]*(?:failed to launch|terminated with exit code)/i
  });
  // Explorer can be ready before either the project extension host or the terminal host.
  const attempts = owner ? Math.ceil(planningStartupTimeout / pollInterval) : 250;
  const windowName = owner ? ` in ${await owner.title()}` : '';
  await until(async () => {
    const terminalError = owner && await fs.readFile(planningReceiptFile(`${action}-error`), 'utf8').catch(error => {
      if (error.code !== 'ENOENT') throw error;
    });
    if (terminalError) assert.fail(`Planning Chat launch failed${windowName}\n${terminalError}`);
    const errors = await launchError?.allTextContents();
    if (errors?.length) assert.fail(`Planning Chat launch failed${windowName}\n${errors.join('\n')}`);
    return fs.access(receipt).then(() => true, () => false);
  }, `the planning chat was not ${action}${windowName}`, attempts);
  return JSON.parse(await fs.readFile(receipt, 'utf8'));
}

async function verifyPlanningButton(frame, runner, project, folder, action, owner) {
  await clearPlanningReceipt(action);
  await lane(frame, project.name).getByRole('button', { name: 'Planning Chat', exact: true }).click();
  const planning = await planningReceipt(action, owner || await projectWindow(frame.page().context().browser(), folder));
  const { projects } = await runner.call('board');
  assert.equal(planning.sessionId, projects[project.id].planningSession);
  assert.equal(planning.cwd, await fs.realpath(folder));
  await fs.rm(planningReceiptFile(action), { force: true });
  return planning;
}

async function verifyClaudeJobResume(page, run) {
  const owner = await projectWindow(page.context().browser(), run.worktree, undefined, planningStartupTimeout);
  const resumed = await planningReceipt('resumed', owner);
  assert.equal(resumed.sessionId, run.sessionId);
  assert.equal(resumed.cwd, await fs.realpath(run.worktree));
}

async function acceptClaudeFallback(source, receipt, failure) {
  const exists = file => file && fs.access(file).then(() => true, () => false);
  await until(async () => {
    if (await exists(receipt) || await exists(failure)) return true;
    for (const page of failure ? [source] : source.context().pages()) {
      const action = page.locator('.notification-toast').filter({ hasText: /Claude Code/ })
        .getByRole('button', { name: 'Open in Terminal', exact: true }).first();
      if (await action.isVisible().catch(() => false)) {
        await action.click();
        return true;
      }
    }
    return false;
  }, 'the Claude test did not launch or offer its terminal fallback', 750);
}

function lane(frame, project) {
  return frame.locator('section.lane').filter({ has: frame.getByRole('heading', { name: project, exact: true }) });
}

async function verifyTaskIntake(frame, project, plan) {
  const published = await fs.readFile(plan, 'utf8');
  const task = '\n### TEST-02 Queued from chat\n\nIntake fixture.\n\n#### Acceptance criteria\n\n- The card appears.\n';
  const card = lane(frame, project).locator('.column.todo article.card').getByRole('button', { name: 'Queued from chat', exact: true });
  try {
    await fs.writeFile(plan, published + task);
    const output = execFileSync('node', [path.join(__dirname, '../scripts/queue-task.js'), 'TEST-02'], {
      cwd: path.dirname(plan), encoding: 'utf8'
    });
    assert.match(output, /TEST-02 is on the board/);
    await card.waitFor();
  } finally {
    await fs.writeFile(plan, published);
  }
  await publishPlan(frame, project);
  await card.waitFor({ state: 'detached' });
}

function chatIntake({ executable, dataDir }, directory, mode, task) {
  return JSON.parse(execFileSync(executable, ['chat-intake', '--data-dir', dataDir, mode], {
    cwd: directory, env: { ...process.env, CODEX_THREAD_ID: originatingCodexChat },
    input: task && JSON.stringify(task), encoding: 'utf8', stdio: ['pipe', 'pipe', 'pipe']
  }));
}

async function verifyCodexChatIntake(runner, browser, page, frame, project) {
  const plan = path.join(project.path, 'PLAN.md');
  const original = await fs.readFile(plan, 'utf8');
  const profile = process.env.CODEX_HOME;
  const otherSkill = path.join(profile, 'skills', 'unrelated');
  const skill = path.join(profile, 'skills', 'agent-dashboard-intake');
  const manifest = path.join(skill, 'SKILL.md');
  const runnerFile = path.join(skill, 'runner.json');
  await fs.mkdir(otherSkill, { recursive: true });
  const preserved = new Map([
    [path.join(profile, 'config.toml'), 'model = "fixture"\n'],
    [path.join(profile, 'hooks.json'), '{"hooks":{}}\n'],
    [path.join(otherSkill, 'SKILL.md'), 'Other user skill.\n'],
    [path.join(project.path, 'AGENTS.md'), 'Keep these project instructions.\n']
  ]);
  for (const [filename, content] of preserved) await fs.writeFile(filename, content);
  await fs.access(path.join(project.path, 'docs'));
  await assert.rejects(fs.access(path.join(project.path, 'scripts')), { code: 'ENOENT' });
  const setup = async label => {
    const command = vscode.commands.executeCommand('agentDashboard.chatIntakeSetup');
    await page.locator('.quick-input-widget').getByText(label, { exact: true }).click();
    await command;
  };
  const request = {
    request: 'Investigate why the report takes so long.', title: 'Investigate slow reports',
    description: 'Measure the slow report queries.', acceptance: ['Record query timings and the slowest query.']
  };
  let launch;
  try {
    await setup('Enable');
    assert.match(await fs.readFile(manifest, 'utf8'), /name: agent-dashboard-intake/);
    launch = JSON.parse(await fs.readFile(runnerFile, 'utf8'));
    assert.equal(launch.dataDir, await fs.realpath(runner.dataDir));
    await setup('Verify');
    await page.getByText(/Codex Chat Intake is ready/).first().waitFor();

    const directory = path.join(project.path, 'docs');
    const before = chatIntake(launch, directory, 'status');
    assert.equal(before.project.id, project.id);
    assert.equal(before.cards.length, 1);
    const { card } = chatIntake(launch, directory, 'capture', request);
    assert.match(card.spec.id, /^CHAT-/);
    assert.equal(card.spec.originSession, originatingCodexChat);
    assert.equal(card.status, 'todo');
    assert.equal(chatIntake(launch, directory, 'capture', request).card.key, card.key);
    const item = lane(frame, project.name).locator('.column.todo article.card').filter({ hasText: card.spec.id });
    await item.getByRole('button', { name: request.title, exact: true }).waitFor();
    await item.getByRole('button', { name: 'Details', exact: true }).click();
    const details = (await findProjectBoard(browser, project)).frame.getByRole('dialog', { name: request.title, exact: true });
    await details.waitFor();
    assert.equal(await details.getByRole('button', { name: 'Open Originating Codex Chat' }).getAttribute('title'), originatingCodexChat);
    await details.getByRole('button', { name: 'Close details' }).click();

    await page.bringToFront();
    await setup('Disable');
    await assert.rejects(fs.access(manifest), { code: 'ENOENT' });
    await assert.rejects(fs.access(runnerFile), { code: 'ENOENT' });
    assert.throws(() => chatIntake(launch, directory, 'capture', request), /enable Codex Chat Intake/);
    assert.equal(chatIntake(launch, directory, 'status').cards.length, 2);
    for (const [filename, content] of preserved) assert.equal(await fs.readFile(filename, 'utf8'), content);
  } finally {
    await fs.writeFile(plan, original);
  }
  await publishPlan(frame, project.name);
  return launch;
}

async function checkPlan(frame, project) {
  // Upgrade scenarios may start with a VSIX whose preview still opens from the lane header.
  await lane(frame, project).getByRole('button', { name: /^(Review Plan|Check Plan)$/ }).click();
  const dialog = frame.getByRole('dialog', { name: 'Plan Preview' });
  await dialog.waitFor();
  return dialog;
}

async function publishPlan(frame, project, legacy = false) {
  const dialog = await checkPlan(frame, project);
  await dialog.getByRole('button', { name: 'Publish Plan', exact: true }).click();
  if (legacy) {
    await dialog.getByText('This saved revision is published.', { exact: true }).waitFor();
    await dialog.getByRole('button', { name: 'Close details' }).click();
  }
  await dialog.waitFor({ state: 'hidden' });
}

async function findBoard(browser, targetPage, scope) {
  const selector = scope === undefined ? 'main#board' : `body[data-project-id="${scope}"] main#board`;
  let result;
  await until(async () => {
    for (const page of targetPage ? [targetPage] : browser.contexts().flatMap(context => context.pages())) {
      for (const frame of page.frames()) {
        if (await frame.locator(selector).isVisible().catch(() => false)) {
          result = { page, frame };
          return true;
        }
      }
    }
    return false;
  }, 'the Agent Dashboard webview did not become visible');
  return result;
}

async function capture(page, filename) {
  const directory = process.env.AGENT_DASHBOARD_TEST_SCREENSHOTS;
  if (!directory) return;
  await fs.mkdir(directory, { recursive: true });
  await page.screenshot({ path: path.join(directory, filename), scale: 'css' });
}

async function until(condition, message = 'the real VS Code webview did not load the expected board state', attempts = 100) {
  for (let i = 0; i < attempts; i++) {
    if (await condition()) return;
    await new Promise(resolve => setTimeout(resolve, pollInterval));
  }
  assert.fail(message);
}

module.exports = {
  verifyBoardRouting, verifyOpenPlanWorkbench, verifyChatIntakeWorkbench, verifyPackageSmoke, verifyWorkerInputWorkbench,
  verifyProjectRunWorkbench, verifyProjectCompletion, verifyProjectAgentLimit, verifyProjectActivityWorkbench,
  verifyPlanReviewWorkbench, verifyWorkbench, verifyPlanningReopen,
  verifyPlanningChatFailure, verifyReviewPolicy, verifyReviewWorktree, verifyReviewRecoveryWorkbench, verifyReviewerWindowReopen, until, importedFixtureId,
  connectWorkbench, findBoard, projectWindow, lane
};
