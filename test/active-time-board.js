// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { test } = require('node:test');
const { chromium } = require('playwright-core');
const { loadBoard } = require('./fixtures/board-webview');

test('both boards show card-scoped active time and details break it down by attempt and role', async () => {
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE_PATH });
  try {
    const tasks = {
      'p:APP-01': { key: 'p:APP-01', projectId: 'p', runId: 'second', status: 'in_progress', spec: { id: 'APP-01', title: 'Timed work' } },
      'other:APP-01': { key: 'other:APP-01', projectId: 'other', runId: 'other', status: 'done', spec: { id: 'APP-01', title: 'Other work' } },
      'p:APP-02': { key: 'p:APP-02', projectId: 'p', runId: 'legacy', status: 'done', spec: { id: 'APP-02', title: 'Legacy work' } },
      'p:APP-03': { key: 'p:APP-03', projectId: 'p', status: 'todo', spec: { id: 'APP-03', title: 'Queued work' } },
      'p:APP-04': { key: 'p:APP-04', projectId: 'p', runId: 'waiting-review', status: 'review', spec: { id: 'APP-04', title: 'Waiting reviewer' } },
      'p:APP-05': { key: 'p:APP-05', projectId: 'p', runId: 'offline-resume', status: 'review', spec: { id: 'APP-05', title: 'Resumed offline' } }
    };
    const runs = {
      first: { id: 'first', created: 1, taskKey: 'p:APP-01', agent: 'codex', sessionId: 'first-thread', phase: 'review', activeTime: {
        worker: { intervals: [{ start: 1000, end: 6000 }] },
        reviewer: { intervals: [{ start: 7000, end: 15000 }] }
      } },
      second: { id: 'second', created: 2, taskKey: 'p:APP-01', agent: 'codex', sessionId: 'second-thread', phase: 'active', activeTime: {
        worker: { intervals: [{ start: 11000, end: 14000 }], incomplete: true },
        repair: { open: { start: 14000, end: 19000 } }
      } },
      other: { id: 'other', taskKey: 'other:APP-01', agent: 'claude', sessionId: 'other-thread', phase: 'done', activeTime: {
        worker: { intervals: [{ start: 1000, end: 41000 }] }
      } },
      legacy: { id: 'legacy', taskKey: 'p:APP-02', agent: 'codex', sessionId: 'legacy-thread', phase: 'done', created: 1, updated: 200000 },
      'waiting-review': { id: 'waiting-review', taskKey: 'p:APP-04', agent: 'codex', sessionId: 'waiting-thread', phase: 'review',
        activeTime: { worker: { intervals: [{ start: 1000, end: 6000 }] } }, activeTimeMissing: { reviewer: true } },
      'offline-resume': { id: 'offline-resume', taskKey: 'p:APP-05', agent: 'codex', sessionId: 'offline-thread', phase: 'review', activeTime: {
        worker: { intervals: [{ start: 1000, end: 4000 }], incomplete: true }
      } }
    };
    const fixture = {
      tasks, runs, projects: { p: { id: 'p', name: 'Project', defaultAgent: 'codex' },
        other: { id: 'other', name: 'Other Project', defaultAgent: 'claude' } }, sessions: {}, blocked: {},
      settings: { maxConcurrent: 1 }, running: 1, waiting: 0, available: 0
    };
    for (const scope of ['', 'p']) {
      const page = await browser.newPage();
      await loadBoard(page, fixture, scope);
      const card = title => page.locator('article.card').filter({ has: page.getByRole('button', { name: title, exact: true }) });
      const activeCard = card('Timed work');
      const expected = 'Active time · 17s recorded';
      await activeCard.getByText(expected, { exact: true }).waitFor();
      await card('Queued work').getByText('Active time · 0s', { exact: true }).waitFor();
      await card('Legacy work').getByText('Active time · Unavailable', { exact: true }).waitFor();
      if (scope) assert.equal(await card('Other work').count(), 0);
      else await card('Other work').getByText('Active time · 40s', { exact: true }).waitFor();

      await activeCard.getByRole('button', { name: 'Details', exact: true }).click();
      const dialog = page.getByRole('dialog', { name: 'Timed work' });
      const time = dialog.locator('section').filter({ has: page.getByRole('heading', { name: 'Active time', exact: true }) });
      for (const label of ['Total · 17s recorded', 'Some historical activity could not be measured.', 'Attempt 1 · Codex · 13s', 'Worker · 5s',
        'Reviewer · 8s', 'Attempt 2 · Codex · 8s recorded', 'Worker · 3s recorded', 'Repair · 5s']) {
        await time.getByText(label, { exact: true }).waitFor();
      }
      await dialog.getByRole('button', { name: 'Close details' }).click();
      await card('Legacy work').getByRole('button', { name: 'Details', exact: true }).click();
      await page.getByRole('dialog', { name: 'Legacy work' }).getByText('Total · Unavailable', { exact: true }).waitFor();
      await page.getByRole('dialog', { name: 'Legacy work' }).getByRole('button', { name: 'Close details' }).click();
      const offlineCard = card('Resumed offline');
      await offlineCard.getByText('Active time · 3s recorded', { exact: true }).waitFor();
      await offlineCard.getByRole('button', { name: 'Review', exact: true }).click();
      const offline = page.getByRole('dialog', { name: 'Resumed offline' });
      await offline.getByText('Total · 3s recorded', { exact: true }).waitFor();
      await offline.getByText('Some historical activity could not be measured.', { exact: true }).waitFor();
      await offline.getByRole('button', { name: 'Close details' }).click();
      const waitingCard = card('Waiting reviewer');
      await waitingCard.getByText('Active time · 5s recorded', { exact: true }).waitFor();
      await waitingCard.getByRole('button', { name: 'Review', exact: true }).click();
      await page.getByRole('dialog', { name: 'Waiting reviewer' }).getByText('Reviewer · Unavailable', { exact: true }).waitFor();
      await page.close();
    }
  } finally {
    await browser.close();
  }
});
