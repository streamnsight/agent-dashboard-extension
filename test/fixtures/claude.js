#!/usr/bin/env node
'use strict';

const fs = require('node:fs');
const path = require('node:path');
const { execFileSync } = require('node:child_process');
const { randomUUID } = require('node:crypto');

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
  console.log('Task completed.\nTests: fixture repository check passed.\n\n## Handoff\nAdded verified.txt. The repository check passed.');
} else if (args[0] === 'attach') {
  const session = inventory().find(job => job.id === args[1]);
  if (!session) throw new Error('The imported session ID does not match an Agent View entry.');
  fs.writeFileSync(stateFile + '.attached', JSON.stringify({ id: args[1], cwd: fs.realpathSync(process.cwd()) }));
  console.log(`Opened ${session.name}`);
} else if (args.includes('--bg')) {
  const cwd = fs.realpathSync(process.cwd());
  const worktrees = path.join(fs.realpathSync(path.dirname(stateFile)), 'state', 'worktrees') + path.sep;
  if (!cwd.startsWith(worktrees)) throw new Error('The test fixture received a checkout outside its sandbox.');
  const requestedId = args.indexOf('--session-id');
  // Older VSIX upgrade tests still use their original fixture behavior.
  const sessionId = requestedId === -1 ? randomUUID() : args[requestedId + 1];
  const name = args[args.indexOf('--name') + 1];
  const id = sessionId.slice(0, 8);
  const sessions = inventory();
  if (sessions.some(session => session.sessionId === sessionId)) throw new Error('The fixture session already exists.');
  fs.writeFileSync(path.join(cwd, 'verified.txt'), 'completed by the Claude fixture\n');
  execFileSync('git', ['add', 'verified.txt'], { cwd });
  execFileSync('git', ['commit', '-m', 'Complete fixture task'], { cwd });
  sessions.push({ id, sessionId, name, cwd, kind: 'background', state: 'done', startedAt: Date.now() });
  saveInventory(sessions);
  console.log(`backgrounded · ${id} · ${name}\n  claude attach ${id}    open in this terminal`);
} else if (args[0] === '--session-id') {
  const sessionId = args[1];
  const cwd = fs.realpathSync(process.cwd());
  const sessions = inventory();
  if (sessions.some(session => session.sessionId === sessionId)) throw new Error('A saved planning session was started again.');
  sessions.push({ sessionId, cwd, name: 'Test planning chat', kind: 'interactive', status: 'idle', startedAt: Date.now() });
  saveInventory(sessions);
  const append = args.indexOf('--append-system-prompt');
  const instructions = append < 0 ? undefined : args[append + 1];
  fs.writeFileSync(stateFile + '.planning-started', JSON.stringify({ sessionId, cwd, instructions }));
} else if (args[0] === '--resume') {
  if (!inventory().some(session => session.sessionId === args[1])) throw new Error('The planning chat ID is missing.');
  fs.writeFileSync(stateFile + '.planning-resumed', JSON.stringify({ sessionId: args[1], cwd: fs.realpathSync(process.cwd()) }));
} else {
  throw new Error('Unexpected command in the Claude test fixture.');
}

function inventory() {
  try { return JSON.parse(fs.readFileSync(stateFile, 'utf8')); }
  catch (error) { if (error.code !== 'ENOENT') throw error; return []; }
}

function saveInventory(sessions) {
  const temp = `${stateFile}.${process.pid}`;
  fs.writeFileSync(temp, JSON.stringify(sessions));
  fs.renameSync(temp, stateFile);
}
