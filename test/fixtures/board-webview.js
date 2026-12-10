// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const path = require('node:path');

async function loadBoard(page, fixture, projectId = '', onMessage) {
  await page.setContent(`<!doctype html><body data-project-id="${projectId}"><main id="board"></main><div id="drawer" hidden></div><div id="notice"></div></body>`);
  await page.addStyleTag({ path: path.join(__dirname, '../../media/board.css') });
  if (onMessage) await page.exposeFunction('sendBoardMessage', onMessage);
  await page.evaluate(({ state, live }) => {
    window.acquireVsCodeApi = () => ({
      getState() {}, setState() {},
      postMessage(message) {
        if (live) return window.sendBoardMessage(message);
        if (message.type === 'ready') window.postMessage({ type: 'board', state }, '*');
        if (message.type === 'details') {
          const task = state.tasks[message.taskKey];
          window.postMessage({ type: 'details', open: true, key: task.key, task, run: state.runs[task.runId],
            details: state.details?.[task.key] || {} }, '*');
        }
      }
    });
  }, { state: fixture, live: !!onMessage });
  await page.addScriptTag({ path: path.join(__dirname, '../../media/board.js') });
}

module.exports = { loadBoard };
