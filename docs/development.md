<!-- Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl. -->

# Agent Dashboard development guide

[Agent Dashboard README](../README.md)

## Build and test

Use Go 1.23 or newer, Node.js 22 or newer, and a native C compiler for SQLite. Use the Apple command-line developer tools on macOS, GCC on Linux, or x64 MinGW-w64 GCC on Windows. CI uses Go 1.26 and Node.js 24, with the UCRT64 MinGW-w64 toolchain on Windows. Linux packaging uses `musl-gcc` from `musl-tools` to build a static runner. Install dependencies with `npm ci`, then choose tests based on the change.

| Change | Command | Coverage |
| --- | --- | --- |
| Runner, plan parsing, scheduling, or agent adapters | `npm run test:runner` | Go tests for plan validation, queue and review state, Git worktrees, and agent protocol fixtures. |
| Extension utilities | `npm run test:extension` | Node unit tests without VS Code or a runner. |
| Local runner portability | `npm run test:local-runner` | Independent extension clients, private endpoint access, Git and agent paths with spaces, and SQLite history after restart. Run on each target OS. |
| Board routing | `npm run build`, then `npm run test:vscode:launcher` | Isolated VS Code windows check Activity Bar scope, window and tab reuse, and pinned-chat routing with a Codex sidebar fixture. |
| Open and edit plans | `npm run build`, then `npm run test:vscode -- --open-plan` | Both boards open Markdown preview and save source edits for two registered projects. A missing file shows a board error. |
| Claude session opening | `npm run build`, then `npm run test:vscode -- --claude-sessions [claude-code.vsix]` | Opens saved chats in an isolated profile with the supplied official Claude Code VSIX. Omit the VSIX to test the terminal fallback with the same fixture. |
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

## Publish a desktop release

Use `npm version <version> --no-git-tag-version` to update the extension version and lockfile, then land the version commit on `main`. A push to `main` publishes `v<version>` after all four Desktop VSIX jobs pass packaging, archive verification, and the installed smoke test. The publishing job downloads the four VSIXs from that run, checks their names and uploaded checksums, and tags the tested commit. The release includes GitHub-generated notes and a link to the source run. Pull requests, other branches, and manual runs still provide downloads in Actions.

If the build or publication fails, open the original `main` push under **Actions → Desktop VSIX** and choose **Re-run all jobs** to rebuild the four artifacts for the same commit. An interrupted upload leaves a draft that the publishing job can finish. Published versions are skipped on later runs. If a tag already points to another commit, use a new extension version for the next commit.

If GitHub denies draft or tag creation for an older commit after workflow files on `main` change, have a maintainer authorized to tag that commit create the missing `v<version>` tag at the full commit SHA shown on the original Actions run. Rerun that push. The publisher checks the tag against the tested commit before publishing. Reruns use the publisher from the original commit, so use a fresh version on `main` if the historical run still fails with a workflow permission error. [GitHub release permissions](https://docs.github.com/en/rest/releases/releases#create-a-release) · [Rerunning workflows](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/re-run-workflows-and-jobs)

Run `node --test test/unit/desktop-release.test.js` to check the workflow gate and release recovery with fixtures.
