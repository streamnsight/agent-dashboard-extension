// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { existsSync, readFileSync } = require('node:fs');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const net = require('node:net');
const { execFile, execFileSync, spawn } = require('node:child_process');
const { once } = require('node:events');
const { parseArgs, promisify } = require('node:util');
const { downloadAndUnzipVSCode, runTests, resolveCliPathFromVSCodeExecutablePath } = require('@vscode/test-electron');
const { Runner } = require('../extension/runner');
const { legacySocketIdentity, processRunning } = require('../extension/runner-platform');

const run = promisify(execFile);

async function main() {
  const flags = ['launcher', 'chat-intake', 'package-smoke', 'review-policy', 'review-recovery', 'worker-input', 'project-run',
    'project-complete', 'project-agent-limit', 'project-activity', 'planning-chat', 'plan-review', 'open-plan', 'claude-sessions'];
  const { values, positionals } = parseArgs({
    options: Object.fromEntries(flags.map(flag => [flag, { type: 'boolean' }])),
    allowPositionals: true
  });
  const { launcher, 'chat-intake': chatIntake, 'package-smoke': smoke, 'review-policy': reviewPolicy, 'review-recovery': reviewRecovery,
    'worker-input': workerInput, 'project-run': projectRun, 'project-complete': projectComplete, 'project-agent-limit': projectAgentLimit,
    'project-activity': projectActivity, 'planning-chat': planningChat, 'plan-review': planReview, 'open-plan': openPlan,
    'claude-sessions': claudeSessions } = values;
  const selectedModes = Object.values(values).filter(Boolean).length;
  if (selectedModes > 1 ||
      positionals.length > (launcher || chatIntake || reviewPolicy || claudeSessions ? 1 : 2) ||
      (smoke && !positionals.length) || ((planReview || reviewRecovery) && positionals.length !== 1) ||
      ((workerInput || projectRun || projectComplete || projectAgentLimit || projectActivity || planningChat || openPlan) && positionals.length)) {
    throw new Error(`Usage: test/run-vscode.js [--${flags.join(' | --')}] [initial.vsix] [update.vsix]\nFor --claude-sessions, pass an official Claude Code VSIX to test native links or omit it to test fallback.`);
  }
  const useCodexFixture = launcher || workerInput || planningChat || reviewPolicy || reviewRecovery || projectComplete || !selectedModes;
  const useSidebarFixture = launcher || reviewRecovery;
  const sharedProfile = reviewPolicy ? 'review' : reviewRecovery ? 'reviewRecovery' : undefined;
  const [initialPackage, updatePackage] = claudeSessions ? [] : positionals.map(filename => path.resolve(filename));
  const claudePackage = claudeSessions && positionals[0] && path.resolve(positionals[0]);
  const windows = process.platform === 'win32';
  const root = await fs.mkdtemp(path.join(windows ? os.tmpdir() : '/tmp', 'agent-dashboard-vscode-'));
  const sourcePath = path.resolve(__dirname, '..');
  const extensionDevelopmentPath = initialPackage ? path.join(root, 'test-driver') : sourcePath;
  const sidebarFixture = path.join(root, 'codex-sidebar');
  const extensionTestsPath = path.join(__dirname, 'vscode.js');
  const dataDir = path.join(root, 'state');
  const master = path.join(dataDir, 'Dashboard.code-workspace');
  const first = path.join(root, smoke ? 'project with spaces' : 'site');
  const second = path.join(root, 'elsewhere', 'tool');
  const worktree = path.join(root, 'site-worktree');
  const extensions = path.join(root, 'extensions');
  const claude = path.join(root, windows ? 'claude-fixture.exe' : 'claude-fixture');
  const codex = path.join(root, windows ? 'codex-fixture.exe' : 'codex-fixture');
  const claudeConfig = path.join(root, 'claude-config');
  const claudeState = path.join(root, 'claude-state.json');
  const upgradeState = path.join(root, 'package-upgrade.json');
  const prior = process.env.AGENT_DASHBOARD_DATA_DIR;
  const electronAsNode = process.env.ELECTRON_RUN_AS_NODE;
  delete process.env.ELECTRON_RUN_AS_NODE;
  process.env.AGENT_DASHBOARD_DATA_DIR = dataDir;
  const codexExecutable = useCodexFixture ? codex : path.join(root, 'no-codex');
  let runner = new Runner(sourcePath, () => ({ codex: codexExecutable, claude }));
  let fixture, fixtureExited;
  try {
    const vscodeExecutablePath = process.env.VSCODE_EXECUTABLE_PATH || (smoke
      ? await downloadDesktop()
      : '/Applications/Visual Studio Code.app/Contents/MacOS/Code');
    await fs.mkdir(dataDir, { recursive: true, mode: 0o700 });
    await fs.writeFile(master, '{"folders":[]}');
    const runtimePath = smoke ? await preparePackageSmoke() : undefined;
    const smokeProfile = path.join(root, 'profile-packageSmoke');
    if (initialPackage) {
      await fs.mkdir(extensionDevelopmentPath);
      await fs.writeFile(path.join(extensionDevelopmentPath, 'package.json'), JSON.stringify({
        name: 'agent-dashboard-test-driver', publisher: 'local-agent-tools', version: '0.0.1', engines: { vscode: '^1.96.0' }, main: 'index.js'
      }));
      await fs.writeFile(path.join(extensionDevelopmentPath, 'index.js'), 'exports.activate = () => {};\n');
      install(initialPackage, smoke ? smokeProfile : undefined);
      if (reviewPolicy || reviewRecovery) {
        const installed = (await fs.readdir(extensions)).find(entry => entry.startsWith('local-agent-tools.agent-dashboard-'));
        assert.ok(installed, 'the review test must use the installed Dashboard extension');
        runner = new Runner(path.join(extensions, installed), () => ({ codex: codexExecutable, claude }));
      }
    }
    if (launcher) {
      await fs.mkdir(first);
      await fs.writeFile(path.join(first, 'PLAN.md'), '# Launcher smoke test\n');
      git(first, ['init', '-b', 'main']);
      git(first, ['add', 'PLAN.md']);
      git(first, ['-c', 'user.name=Dashboard test', '-c', 'user.email=dashboard-test@example.invalid',
        '-c', 'commit.gpgsign=false', 'commit', '-m', 'Initialize project']);
      git(first, ['worktree', 'add', '-b', 'test/worktree', worktree]);
      await fs.mkdir(second, { recursive: true });
      git(second, ['init', '-b', 'main']);
      git(second, ['config', 'user.name', 'Dashboard test']);
      git(second, ['config', 'user.email', 'dashboard-test@example.invalid']);
      git(second, ['-c', 'commit.gpgsign=false', 'commit', '--allow-empty', '-m', 'Initialize project']);
      await fs.copyFile(path.join(__dirname, 'fixtures', 'claude.js'), claude);
      await fs.chmod(claude, 0o700);
      await fs.writeFile(master, JSON.stringify({ folders: [{ path: first }] }));
    } else if (openPlan) {
      await fs.mkdir(first);
      await fs.mkdir(second, { recursive: true });
    } else if (claudeSessions) {
      if (claudePackage) install(claudePackage);
      await fs.mkdir(first);
      await fs.mkdir(claudeConfig);
      await fs.copyFile(path.join(__dirname, 'fixtures', 'claude.js'), claude);
      await fs.chmod(claude, 0o700);
      await fs.writeFile(claudeState, '[]');
      await fs.writeFile(path.join(first, 'PLAN.md'), '# Claude session fixture\n');
      git(first, ['init', '-b', 'main']);
      git(first, ['config', 'user.name', 'Dashboard test']);
      git(first, ['config', 'user.email', 'dashboard-test@example.invalid']);
      git(first, ['add', 'PLAN.md']);
      git(first, ['-c', 'commit.gpgsign=false', 'commit', '-m', 'Initialize project']);
      git(first, ['worktree', 'add', '-b', 'test/worktree', worktree]);
      if (claudePackage) await fs.writeFile(master, JSON.stringify({ folders: [{ path: first }, { path: worktree }] }));
    } else if (workerInput || planningChat) {
      await fs.mkdir(first);
      git(first, ['init', '-b', 'main']);
      git(first, ['-c', 'user.name=Dashboard test', '-c', 'user.email=dashboard-test@example.invalid',
        '-c', 'commit.gpgsign=false', 'commit', '--allow-empty', '-m', 'Initialize project']);
    } else if (!smoke) {
      await prepareWorkflow();
      if (projectRun || reviewRecovery) await fs.writeFile(claudeState, '[]');
    }
    if (useSidebarFixture) {
      await fs.cp(path.join(__dirname, 'fixtures', 'codex-sidebar'), sidebarFixture, { recursive: true });
      await fs.copyFile(path.join(sourcePath, 'media', 'activity-bar.svg'), path.join(sidebarFixture, 'icon.svg'));
    }
    if (useCodexFixture) {
      execFileSync('go', ['build', '-o', codex, './test/fixtures/native-agent'], { cwd: sourcePath });
      const socket = path.join(await fs.realpath(dataDir), 'codex.sock');
      fixture = spawn(codex, [reviewRecovery ? 'serve-review-fixture' : 'serve-input-fixture', socket], { stdio: 'inherit' });
      fixtureExited = once(fixture, 'exit');
      await Promise.race([
        onceSocket(socket),
        fixtureExited.then(([code]) => { throw new Error(`The Codex fixture exited with ${code}`); })
      ]);
    }
    if (reviewPolicy || reviewRecovery || projectAgentLimit) {
      await fs.writeFile(master, JSON.stringify({ folders: [{ path: first }, { path: second }] }));
    }
    if (reviewPolicy) {
      await fs.mkdir(path.join(worktree, '.vscode'));
      await fs.writeFile(path.join(worktree, '.vscode', 'settings.json'), '{"agentDashboard.requireReviewOfFinishedWork":true}');
    }
    const scopes = smoke ? [['packageSmoke', first]] : launcher ? [['launcher', master]] : planningChat ? [['planningChat', master]] :
      claudeSessions ? [['claudeSessions', master]] :
      chatIntake ? [['chatIntake', master]] : workerInput ? [['workerInput', first]] :
      projectRun ? [['projectRun', first], ['projectRunReopen', first]] :
      projectComplete ? [['projectComplete', master]] :
      planReview ? [['planReview', master]] : openPlan ? [['openPlan', first]] :
      reviewRecovery ? [['reviewRecovery', master], ['reviewRecoveryReopen', master]] :
      projectActivity ? [['projectActivity', first]] :
      projectAgentLimit ? [['projectAgentLimit', master]] :
      reviewPolicy ? [['reviewMaster', master], ['reviewWorktree', worktree]] :
      [['master', master], ['project', first], ['worktree', worktree], ['masterWithFolder', master]];
    const common = { AGENT_DASHBOARD_DATA_DIR: dataDir, AGENT_DASHBOARD_TEST_FIRST: first, AGENT_DASHBOARD_TEST_SECOND: second,
      AGENT_DASHBOARD_TEST_WORKTREE: worktree,
      AGENT_DASHBOARD_TEST_RUNNER_RACE: root,
      AGENT_DASHBOARD_TEST_CLAUDE_STATE: claudeState, CLAUDE_CONFIG_DIR: claudeConfig,
      CODEX_HOME: path.join(root, 'codex-config') };
    if (!selectedModes && !initialPackage) {
      const peers = await Promise.allSettled([runWindow('peer1', first), runWindow('peer2', second)]);
      for (const peer of peers) if (peer.status === 'rejected') throw peer.reason;
    }
    for (const [scope, folder] of scopes) {
      if (scope === 'reviewWorktree') {
        const previous = await runner.health();
        await stopRunner();
        const restarted = await runner.start();
        const board = await runner.call('board');
        if (!previous || restarted.pid === previous.pid || board.reviewDefault !== true ||
            Object.values(board.projects).find(project => project.name === 'site')?.reviewPolicy.folder !== false ||
            !Object.values(board.runs).some(run => run.phase === 'done' && run.deliverable)) {
          throw new Error('The runner did not retain the policy and the accepted result with VS Code closed.');
        }
      }
      await runWindow(scope, folder);
    }
    if (projectAgentLimit) {
      const limits = async () => {
        const board = await runner.call('board');
        const projects = Object.fromEntries(Object.values(board.projects).map(project => [project.name, project.agentLimit]));
        return { user: board.projectAgentLimitDefault, site: projects.site, tool: projects.tool };
      };
      const retained = { user: 3, site: { folder: 1 }, tool: {} };
      const previous = await runner.health();
      assert.ok(previous, 'the runner remains available after VS Code closes');
      assert.deepEqual(await limits(), retained);
      await stopRunner();
      const restarted = await runner.start();
      assert.notEqual(restarted.pid, previous.pid);
      assert.deepEqual(await limits(), retained, 'the runner preserved the project limits with VS Code closed');
      console.log('Project limits persisted after the editor closed and the runner restarted');
    }
    if (smoke && updatePackage) {
      const previous = await runner.health();
      if (!previous) throw new Error('The installed runner did not stay running after VS Code closed.');
      const socket = previous.pid ? '' : await legacySocketIdentity(await runner.endpoint());
      const staleExtensions = path.join(root, 'stale-extensions');
      await fs.cp(extensions, staleExtensions, { recursive: true });
      install(updatePackage, smokeProfile);
      assert.deepEqual(await runner.health(), previous, 'the previous runner is still serving after the VSIX installation');

      const profiles = ['profile-packageSmoke', 'profile-packagePeer'];
      const observed = profile => path.join(root, `${profile}-runtime.json`);
      const peers = await Promise.allSettled(profiles.map(profile => runWindow('packageSmoke', first, {
        profile, upgrade: { previous, output: observed(profile) }
      })));
      for (const peer of peers) if (peer.status === 'rejected') throw peer.reason;
      const [updated, peer] = await Promise.all(profiles.map(async profile => JSON.parse(await fs.readFile(observed(profile), 'utf8'))));
      assert.deepEqual(updated, peer, 'two VS Code windows connected to the same replacement');
      if (previous.pid) assert.equal(processRunning(previous.pid), false, 'the previous runner exited');
      else assert.notEqual(await legacySocketIdentity(await runner.endpoint()), socket, 'the prior runner socket was replaced');
      console.log(`Two upgraded windows shared runner ${updated.version} (PID ${updated.pid}), replacing ${previous.version}`);

      await runWindow('packageSmoke', first, { upgrade: { previous, expected: updated } });
      await runWindow('packageSmoke', first, { profile: 'profile-packageStale', extensionsDir: staleExtensions,
        upgrade: { previous, expected: updated, stale: true } });
    }

    async function runWindow(scope, folder, { profile = `profile-${sharedProfile || scope}`,
      extensionsDir = extensions, upgrade } = {}) {
      console.log(`Testing VS Code ${scope} window`);
      const userData = path.join(root, profile);
      await fs.mkdir(path.join(userData, 'User'), { recursive: true });
      if (scope !== 'reviewWorktree' && (!upgrade || profile !== 'profile-packageSmoke')) {
        await fs.writeFile(path.join(userData, 'User', 'settings.json'), JSON.stringify({
          'agentDashboard.codexExecutable': codexExecutable,
          'agentDashboard.claudeExecutable': claude,
          ...(planningChat && { 'agentDashboard.openCodexSessionsIn': 'terminal' }),
          ...(reviewRecovery && { 'agentDashboard.requireReviewOfFinishedWork': false }),
          'workbench.startupEditor': 'none', 'telemetry.telemetryLevel': 'off', 'window.restoreWindows': 'none', 'window.title': '${rootPath}',
          'files.simpleDialog.enable': true,
          'git.openRepositoryInParentFolders': 'never',
          ...((launcher || reviewPolicy || reviewRecovery || planReview || projectComplete || openPlan) && { 'chat.disableAIFeatures': true }),
          ...((useSidebarFixture || reviewPolicy) && { 'extensions.autoUpdate': false, 'extensions.autoCheckUpdates': false }),
          ...(useSidebarFixture && {
            'chatgpt.cliExecutable': path.join(await fs.realpath(dataDir), 'bin', 'codex-sidebar'),
            'extensions.confirmedUriHandlerExtensionIds': ['openai.chatgpt'] }),
          ...(chatIntake && { 'extensions.confirmedUriHandlerExtensionIds': ['local-agent-tools.agent-dashboard'] }),
          ...(claudeSessions && {
            'extensions.autoUpdate': false, 'extensions.autoCheckUpdates': false, 'chat.disableAIFeatures': true,
            'extensions.confirmedUriHandlerExtensionIds': ['anthropic.claude-code'],
            'claudeCode.disableLoginPrompt': true, 'claudeCode.promptSuggestions': false, 'claudeCode.continueAfterReload': false
          }),
          ...((planningChat || planReview || reviewRecovery) && { 'window.dialogStyle': 'custom' })
        }));
      }
      let updatedVersion = '';
      let previousPID = '';
      if (scope === 'masterWithFolder') {
        await fs.writeFile(master, JSON.stringify({ folders: [{ path: first }] }));
        if (updatePackage) {
          const previous = await runner.health();
          assert.ok(previous, 'the previous runner is available before installing the update');
          previousPID = String(previous.pid || 0);
          install(updatePackage);
          assert.deepEqual(await runner.health(), previous);
          updatedVersion = JSON.parse(execFileSync('unzip', ['-p', updatePackage, 'extension/package.json'], { encoding: 'utf8' })).version;
        }
      }
      const launchArgs = [folder, '--user-data-dir', userData, '--extensions-dir', extensionsDir, '--skip-welcome', '--disable-workspace-trust'];
      if (launcher || planReview || openPlan) launchArgs.push('--disable-extension', 'GitHub.copilot-chat');
      const env = { ...common, AGENT_DASHBOARD_TEST_SCOPE: scope, AGENT_DASHBOARD_TEST_WINDOW: folder,
        AGENT_DASHBOARD_TEST_UPDATED_VERSION: updatedVersion, AGENT_DASHBOARD_TEST_PREVIOUS_PID: previousPID };
      if (scope === 'chatIntake') env.AGENT_DASHBOARD_TEST_PROFILE = userData;
      if (scope === 'planningChat') env.AGENT_DASHBOARD_TEST_PLANNING_RESUME = path.join(root, 'planning-resume.jsonl');
      if (reviewRecovery) env.AGENT_DASHBOARD_TEST_REVIEW_RESUME = path.join(root, 'review-resume.jsonl');
      if (claudeSessions) Object.assign(env, {
        AGENT_DASHBOARD_TEST_CLAUDE_NATIVE: claudePackage ? '1' : '', CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: '1',
        ANTHROPIC_BASE_URL: 'http://127.0.0.1:1', ANTHROPIC_API_KEY: '', ANTHROPIC_AUTH_TOKEN: '', CLAUDE_CODE_OAUTH_TOKEN: ''
      });
      if (scope === 'packageSmoke') {
        env.PATH = runtimePath;
        env.AGENT_DASHBOARD_TEST_PACKAGE_UPGRADE = JSON.stringify(upgrade || null);
        env.AGENT_DASHBOARD_TEST_UPGRADE_STATE = updatePackage ? upgradeState : '';
      }
      if (['launcher', 'chatIntake', 'workerInput', 'planningChat', 'claudeSessions', 'projectRun', 'projectRunReopen', 'projectComplete', 'projectAgentLimit',
        'projectActivity', 'planReview', 'openPlan', 'master', 'project', 'masterWithFolder', 'reviewMaster', 'reviewWorktree', 'reviewRecovery',
        'reviewRecoveryReopen'].includes(scope)) {
        const port = await loopbackPort();
        launchArgs.push('--remote-debugging-address=127.0.0.1', `--remote-debugging-port=${port}`);
        env.AGENT_DASHBOARD_TEST_UI_PORT = String(port);
      }
      if (scope === 'reviewRecoveryReopen') {
        // VS Code suppresses modal prompts in extension-test windows. Drive a normal workbench for this phase.
        const { verifyReviewerWindowReopen, until } = require('./workbench');
        const runtime = await runner.health();
        assert.ok(runtime, 'the review runner stays connected after the editor closes');
        const app = spawn(vscodeExecutablePath, [...launchArgs, '--shared-data-dir', path.join(userData, 'shared-data'),
          '--no-sandbox', '--disable-updates', '--skip-release-notes',
          `--extensionDevelopmentPath=${sidebarFixture}`], { env: { ...process.env, ...env }, stdio: 'inherit' });
        const exited = once(app, 'exit');
        const port = env.AGENT_DASHBOARD_TEST_UI_PORT;
        const verify = async () => {
          await until(() => fetch(`http://127.0.0.1:${port}/json/version`).then(response => response.ok, () => false),
            'the reopened workbench did not start', 225);
          await verifyReviewerWindowReopen(runner, first, second, runtime.codexSocket, port, env.AGENT_DASHBOARD_TEST_REVIEW_RESUME);
        };
        try {
          await Promise.race([verify(), exited.then(([code, signal]) => {
            throw new Error(`The reopened workbench exited during testing with ${code ?? signal}`);
          })]);
        } finally {
          if (app.exitCode === null && app.signalCode === null) app.kill();
          await exited;
        }
        return;
      }
      const developmentPaths = useSidebarFixture ? [extensionDevelopmentPath, sidebarFixture] : [extensionDevelopmentPath];
      if (windows) {
        // Pass paths directly to the executable so cmd.exe never interprets them.
        const child = run(vscodeExecutablePath, [...launchArgs, '--disable-updates', '--skip-release-notes',
          ...developmentPaths.map(directory => `--extensionDevelopmentPath=${directory}`), '--extensionTestsPath', extensionTestsPath],
        { env: { ...process.env, ...env }, timeout: 120000 });
        child.child.stdout.pipe(process.stdout, { end: false });
        child.child.stderr.pipe(process.stderr, { end: false });
        await child;
      } else {
        await runTests({ vscodeExecutablePath, extensionDevelopmentPath: developmentPaths, extensionTestsPath, launchArgs, extensionTestsEnv: env });
      }
    }

    function install(filename, userData = path.join(root, 'installer')) {
      const args = ['--user-data-dir', userData, '--extensions-dir', extensions, '--install-extension', filename, '--no-sandbox', '--force'];
      if (!windows && !smoke) {
        execFileSync(resolveCliPathFromVSCodeExecutablePath(vscodeExecutablePath), args, { stdio: 'inherit' });
        return;
      }
      const executableDir = path.dirname(vscodeExecutablePath);
      const resources = process.platform === 'darwin' ? '../Resources' : 'resources';
      let cli = path.join(executableDir, resources, 'app', 'out', 'cli.js');
      if (windows) {
        const launcher = resolveCliPathFromVSCodeExecutablePath(vscodeExecutablePath);
        if (existsSync(launcher)) {
          // The Windows launcher identifies the active CLI in a versioned installation.
          const entry = /"%~dp0\.\.\\([^"\r\n]*resources\\app\\out\\cli\.js)"/i.exec(readFileSync(launcher, 'utf8'));
          if (entry) cli = path.join(executableDir, entry[1]);
        }
      }
      const env = { ...process.env, ELECTRON_RUN_AS_NODE: '1' };
      if (smoke) env.PATH = runtimePath;
      execFileSync(vscodeExecutablePath, [cli, ...args], { stdio: 'inherit', env });
    }
  } finally {
    try {
      await stopRunner();
    } finally {
      if (fixture) {
        fixture.kill();
        await fixtureExited;
      }
    }
    if (prior === undefined) delete process.env.AGENT_DASHBOARD_DATA_DIR;
    else process.env.AGENT_DASHBOARD_DATA_DIR = prior;
    if (electronAsNode !== undefined) process.env.ELECTRON_RUN_AS_NODE = electronAsNode;
    await fs.rm(root, { recursive: true, force: true });
  }

  async function preparePackageSmoke() {
    await fs.mkdir(claudeConfig);
    await fs.writeFile(path.join(claudeConfig, 'inventory.json'), '[]');
    execFileSync('go', ['build', '-o', claude, './test/fixtures/native-agent'], {
      cwd: sourcePath, env: { ...process.env, CGO_ENABLED: '0', GOARCH: process.arch === 'x64' ? 'amd64' : 'arm64' }
    });
    await fs.mkdir(first);
    git(first, ['init', '-b', 'main']);
    git(first, ['-c', 'user.name=Dashboard test', '-c', 'user.email=dashboard-test@example.invalid',
      '-c', 'commit.gpgsign=false', 'commit', '--allow-empty', '-m', 'Initialize project']);
    const gitBinary = execFileSync(windows ? 'where.exe' : 'which', [windows ? 'git.exe' : 'git'], { encoding: 'utf8' })
      .trim().split(/\r?\n/)[0];
    if (windows) return path.dirname(gitBinary);
    const runtimePath = path.join(root, 'runtime-bin');
    await fs.mkdir(runtimePath);
    await fs.symlink(gitBinary, path.join(runtimePath, 'git'));
    return runtimePath;
  }

  async function prepareWorkflow() {
    await fs.copyFile(path.join(__dirname, 'fixtures', 'claude.js'), claude);
    await fs.chmod(claude, 0o700);
    const unassigned = path.join(root, 'unassigned');
    const subfolder = path.join(first, 'docs');
    await fs.mkdir(unassigned);
    await fs.writeFile(claudeState, JSON.stringify([{
      id: 'outside', sessionId: 'outside-fixture', name: 'Outside test session', cwd: unassigned,
      kind: 'background', state: 'working', startedAt: Date.now()
    }, {
      sessionId: '36a3e04c-795e-4b7f-908b-0a8c7a864e42', name: 'Existing planning chat', cwd: subfolder,
      kind: 'interactive', status: 'idle', startedAt: Date.now(), repair: 'TEST-99 was a typo. TEST-01 has no prerequisite.'
    }, {
      sessionId: '6d7a1ef8-f05a-481a-aa30-7f81180bf57a', name: 'Tool planning chat', cwd: second,
      kind: 'interactive', status: 'idle', startedAt: Date.now(),
      acceptance: 'The CSV includes the agreed account and balance columns.',
      hold: 'Confirm the delivery time zone with operations.'
    }]));
    for (const directory of [first, second]) {
      await fs.mkdir(directory, { recursive: true });
      git(directory, ['init', '-b', 'main']);
      git(directory, ['config', 'user.name', 'Dashboard test']);
      git(directory, ['config', 'user.email', 'dashboard-test@example.invalid']);
      git(directory, ['-c', 'commit.gpgsign=false', 'commit', '--allow-empty', '-m', 'Initialize project']);
    }
    await fs.mkdir(subfolder);
    git(first, ['worktree', 'add', '-b', 'test/worktree', worktree]);
  }

  async function stopRunner() {
    await runner.stop();
  }
}

function git(cwd, args) {
  return execFileSync('git', args, { cwd, stdio: 'pipe' });
}

async function downloadDesktop() {
  const executable = await downloadAndUnzipVSCode('1.147.0');
  // test-electron 2.5.2 still returns the previous macOS executable name.
  return process.platform === 'darwin' ? path.join(path.dirname(executable), 'Code') : executable;
}

function loopbackPort() {
  return new Promise((resolve, reject) => {
    const listener = net.createServer();
    listener.once('error', reject);
    listener.listen(0, '127.0.0.1', () => {
      const { port } = listener.address();
      listener.close(error => error ? reject(error) : resolve(port));
    });
  });
}

async function onceSocket(socket) {
  for (let attempt = 0; attempt < 50; attempt++) {
    if (await fs.stat(socket).then(stat => stat.isSocket(), () => false)) return;
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  throw new Error('The Codex fixture did not listen on its socket');
}

main().catch(error => { console.error(error); process.exitCode = 1; });
