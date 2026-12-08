'use strict';

const crypto = require('node:crypto');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const { spawn } = require('node:child_process');

const target = `${process.platform}-${process.arch}`;
const supported = ['darwin-arm64', 'darwin-x64', 'linux-x64', 'win32-x64'].includes(target);
const executableName = process.platform === 'win32' ? 'agent-dashboard-runner.exe' : 'agent-dashboard-runner';
const codexBundle = {
  'darwin-arm64': 'macos-aarch64', 'darwin-x64': 'macos-x86_64', 'linux-x64': 'linux-x86_64'
}[target];

function dataDirectory() {
  const { AGENT_DASHBOARD_DATA_DIR, LOCALAPPDATA, XDG_DATA_HOME } = process.env;
  if (AGENT_DASHBOARD_DATA_DIR) return path.resolve(AGENT_DASHBOARD_DATA_DIR);
  if (process.platform === 'win32') {
    return path.join(LOCALAPPDATA || path.join(os.homedir(), 'AppData', 'Local'), 'Agent Dashboard');
  }
  if (process.platform === 'darwin') return path.join(os.homedir(), 'Library', 'Application Support', 'Agent Dashboard');
  const local = XDG_DATA_HOME && path.isAbsolute(XDG_DATA_HOME) ? XDG_DATA_HOME : path.join(os.homedir(), '.local', 'share');
  return path.join(local, 'agent-dashboard');
}

function socketPath(directory, mode = 0o700) {
  const direct = path.join(directory, 'runner.sock');
  if (Buffer.byteLength(direct) < 100 && (mode & 0o077) === 0) return direct;
  const hash = crypto.createHash('sha256').update(directory).digest('hex').slice(0, 20);
  return path.join('/tmp', `agent-dashboard-${process.getuid()}-${hash}`, 'runner.sock');
}

async function runnerEndpoint(dataDir) {
  if (process.platform === 'win32') {
    const pipe = await fs.readFile(path.join(dataDir, 'runner.endpoint'), 'utf8');
    if (!/^\\\\\.\\pipe\\agent-dashboard-[a-f0-9]{32}$/.test(pipe)) {
      throw new Error('The Agent Dashboard runner endpoint is unavailable.');
    }
    return pipe;
  }
  const directory = await fs.realpath(dataDir).catch(() => dataDir);
  const info = await fs.stat(directory).catch(() => null);
  return socketPath(directory, info?.mode);
}

async function installRunner(extensionPath, directory) {
  const binDir = path.join(directory, 'bin');
  await fs.mkdir(binDir, { recursive: true, mode: 0o700 });
  const bundled = path.join(extensionPath, 'dist', executableName);
  let target = path.join(binDir, executableName);
  const windows = process.platform === 'win32';
  if (windows) {
    // Windows keeps a running executable open. Publish each build at a
    // stable path so both windows can use it without replacing that file.
    const hash = crypto.createHash('sha256').update(await fs.readFile(bundled)).digest('hex');
    target = path.join(binDir, `agent-dashboard-runner-${hash}.exe`);
    if (await fs.access(target).then(() => true, () => false)) return target;
  }
  const temporary = `${target}.${crypto.randomUUID()}`;
  try {
    await fs.copyFile(bundled, temporary);
    if (!windows) await fs.chmod(temporary, 0o700);
    await fs.rename(temporary, target).catch(async error => {
      if (!windows || !await fs.access(target).then(() => true, () => false)) throw error;
    });
  } finally {
    await fs.rm(temporary, { force: true });
  }
  return target;
}

function spawnRunner(target, args, log) {
  const child = spawn(target, args, { detached: true, windowsHide: true, stdio: ['ignore', log, log] });
  child.unref();
  return child;
}

function processRunning(pid) {
  try {
    process.kill(pid, 0);
    return true;
  } catch (error) {
    if (error.code === 'ESRCH') return false;
    throw error;
  }
}

module.exports = {
  codexBundle, dataDirectory, executableName, installRunner, processRunning, runnerEndpoint, socketPath, spawnRunner, supported, target
};
