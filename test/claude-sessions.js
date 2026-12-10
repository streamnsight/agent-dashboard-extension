// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { spawn } = require('node:child_process');
const { randomUUID } = require('node:crypto');
const { once } = require('node:events');
const fs = require('node:fs/promises');
const path = require('node:path');
const vscode = require('vscode');
const { connectWorkbench, findBoard, projectWindow, lane, until } = require('./workbench');

async function verifyClaudeSessions(runner, first, worktree) {
  const native = vscode.extensions.getExtension('anthropic.claude-code');
  assert.equal(Boolean(native), process.env.AGENT_DASHBOARD_TEST_CLAUDE_NATIVE === '1');
  console.log(`VS Code ${vscode.version}, Claude Code extension ${native?.packageJSON.version || 'absent'}`);
  const project = await runner.call('register', { path: first, agent: 'claude' });
  const stateFile = process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE;
  const attach = `${stateFile}.attached`;
  const started = `${stateFile}.planning-started`;
  const resumed = `${stateFile}.planning-resumed`;
  const waitingFor = 'Approve the original fixture request';
  const browser = await connectWorkbench();
  try {
    const { page: master, frame: global } = await findBoard(browser, undefined, '');
    const planningButton = frame => lane(frame, project.name).getByRole('button', { name: 'Planning Chat', exact: true });
    const pin = await runner.call('planning', { projectId: project.id, agent: 'claude' });
    await planningButton(global).click();
    const owner = await projectWindow(browser, first, master);
    await chooseTerminal(owner, native ? /assigns its own ID/ : /Install or enable/, started);
    const kickoff = await closedTerminalReceipt(started, pin.id);
    assert.equal(kickoff.cwd, project.path);
    assert.match(kickoff.instructions, /Review Plan/);
    assert.equal(kickoff.sessionId, pin.id);
    assert.equal((await runner.call('resolveProject', { path: first })).planningSession, kickoff.sessionId);
    const planningPrompt = 'Claude fixture saved the original Planning Chat';
    await saveHistory(kickoff.sessionId, kickoff.cwd, planningPrompt);
    const { sessions } = await runner.call('board');
    assert.equal(sessions[`claude:${pin.id}`]?.launcher, 'claude-new', 'Agent View missed the quick terminal exit');
    const savedPin = await runner.call('planning', { projectId: project.id, agent: 'claude' });
    assert.equal(savedPin.id, pin.id);
    console.log('New Planning Chat used the reserved ID and planning instructions in the project terminal');

    await master.bringToFront();
    await lane(global, project.name).getByRole('button', { name: project.name, exact: true }).click();
    await findBoard(browser, owner, project.id);
    const projectBoard = async () => {
      await owner.bringToFront();
      await owner.getByRole('tab', { name: /^site Board\b/ }).click();
      return (await findBoard(browser, owner, project.id)).frame;
    };

    for (const board of ['global', 'project']) {
      if (board === 'global') await master.bringToFront();
      await fs.rm(resumed, { force: true });
      await planningButton(board === 'global' ? global : await projectBoard()).click();
      if (native) {
        await expectChat(owner, planningPrompt);
        await assert.rejects(fs.access(resumed), { code: 'ENOENT' });
      } else {
        await chooseTerminal(owner, /Install or enable/, resumed);
        assert.deepEqual(await closedTerminalReceipt(resumed, kickoff.sessionId), { sessionId: kickoff.sessionId, cwd: kickoff.cwd });
      }
    }
    assert.equal((await runner.call('resolveProject', { path: first })).planningSession, kickoff.sessionId);
    console.log('Both Planning Chat buttons reopened the exact saved pin');

    const imported = { sessionId: randomUUID(), name: 'Saved worktree chat', cwd: await fs.realpath(worktree), kind: 'interactive', status: 'busy' };
    const worktreePrompt = 'Claude fixture saved the worktree conversation';
    await saveHistory(imported.sessionId, imported.cwd, worktreePrompt, project.path);
    const renamed = { ...imported, sessionId: randomUUID(), name: 'Rename-only worktree chat' };
    const renameHistory = await saveHistory(renamed.sessionId, renamed.cwd, 'Discarded fixture messages', project.path);
    const metadata = [
      { type: 'custom-title', customTitle: renamed.name },
      { type: 'user', message: { role: 'user',
        content: '<command-name>/rename</command-name>\n<command-message>rename</command-message>\n<command-args>Rename-only worktree chat</command-args>' } },
      { type: 'system', subtype: 'local_command', content: 'Session renamed' }
    ].map(entry => JSON.stringify({ ...entry, sessionId: renamed.sessionId, cwd: renamed.cwd })).join('\n') + '\n';
    await fs.writeFile(renameHistory, metadata);
    await changeInventory(stateFile, rows => rows.push(imported, renamed));
    const chats = [imported, renamed];
    const getBoard = () => runner.call('board');
    await until(async () => {
      const { tasks } = await getBoard();
      return chats.every(chat => tasks[`external:claude:${chat.sessionId}`]?.projectId === project.id);
    }, 'worktree sessions were not discovered in their owning project');
    await changeInventory(stateFile, rows => {
      for (const chat of chats) rows.find(row => row.sessionId === chat.sessionId).status = 'idle';
    });
    await until(async () => {
      const { sessions } = await getBoard();
      return chats.every(chat => sessions[`claude:${chat.sessionId}`]?.status === 'idle');
    });

    const openCard = async (board, title) => {
      if (board === 'global') await master.bringToFront();
      const frame = board === 'global' ? global : await projectBoard();
      const card = lane(frame, project.name).locator('article.card').filter({ hasText: title });
      await card.getByRole('button', { name: board === 'global' ? 'Open Session' : title, exact: true }).click();
    };
    await fs.rm(resumed, { force: true });
    await openCard('global', renamed.name);
    const renamedWindow = await projectWindow(browser, renamed.cwd, master);
    await chooseTerminal(renamedWindow, native ? /saved history/ : /Install or enable/, resumed);
    assert.deepEqual(await closedTerminalReceipt(resumed, renamed.sessionId), { sessionId: renamed.sessionId, cwd: renamed.cwd });
    assert.equal(await fs.readFile(renameHistory, 'utf8'), metadata);
    console.log('Rename-only history offered explicit terminal resume with the original worktree and UUID');

    for (const board of ['global', 'project']) {
      await fs.rm(resumed, { force: true });
      await openCard(board, imported.name);
      const worker = await projectWindow(browser, imported.cwd, master);
      if (native) {
        await expectChat(worker, worktreePrompt);
        await assert.rejects(fs.access(resumed), { code: 'ENOENT' });
      } else {
        await chooseTerminal(worker, /Install or enable/, resumed);
        assert.deepEqual(await closedTerminalReceipt(resumed, imported.sessionId), { sessionId: imported.sessionId, cwd: imported.cwd });
      }
    }
    console.log('Global and Project Board opened the exact saved session in the original worktree');

    await fs.writeFile(path.join(project.path, 'PLAN.md'),
      '## Tasks\n\n### NATIVE-01 Managed Claude fixture\n\nVerify session opening.\n\n#### Acceptance criteria\n\n- Verify the original session.\n');
    const { revision } = await runner.call('preview', { projectId: project.id });
    await runner.call('publish', { projectId: project.id, revision, start: true });
    const taskKey = `${project.id}:NATIVE-01`;
    const workerSession = async () => {
      const state = await getBoard();
      const run = state.runs[state.tasks[taskKey]?.runId];
      return state.sessions[`claude:${run?.sessionId}`];
    };
    await until(async () => (await workerSession())?.id?.length === 36, 'managed Claude UUID was not discovered');
    const job = await workerSession();
    const jobPrompt = 'Claude fixture saved the original managed job history';
    const history = await saveHistory(job.id, job.cwd, jobPrompt);
    const original = await fs.readFile(history, 'utf8');
    await changeInventory(stateFile, rows => Object.assign(rows.find(row => row.sessionId === job.id), {
      state: 'done', updatedAt: Date.now()
    }));
    await until(async () => (await workerSession())?.status === 'done', 'the runner did not observe the completed job');
    const removeJob = rows => rows.splice(rows.findIndex(row => row.id === job.token), 1)[0];
    let completed;
    await changeInventory(stateFile, rows => { completed = removeJob(rows); });
    await until(async () => (await workerSession())?.agentViewMissing, 'the runner did not observe the completed job leaving Agent View');
    await changeInventory(stateFile, rows => rows.push({ ...completed, sessionId: undefined, state: 'blocked',
      status: 'waiting', pid: 1234, waitingFor, updatedAt: Date.now() }));
    await until(async () => {
      const session = await workerSession();
      return session?.id === job.id && session.status === 'waiting' && session.reason === waitingFor && session.pid === 1234;
    }, 'the short-token observation did not update the recorded UUID and pending request');
    assert.equal((await getBoard()).sessions[`claude:${job.token}`], undefined);
    await fs.rm(resumed, { force: true });
    await openCard('global', 'Managed Claude fixture');
    const worker = await projectWindow(browser, job.cwd, master);
    await chooseTerminal(worker, /cannot attach to a live Agent View job/, attach);
    assert.deepEqual(await closedTerminalReceipt(attach, job.token), { id: job.token, cwd: job.cwd });
    assert.equal((await workerSession()).reason, waitingFor);
    assert.equal(await fs.readFile(history, 'utf8'), original);
    await assert.rejects(fs.access(resumed), { code: 'ENOENT' });
    console.log('A job that returned by short token attached in its worktree and kept its original UUID, transcript, and pending request');

    await fs.rm(attach);
    await openCard('project', 'Managed Claude fixture');
    const jobAction = await terminalChoice(worker, /cannot attach to a live Agent View job/, attach);
    await changeInventory(stateFile, removeJob);
    await until(async () => {
      const session = await workerSession();
      return session?.agentViewMissing && !session.pid;
    }, 'the runner did not observe the job leaving Agent View');
    await jobAction.click();
    assert.deepEqual(await closedTerminalReceipt(resumed, job.id), { sessionId: job.id, cwd: job.cwd });
    await fs.rm(resumed);
    console.log('The visible terminal action resumed the saved UUID after the waiting job left Agent View');
    await openCard('project', 'Managed Claude fixture');
    if (native) {
      await expectChat(worker, jobPrompt);
      console.log('After the managed job left Agent View, its history opened natively by UUID');
    } else {
      await chooseTerminal(worker, /Install or enable/, resumed);
      assert.deepEqual(await closedTerminalReceipt(resumed, job.id), { sessionId: job.id, cwd: job.cwd });
      console.log('After the managed job left Agent View, its history resumed in the terminal by UUID');
    }
    await assert.rejects(fs.access(attach), { code: 'ENOENT' });
    await assert.rejects(fs.access(`${attach}.closed`), { code: 'ENOENT' });
    assert.equal(await fs.readFile(history, 'utf8'), original);

    const legacyId = randomUUID();
    const legacy = { id: legacyId.slice(0, 8), name: 'Saved legacy job', cwd: imported.cwd, kind: 'background', state: 'blocked' };
    const legacyPrompt = 'Original history for the job recorded by its short token';
    const legacyHistory = await saveHistory(legacyId, legacy.cwd, legacyPrompt);
    const legacyContents = await fs.readFile(legacyHistory, 'utf8');
    await changeInventory(stateFile, rows => rows.push(legacy));
    const legacyKey = `claude:${legacy.id}`;
    await until(async () => (await getBoard()).sessions[legacyKey]?.status === 'waiting', 'the legacy token was not discovered');
    await changeInventory(stateFile, rows => rows.splice(rows.findIndex(row => row.id === legacy.id), 1));
    await until(async () => (await getBoard()).sessions[legacyKey]?.agentViewMissing, 'the legacy job did not leave Agent View');
    await fs.rm(resumed, { force: true });
    await openCard('global', legacy.name);
    const legacyWindow = await projectWindow(browser, legacy.cwd, master);
    if (native) {
      await expectChat(legacyWindow, legacyPrompt);
      await assert.rejects(fs.access(resumed), { code: 'ENOENT' });
    } else {
      await chooseTerminal(legacyWindow, /Install or enable/, resumed);
      assert.deepEqual(await closedTerminalReceipt(resumed, legacyId), { sessionId: legacyId, cwd: legacy.cwd });
    }
    assert.equal(await fs.readFile(legacyHistory, 'utf8'), legacyContents);
    assert.equal((await getBoard()).sessions[legacyKey]?.id, legacy.id);
    console.log('The stopped legacy job reopened its original saved UUID in the owning worktree');

    const latePin = await runner.call('planning', { projectId: project.id, agent: 'claude', replace: true });
    await fs.rm(started);
    await fs.rm(resumed, { force: true });
    await planningButton(await projectBoard()).click();
    const pinAction = await terminalChoice(owner, native ? /assigns its own ID/ : /Install or enable/, started);
    await saveHistory(latePin.id, latePin.cwd, 'The reserved chat was saved while the terminal action was visible');
    await changeInventory(stateFile, rows => rows.push({
      sessionId: latePin.id, cwd: latePin.cwd, name: 'Test planning chat', kind: 'interactive', status: 'idle'
    }));
    await pinAction.click();
    assert.deepEqual(await closedTerminalReceipt(resumed, latePin.id), {
      sessionId: latePin.id, cwd: latePin.cwd, instructions: kickoff.instructions
    });
    await assert.rejects(fs.access(started), { code: 'ENOENT' });
    assert.equal((await runner.call('resolveProject', { path: first })).planningSession, latePin.id);
    console.log('The visible terminal action resumed the newly saved Planning Chat UUID with its original guide');
    await verifySavedEditor(runner, browser, project, await projectBoard(), stateFile, resumed, native);
    if (native) {
      const child = spawn(process.execPath, ['-e', 'process.stdin.resume()'], {
        env: { ...process.env, ELECTRON_RUN_AS_NODE: '1' }, stdio: ['pipe', 'ignore', 'ignore'], windowsHide: true
      });
      try {
        await once(child, 'spawn');
        await verifyLiveEditor(runner, project, browser, master, stateFile, child.pid, projectBoard);
      } finally {
        child.stdin.end();
      }
    }
  } finally {
    await browser.close();
  }
}

async function verifySavedEditor(runner, browser, project, frame, stateFile, resumed, native) {
  const nested = path.join(project.path, 'nested-editor');
  await fs.mkdir(nested);
  const cwd = await fs.realpath(nested);
  const id = randomUUID();
  const name = 'Saved Claude editor in a nested folder';
  const prompt = 'Claude fixture saved the conversation in the nested editor folder';
  const history = await saveHistory(id, cwd, prompt);
  const original = await fs.readFile(history, 'utf8');
  const pid = process.pid;
  const directory = path.join(process.env.CLAUDE_CONFIG_DIR, 'sessions');
  await fs.mkdir(directory, { recursive: true });
  const record = path.join(directory, `${pid}.json`);
  await fs.writeFile(record, JSON.stringify({ sessionId: id, pid, entrypoint: 'claude-vscode' }));
  await changeInventory(stateFile, rows => rows.push({
    sessionId: id, cwd, name, kind: 'interactive', status: 'busy', pid, updatedAt: Date.now()
  }));
  const session = async () => (await runner.call('board')).sessions[`claude:${id}`];
  await until(async () => (await session())?.launcher === 'claude-vscode', 'the nested Claude editor was not discovered');
  await changeInventory(stateFile, rows => { rows.find(row => row.sessionId === id).status = 'idle'; });
  await until(async () => (await session())?.status === 'idle', 'the nested Claude editor did not settle');
  await changeInventory(stateFile, rows => rows.splice(rows.findIndex(row => row.sessionId === id), 1));
  await fs.rm(record);
  await until(async () => (await session())?.pid === undefined, 'the runner did not observe the closed nested editor');
  assert.equal((await session()).launcher, 'claude-vscode');

  await fs.rm(resumed, { force: true });
  const card = lane(frame, project.name).locator('article.card').filter({ hasText: name });
  await card.getByRole('button', { name, exact: true }).click();
  const owner = await projectWindow(browser, cwd, frame.page());
  if (native) {
    await expectChat(owner, prompt);
    await assert.rejects(fs.access(resumed), { code: 'ENOENT' });
  } else {
    await chooseTerminal(owner, /Install or enable/, resumed);
    assert.deepEqual(await closedTerminalReceipt(resumed, id), { sessionId: id, cwd });
  }
  assert.equal(await fs.readFile(history, 'utf8'), original);
  console.log('Project Board reopened the closed Claude editor in its exact folder');
}

async function verifyLiveEditor(runner, project, browser, page, stateFile, pid, projectBoard) {
  assert.equal(vscode.workspace.workspaceFolders.length, 2);
  const sessionId = randomUUID();
  const cwd = project.path;
  const name = 'Waiting Claude editor chat';
  const waitingFor = 'Approve the request in the original Claude editor';
  const prompt = 'The original Claude editor conversation';
  const filename = await saveHistory(sessionId, cwd, prompt);
  const original = await fs.readFile(filename, 'utf8');
  const directory = path.join(process.env.CLAUDE_CONFIG_DIR, 'sessions');
  await fs.mkdir(directory, { recursive: true });
  await fs.writeFile(path.join(directory, `${pid}.json`), JSON.stringify({ sessionId, pid, entrypoint: 'claude-vscode' }));
  await changeInventory(stateFile, rows => rows.push({
    sessionId, cwd, name, kind: 'interactive', status: 'waiting', waitingFor, pid, startedAt: Date.now()
  }));
  const session = async () => (await runner.call('board')).sessions[`claude:${sessionId}`];
  await until(async () => (await session())?.launcher === 'claude-vscode', 'the live Claude editor was not discovered');

  await page.bringToFront();
  const uri = vscode.Uri.parse(`${vscode.env.uriScheme}://anthropic.claude-code/open?session=${sessionId}`);
  await vscode.commands.executeCommand('vscode.open', await vscode.env.asExternalUri(uri));
  await expectChat(page, prompt);
  const tab = vscode.window.tabGroups.activeTabGroup.activeTab;
  assert.ok(tab?.input instanceof vscode.TabInputWebview && tab.input.viewType.endsWith('claudeVSCodePanel'));
  const windowCount = page.context().pages().length;
  for (const action of ['Open Session', 'Planning Chat']) {
    if (action === 'Planning Chat') await runner.call('planning', { projectId: project.id, sessionId, agent: 'claude', replace: true });
    const other = await projectBoard();
    const otherLane = lane(other, project.name);
    const otherAction = action === 'Open Session'
      ? otherLane.locator('article.card').filter({ hasText: name }).getByRole('button', { name, exact: true })
      : otherLane.getByRole('button', { name: action, exact: true });
    const editorTabs = other.page().locator('[id="workbench.parts.editor"]').getByRole('tab');
    const tabCount = await editorTabs.count();
    const warning = other.page().locator('.notification-toast').filter({ hasText: sessionId })
      .getByText(/original VS Code window/);
    await warning.waitFor({ state: 'hidden' });
    await otherAction.click();
    await warning.waitFor();
    assert.equal(await editorTabs.count(), tabCount, `${action} opened an editor in the other window`);

    await page.bringToFront();
    await vscode.commands.executeCommand('agentDashboard.openGlobalBoard');
    const { frame } = await findBoard(browser, page, '');
    const projectLane = lane(frame, project.name);
    const target = action === 'Open Session' ? projectLane.locator('article.card').filter({ hasText: name }) : projectLane;
    assert.notEqual(vscode.window.tabGroups.activeTabGroup.activeTab, tab);
    await target.getByRole('button', { name: action, exact: true }).click();
    await until(() => vscode.window.tabGroups.activeTabGroup.activeTab === tab, `${action} did not reveal the original Claude editor tab`);
    assert.equal(page.context().pages().length, windowCount);
    assert.equal((await session())?.reason, waitingFor);
    assert.equal(await fs.readFile(filename, 'utf8'), original);
  }
  console.log('Open Session and Planning Chat kept the waiting Claude panel in its original window, even with a shared folder');
}

async function chooseTerminal(page, explanation, filename) {
  await (await terminalChoice(page, explanation, filename)).click();
}

async function terminalChoice(page, explanation, filename) {
  const toast = page.locator('.notification-toast').filter({ hasText: explanation });
  const action = toast.getByRole('button', { name: 'Open in Terminal', exact: true });
  await action.waitFor();
  await assert.rejects(fs.access(filename), { code: 'ENOENT' });
  return action;
}

async function expectChat(page, prompt) {
  await until(async () => {
    for (const frame of page.frames()) {
      if (await frame.getByText(prompt, { exact: true }).first().isVisible().catch(() => false)) return true;
    }
    return false;
  }, `the Claude Code chat did not show ${prompt}`, 250);
}

async function receipt(filename) {
  let value;
  await until(async () => (value = await fs.readFile(filename, 'utf8').catch(() => '')), `missing fixture receipt ${filename}`);
  return JSON.parse(value);
}

function watchClaudeTerminalCloses() {
  const actions = new Map([['--session-id', 'planning-started'], ['--resume', 'planning-resumed'], ['attach', 'attached']]);
  vscode.window.onDidCloseTerminal(terminal => {
    const args = terminal.creationOptions.shellArgs;
    const action = Array.isArray(args) && actions.get(args[0]);
    if (action) {
      const filename = `${process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE}.${action}.closed`;
      void fs.writeFile(filename, JSON.stringify({ id: args[1], code: terminal.exitStatus?.code }));
    }
  });
}

async function closedTerminalReceipt(filename, id) {
  const launch = await receipt(filename);
  const closed = `${filename}.closed`;
  assert.deepEqual(await receipt(closed), { id, code: 0 });
  await fs.rm(closed);
  return launch;
}

async function changeInventory(filename, update) {
  const rows = JSON.parse(await fs.readFile(filename, 'utf8'));
  update(rows);
  const temporary = `${filename}.replace`;
  await fs.writeFile(temporary, JSON.stringify(rows));
  await fs.rename(temporary, filename);
}

async function saveHistory(sessionId, cwd, prompt, storageCwd = cwd) {
  const bucket = process.env.CLAUDE_CODE_PROJECT_DIR_NAME || storageCwd.replace(/[^a-zA-Z0-9]/g, '-');
  const project = path.join(process.env.CLAUDE_CONFIG_DIR, 'projects', bucket);
  await fs.mkdir(project, { recursive: true });
  const filename = path.join(project, `${sessionId}.jsonl`);
  const user = { uuid: randomUUID(), parentUuid: null, type: 'user', message: { role: 'user', content: prompt } };
  const assistant = { uuid: randomUUID(), parentUuid: user.uuid, type: 'assistant', message: {
    id: 'msg_fixture', type: 'message', role: 'assistant', model: 'claude-sonnet-4-6', stop_reason: 'end_turn',
    content: [{ type: 'text', text: 'This is the original fixture response.' }], usage: { input_tokens: 3, output_tokens: 5 }
  } };
  await fs.writeFile(filename, [user, assistant].map(entry => JSON.stringify({
    ...entry, sessionId, cwd, timestamp: new Date().toISOString(), version: '2.1.337', userType: 'external', isSidechain: false
  })).join('\n') + '\n');
  return filename;
}

module.exports = { verifyClaudeSessions, watchClaudeTerminalCloses };
