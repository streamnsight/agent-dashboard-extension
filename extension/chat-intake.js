// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const fs = require('node:fs/promises');
const crypto = require('node:crypto');
const os = require('node:os');
const path = require('node:path');

const skillName = 'agent-dashboard-intake';

class CodexChatIntake {
  constructor(extensionPath, dataDir) {
    const skills = process.env.CODEX_HOME ? path.join(process.env.CODEX_HOME, 'skills') : path.join(os.homedir(), '.agents', 'skills');
    this.link = path.join(skills, skillName);
    this.target = path.join(dataDir, 'skills', skillName);
    this.source = path.join(extensionPath, 'templates', 'skills', skillName, 'SKILL.md');
    this.manifest = path.join(this.target, 'SKILL.md');
    this.runnerFile = path.join(this.target, 'runner.json');
  }

  async status() {
    let target;
    try {
      target = await fs.readlink(this.link);
    } catch (error) {
      if (error.code === 'ENOENT') return 'disabled';
      if (error.code === 'EINVAL') return 'conflict';
      throw error;
    }
    if (path.toNamespacedPath(target) !== path.toNamespacedPath(this.target)) return 'conflict';
    try {
      const [installed, bundled, launch] = await Promise.all([
        fs.readFile(this.manifest, 'utf8'), fs.readFile(this.source, 'utf8'), fs.readFile(this.runnerFile, 'utf8')
      ]);
      const config = JSON.parse(launch);
      if (installed !== bundled || typeof config?.executable !== 'string' || typeof config.dataDir !== 'string' ||
          !path.isAbsolute(config.executable) || !path.isAbsolute(config.dataDir)) return 'needs repair';
      await fs.access(config.executable);
      return 'enabled';
    } catch (error) {
      if (error.code === 'ENOENT' || error instanceof SyntaxError) return 'needs repair';
      throw error;
    }
  }

  async enable(executable, dataDir) {
    const status = await this.status();
    if (status === 'conflict') throw new Error(`A separate skill already uses ${this.link}.`);
    if (status === 'disabled') {
      await fs.mkdir(path.dirname(this.link), { recursive: true });
      await fs.symlink(this.target, this.link, process.platform === 'win32' ? 'junction' : 'dir');
    }
    await fs.mkdir(this.target, { recursive: true, mode: 0o700 });
    const files = [[this.runnerFile, JSON.stringify({ executable, dataDir }, null, 2) + '\n'], [this.manifest, await fs.readFile(this.source)]];
    for (const [destination, contents] of files) {
      const temporary = path.join(this.target, `.install-${crypto.randomUUID()}`);
      try {
        await fs.writeFile(temporary, contents, { flag: 'wx', mode: 0o600 });
        await fs.rename(temporary, destination);
      } finally {
        await fs.rm(temporary, { force: true });
      }
    }
  }

  async disable() {
    const status = await this.status();
    if (status === 'conflict') throw new Error(`A separate skill already uses ${this.link}.`);
    await fs.rm(this.manifest, { force: true });
    await fs.rm(this.runnerFile, { force: true });
    if (status !== 'disabled') await fs.unlink(this.link);
  }
}

module.exports = { CodexChatIntake };
