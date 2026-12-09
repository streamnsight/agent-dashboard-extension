// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const path = require('node:path');

async function loadBoard(page, fixture, projectId = '') {
  await page.setContent(`<!doctype html><body data-project-id="${projectId}"><main id="board"></main><div id="drawer" hidden></div><div id="notice"></div></body>`);
  await page.addStyleTag({ path: path.join(__dirname, '../../media/board.css') });
  await page.evaluate(state => {
    window.acquireVsCodeApi = () => ({
      getState() {}, setState() {},
      postMessage(message) {
        if (message.type === 'ready') window.postMessage({ type: 'board', state }, '*');
        if (message.type === 'details') {
          const task = state.tasks[message.taskKey];
          window.postMessage({ type: 'details', open: true, key: task.key, task, run: state.runs[task.runId],
            details: state.details?.[task.key] || {} }, '*');
        }
      }
    });
  }, fixture);
  await page.addScriptTag({ path: path.join(__dirname, '../../media/board.js') });
}

module.exports = { loadBoard };
