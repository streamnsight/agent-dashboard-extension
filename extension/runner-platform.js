// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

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

async function legacySocketIdentity(socket) {
  const info = await fs.lstat(socket, { bigint: true });
  if (!info.isSocket()) throw new Error('The previous runner socket is unavailable.');
  return `socket:${info.dev}:${info.ino}:${info.mtimeNs}`;
}

async function installRunner(extensionPath, directory) {
  const binDir = path.join(directory, 'bin');
  await fs.mkdir(binDir, { recursive: true, mode: 0o700 });
  const bundled = path.join(extensionPath, 'dist', executableName);
  const contents = await fs.readFile(bundled);
  const hash = crypto.createHash('sha256').update(contents).digest('hex');
  // Keep previous binaries available to running processes and saved hooks.
  const windows = process.platform === 'win32';
  const target = path.join(binDir, `agent-dashboard-runner-${hash}${windows ? '.exe' : ''}`);
  const matchesBundle = () => fs.readFile(target).then(installed => installed.equals(contents), error => {
    if (error.code === 'ENOENT') return false;
    throw error;
  });
  if (await matchesBundle()) return target;
  const temporary = `${target}.${crypto.randomUUID()}`;
  try {
    await fs.writeFile(temporary, contents, { flag: 'wx', mode: 0o600 });
    if (!windows) await fs.chmod(temporary, 0o700);
    await fs.rename(temporary, target).catch(async error => {
      if (!windows || !await matchesBundle()) throw error;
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
  codexBundle, dataDirectory, executableName, installRunner, legacySocketIdentity, processRunning,
  runnerEndpoint, socketPath, spawnRunner, supported, target
};
