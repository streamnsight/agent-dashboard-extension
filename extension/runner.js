'use strict';

const fs = require('node:fs/promises');
const path = require('node:path');
const os = require('node:os');
const http = require('node:http');
const crypto = require('node:crypto');
const { spawn } = require('node:child_process');

function socketPath(directory) {
  const direct = path.join(directory, 'runner.sock');
  if (Buffer.byteLength(direct) < 100) return direct;
  const hash = crypto.createHash('sha256').update(directory).digest('hex').slice(0, 20);
  return path.join('/tmp', `agent-dashboard-${process.getuid()}-${hash}`, 'runner.sock');
}

class Runner {
  constructor(extensionPath, configuredAgents) {
    this.extensionPath = extensionPath;
    this.configuredAgents = configuredAgents;
    this.dataDir = process.env.AGENT_DASHBOARD_DATA_DIR || path.join(os.homedir(), 'Library', 'Application Support', 'Agent Dashboard');
  }

  async endpoint() {
    const directory = await fs.realpath(this.dataDir).catch(() => this.dataDir);
    return socketPath(directory);
  }

  async call(action, parameters = {}, timeout = 50000) {
    const socket = await this.endpoint();
    const body = JSON.stringify({ ...parameters, action });
    return new Promise((resolve, reject) => {
      const request = http.request({
        socketPath: socket, path: '/rpc', method: 'POST',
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

  planningRequestPath(directory) {
    const key = crypto.createHash('sha256').update(directory).digest('hex');
    return path.join(this.dataDir, 'planning-open', `${key}.json`);
  }

  async queuePlanningOpen(directory, request) {
    const filename = this.planningRequestPath(directory);
    const temporary = `${filename}.${crypto.randomUUID()}`;
    await fs.mkdir(path.dirname(filename), { recursive: true, mode: 0o700 });
    try {
      await fs.writeFile(temporary, JSON.stringify({ ...request, expires: Date.now() + 120000 }), { flag: 'wx', mode: 0o600 });
      await fs.rename(temporary, filename);
    } finally {
      await fs.rm(temporary, { force: true });
    }
  }

  async takePlanningOpen(directory) {
    const filename = this.planningRequestPath(directory);
    const claimed = `${filename}.${crypto.randomUUID()}`;
    // Claim the request before reading so only one extension host can launch it.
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
    if (this.startup) return this.startup;
    this.startup = this.launch();
    try { return await this.startup; } finally { this.startup = null; }
  }

  async launch() {
    const current = await this.health();
    if (current) return current;
    if (process.platform !== 'darwin' || process.arch !== 'arm64') {
      throw new Error('This Agent Dashboard VSIX runs on Apple silicon macOS.');
    }
    const directory = path.dirname(await this.workspaceFile());
    const target = await this.installBundledRunner(directory);
    const logs = path.join(directory, 'logs');
    await fs.mkdir(logs, { recursive: true, mode: 0o700 });

    const args = ['serve', '--data-dir', directory];
    for (const [agent, executable] of Object.entries(this.configuredAgents())) {
      if (executable) args.push(`--${agent}`, executable);
    }
    const log = await fs.open(path.join(logs, 'runner.log'), 'a', 0o600);
    let error;
    try {
      const child = spawn(target, args, { detached: true, stdio: ['ignore', log.fd, log.fd] });
      child.once('error', failure => { error = failure; });
      child.unref();
    } finally {
      await log.close();
    }
    for (let attempt = 0; attempt < 35; attempt++) {
      if (error) throw error;
      const started = await this.health();
      if (started) return started;
      await new Promise(resolve => setTimeout(resolve, 150));
    }
    throw new Error(`The runner could not start. See ${path.join(logs, 'runner.log')}.`);
  }

  async installBundledRunner(directory) {
    const binDir = path.join(directory, 'bin');
    await fs.mkdir(binDir, { recursive: true, mode: 0o700 });
    const target = path.join(binDir, 'agent-dashboard-runner');
    const temporary = `${target}.${crypto.randomUUID()}`;
    try {
      await fs.copyFile(path.join(this.extensionPath, 'dist', 'agent-dashboard-runner'), temporary);
      await fs.chmod(temporary, 0o700);
      await fs.rename(temporary, target);
    } finally {
      await fs.rm(temporary, { force: true });
    }
    return target;
  }
}

module.exports = { Runner, socketPath };
