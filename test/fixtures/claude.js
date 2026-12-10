#!/usr/bin/env node
// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const fs = require('node:fs');
const path = require('node:path');
const { execFileSync } = require('node:child_process');
const { randomUUID } = require('node:crypto');

const stateFile = process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE;
if (!stateFile) throw new Error('The Claude test fixture requires an isolated state file.');
const scope = process.env.AGENT_DASHBOARD_TEST_SCOPE;
const planningTitle = 'Test planning chat';
const args = process.argv[2] === '--setting-sources' ? process.argv.slice(4) : process.argv.slice(2);
const planningAction = args[0] === '--session-id' ? 'started' : args[0] === '--resume' ? 'resumed' : '';
const planningTerminal = planningAction && !args.includes('--print');
if (planningTerminal) {
  process.on('exit', code => {
    if (code !== 0) {
      fs.writeFileSync(`${stateFile}.planning-${planningAction}-error`, `The Planning Chat terminal exited (exit code ${code}).`);
    }
  });
}
if (args[0] === '--version') {
  console.log('2.1.337 (Claude Code fixture)');
} else if (args[0] === 'auth' && args[1] === 'status') {
  console.log(JSON.stringify({ loggedIn: true, authMethod: 'claude.ai', apiProvider: 'firstParty', subscriptionType: 'max' }));
} else if (args[0] === 'agents') {
  // A quick Planning Chat exit can leave a saved transcript without an Agent View row.
  const sessions = inventory();
  console.log(JSON.stringify(scope === 'claudeSessions' ? sessions.filter(session => session.name !== planningTitle) : sessions));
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
  const verificationOnly = name.includes('AUTO-02');
  if (verificationOnly) {
    if (fs.readFileSync(path.join(cwd, 'verified.txt'), 'utf8') !== 'completed by the Claude fixture\n') {
      throw new Error('The dependent checkout is missing the accepted result.');
    }
  } else {
    fs.writeFileSync(path.join(cwd, 'verified.txt'), 'completed by the Claude fixture\n');
    execFileSync('git', ['add', 'verified.txt'], { cwd });
    execFileSync('git', ['commit', '-m', 'Complete fixture task'], { cwd });
  }
  const state = ['projectRun', 'projectActivity', 'claudeSessions'].includes(scope) ? 'working' : 'done';
  const session = { id, sessionId, name, cwd, kind: 'background', state, startedAt: Date.now() };
  if (/\b(?:AUTO-01|AUTO-02|HUM-01|MAN-01)\b/.test(name)) {
    const prefix = 'Dashboard verification: ';
    const prompt = args.at(-1);
    const binding = JSON.parse(prompt.split('\n').find(line => line.startsWith(prefix)).slice(prefix.length));
    const commit = execFileSync('git', ['rev-parse', 'HEAD'], { cwd, encoding: 'utf8' }).trim();
    execFileSync('git', ['diff', '--exit-code', 'HEAD', '--'], { cwd });
    session.completion = { runId: binding.runId, definition: binding.definition, commit,
      tests: [{ command: 'git diff --exit-code HEAD --', status: 'passed', detail: 'The checkout matches the verified commit.' }],
      criteria: [{ status: 'passed', detail: 'Read the expected contents of verified.txt.' }] };
    if (verificationOnly) session.completion.deliverable = 'Verified the prerequisite file in the successor checkout.';
    const response = /\b(?:AUTO-01|HUM-01)\b/.test(name) ?
      'Which fixture result should be integrated?\n[[dashboard:needs-input]]' :
      `## Handoff\nThe fixture checked verified.txt.\n\n${prefix}${JSON.stringify(session.completion)}`;
    const project = path.join(process.env.CLAUDE_CONFIG_DIR, 'projects', cwd.replace(/[^A-Za-z0-9]/g, '-'));
    fs.mkdirSync(project, { recursive: true });
    fs.writeFileSync(path.join(project, `${sessionId}.jsonl`), JSON.stringify({
      type: 'assistant', sessionId, message: { content: response }
    }) + '\n');
  }
  sessions.push(session);
  saveInventory(sessions);
  console.log(`backgrounded · ${id} · ${name}\n  claude attach ${id}    open in this terminal`);
} else if (args[0] === '--session-id') {
  const sessionId = args[1];
  const cwd = fs.realpathSync(process.cwd());
  const sessions = inventory();
  if (sessions.some(session => session.sessionId === sessionId)) throw new Error('A saved planning session was started again.');
  const append = args.indexOf('--append-system-prompt');
  const instructions = append < 0 ? undefined : args[append + 1];
  sessions.push({ sessionId, cwd, name: planningTitle, kind: 'interactive', status: 'idle', startedAt: Date.now() });
  appendPlanningRecord(sessionId, cwd, { type: 'system', subtype: 'local_command', content: 'Session renamed' });
  saveInventory(sessions);
  fs.writeFileSync(stateFile + '.planning-started', JSON.stringify({ sessionId, cwd, instructions }));
} else if (args[0] === '--resume') {
  if (planningTerminal && fs.existsSync(stateFile + '.planning-fail-resume')) process.exit(23);
  const sessions = inventory();
  const sessionId = args[1];
  const session = sessions.find(entry => entry.sessionId === sessionId);
  const cwd = fs.realpathSync(process.cwd());
  if (!session && (args.includes('--print') || !fs.existsSync(planningTranscript(sessionId, cwd)))) {
    throw new Error('The Claude chat ID and its saved transcript are missing.');
  }
  const append = args.indexOf('--append-system-prompt');
  const instructions = append < 0 ? undefined : args[append + 1];
  if (instructions && session && session.name !== planningTitle) {
    throw new Error('An adopted chat should use its own instructions.');
  }
  fs.writeFileSync(stateFile + '.planning-resumed', JSON.stringify({ sessionId, cwd, instructions }));
  if (args.includes('--print')) {
    const request = fs.readFileSync(0, 'utf8');
    if (request === 'Plan a sample task for this test project.') {
      const destination = /^Use (".+") as the project plan\.$/m.exec(instructions || '');
      if (!destination || !instructions.includes('What would you like this project to accomplish?')) {
        throw new Error('The planning chat needs its registered plan path and opening question.');
      }
      fs.writeFileSync(JSON.parse(destination[1]), '# Test project\n\n## Tasks\n\n### TEST-01 Sample task\n\nDraft text.\n\n#### Acceptance criteria\n\n- The test passes.\n');
      session.brief = request;
      appendPlanningRecord(sessionId, cwd, { type: 'assistant', message: { id: 'msg_planning_fixture', model: 'claude-sonnet-4-6', content: 'Draft saved.' } });
      saveInventory(sessions);
    } else {
      draftPlan(session, request);
    }
  }
} else {
  throw new Error('Unexpected command in the Claude test fixture.');
}

function appendPlanningRecord(sessionId, cwd, record) {
  const transcript = planningTranscript(sessionId, cwd);
  fs.mkdirSync(path.dirname(transcript), { recursive: true });
  fs.appendFileSync(transcript, JSON.stringify({ sessionId, ...record }) + '\n');
}

function planningTranscript(sessionId, cwd) {
  const bucket = process.env.CLAUDE_CODE_PROJECT_DIR_NAME || cwd.replace(/[^A-Za-z0-9]/g, '-');
  return path.join(process.env.CLAUDE_CONFIG_DIR, 'projects', bucket, `${sessionId}.jsonl`);
}

function draftPlan(session, request) {
  const destination = /^Use (".+") as the project plan\.$/m.exec(request);
  if (!destination || !request.includes('relevant local planning documents') || !request.includes('Edit only PLAN.md')) {
    throw new Error('The adoption request needs project sources and a draft scope.');
  }
  const plan = JSON.parse(destination[1]);
  const current = fs.readFileSync(plan, 'utf8');
  if (session.repair && request.includes('Prerequisite TEST-99 is missing from this plan.')) {
    const [, incorrect] = /^(TEST-\d+) was a typo/.exec(session.repair);
    fs.writeFileSync(plan, current.replace(`- Depends on: ${incorrect}\n\n`, ''));
    return;
  }
  if (session.acceptance && request.includes('Draft the empty task list')) {
    const roadmap = fs.readFileSync(path.join(path.dirname(plan), 'docs', 'ROADMAP.md'), 'utf8');
    const [heading, description, pending] = roadmap.trim().split('\n');
    if (current.includes(heading)) return;
    const base = current.startsWith('# Project plan\n\nDescribe the product') ? '# Tool plan\n\n## Tasks\n' : current;
    fs.writeFileSync(plan, `${base}\n${heading}\n\n${description}\n\nSource: docs/ROADMAP.md and the selected planning chat.\n\n#### Acceptance criteria\n\n- ${session.acceptance}\n\n${pending}\n\n- Hold: ${session.hold}\n`);
    return;
  }
  throw new Error('The selected chat has no fixture evidence for this request.');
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
