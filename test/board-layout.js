// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const assert = require('node:assert/strict');
const { test } = require('node:test');
const { chromium } = require('playwright-core');
const { loadBoard } = require('./fixtures/board-webview');

const viewport = { width: 1100, height: 620 };
const projects = {
  atlas: { id: 'atlas', name: 'Atlas', path: '/atlas', defaultAgent: 'codex' },
  beacon: { id: 'beacon', name: 'Beacon', path: '/beacon', defaultAgent: 'codex' }
};
const tasks = {};
for (const [projectId, status, count] of [['atlas', 'done', 40], ['atlas', 'review', 15], ['beacon', 'done', 25], ['beacon', 'todo', 1]]) {
  for (let index = 1; index <= count; index++) {
    const id = `${status.toUpperCase()}-${String(index).padStart(2, '0')}`;
    const key = `${projectId}:${id}`;
    tasks[key] = { key, projectId, status, spec: { id, title: `Task ${id}` } };
  }
}
const fixture = { projects, tasks, runs: {}, sessions: {}, blocked: {}, running: 0, waiting: 0, available: 1, settings: { maxConcurrent: 1 } };

test('board lanes fit the pane and preserve independent sizes and scroll positions', async () => {
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_EXECUTABLE_PATH });
  try {
    const context = await browser.newContext({ viewport });
    const page = await context.newPage();
    await loadBoard(page, fixture);
    const atlas = projectLane(page, 'Atlas');
    const beacon = projectLane(page, 'Beacon');
    const atlasHandle = resizeHandle(atlas, 'Atlas');
    const beaconHandle = resizeHandle(beacon, 'Beacon');
    await atlasHandle.waitFor();
    const initialHeight = await height(atlas);
    assert.ok(initialHeight <= viewport.height);
    assert.ok(await height(atlas.locator('.column.todo')) < 60, 'empty column stays compact');
    assert.ok(await height(beacon.locator('.column.todo')) < 160, 'short column stays compact');

    const done = atlas.locator('.column.done');
    const doneHeading = done.locator('.column-header');
    const doneCards = done.locator('.card-list');
    await doneHeading.scrollIntoViewIfNeeded();
    const headingTop = (await doneHeading.boundingBox()).y;
    await doneCards.evaluate(list => { list.scrollTop = list.scrollHeight; });
    assert.ok(await doneCards.evaluate(list => list.scrollTop > list.clientHeight));
    assert.equal((await doneHeading.boundingBox()).y, headingTop);
    assert.equal(await doneHeading.locator('.column-count').textContent(), '40');
    assert.equal(await atlas.locator('.review .card-list').evaluate(list => list.scrollTop), 0);

    await atlasHandle.scrollIntoViewIfNeeded();
    const grip = await atlasHandle.boundingBox();
    const x = grip.x + grip.width / 2;
    const y = grip.y + grip.height / 2;
    await page.mouse.move(x, y);
    await page.mouse.down();
    await page.mouse.move(x, y - 150, { steps: 5 });
    await page.mouse.up();
    const atlasHeight = await height(atlas);
    assert.equal(atlasHeight, initialHeight - 150);

    await beaconHandle.press('Home');
    const beaconMinimum = await height(beacon);
    await beaconHandle.press('ArrowDown');
    const beaconHeight = await height(beacon);
    assert.equal(beaconHeight, beaconMinimum + 24);
    assert.ok(beaconHeight < atlasHeight);

    await atlas.getByRole('button', { name: 'Collapse Atlas' }).click();
    assert.equal(await atlasHandle.count(), 0);
    await atlas.getByRole('button', { name: 'Expand Atlas' }).click();
    assert.equal(await height(atlas), atlasHeight);
    assert.equal(await height(beacon), beaconHeight);

    await page.setViewportSize({ width: 340, height: 330 });
    await page.waitForFunction(() => document.querySelector('[data-lane-resize="atlas"]').getAttribute('aria-valuemax') === '330');
    assert.ok(await height(atlas) <= 330);
    const grid = atlas.locator('.columns');
    const horizontal = await grid.evaluate(element => {
      element.scrollLeft = element.scrollWidth;
      return element.scrollLeft;
    });
    assert.ok(horizontal > 0, 'Done is reachable by scrolling the columns');
    const vertical = await doneCards.evaluate(list => {
      list.scrollTop = 410;
      return list.scrollTop;
    });
    assert.ok(vertical > 0);
    await beacon.evaluate(lane => lane.scrollIntoView());
    const pageScroll = await page.evaluate(() => window.scrollY);
    assert.ok(pageScroll > 0, 'the next project is reachable by scrolling the board');

    await page.evaluate(state => window.postMessage({ type: 'board', state }, '*'), { ...fixture, settings: { maxConcurrent: 3 } });
    await page.getByText('1 / 3', { exact: true }).waitFor();
    assert.equal(await grid.evaluate(element => element.scrollLeft), horizontal);
    assert.equal(await doneCards.evaluate(list => list.scrollTop), vertical);
    assert.equal(await page.evaluate(() => window.scrollY), pageScroll);

    await done.locator('.card').last().getByRole('button', { name: 'Details' }).click();
    await page.getByRole('dialog', { name: 'Task DONE-40' }).getByRole('button', { name: 'Close details' }).click();
    await page.setViewportSize(viewport);
    await page.waitForFunction(() => document.querySelector('[data-lane-resize="atlas"]').getAttribute('aria-valuemax') === '620');
    assert.equal(await height(atlas), atlasHeight);
    assert.equal(await height(beacon), beaconHeight);

    const projectPage = await context.newPage();
    await loadBoard(projectPage, fixture, 'atlas');
    const project = projectLane(projectPage, 'Atlas');
    await resizeHandle(project, 'Atlas').press('Home');
    assert.equal(await projectPage.locator('.lane').count(), 1);
    assert.ok(await height(project) < initialHeight);
    await project.locator('.done .card').last().getByRole('button', { name: 'Details' }).click();
    await projectPage.getByRole('dialog', { name: 'Task DONE-40' }).waitFor();
  } finally {
    await browser.close();
  }
});

function projectLane(page, name) {
  return page.locator('.lane').filter({ has: page.getByRole('heading', { name, exact: true }) });
}

function resizeHandle(lane, name) {
  return lane.getByRole('separator', { name: `Resize ${name} lane` });
}

function height(locator) {
  return locator.evaluate(element => element.offsetHeight);
}
