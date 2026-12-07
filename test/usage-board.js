'use strict';

const assert = require('node:assert/strict');
const path = require('node:path');
const { test } = require('node:test');
const { chromium } = require('playwright-core');

test('task and project usage includes attempts, keeps cost units, and shows missing data', async () => {
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE_PATH });
  try {
    const page = await browser.newPage({ locale: 'en-US' });
    const tasks = {
      done: { key: 'done', projectId: 'p', runId: 'done', status: 'done', spec: { id: 'ADE-01', title: 'Completed work' } },
      interrupted: { key: 'interrupted', projectId: 'p', runId: 'interrupted', status: 'review',
        reviewKind: 'interrupted', reason: 'Runner token limit reached', spec: { id: 'ADE-02', title: 'Interrupted work' } },
      imported: { key: 'imported', projectId: 'p', runId: 'imported', source: 'imported', status: 'done', spec: { id: 'LOCAL-01', title: 'Imported work' } },
      other: { key: 'other', projectId: 'other', runId: 'other', status: 'done', spec: { id: 'OTHER-01', title: 'Other work' } }
    };
    const runs = {
      done: { id: 'done', taskKey: 'done', agent: 'codex', sessionId: 'completed-thread', tokensUsed: 1_234 },
      earlier: { id: 'earlier', created: 1, taskKey: 'interrupted', agent: 'codex', sessionId: 'earlier-thread', tokensUsed: 44,
        usage: { inputTokens: 40, cachedInputTokens: 0, outputTokens: 4, turnIds: { 'turn-1': true } } },
      interrupted: { id: 'interrupted', created: 2, taskKey: 'interrupted', agent: 'codex', sessionId: 'interrupted-thread', tokensUsed: 456,
        usage: { inputTokens: 400, cachedInputTokens: 125, outputTokens: 56, turnIds: { 'turn-1': true, 'turn-2': true },
          costs: [{ amountMicros: 125_000, unit: 'USD' }, { amountMicros: 99_000, unit: 'USD', estimated: true },
            { amountMicros: 2_500_000, unit: 'credits', estimated: true }] } },
      imported: { id: 'imported', taskKey: 'imported', agent: 'codex', sessionId: 'outside-thread', imported: true },
      earlierImport: { id: 'earlierImport', taskKey: 'imported', agent: 'codex', sessionId: 'outside-thread', imported: true, tokensUsed: 999 },
      other: { id: 'other', taskKey: 'other', agent: 'codex', sessionId: 'other-thread', tokensUsed: 9000 }
    };
    const fixture = {
      tasks, runs, projects: { p: { id: 'p', name: 'Project', defaultAgent: 'codex' },
        other: { id: 'other', name: 'Other Project', defaultAgent: 'codex' } }, sessions: {}, blocked: {},
      settings: { maxConcurrent: 1, tokenLimit: 100 }, budgetTokensUsed: 0, running: 0, waiting: 0, available: 1
    };
    await loadBoard(page, fixture);
    const projectUsage = page.locator('.lane-header').filter({ has: page.getByRole('button', { name: 'Project', exact: true }) }).locator('.lane-usage');
    const expected = '1,734 recorded tokens · Codex 0.125 USD · Codex estimated 2.5 credits · Some token usage unavailable · Some costs unavailable';
    await projectUsage.waitFor();
    assert.equal(await projectUsage.textContent(), expected);
    await page.evaluate(state => window.dispatchEvent(new MessageEvent('message', { data: { type: 'board', state } })), fixture);
    assert.equal(await projectUsage.textContent(), expected);

    const projectPage = await browser.newPage({ locale: 'en-US' });
    await loadBoard(projectPage, fixture, 'p');
    await projectPage.locator('.lane-usage').waitFor();
    assert.equal(await projectPage.locator('.lane-usage').textContent(), expected);
    await projectPage.close();

    const done = page.locator('.column.done .card').filter({ hasText: 'Completed work' });
    await done.getByText('1,234 tokens', { exact: true }).waitFor();
    await done.getByRole('button', { name: 'Details' }).click();
    const completedDetails = page.getByRole('dialog', { name: 'Completed work' });
    await completedDetails.getByText('Partial usage. Some token or turn details are unavailable.').waitFor();
    await completedDetails.getByRole('button', { name: 'Close details' }).click();

    const interrupted = page.locator('.column.review .card');
    await interrupted.getByText('500 tokens', { exact: true }).waitFor();
    await interrupted.getByText('0.125 USD', { exact: true }).waitFor();
    await interrupted.getByText('Est. 2.5 credits', { exact: true }).waitFor();
    assert.equal(await interrupted.getByText('Est. 0.099 USD', { exact: true }).count(), 0);
    assert.equal(await interrupted.locator('.card-note').textContent(), 'Runner token limit reached');
    await interrupted.getByRole('button', { name: 'Review', exact: true }).click();
    const interruptedDetails = page.getByRole('dialog', { name: 'Interrupted work' });
    await interruptedDetails.getByText('Attempt 1 · Codex · 1 recorded turn', { exact: true }).waitFor();
    await interruptedDetails.getByText('44 tokens · Input 40 · Cached input 0 · Output 4', { exact: true }).waitFor();
    await interruptedDetails.getByText('Cost unavailable.', { exact: true }).waitFor();
    await interruptedDetails.getByText('Attempt 2 · Codex · 2 recorded turns', { exact: true }).waitFor();
    await interruptedDetails.getByText('456 tokens · Input 400 · Cached input 125 · Output 56', { exact: true }).waitFor();
    await interruptedDetails.getByText('Reported cost 0.125 USD', { exact: true }).waitFor();
    await interruptedDetails.getByText('Estimated cost 2.5 credits', { exact: true }).waitFor();
    await interruptedDetails.getByRole('button', { name: 'Close details' }).click();

    const imported = page.locator('.column.done .card').filter({ hasText: 'Imported work' });
    assert.doesNotMatch(await imported.textContent(), /\btokens\b/);
    await imported.getByRole('button', { name: 'Details' }).click();
    await page.getByRole('dialog', { name: 'Imported work' }).getByText('Usage unavailable for this imported session.').first().waitFor();
  } finally {
    await browser.close();
  }
});

async function loadBoard(page, fixture, projectId = '') {
  await page.setContent(`<body data-project-id="${projectId}"><div id="board"></div><div id="drawer" hidden></div><div id="notice"></div></body>`);
  await page.addStyleTag({ path: path.join(__dirname, '../media/board.css') });
  await page.evaluate(state => {
    window.acquireVsCodeApi = () => ({
      getState() {}, setState() {},
      postMessage(message) {
        if (message.type === 'ready') window.postMessage({ type: 'board', state }, '*');
        if (message.type === 'details') {
          const task = state.tasks[message.taskKey];
          window.postMessage({ type: 'details', open: true, key: task.key, task, run: state.runs[task.runId], details: {} }, '*');
        }
      }
    });
  }, fixture);
  await page.addScriptTag({ path: path.join(__dirname, '../media/board.js') });
}
