'use strict';

const fs = require('node:fs/promises');
const path = require('node:path');
const http = require('node:http');
const platform = require('./runner-platform');

const pause = ms => new Promise(resolve => setTimeout(resolve, ms));

class Runner {
  constructor(extensionPath, configuredAgents) {
    this.extensionPath = extensionPath;
    this.configuredAgents = configuredAgents;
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

  async start() {
    if (this.startup) return this.startup;
    this.startup = this.launch();
    try { return await this.startup; } finally { this.startup = null; }
  }

  async stop() {
    if (!(await this.health())) return;
    const { pid } = await this.call('stop');
    for (let attempt = 0; attempt < 80; attempt++) {
      if (pid ? !platform.processRunning(pid) : !(await this.health())) return;
      await pause(125);
    }
    throw new Error('The Agent Dashboard runner is still shutting down.');
  }

  async launch() {
    const current = await this.health();
    if (current) return current;
    if (!platform.supported) {
      throw new Error(`Agent Dashboard has no runner for ${platform.target}.`);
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
      const child = platform.spawnRunner(target, args, log.fd);
      child.once('error', failure => { error = failure; });
    } finally {
      await log.close();
    }
    for (let attempt = 0; attempt < 35; attempt++) {
      if (error) throw error;
      const started = await this.health();
      if (started) return started;
      await pause(150);
    }
    throw new Error(`The runner could not start. See ${path.join(logs, 'runner.log')}.`);
  }

  installBundledRunner(directory) {
    return platform.installRunner(this.extensionPath, directory);
  }
}

module.exports = { Runner };
