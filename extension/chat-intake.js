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
    if (target !== this.target) return 'conflict';
    const installed = await fs.readFile(this.manifest, 'utf8').catch(error => {
      if (error.code !== 'ENOENT') throw error;
    });
    return installed === await fs.readFile(this.source, 'utf8') ? 'enabled' : 'needs repair';
  }

  async enable() {
    const status = await this.status();
    if (status === 'enabled') return;
    if (status === 'conflict') throw new Error(`A separate skill already uses ${this.link}.`);
    if (status === 'disabled') {
      await fs.mkdir(path.dirname(this.link), { recursive: true });
      await fs.symlink(this.target, this.link, 'dir');
    }
    await fs.mkdir(this.target, { recursive: true, mode: 0o700 });
    const temporary = path.join(this.target, `.install-${crypto.randomUUID()}`);
    try {
      await fs.writeFile(temporary, await fs.readFile(this.source), { flag: 'wx', mode: 0o600 });
      await fs.rename(temporary, this.manifest);
    } finally {
      await fs.rm(temporary, { force: true });
    }
  }

  async disable() {
    const status = await this.status();
    if (status === 'conflict') throw new Error(`A separate skill already uses ${this.link}.`);
    await fs.rm(this.manifest, { force: true });
    if (status !== 'disabled') await fs.unlink(this.link);
  }
}

module.exports = { CodexChatIntake };
