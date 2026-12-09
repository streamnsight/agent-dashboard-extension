// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const { execFile } = require('node:child_process');
const crypto = require('node:crypto');
const fs = require('node:fs/promises');
const path = require('node:path');
const http = require('node:http');
const { promisify } = require('node:util');
const platform = require('./runner-platform');

const pause = ms => new Promise(resolve => setTimeout(resolve, ms));
const run = promisify(execFile);

function olderVersion(current, bundled) {
  // Dashboard releases use major.minor.patch. Leave unknown builds running.
  const parts = version => /^(\d+)\.(\d+)\.(\d+)$/.exec(version)?.slice(1).map(Number);
  const previous = parts(current);
  const next = parts(bundled);
  if (!previous || !next) return false;
  const changed = previous.findIndex((part, index) => part !== next[index]);
  return changed !== -1 && previous[changed] < next[changed];
}

class Runner {
  constructor(extensionPath, configuredAgents, bundledVersion) {
    this.extensionPath = extensionPath;
    this.configuredAgents = configuredAgents;
    this.bundledVersion = bundledVersion;
    this.dataDir = platform.dataDirectory();
  }

  endpoint() {
    return platform.runnerEndpoint(this.dataDir);
  }

  async call(action, parameters = {}, timeout = 50000) {
    const socket = await this.endpoint();
    const body = JSON.stringify({ ...parameters, action });
    return new Promise((resolve, reject) => {
      const request = http.request({
        socketPath: socket, path: '/rpc', method: 'POST', agent: false,
        headers: { 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(body) },
        timeout
      }, response => {
        let data = '';
        response.setEncoding('utf8');
        response.on('data', part => { data += part; });
        response.on('error', reject);
        response.on('end', () => {
          try {
            const result = JSON.parse(data);
            if (response.statusCode !== 200) throw new Error(result.error || 'Agent Dashboard runner request failed.');
            resolve(result);
          } catch (error) { reject(error); }
        });
      });
      request.on('error', reject);
      request.on('timeout', () => request.destroy(new Error('The Agent Dashboard runner did not respond in time.')));
      request.end(body);
    });
  }

  async health() {
    return this.call('health', {}, 1200).catch(() => null);
  }

  async workspaceFile() {
    await fs.mkdir(this.dataDir, { recursive: true, mode: 0o700 });
    const directory = await fs.realpath(this.dataDir);
    const file = path.join(directory, 'Dashboard.code-workspace');
    await fs.writeFile(file, '{\n  "folders": []\n}\n', { flag: 'wx', mode: 0o600 }).catch(error => {
      if (error.code !== 'EEXIST') throw error;
    });
    return file;
  }

  windowRequestPath(kind, directory) {
    const key = crypto.createHash('sha256').update(directory).digest('hex');
    return path.join(this.dataDir, `${kind}-open`, `${key}.json`);
  }

  async queueWindowOpen(kind, directory, request) {
    const filename = this.windowRequestPath(kind, directory);
    const temporary = `${filename}.${crypto.randomUUID()}`;
    await fs.mkdir(path.dirname(filename), { recursive: true, mode: 0o700 });
    try {
      await fs.writeFile(temporary, JSON.stringify({ ...request, expires: Date.now() + 120000 }), { flag: 'wx', mode: 0o600 });
      await fs.rename(temporary, filename);
    } finally {
      await fs.rm(temporary, { force: true });
    }
  }

  async takeWindowOpen(kind, directory) {
    const filename = this.windowRequestPath(kind, directory);
    const claimed = `${filename}.${crypto.randomUUID()}`;
    // Claim the request before reading so only one extension host can handle it.
    try {
      await fs.rename(filename, claimed);
    } catch (error) {
      if (error.code === 'ENOENT') return null;
      throw error;
    }
    try {
      const request = JSON.parse(await fs.readFile(claimed, 'utf8'));
      return request.expires > Date.now() ? request : null;
    } finally {
      await fs.rm(claimed, { force: true });
    }
  }

  async start() {
    return await this.reconnect() || this.connect(true);
  }

  reconnect() {
    return this.connect(false);
  }

  async connect(startIfStopped) {
    if (this.startup) return this.startup;
    this.startup = this.launch(startIfStopped);
    try { return await this.startup; } finally { this.startup = null; }
  }

  async stop() {
    await this.startup?.catch(() => {});
    if (!(await this.health())) return;
    const { pid } = await this.call('stop');
    for (let attempt = 0; attempt < 80; attempt++) {
      if (pid ? !platform.processRunning(pid) : !(await this.health())) return;
      await pause(125);
    }
    throw new Error('The Agent Dashboard runner is still shutting down.');
  }

  async launch(startIfStopped) {
    const current = await this.health();
    if (!current && !startIfStopped) return null;
    if (current && !olderVersion(current.version, this.bundledVersion)) return current;
    if (!platform.supported) {
      throw new Error(`Agent Dashboard has no runner for ${platform.target}.`);
    }
    let identity;
    if (current?.pid) {
      identity = `pid:${current.pid}`;
    } else if (current) {
      // Releases before 0.1.29 have no PID in health. Snapshot the socket around another health check.
      const socket = await this.endpoint();
      identity = await platform.legacySocketIdentity(socket);
      const observed = await this.health();
      if (observed?.version !== current.version || observed.pid || observed.dataDir !== current.dataDir ||
          await platform.legacySocketIdentity(socket) !== identity) {
        throw new Error('The previous runner changed before the upgrade could be prepared.');
      }
    }
    const directory = path.dirname(await this.workspaceFile());
    const target = await this.installBundledRunner(directory);
    if (this.bundledVersion) {
      const { stdout } = await run(target, ['--version'], { timeout: 5000, maxBuffer: 4096, windowsHide: true });
      if (stdout.trim() !== this.bundledVersion) {
        throw new Error(`The bundled runner reported version ${JSON.stringify(stdout.trim())}. Expected ${this.bundledVersion}.`);
      }
    }
    const logs = path.join(directory, 'logs');
    await fs.mkdir(logs, { recursive: true, mode: 0o700 });

    const args = ['serve', '--data-dir', directory];
    if (current) args.push('--replace-identity', identity, '--replace-version', current.version);
    const agents = current ? { codex: current.codex, claude: current.claude } : this.configuredAgents();
    for (const [agent, executable] of Object.entries(agents)) {
      if (executable) args.push(`--${agent}`, executable);
    }
    const log = await fs.open(path.join(logs, 'runner.log'), 'a', 0o600);
    let child, error;
    try {
      child = platform.spawnRunner(target, args, log.fd);
      child.once('error', failure => { error = failure; });
    } finally {
      await log.close();
    }
    const deadline = Date.now() + (current ? 20000 : 5250);
    do {
      const started = await this.health();
      const updatedByPeer = started?.pid !== child.pid && olderVersion(this.bundledVersion, started?.version);
      if (started?.pid > 0 && started.pid !== current?.pid && (!this.bundledVersion ||
          started.version === this.bundledVersion || updatedByPeer)) return started;
      if (error) throw error;
      await pause(150);
    } while (Date.now() < deadline);
    const problem = current ? `Could not switch the runner to ${this.bundledVersion}.` : 'The runner could not start.';
    throw new Error(`${problem} See ${path.join(logs, 'runner.log')}.`);
  }

  installBundledRunner(directory) {
    return platform.installRunner(this.extensionPath, directory);
  }
}

module.exports = { Runner };
