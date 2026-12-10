<!-- Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl. -->

# Agent Dashboard

Agent Dashboard tracks local Codex and Claude Code work in VS Code. The Global Board shows every project and discovered work. The Project Board gives a single checkout its own planning, task, and review view. Both connect to one local runner.

## Install Agent Dashboard

1. Download the VSIX for your VS Code platform and architecture from [GitHub Releases](https://github.com/streamnsight/agent-dashboard-extension/releases), then run **Extensions: Install from VSIX** in VS Code. The desktop targets are `darwin-arm64`, `darwin-x64`, `win32-x64`, and `linux-x64`. Each includes the runner and SQLite. Go and a C compiler are only needed to build the package.
2. Install Git and sign in to Codex with ChatGPT or to Claude Code with your Claude subscription. Set the executable path in VS Code Settings if the runner can't find your agent. On Windows, select the native `.exe` and use a Codex CLI version that supports native Windows Unix sockets for the managed App Server. [Codex CLI](https://learn.chatgpt.com/docs/cli) · [Claude Code setup](https://code.claude.com/docs/en/setup)
3. Click the **Agent Dashboard** icon in the left Activity Bar to open the board in the center editor. With the runner active, a single-folder window for a registered project or its worktree opens the Project Board. The master workspace and unregistered windows open the Global Board. Click **Start Runner** if prompted. Run **Agent Dashboard: Open Master Workspace** for a separate window with all projects.
4. On the Global Board, click **New Project Plan**, select a folder or create one, and choose your agent. Pick an existing chat from the project or its Git worktrees if suggested, or start a new chat in the project folder. The project window opens with its `PLAN.md` and planning guide. New chats receive the registered plan path, the bundled guide, and instructions to ask for your project goals. The master workspace can display any folders you add to its Explorer.

**Planning Chat** opens the project folder in VS Code and returns to its pinned conversation. If the saved Codex chat is unavailable, **Choose Chat** lets you open an existing conversation or start a new one. For a live chat owned by another client, the dashboard opens that conversation where supported or shows its original client, working directory, and session ID.

Click a project name on the Global Board to open or focus its folder window. Its Project Board opens in the editor alongside the pinned Codex Planning Chat when the Codex sidebar is available. On either board, use **More → Open Plan** to read the selected project's `PLAN.md` in VS Code's Markdown preview or **More → Edit Plan** to open the source. From the Project Board, click **View All Projects** or run **Agent Dashboard: View All Projects** from the Command Palette.

The runner starts as a separate local process and keeps dispatching while VS Code is closed and the computer is awake. All VS Code windows for the same user reconnect to the runner. Use **Agent Dashboard: Stop Runner** to stop the scheduler.

After installing an updated VSIX, the extension verifies its bundled runner and upgrades an older running version when it activates. The new runner reconnects to the same sessions and uses the same project and task history. If the runner was stopped, use **Start Runner** when you're ready. Existing binaries stay available for saved hook commands.

## Publish work and review it

Save your planning draft in `PLAN.md`, then open **Review Plan** at the top of the project's Review column on either board. The preview shows which cards would change and reports validation issues by line. You can also open the preview with **Agent Dashboard: Check Plan** in the Command Palette. Open the planning guide with **More → Planning Instructions** or the **Agent Dashboard: Open Planning Instructions** command.

Choose **Publish Plan** to save the reviewed revision and keep the project's Run or Pause state. Running projects continue work and review. Choose **Publish and Start Working** to save the revision and set the project to Run in one step. Both actions close the preview after publication.

For a project already in progress, use **Adopt Existing Project** on the Global Board. Select its folder and confirm a matching planning chat. With no task plan, click **Planning Chat** to discuss your goals in the project window. Use **Import with Planning Chat** to draft tasks from chat history and local planning documents. If validation finds errors, open **Review Plan** and use **Repair with Planning Chat** to include the affected lines in the request. Import and repair open the selected chat and copy a drafting request to paste into it. Once the draft is saved, open **Review Plan** from the project's Review column. Use **Publish Plan** to keep the newly adopted project paused or **Publish and Start Working** to make its cards eligible for dispatch.

An item that needs a decision can carry `- Hold: reason` above its acceptance criteria. The preview and the published card show the reason. Resolve the issue, complete the task definition, and publish it with the hold removed to make it eligible for dispatch.

### Capture work from Codex chat

Run **Agent Dashboard: Set Up Codex Chat Intake** in VS Code and choose **Enable**, then **Verify**. The command installs the user skill under `~/.agents/skills` or the configured `CODEX_HOME` skill directory. It leaves your Codex settings, hooks, and project instructions in place. Return to an existing Codex chat in an enrolled project. If Codex has yet to discover the skill, restart the client and reopen the same chat. [Codex skill discovery](https://learn.chatgpt.com/docs/build-skills#where-codex-loads-local-skills)

Ask for a feature, report a bug, or request an investigation. Codex can select `$agent-dashboard-intake` automatically, and you can invoke it by name in the same chat. The runner saves one task in the registered `PLAN.md` and returns its card ID. Open **Details → Open Originating Codex Chat** to find the request's original conversation. Follow up with the card ID to refine an unclaimed task, including clearing a hold. Started work keeps its existing run. A progress question reads card status without queueing work.

Ask Codex to adopt an unenrolled project and follow the adoption link from that chat. Confirm the suggested planning chat and review the draft in **Plan Preview**. The setup command's **Disable** action removes the Dashboard user skill and turns off chat capture. Existing cards remain available on the board.

**Ready to start** counts published TODOs whose project is running and whose prerequisites and agent checks have cleared. Open slots show capacity across projects. Each blocked card shows its hold reason. The default maximum is five concurrent agents across all projects. Repositories need an initial commit and an integration branch before the runner can create worktrees.

Use the **Project Settings** gear beside each project's Run or Pause control to open its native Workspace or Folder Settings. Set **Maximum Concurrent Project Agents** there to cap managed workers for that project. User settings set the default. Use `0` to share the runner's capacity. Active workers and reserved starts count toward the project limit, and lowering it holds new starts until a project slot opens. The gear also opens the project's default agent, integration branch, and Codex approvals.

Use **Run** or **Pause** beside each project on the Global Board or Project Board. New and newly adopted projects start paused. Upgrading with the old global dispatch switch off pauses all existing projects. Each project can resume independently, and the runner saves your choices across restarts. **Run** makes the project's work eligible under the shared capacity, billing, token, provider, and dependency rules.

**Pause** holds automatic starts, assignments, reviews, and repairs for that project. The board shows **Pausing** while active work is settling. A runner-started Codex worker turn can stop and resume in its original session and checkout. Claude Code and the pinned Planning Chat can finish their current turns before yielding the slot. Pending requests stay attached to their sessions, and you can keep using your own chats.

When its project is running, a pinned Codex **Planning Chat** chooses eligible cards and claims them through the runner's local `project-agent` command. The command returns the worker's run ID, branch, and checkout path. An assigned worker starts in its own session as soon as a slot is available. The Planning Chat reviews completed worker commits against the card's acceptance criteria, records the checks it ran, and requests fixes in the original worker session when a check fails. Use the card's **Open Planning Chat** action when a review needs a decision.

Codex uses your ChatGPT sign-in. Set a positive **Runner token limit** in Runner Settings to let queued Codex tasks use your workspace's billing rules. Eligible Business usage can draw from shared credits after the included allowance. The runner still checks the ChatGPT sign-in and honors reported usage and spend limits. A limit of `0` requires verified included usage. For Claude Code, check the account's Usage credits setting. [ChatGPT Business credits and spend controls](https://help.openai.com/en/articles/20001155-managing-credits-and-spend-controls-in-chatgpt-business)

The token budget is shared across all projects. The runner adds the input and output tokens reported for managed Codex workers and for the assignment turns it starts in pinned Planning Chats. Imported sessions and user-started planning turns run independently. The runner holds queued cards and interrupts active managed Codex turns when their reported total reaches the limit. In-flight requests can push the total over the limit. While a limit is set, automatic launches require an agent the runner can meter. Cards show recorded tokens and any available task cost across their attempts. Project headers add up that usage and group cost by provider and unit. The budget counter persists across restarts. **Reset Token Counter** gives the runner a fresh budget and keeps the usage recorded on cards.

Managed Claude workers use the native login with optional user, project, and local settings sources disabled. This keeps API key settings out of automated runs. Native workspace trust and manual approvals still apply.

If a managed Claude session reports a usage limit, its card shows the reason in **Review** and new Claude tasks stay in **TODO**. You can retry in the original session. The runner starts queued Claude work again after it observes a new response from that session.

In VS Code User settings, **Agent Dashboard: Open Codex Sessions In** controls how worker, reviewer, and planning sessions open. **Codex Sidebar** is the default. Select **Terminal** to resume them in the integrated terminal. If the sidebar cannot open a managed session, Agent Dashboard offers connection or retry and **Open in Terminal** for that session. On Windows, select **Terminal** for managed Codex sessions.

On macOS and Linux, **Agent Dashboard: Connect or Disconnect Codex Sidebar** uses the official extension's experimental CLI setting to share a Codex App Server with the runner. VS Code windows pick up the setting as they reload. A reply continues the original thread, moves its card to **In Progress**, and counts toward its recorded usage. Run the same command to restore your previous Codex CLI setting.

Use a card's **Review** action for history, changed files, tests, pending requests, and final acceptance. **Open in Terminal** connects to the same Codex thread and reuses the terminal in that window. Discovered Codex IDE conversations link to their Codex sidebar. Claude Code background jobs open through `claude attach`. For Claude Code worktree trust, use **Open Claude Code to Trust Worktree**, accept native workspace trust, and retry the task.

Managed Codex uses the approval settings from the pinned Planning Chat’s latest saved turn. When the chat has no saved settings, the runner reads Codex’s defaults for the project folder. Use **Project Settings → Codex Approvals** to choose the reviewer for a project. **Auto-review** lets Codex evaluate eligible tool requests. A project or repository that requires manual approval keeps the reviewed commit and test evidence in **Review**. Pending approvals and decisions also hold the card. [Codex Auto-review](https://learn.chatgpt.com/docs/sandboxing/auto-review)

The **Project Settings** gear opens **Require Review of Finished Work** in native VS Code Settings for the selected project. User settings set the default, which is on unless you change it. A registered project's Workspace or folder setting can override it. Task worktrees use the registered project's policy. The runner keeps the synchronized setting when VS Code closes or the runner restarts.

A dedicated Codex reviewer checks finished work, including cards already in **Review**. The runner prepares a merge in a separate checkout from the worker's exact commit and the configured integration branch's current head. The reviewer resolves conflicts there and checks the candidate against the published criteria, prerequisite results, and project instructions. A question keeps the reviewer session and checkout available while other cards can be checked.

With final review required, inspect the review evidence, edit the **Handoff**, and click **Approve**. When final review is optional and the project's approval policy permits it, the runner applies the checked candidate or records the verified deliverable. An advanced target triggers a fresh candidate and checks. Pending decisions are available in **Review** and through **Open Review Session**. If the reviewer requests changes, the card moves to **In Progress** as soon as the repair is queued. Both boards show the findings and any wait for the original worker. **Pause** holds new checks and integration. **Run** resumes eligible work, including recovery of a merge already applied by the runner.

Failed checks and unfinished worker changes can require repair in the original session. The existing card shows the reason and keeps the review draft. A queued repair waits for dispatch, agent availability, and the token budget. Once Codex receives the repair in its original session, the card moves to **In Progress**. For Claude Code, **Open Original Session with Repair** copies the request to paste into the attached session. If the same check fails again after repair, the card shows when the original session needs attention.

Manual approval and dedicated review share the runner's integration and repair flow. Review receipts, test evidence, and prior repair attempts survive a runner restart.

For an imported or linked session, review its latest response and the result shown in the card. With finished-work review off, the response must identify a commit or declare `Result: verification only` for manual acceptance. For a verification-only result, review the evidence in **Handoff** and click **Approve Verification**. For Git work, the card identifies a commit reported by the original session as `Commit: <hash>` and opens its patch with **View Reviewed Commit**. **Approve** uses the project's integration branch. If the result needs preparation, **Ask Original Session** sends a follow-up where supported or opens the original session with the request copied for you to paste.

Dependent tasks receive the reviewed notes with their prerequisite card IDs, source runs, and accepted commits or deliverables. Their worktree starts from the integration branch with the accepted changes. Each run keeps the prerequisite results it used.

When publishing a plan that includes work completed earlier, open its queued card and choose **Record Completed Work**. Enter the integration commit and how you verified the result. The board records Done without starting an agent session.

## Local discovery and storage

Claude Code discovery uses its Agent View inventory. The dashboard reads saved Codex threads and checks any running local Codex daemon for live sessions. Terminal opens sessions discovered on that daemon through the original connection. **Agent Dashboard: Set Up Codex Discovery** generates optional lifecycle hooks for Codex clients that use another server. Merge the entries into your hooks configuration and review and trust the commands in Codex. In the VS Code window where a Codex chat started, clicking the card can reopen that live chat in the sidebar. Available history is shown with an unknown status when live activity cannot be confirmed. [Codex hooks configuration](https://learn.chatgpt.com/docs/hooks#where-codex-looks-for-hooks)

When discovery hooks observe a chat from the Codex desktop app, clicking its card opens that chat in the app. [Codex desktop thread links](https://learn.chatgpt.com/docs/app/commands#chats)

Completed linked tasks stay Done when their original chats are reused for other work. To follow up in a Codex chat with discovery hooks, begin the new prompt with `Dashboard task <ID>`.

In the project window, a live Claude chat started in VS Code opens in its original sidebar. Live chats started in a terminal stay there, with available details on the card. Saved Claude chats can open beside the board, including chats from sibling Git worktrees with Claude Code for VS Code 2.1.300 or later. [Claude Code session links](https://code.claude.com/docs/en/vs-code#launch-a-vs-code-tab-from-other-tools)

The local data directory holds `dashboard.sqlite`, `Dashboard.code-workspace`, `GLOBAL_PLAN.md`, runner binaries and logs, and task worktrees. Project draft files live in their selected project folders. Codex and Claude Code use their native credentials and session files.

| Platform | Data directory | Runner connection |
| --- | --- | --- |
| macOS | `~/Library/Application Support/Agent Dashboard/` | Private Unix socket |
| Windows | `%LOCALAPPDATA%\Agent Dashboard\` | Named pipe restricted to the current user |
| Linux | `$XDG_DATA_HOME/agent-dashboard/`, defaulting to `~/.local/share/agent-dashboard/` | Private Unix socket |

Use a directory controlled by your account when setting `AGENT_DASHBOARD_DATA_DIR`.

## Build and test

Use Go 1.23 or newer, Node.js 22 or newer, and a native C compiler for SQLite. Use the Apple command-line developer tools on macOS, GCC on Linux, or x64 MinGW-w64 GCC on Windows. CI uses Go 1.26 and Node.js 24, with the UCRT64 MinGW-w64 toolchain on Windows. Linux packaging uses `musl-gcc` from `musl-tools` to build a static runner. Install dependencies with `npm ci`, then choose tests based on the change.

| Change | Command | Coverage |
| --- | --- | --- |
| Runner, plan parsing, scheduling, or agent adapters | `npm run test:runner` | Go tests for plan validation, queue and review state, Git worktrees, and agent protocol fixtures. |
| Extension utilities | `npm run test:extension` | Node unit tests without VS Code or a runner. |
| Local runner portability | `npm run test:local-runner` | Independent extension clients, private endpoint access, Git and agent paths with spaces, and SQLite history after restart. Run on each target OS. |
| Board routing | `npm run build`, then `npm run test:vscode:launcher` | Isolated VS Code windows check Activity Bar scope, window and tab reuse, and pinned-chat routing with a Codex sidebar fixture. |
| Open and edit plans | `npm run build`, then `npm run test:vscode -- --open-plan` | Both boards open Markdown preview and save source edits for two registered projects. A missing file shows a board error. |
| Codex chat intake | `npm run build`, then `npm run test:vscode -- --chat-intake` | An isolated macOS VS Code profile checks intake, card provenance, skill setup, and the adoption link. |
| Project Run and Pause | `npm run build`, then `npm run test:vscode -- --project-run` | Both boards share project state and one worker slot across runner and editor restarts. |
| Review recovery | `npm run package`, then `npm run test:vscode -- --review-recovery dist/agent-dashboard-<platform>.vsix` | The installed boards show reviewer activity and repairs across two projects. The fixture restarts the runner during review and after the Git update, and tests native input and required sign-off. |
| Plan review and publication | `npm run package`, then `npm run test:vscode -- --plan-review dist/agent-dashboard-<platform>.vsix` | Both boards follow external saves for new and adopted plans. The installed extension checks stale previews, publication while paused or running, and publication that sets the project to Run. |
| Plan publication with no isolated workbench | `npm run test:publication-board` | Headless Chromium loads the Global and Project Boards and uses the real runner to verify both publish actions, stale previews, queued review, and eligible starts. |
| Project agent limit | `npm run build`, then `npm run test:vscode -- --project-agent-limit` | Native User, Workspace, and folder settings, clearing an override, and persistence with VS Code closed. |
| Installed desktop package | `npm run test:vscode:package -- dist/agent-dashboard-<platform>.vsix` | A clean VS Code profile installs the VSIX and opens the board with the packaged runner, Git, and a native Claude fixture. The runner has only Git on its search path. |
| Board workflow or extension-to-runner integration | `npm run build`, then `npm run test:vscode` | The macOS pilot's two-window startup and publish, review, and reconnect workflow across master, project, and worktree windows. |
| Finished work review policy | `npm run build`, then `npm run test:vscode -- --review-policy` | Native User and project settings, runner restart, manual and automatic approval, pending input, repair, and successor dispatch. |

Use `npm run test:runner -- -run 'TestPlanValidation|TestPublishRequiresExactValidRevision'` to run only the plan and publish tests. `npm test` runs the Go and Node suites together.

Run `npm run package` with Node.js and the toolchain for the target architecture to write `dist/agent-dashboard-<platform>.vsix`. The **Desktop VSIX** GitHub Actions workflow builds and uploads one archive per target under the same extension ID and version. It checks the target metadata, executable architecture and version, and system library dependencies, then runs the installed desktop test. To run the archive check locally, use `python3 scripts/verify-vsix.py <platform> <vsix>` on the build host.

Pass two VSIXs in release order to the installed desktop test. It installs the newer VSIX while the previous runner is active and checks that activation connects both windows to the same updated process with the saved project, task history, and runner settings. For the macOS pilot, `npm run test:vscode --` accepts the same paths and runs the full workflow. The launcher command also accepts one VSIX path.

The VS Code tests use isolated profiles, disposable repositories, and simulated agents. Set `VSCODE_EXECUTABLE_PATH` to the test installation. The installed desktop smoke test can download VS Code when that variable is unset. On the owner's Mac, use the dedicated VS Code Insiders copy on Desktop 2 when it can open there without switching desktops. When Desktop 2 is unavailable, build the Linux package and run the workbench command under `xvfb-run -a` in Linux. If an isolated workbench is unavailable, run the applicable runner and headless board tests and record any remaining native-window checks. The development plan tracks signed-in agent validation.

For headless board tests, set `CHROMIUM_EXECUTABLE_PATH` to an installed Chromium executable or run `npx playwright-core install chromium` to install the pinned test browser. The publication check uses disposable repositories and local agent fixtures.

### Publish a desktop release

Use `npm version <version> --no-git-tag-version` to update the extension version and lockfile, then land the version commit on `main`. A push to `main` publishes `v<version>` after all four Desktop VSIX jobs pass packaging, archive verification, and the installed smoke test. The publishing job downloads the four VSIXs from that run, checks their names and uploaded checksums, and tags the tested commit. The release includes GitHub-generated notes and a link to the source run. Pull requests, other branches, and manual runs still provide downloads in Actions.

If the build or publication fails, open the original `main` push under **Actions → Desktop VSIX** and choose **Re-run all jobs** to rebuild the four artifacts for the same commit. An interrupted upload leaves a draft that the publishing job can finish. Published versions are skipped on later runs. If a tag already points to another commit, use a new extension version for the next commit.

If GitHub denies draft or tag creation for an older commit after workflow files on `main` change, have a maintainer authorized to tag that commit create the missing `v<version>` tag at the full commit SHA shown on the original Actions run. Rerun that push. The publisher checks the tag against the tested commit before publishing. Reruns use the publisher from the original commit, so use a fresh version on `main` if the historical run still fails with a workflow permission error. [GitHub release permissions](https://docs.github.com/en/rest/releases/releases#create-a-release) · [Rerunning workflows](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/re-run-workflows-and-jobs)

Run `node --test test/unit/desktop-release.test.js` to check the workflow gate and release recovery with fixtures.

## License

Agent Dashboard is licensed under the Universal Permissive License (UPL), Version 1.0 (`UPL-1.0`). Each VSIX includes the full text in `LICENSE.txt`, along with `THIRD_PARTY_NOTICES.txt` and the third-party license texts in `licenses/`.
