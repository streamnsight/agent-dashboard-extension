// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { test } = require('node:test');
const { chromium } = require('playwright-core');
const { loadBoard } = require('./fixtures/board-webview');

test('review shows the current blocker and only offers approval for human review', async () => {
  const projects = { site: { id: 'site', name: 'Site', planningSession: 'planning' }, tool: { id: 'tool', name: 'Tool' } };
  const cards = [
    { key: 'git', projectId: 'site', title: 'Blocked integration', reason: 'Local edits block integration into pilot.', action: 'Open Worktree' },
    { key: 'signoff', projectId: 'site', title: 'Sign-off required', reason: 'Human sign-off required: repository policy', action: 'Approve' },
    { key: 'discovered', projectId: 'site', title: 'Discovered session', reason: 'Check the latest result from the original session', action: 'Ask Original Session' },
    { key: 'input', projectId: 'site', title: 'Needs a decision', reason: 'Which branch should I use?', action: 'Send Answers' },
    { key: 'planning', projectId: 'site', title: 'Planning decision', reason: 'Can I integrate this result?', action: 'Open Planning Chat' },
    { key: 'reviewer', projectId: 'tool', title: 'Reviewer decision', reason: 'Which fixture should I use?', action: 'Open Review Session' },
    { key: 'claude', projectId: 'tool', title: 'Claude result', reason: 'The dedicated reviewer is unavailable.', action: 'Approve' },
    { key: 'manual', projectId: 'tool', title: 'Manual review', reason: 'Final review is required by the VS Code setting', action: 'Approve' }
  ];
  const tasks = {}, runs = {}, blocked = {};
  for (const { key, projectId, title, reason } of cards) {
    tasks[key] = { key, projectId, runId: key, status: 'review', source: key === 'discovered' ? 'imported' : 'plan',
      reviewKind: key === 'input' ? 'input' : 'final', spec: { id: key, title } };
    runs[key] = { id: key, taskKey: key, agent: 'codex', worktree: '/worktree', sessionId: key, imported: key === 'discovered' };
    blocked[key] = reason;
  }
  const blocker = 'The latest response identifies no verified result.';
  runs.manual.projectReviews = [{ dedicated: true, status: 'manual', reason: blocked.manual, report: { commit: 'fixture-commit', summary: 'Independent review passed.',
    checks: [{ command: 'go test ./...', status: 'passed', detail: 'All packages passed.' }],
    criteria: [{ status: 'passed', detail: 'Verified the fixture requirement.' }] } }];
  runs.claude.agent = 'claude';
  runs.claude.projectReviews = [{ dedicated: true, status: 'stale', reason: 'The previous worker result changed.' }];
  const state = { projects, tasks, runs, blocked, automaticReview: { git: true, reviewer: true, claude: false }, reviewInPlanning: { planning: true },
    reviewerSessions: { reviewer: 'dedicated-review-thread' },
    sessions: { 'codex:planning': { status: 'idle', input: { question: blocked.planning } } },
    running: 0, waiting: 1, available: 1, settings: { maxConcurrent: 1 }, details: {
      discovered: { importedReview: { blocker, canPrepare: true } },
      input: { requests: [{ id: 'question', type: 'question', text: blocked.input,
        questions: [{ id: 'branch', text: blocked.input, options: ['pilot', 'main'] }] }] }
    } };

  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE_PATH });
  try {
    for (const scope of ['', 'site', 'tool']) {
      const page = await browser.newPage();
      await loadBoard(page, state, scope);
      for (const { key, projectId, title, reason, action } of cards.filter(card => !scope || card.projectId === scope)) {
        const card = page.locator('.column.review article.card').filter({ has: page.getByRole('button', { name: title, exact: true }) });
        await card.getByText(reason, { exact: true }).waitFor();
        await card.getByRole('button', { name: 'Review', exact: true }).click();
        const dialog = page.getByRole('dialog', { name: title });
        await dialog.getByText(key === 'discovered' ? blocker : reason, { exact: true }).first().waitFor();
        await dialog.getByRole('button', { name: action, exact: true }).waitFor();
        if (key === 'manual') {
          assert.equal(await dialog.getByText(reason, { exact: true }).count(), 1);
          await dialog.getByText('go test ./... · passed · All packages passed.').waitFor();
          await dialog.getByText('passed · Verified the fixture requirement.').waitFor();
        }
        assert.equal(await dialog.getByRole('button', { name: /^Approve/ }).count(), action === 'Approve' ? 1 : 0);
        await dialog.getByRole('button', { name: 'Close details' }).click();
      }
      await page.close();
    }
  } finally {
    await browser.close();
  }
});
