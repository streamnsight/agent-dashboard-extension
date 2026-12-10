// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { test } = require('node:test');
const { chromium } = require('playwright-core');
const { loadBoard } = require('./fixtures/board-webview');

test('task and project usage compacts totals across attempts and retains cost units and estimates', async () => {
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE_PATH });
  try {
    const context = await browser.newContext({ locale: 'en-US' });
    const page = await context.newPage();
    const tasks = {
      done: { key: 'done', projectId: 'p', runId: 'done', status: 'done', spec: { id: 'ADE-01', title: 'Completed work' } },
      interrupted: { key: 'interrupted', projectId: 'p', runId: 'interrupted', status: 'review',
        reviewKind: 'interrupted', reason: 'Runner token limit reached', spec: { id: 'ADE-02', title: 'Interrupted work' } },
      imported: { key: 'imported', projectId: 'p', runId: 'imported', source: 'imported', status: 'done', spec: { id: 'LOCAL-01', title: 'Imported work' } },
      other: { key: 'other', projectId: 'other', runId: 'other', status: 'done', spec: { id: 'OTHER-01', title: 'Other work' } }
    };
    const runs = {
      done: { id: 'done', taskKey: 'done', agent: 'codex', sessionId: 'completed-thread', tokensUsed: 12_345,
        usage: { costs: [{ amountMicros: 65_000, unit: 'credits', estimated: true }] } },
      earlier: { id: 'earlier', created: 1, taskKey: 'interrupted', agent: 'codex', sessionId: 'earlier-thread', tokensUsed: 44,
        usage: { inputTokens: 40, cachedInputTokens: 0, outputTokens: 4, turnIds: { 'turn-1': true } } },
      interrupted: { id: 'interrupted', created: 2, taskKey: 'interrupted', agent: 'codex', sessionId: 'interrupted-thread', tokensUsed: 1_234_990,
        usage: { inputTokens: 1_234_934, cachedInputTokens: 12_345, outputTokens: 56, turnIds: { 'turn-1': true, 'turn-2': true },
          costs: [{ amountMicros: 125_000, unit: 'USD' }, { amountMicros: 99_000, unit: 'USD', estimated: true },
            { amountMicros: 2_345_000, unit: 'credits', estimated: true }] } },
      imported: { id: 'imported', taskKey: 'imported', agent: 'codex', sessionId: 'outside-thread', imported: true },
      earlierImport: { id: 'earlierImport', taskKey: 'imported', agent: 'codex', sessionId: 'outside-thread', imported: true, tokensUsed: 999 },
      other: { id: 'other', taskKey: 'other', agent: 'codex', sessionId: 'other-thread', tokensUsed: 9000,
        usage: { costs: [{ amountMicros: 12_345_000_000, unit: 'credits', estimated: true }] } }
    };
    const fixture = {
      tasks, runs, projects: { p: { id: 'p', name: 'Project', defaultAgent: 'codex' },
        other: { id: 'other', name: 'Other Project', defaultAgent: 'codex' } }, sessions: {}, blocked: {},
      settings: { maxConcurrent: 1, tokenLimit: 12_346 }, budgetTokensUsed: 12_345, running: 0, waiting: 0, available: 1
    };
    await loadBoard(page, fixture);
    const projectUsage = page.locator('.lane-header').filter({ has: page.getByRole('button', { name: 'Project', exact: true }) }).locator('.lane-usage');
    const expected = '1.25M recorded tokens · Codex estimated 2.41 credits · Codex 0.125 USD · Some token usage unavailable · Some costs unavailable';
    await projectUsage.waitFor();
    assert.equal(await projectUsage.textContent(), expected);
    await page.getByText('9K recorded tokens · Codex estimated 12.35K credits', { exact: true }).waitFor();
    await page.evaluate(state => window.dispatchEvent(new MessageEvent('message', { data: { type: 'board', state } })), fixture);
    assert.equal(await projectUsage.textContent(), expected);

    const projectPage = await context.newPage();
    await loadBoard(projectPage, fixture, 'p');
    await projectPage.locator('.lane-usage').waitFor();
    assert.equal(await projectPage.locator('.lane-usage').textContent(), expected);
    const projectBudget = projectPage.locator('.stat').filter({ hasText: 'Shared budget tokens used' });
    assert.equal(await projectBudget.locator('.stat-value').textContent(), '12.35K / 12.35K');
    await projectPage.close();

    const done = page.locator('.column.done .card').filter({ hasText: 'Completed work' });
    await done.getByText('12.35K tokens', { exact: true }).waitFor();
    await done.getByText('Est. 0.07 credits', { exact: true }).waitFor();
    await done.getByRole('button', { name: 'Details' }).click();
    const completedDetails = page.getByRole('dialog', { name: 'Completed work' });
    await completedDetails.getByText('Partial usage. Some token or turn details are unavailable.').waitFor();
    await completedDetails.getByRole('button', { name: 'Close details' }).click();

    const interrupted = page.locator('.column.review .card');
    await interrupted.getByText('1.24M tokens', { exact: true }).waitFor();
    await interrupted.getByText('0.125 USD', { exact: true }).waitFor();
    await interrupted.getByText('Est. 2.35 credits', { exact: true }).waitFor();
    assert.equal(await interrupted.getByText('Est. 0.099 USD', { exact: true }).count(), 0);
    assert.equal(await interrupted.locator('.card-note').textContent(), 'Runner token limit reached');
    await interrupted.getByRole('button', { name: 'Review', exact: true }).click();
    const interruptedDetails = page.getByRole('dialog', { name: 'Interrupted work' });
    await interruptedDetails.getByText('Attempt 1 · Codex · 1 recorded turn', { exact: true }).waitFor();
    await interruptedDetails.getByText('44 tokens · Input 40 · Cached input 0 · Output 4', { exact: true }).waitFor();
    await interruptedDetails.getByText('Cost unavailable.', { exact: true }).waitFor();
    await interruptedDetails.getByText('Attempt 2 · Codex · 2 recorded turns', { exact: true }).waitFor();
    await interruptedDetails.getByText('1.23M tokens · Input 1.23M · Cached input 12.35K · Output 56', { exact: true }).waitFor();
    await interruptedDetails.getByText('Reported cost 0.125 USD', { exact: true }).waitFor();
    await interruptedDetails.getByText('Estimated cost 2.35 credits', { exact: true }).waitFor();
    await interruptedDetails.getByRole('button', { name: 'Close details' }).click();

    const imported = page.locator('.column.done .card').filter({ hasText: 'Imported work' });
    assert.doesNotMatch(await imported.textContent(), /\btokens\b/);
    await imported.getByRole('button', { name: 'Details' }).click();
    await page.getByRole('dialog', { name: 'Imported work' }).getByText('Usage unavailable for this imported session.').first().waitFor();
  } finally {
    await browser.close();
  }
});

test('usage distinguishes zero, tiny credits, and missing data and uses the exact budget threshold', async () => {
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE_PATH });
  try {
    const page = await browser.newPage({ locale: 'en-US' });
    const fixture = {
      projects: { p: { id: 'p', name: 'Has usage' }, missing: { id: 'missing', name: 'Missing usage' } },
      tasks: {
        zero: { key: 'zero', projectId: 'p', runId: 'zero', status: 'done', spec: { id: 'ADE-01', title: 'Zero usage' } },
        tiny: { key: 'tiny', projectId: 'p', runId: 'tiny', status: 'done', spec: { id: 'ADE-02', title: 'Tiny cost' } },
        missing: { key: 'missing', projectId: 'missing', status: 'done', spec: { id: 'ADE-03', title: 'Unrecorded work' } }
      },
      runs: {
        zero: { id: 'zero', taskKey: 'zero', agent: 'codex', sessionId: 'zero-thread',
          usage: { reported: true, costs: [{ amountMicros: 0, unit: 'credits', estimated: true }] } },
        tiny: { id: 'tiny', taskKey: 'tiny', agent: 'codex', sessionId: 'tiny-thread',
          usage: { reported: true, costs: [{ amountMicros: 1, unit: 'credits', estimated: true }] } }
      },
      settings: { maxConcurrent: 1, tokenLimit: 12_346 }, budgetTokensUsed: 12_345,
      sessions: {}, blocked: {}, running: 0, waiting: 0, available: 1
    };
    await loadBoard(page, fixture);
    const summaries = page.locator('.lane-usage');
    await summaries.first().waitFor();
    assert.deepEqual(await summaries.allTextContents(), [
      '0 recorded tokens · Codex estimated <0.01 credits', 'Token usage unavailable · Cost unavailable'
    ]);

    const zero = page.locator('.card').filter({ hasText: 'Zero usage' });
    await zero.getByText('0 tokens', { exact: true }).waitFor();
    await zero.getByText('Est. 0 credits', { exact: true }).waitFor();
    const tiny = page.locator('.card').filter({ hasText: 'Tiny cost' });
    await tiny.getByText('Est. <0.01 credits', { exact: true }).waitFor();
    await tiny.getByRole('button', { name: 'Details' }).click();
    const tinyDetails = page.getByRole('dialog', { name: 'Tiny cost' });
    await tinyDetails.getByText('Estimated cost <0.01 credits', { exact: true }).waitFor();
    await tinyDetails.getByRole('button', { name: 'Close details' }).click();

    const budget = page.locator('.stat').filter({ hasText: 'Budget tokens used' });
    assert.equal(await budget.locator('.stat-value').textContent(), '12.35K / 12.35K');
    assert.equal(await page.locator('.budget-hold').count(), 0);
    await page.getByRole('button', { name: 'Settings', exact: true }).click();
    const settings = page.getByRole('dialog', { name: 'Runner Settings' });
    await settings.getByText('12.35K tokens used since the last reset.', { exact: true }).waitFor();
    assert.equal(await settings.getByLabel('Runner token limit').inputValue(), '12346');

    await page.evaluate(state => window.dispatchEvent(new MessageEvent('message', { data: { type: 'board', state } })),
      { ...fixture, budgetTokensUsed: 12_456 });
    assert.equal(await page.locator('.budget-hold').textContent(), 'Token limit reached.');
    await settings.getByText('12.46K tokens used since the last reset.', { exact: true }).waitFor();
  } finally {
    await browser.close();
  }
});
