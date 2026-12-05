# Agent Dashboard

Agent Dashboard tracks local Codex and Claude Code work in VS Code. The Global Board shows every project and discovered work. The Project Board gives a single checkout its own planning, task, and review view. Both connect to one local runner.

## Install the Apple silicon pilot

1. In VS Code, run **Extensions: Install from VSIX** and choose `agent-dashboard-darwin-arm64.vsix`.
2. Install [Codex](https://learn.chatgpt.com/docs/cli) and [Claude Code](https://code.claude.com/docs/en/setup) and sign in with your subscriptions. Set their executable paths in VS Code Settings if the runner can't find them.
3. Run **Agent Dashboard: Open Master Workspace**, then click **Start Runner** on the board.
4. Click **New Project Plan** and select a repository or create a folder. Use **Planning Chat** to return to the saved conversation. The master workspace can display any folders you add to its Explorer.

The runner starts as a separate local process and keeps dispatching while VS Code is closed and the Mac is awake. Use **Agent Dashboard: Stop Runner** to stop the scheduler. You can view a project board by running **Agent Dashboard: Open Board** in that project's folder or worktree.

After installing an updated VSIX, use **Stop Runner** and **Start Runner** when you're ready to switch to the bundled runner in that version. The new runner reads the same local project and task history.

## Publish work and review it

**Check Plan** previews the saved `PLAN.md`, reports validation issues by line, and shows what cards would change. **Publish Plan** activates that exact revision. The command **Agent Dashboard: Open Planning Instructions** provides guidance you can add to a project's `AGENTS.md`.

Enable dispatch in the board's settings after verifying included subscription usage. Check that Claude Usage credits and Codex automatic reload are off and Codex has zero spendable credits. The runner checks the effective login and holds Codex dispatch when the account reports spendable credits or an unavailable included quota. The default maximum is five concurrent agents across all projects. Repositories need an initial commit and an integration branch before the runner can create worktrees.

Managed Claude workers use the native login with optional user, project, and local settings sources disabled. This keeps API key settings out of automated runs. Native workspace trust and manual approvals still apply.

Click a card to open its existing session. Codex runs owned by the runner use Codex's terminal UI on the same App Server socket. Claude Code background jobs open through `claude attach`. Supported editor sessions can open in their original extension. A card can also show available history, pending Codex reviews, changed files, and test evidence. For Claude Code worktree trust, use the **Open Claude Code to Trust Worktree** action, accept native workspace trust, and retry the task.

**Accept & Mark Done** records an accepted deliverable or validates that the reviewed code is available on the integration branch. The reviewer integrates code through their normal Git workflow. Prerequisites release after acceptance.

## Local discovery and storage

Claude Code discovery uses its Agent View inventory. Codex uses the App Server's thread inventory. **Agent Dashboard: Set Up Codex Discovery** generates optional observation hooks for Codex CLI or editor sessions on another server. Merge the entries into the `hooks` object in your [Codex hooks configuration](https://learn.chatgpt.com/docs/hooks#where-codex-looks-for-hooks) and review and trust the hook commands in Codex. Available history is shown with an unknown status when live activity cannot be confirmed.

`~/Library/Application Support/Agent Dashboard/` holds `dashboard.sqlite`, `Dashboard.code-workspace`, `GLOBAL_PLAN.md`, runner binaries and logs, and task worktrees. Project draft files live in their selected project folders. Codex and Claude Code use their native credentials and session files.

## Build and test

Use Go 1.23 or newer, Apple command-line developer tools, and Node.js 22 or newer.

```sh
npm ci
npm test
npm run build
npm run test:vscode
npm run package
```

The VS Code tests use isolated profiles, disposable repositories, and a simulated worker. Playwright checks the actual board controls through VS Code's renderer. Set `VSCODE_EXECUTABLE_PATH` to use a different VS Code installation. The VSIX is written to `dist/agent-dashboard-darwin-arm64.vsix`. Pass a VSIX path to `npm run test:vscode --` to verify its install in a fresh profile. Pass two paths in release order to verify an upgrade.
