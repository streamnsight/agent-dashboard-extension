'use strict';

const vscode = require('vscode');

function activate(context) {
  let sidebar;
  let session;
  let opens = 0;
  const focus = () => vscode.commands.executeCommand('codexFixture.chat.focus');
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
