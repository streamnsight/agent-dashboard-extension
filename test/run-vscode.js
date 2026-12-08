'use strict';

const fs = require('node:fs/promises');
const path = require('node:path');
const net = require('node:net');
const { execFileSync } = require('node:child_process');
const { parseArgs } = require('node:util');
const { runTests, resolveCliPathFromVSCodeExecutablePath } = require('@vscode/test-electron');
const { Runner } = require('../extension/runner');

async function main() {
  const { values: { launcher, 'chat-intake': chatIntake }, positionals } = parseArgs({
    options: { launcher: { type: 'boolean' }, 'chat-intake': { type: 'boolean' } },
    allowPositionals: true
  });
  if ((launcher && chatIntake) || positionals.length > (launcher || chatIntake ? 1 : 2)) {
    throw new Error('Usage: test/run-vscode.js [--launcher | --chat-intake] [initial.vsix] [update.vsix for full workflow]');
  }
  const [initialPackage, updatePackage] = positionals.map(filename => path.resolve(filename));
  const root = await fs.mkdtemp('/tmp/agent-dashboard-vscode-');
  const sourcePath = path.resolve(__dirname, '..');
  const extensionDevelopmentPath = initialPackage ? path.join(root, 'test-driver') : sourcePath;
  const extensionTestsPath = path.join(__dirname, 'vscode.js');
  const dataDir = path.join(root, 'state');
  const master = path.join(dataDir, 'Dashboard.code-workspace');
  const first = path.join(root, 'site');
  const second = path.join(root, 'elsewhere', 'tool');
  const worktree = path.join(root, 'site-worktree');
  const vscodeExecutablePath = process.env.VSCODE_EXECUTABLE_PATH || '/Applications/Visual Studio Code.app/Contents/MacOS/Code';
  const extensions = path.join(root, 'extensions');
  const claude = path.join(root, 'claude-fixture');
  const claudeState = path.join(root, 'claude-state.json');
  const prior = process.env.AGENT_DASHBOARD_DATA_DIR;
  const electronAsNode = process.env.ELECTRON_RUN_AS_NODE;
  delete process.env.ELECTRON_RUN_AS_NODE;
  process.env.AGENT_DASHBOARD_DATA_DIR = dataDir;
  const runner = new Runner(sourcePath, () => ({}));
  try {
    await fs.mkdir(dataDir, { recursive: true });
    await fs.writeFile(master, '{"folders":[]}');
    if (initialPackage) {
      await fs.mkdir(extensionDevelopmentPath);
      await fs.writeFile(path.join(extensionDevelopmentPath, 'package.json'), JSON.stringify({
        name: 'agent-dashboard-test-driver', publisher: 'local-agent-tools', version: '0.0.1', engines: { vscode: '^1.96.0' }, main: 'index.js'
      }));
      await fs.writeFile(path.join(extensionDevelopmentPath, 'index.js'), 'exports.activate = () => {};\n');
      install(initialPackage);
    }
    if (launcher) {
      await fs.mkdir(first);
      await fs.writeFile(path.join(first, 'PLAN.md'), '# Launcher smoke test\n');
    } else {
      await prepareWorkflow();
    }
    const smoke = launcher ? [['launcher', first]] : [['chatIntake', master]];
    const windows = launcher || chatIntake ? smoke :
      [['master', master], ['project', first], ['worktree', worktree], ['masterWithFolder', master]];
    const common = { AGENT_DASHBOARD_DATA_DIR: dataDir, AGENT_DASHBOARD_TEST_FIRST: first, AGENT_DASHBOARD_TEST_SECOND: second,
      AGENT_DASHBOARD_TEST_CLAUDE_STATE: claudeState, CLAUDE_CONFIG_DIR: path.join(root, 'claude-config'),
      CODEX_HOME: path.join(root, 'codex-config') };
    for (const [scope, folder] of windows) {
      console.log(`Testing VS Code ${scope} window`);
      const userData = path.join(root, `profile-${scope}`);
      await fs.mkdir(path.join(userData, 'User'), { recursive: true });
      await fs.writeFile(path.join(userData, 'User', 'settings.json'), JSON.stringify({
        'agentDashboard.codexExecutable': path.join(root, 'no-codex'),
        'agentDashboard.claudeExecutable': claude,
        'workbench.startupEditor': 'none', 'telemetry.telemetryLevel': 'off', 'window.restoreWindows': 'none', 'window.title': '${rootPath}',
        'files.simpleDialog.enable': true,
        'git.openRepositoryInParentFolders': 'never',
        ...(chatIntake && { 'extensions.confirmedUriHandlerExtensionIds': ['local-agent-tools.agent-dashboard'] })
      }));
      let updatedVersion = '';
      if (scope === 'masterWithFolder') {
        await fs.writeFile(master, JSON.stringify({ folders: [{ path: first }] }));
        if (updatePackage) {
          await stopRunner();
          install(updatePackage);
          updatedVersion = JSON.parse(execFileSync('unzip', ['-p', updatePackage, 'extension/package.json'], { encoding: 'utf8' })).version;
        }
      }
      const launchArgs = [folder, '--user-data-dir', userData, '--extensions-dir', extensions, '--skip-welcome', '--disable-workspace-trust'];
      const env = { ...common, AGENT_DASHBOARD_TEST_SCOPE: scope, AGENT_DASHBOARD_TEST_WINDOW: folder,
        AGENT_DASHBOARD_TEST_UPDATED_VERSION: updatedVersion, AGENT_DASHBOARD_TEST_PROFILE: userData };
      if (scope !== 'worktree') {
        const port = await loopbackPort();
        launchArgs.push('--remote-debugging-address=127.0.0.1', `--remote-debugging-port=${port}`);
        env.AGENT_DASHBOARD_TEST_UI_PORT = String(port);
      }
      await runTests({ vscodeExecutablePath, extensionDevelopmentPath, extensionTestsPath, launchArgs, extensionTestsEnv: env });
    }
  } finally {
    await stopRunner();
    if (prior === undefined) delete process.env.AGENT_DASHBOARD_DATA_DIR;
    else process.env.AGENT_DASHBOARD_DATA_DIR = prior;
    if (electronAsNode !== undefined) process.env.ELECTRON_RUN_AS_NODE = electronAsNode;
    await fs.rm(root, { recursive: true, force: true });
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

  function install(filename) {
    const cli = resolveCliPathFromVSCodeExecutablePath(vscodeExecutablePath);
    execFileSync(cli, ['--user-data-dir', path.join(root, 'installer'), '--extensions-dir', extensions, '--install-extension', filename, '--force'], { stdio: 'inherit' });
  }

  async function stopRunner() {
    if (await runner.health()) await runner.call('stop');
    for (let attempt = 0; attempt < 30 && await runner.health(); attempt++) await new Promise(resolve => setTimeout(resolve, 60));
  }
}

function git(cwd, args) {
  return execFileSync('git', args, { cwd, stdio: 'pipe' });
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

main().catch(error => { console.error(error); process.exitCode = 1; });
