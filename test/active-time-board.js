// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { test } = require('node:test');
const { chromium } = require('playwright-core');
const { loadBoard } = require('./fixtures/board-webview');

test('both boards show current work time with earlier cycles and role totals in details', async () => {
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE_PATH });
  try {
    const tasks = {
      'p:APP-01': { key: 'p:APP-01', projectId: 'p', runId: 'second', status: 'in_progress', spec: { id: 'APP-01', title: 'Timed work' } },
      'other:APP-01': { key: 'other:APP-01', projectId: 'other', runId: 'other', status: 'done', spec: { id: 'APP-01', title: 'Other work' } },
      'p:APP-02': { key: 'p:APP-02', projectId: 'p', runId: 'legacy', status: 'done', spec: { id: 'APP-02', title: 'Legacy work' } },
      'p:APP-03': { key: 'p:APP-03', projectId: 'p', status: 'todo', spec: { id: 'APP-03', title: 'Queued work' } },
      'p:APP-04': { key: 'p:APP-04', projectId: 'p', runId: 'waiting-review', status: 'review', spec: { id: 'APP-04', title: 'Waiting reviewer' } },
      'p:APP-05': { key: 'p:APP-05', projectId: 'p', runId: 'offline-resume', status: 'review', spec: { id: 'APP-05', title: 'Resumed offline' } },
      'p:APP-06': { key: 'p:APP-06', projectId: 'p', runId: 'quota-retry', status: 'todo', workTimeSince: 13000, spec: { id: 'APP-06', title: 'Queued retry' } },
      'p:APP-07': { key: 'p:APP-07', projectId: 'p', runId: 'revised', status: 'done', workTimeSince: 30000, spec: { id: 'APP-07', title: 'Revised work' } },
      'p:APP-08': { key: 'p:APP-08', projectId: 'p', runId: 'frozen', status: 'done', spec: { id: 'APP-08', title: 'Finished with pending timing' } },
      'p:APP-09': { key: 'p:APP-09', projectId: 'p', runId: 'frozen-hook', status: 'done', spec: { id: 'APP-09', title: 'Finished with pending hook' } }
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
      } },
      'quota-retry': { id: 'quota-retry', taskKey: 'p:APP-06', agent: 'codex', sessionId: 'quota-thread', phase: 'setup', workTimeSince: 13000,
        activeTimeHistory: [{ worker: { session: 'codex:quota-thread', intervals: [{ start: 1000, end: 12000 }],
          native: { 'quota-turn': { endInterval: 1 } } } }] },
      accepted: { id: 'accepted', taskKey: 'p:APP-07', agent: 'codex', sessionId: 'accepted-thread', phase: 'done', created: 1, activeTime: {
        worker: { session: 'codex:accepted-thread', intervals: [{ start: 1000, end: 26000 }],
          native: { 'accepted-turn': { session: 'codex:accepted-thread', endInterval: 1 } } }
      } },
      frozen: { id: 'frozen', taskKey: 'p:APP-08', agent: 'codex', sessionId: 'frozen-thread', phase: 'done', activeTime: {
        worker: { session: 'codex:frozen-thread', intervals: [{ start: 1000, end: 7000 }],
          native: { 'frozen-turn': { session: 'codex:frozen-thread', endInterval: 1 } } }
      } },
      'frozen-hook': { id: 'frozen-hook', taskKey: 'p:APP-09', agent: 'codex', sessionId: 'hook-thread', imported: true, phase: 'done', activeTime: {
        worker: { session: 'codex:hook-thread', intervals: [{ start: 1000, end: 9000 }],
          hookStops: [{ session: 'codex:hook-thread', index: 0, activeAt: 1000 }] }
      } },
      revised: { id: 'revised', taskKey: 'p:APP-07', agent: 'claude', sessionId: 'revised-thread', phase: 'done', created: 2, workTimeSince: 30000,
        approvalRepairs: [{ nativeTurn: 'old-repair', reviewUpdated: 28000, state: 'finished', failure: { operation: 'Git merge' } }],
        activeTime: {
          worker: { intervals: [{ start: 31000, end: 35000 }] },
          reviewer: { intervals: [{ start: 33000, end: 38000 }] }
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
      const expected = 'Work time · 17s recorded';
      await activeCard.getByText(expected, { exact: true }).waitFor();
      await card('Queued work').getByText('Work time · 0s', { exact: true }).waitFor();
      await card('Legacy work').getByText('Work time · Unavailable', { exact: true }).waitFor();
      if (scope) assert.equal(await card('Other work').count(), 0);
      else await card('Other work').getByText('Work time · 40s', { exact: true }).waitFor();

      await activeCard.getByRole('button', { name: 'Details', exact: true }).click();
      const dialog = page.getByRole('dialog', { name: 'Timed work' });
      const time = dialog.locator('section.criteria').filter({ has: page.getByRole('heading', { name: 'Work time', exact: true }) });
      for (const label of ['Total · 17s recorded', 'Some historical activity could not be measured.', 'Time worked in parallel counts once toward the total.',
        'Attempt 1 · Codex · 13s', 'Worker · 5s', 'Reviewer · 8s', 'Attempt 2 · Codex · 8s recorded', 'Worker · 3s recorded', 'Repair · 5s']) {
        await time.getByText(label, { exact: true }).waitFor();
      }
      await dialog.getByRole('button', { name: 'Close details' }).click();
      await card('Legacy work').getByRole('button', { name: 'Details', exact: true }).click();
      await page.getByRole('dialog', { name: 'Legacy work' }).getByText('Total · Unavailable', { exact: true }).waitFor();
      await page.getByRole('dialog', { name: 'Legacy work' }).getByRole('button', { name: 'Close details' }).click();
      const offlineCard = card('Resumed offline');
      await offlineCard.getByText('Work time · 3s recorded', { exact: true }).waitFor();
      await offlineCard.getByRole('button', { name: 'Review', exact: true }).click();
      const offline = page.getByRole('dialog', { name: 'Resumed offline' });
      await offline.getByText('Total · 3s recorded', { exact: true }).waitFor();
      await offline.getByText('Some historical activity could not be measured.', { exact: true }).waitFor();
      await offline.getByRole('button', { name: 'Close details' }).click();
      const waitingCard = card('Waiting reviewer');
      await waitingCard.getByText('Work time · 5s recorded', { exact: true }).waitFor();
      await waitingCard.getByRole('button', { name: 'Review', exact: true }).click();
      await page.getByRole('dialog', { name: 'Waiting reviewer' }).getByText('Reviewer · Unavailable', { exact: true }).waitFor();
      await page.getByRole('dialog', { name: 'Waiting reviewer' }).getByRole('button', { name: 'Close details' }).click();

      for (const [title, total, previous] of [
        ['Queued retry', '0s', '11s recorded'], ['Revised work', '7s', '25s recorded']
      ]) {
        await card(title).getByText(`Work time · ${total}`, { exact: true }).waitFor();
        await card(title).getByRole('button', { name: 'Details', exact: true }).click();
        const details = page.getByRole('dialog', { name: title });
        await details.getByText(`Total · ${total}`, { exact: true }).waitFor();
        await details.getByText(`Attempt 1 · Codex · ${previous} · Previous cycle`, { exact: true }).waitFor();
        await details.getByText('Some historical activity could not be measured.', { exact: true }).waitFor();
        await details.getByRole('button', { name: 'Close details' }).click();
      }
      for (const [title, total] of [['Finished with pending timing', '6s'], ['Finished with pending hook', '8s']]) {
        const finished = card(title);
        await finished.getByText(`Work time · ${total} recorded`, { exact: true }).waitFor();
        await finished.getByRole('button', { name: 'Details', exact: true }).click();
        const details = page.getByRole('dialog', { name: title });
        await details.getByText(`Worker · ${total} recorded`, { exact: true }).waitFor();
        await details.getByText('Some historical activity could not be measured.', { exact: true }).waitFor();
        await details.getByRole('button', { name: 'Close details' }).click();
      }
      await page.close();
    }
  } finally {
    await browser.close();
  }
});
