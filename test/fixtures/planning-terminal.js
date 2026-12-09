// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

'use strict';

const fs = require('node:fs/promises');
const path = require('node:path');

function planningReceiptFile(action) {
  return `${process.env.AGENT_DASHBOARD_TEST_CLAUDE_STATE}.planning-${action}`;
}

function watchPlanningTerminalExits(vscode) {
  return vscode.window.onDidCloseTerminal(terminal => {
    const { shellPath, shellArgs } = terminal.creationOptions;
    const status = terminal.exitStatus;
    if (!['claude-fixture', 'claude-fixture.exe'].includes(path.basename(shellPath || '')) ||
        !status || status.code === 0 || status.reason === vscode.TerminalExitReason.Shutdown ||
        status.reason === vscode.TerminalExitReason.User) return;
    const action = { '--session-id': 'started', '--resume': 'resumed' }[shellArgs?.[0]];
    if (!action) return;
    const reason = status.code === undefined ? 'no exit code' : `exit code ${status.code}`;
    void fs.writeFile(planningReceiptFile(`${action}-error`), `The ${terminal.name} terminal closed (${reason}).`)
      .catch(error => console.error(error));
  });
}

module.exports = { planningReceiptFile, watchPlanningTerminalExits };
