// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const fs = require('node:fs/promises');
const path = require('node:path');
const vscode = require('vscode');

function activate(context) {
  let sidebar;
  let session;
  let opens = 0;
  const focus = async () => {
    const directory = await fs.realpath(process.env.AGENT_DASHBOARD_DATA_DIR);
    // Simulate the bridge's readiness marker in this disposable profile.
    await fs.writeFile(path.join(directory, `codex-sidebar-${process.pid}`), String(process.pid), { mode: 0o600 });
    return vscode.commands.executeCommand('codexFixture.chat.focus');
  };
  const render = () => {
    if (sidebar) sidebar.webview.html = `<!doctype html><body data-opens="${opens}"><p>${session || ''}</p></body>`;
  };
  context.subscriptions.push(
    vscode.window.registerWebviewViewProvider('codexFixture.chat', {
      resolveWebviewView(view) { sidebar = view; render(); }
    }),
    vscode.commands.registerCommand('chatgpt.openSidebar', focus),
    vscode.window.registerUriHandler({
      handleUri(uri) {
        const match = /^\/local\/([a-z0-9-]+)$/.exec(uri.path);
        if (!match) return;
        session = match[1];
        opens++;
        render();
      }
    })
  );
}

module.exports = { activate };
