'use strict';

const assert = require('node:assert/strict');
const path = require('node:path');
const { test } = require('node:test');
const { chromium } = require('playwright-core');

test('task cards display saved tokens for completed and budget-interrupted runs', async () => {
  const browser = await chromium.launch({ executablePath: process.env.VSCODE_TEST_CHROMIUM_PATH });
  try {
    const page = await browser.newPage({ locale: 'en-US' });
    await page.setContent('<div id="board"></div><div id="drawer" hidden></div><div id="notice"></div>');
    await page.evaluate(() => {
      window.acquireVsCodeApi = () => ({ getState() {}, setState() {}, postMessage() {} });
    });
    await page.addScriptTag({ path: path.join(__dirname, '../media/board.js') });
    const tasks = {
      done: { key: 'done', projectId: 'p', runId: 'done', status: 'done', spec: { id: 'ADE-01', title: 'Completed work' } },
      interrupted: { key: 'interrupted', projectId: 'p', runId: 'interrupted', status: 'review',
        reviewKind: 'interrupted', reason: 'Runner token limit reached', spec: { id: 'ADE-02', title: 'Interrupted work' } }
    };
    const runs = {
      done: { taskKey: 'done', agent: 'codex', sessionId: 'completed-thread', tokensUsed: 1_234 },
      interrupted: { taskKey: 'interrupted', agent: 'codex', sessionId: 'interrupted-thread', tokensUsed: 456 }
    };
    await page.evaluate(state => window.postMessage({ type: 'board', state }, '*'), {
      tasks, runs, projects: { p: { id: 'p', name: 'Project', defaultAgent: 'codex' } }, sessions: {}, blocked: {},
      settings: { maxConcurrent: 1, tokenLimit: 100 }, budgetTokensUsed: 0
    });
    await page.locator('.column.done .card').getByText('1,234 tokens', { exact: true }).waitFor();
    const interrupted = page.locator('.column.review .card');
    await interrupted.getByText('456 tokens', { exact: true }).waitFor();
    assert.equal(await interrupted.locator('.card-note').textContent(), 'Runner token limit reached');
  } finally {
    await browser.close();
  }
});
