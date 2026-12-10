// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const fs = require('node:fs/promises');
const path = require('node:path');
const { execFile } = require('node:child_process');
const { promisify } = require('node:util');
const vscode = require('vscode');

const run = promisify(execFile);

function activate(context) {
  let sidebar;
  let session;
  let opens = 0;
  const focus = async () => {
    const directory = await fs.realpath(process.env.AGENT_DASHBOARD_DATA_DIR);
    // Simulate the bridge's readiness marker in this disposable profile.
    const unavailable = await fs.access(path.join(directory, 'codex-sidebar-unavailable')).then(() => true, () => false);
    if (!unavailable) {
      await fs.writeFile(path.join(directory, `codex-sidebar-${process.pid}`), String(process.pid), { mode: 0o600 });
    }
    return vscode.commands.executeCommand('codexFixture.chat.focus');
  };
  const render = () => {
    const lines = [session?.id, session?.cwd, session?.question].filter(Boolean);
    const content = lines.map(line => `<p>${line.replaceAll('&', '&amp;').replaceAll('<', '&lt;')}</p>`).join('');
    if (sidebar) sidebar.webview.html = `<!doctype html><body data-opens="${opens}">${content}</body>`;
  };
  context.subscriptions.push(
    vscode.window.registerWebviewViewProvider('codexFixture.chat', {
      resolveWebviewView(view) { sidebar = view; render(); }
    }),
    vscode.commands.registerCommand('chatgpt.openSidebar', focus),
    vscode.window.registerUriHandler({
      async handleUri(uri) {
        const match = /^\/local\/([a-z0-9-]+)$/.exec(uri.path);
        if (!match) return;
        session = { id: match[1] };
        if (process.env.AGENT_DASHBOARD_TEST_REVIEW_RESUME) {
          const dataDir = await fs.realpath(process.env.AGENT_DASHBOARD_DATA_DIR);
          const codex = vscode.workspace.getConfiguration('agentDashboard').get('codexExecutable');
          const { stdout } = await run(codex, ['sidebar-review', path.join(dataDir, 'codex.sock'), session.id]);
          session = JSON.parse(stdout);
        }
        opens++;
        render();
      }
    })
  );
}

module.exports = { activate };
