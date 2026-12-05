#!/usr/bin/env node
'use strict';

const fs = require('node:fs');
const path = require('node:path');
const { execFileSync } = require('node:child_process');

const stateFile = process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE;
if (!stateFile) throw new Error('The Claude test fixture requires an isolated state file.');
const args = process.argv[2] === '--setting-sources' ? process.argv.slice(4) : process.argv.slice(2);
if (args[0] === '--version') {
  console.log('2.1.337 (Claude Code fixture)');
} else if (args[0] === 'auth' && args[1] === 'status') {
  console.log(JSON.stringify({ loggedIn: true, authMethod: 'claude.ai', apiProvider: 'firstParty', subscriptionType: 'max' }));
} else if (args[0] === 'agents') {
  console.log(JSON.stringify(inventory()));
} else if (args[0] === 'logs') {
  console.log('Task completed.\nTests: fixture repository check passed.');
} else if (args.includes('--bg')) {
  const cwd = fs.realpathSync(process.cwd());
  const worktrees = path.join(fs.realpathSync(path.dirname(stateFile)), 'state', 'worktrees') + path.sep;
  if (!cwd.startsWith(worktrees)) throw new Error('The test fixture received a checkout outside its sandbox.');
  const sessionId = args[args.indexOf('--session-id') + 1];
  const name = args[args.indexOf('--name') + 1];
  const id = sessionId.slice(0, 8);
  const sessions = inventory();
  if (sessions.some(session => session.sessionId === sessionId)) throw new Error('The fixture session already exists.');
  fs.writeFileSync(path.join(cwd, 'verified.txt'), 'completed by the Claude fixture\n');
  execFileSync('git', ['add', 'verified.txt'], { cwd });
  execFileSync('git', ['commit', '-m', 'Complete fixture task'], { cwd });
  sessions.push({ id, sessionId, name, cwd, kind: 'background', state: 'done', startedAt: Date.now() });
  const temp = `${stateFile}.${process.pid}`;
  fs.writeFileSync(temp, JSON.stringify(sessions));
  fs.renameSync(temp, stateFile);
  console.log(`Started in the background. Reopen with claude attach ${id}`);
} else {
  throw new Error('Unexpected command in the Claude test fixture.');
}

function inventory() {
  try { return JSON.parse(fs.readFileSync(stateFile, 'utf8')); }
  catch (error) { if (error.code !== 'ENOENT') throw error; return []; }
}
