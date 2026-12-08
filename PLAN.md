# Local coding agent dashboard

**Approved implementation plan**

Build a Kanban board in VS Code for planning, dispatching, and reviewing work across projects. A local runner keeps eligible tasks moving while VS Code is closed. The board also finds work you start directly in Codex or Claude Code, adds it to the global plan, and links to the existing session.

## Who it serves

| Role | User story |
| --- | --- |
| Planner | I can start a plan in a folder I choose, return to that project's planning chat as new work comes up, and publish its Markdown tasks with visible prerequisites. |
| Project owner | I can oversee all projects and agent activity in one board, then open a focused board alongside a project's files. |
| Developer | I can start an agent in my terminal or editor and find its task on the board without entering it again. |
| Reviewer | I can open a card, inspect the session and the files in its worktree, answer a question, or validate the result and release dependent work. |

## Product scope

The proposed MVP is a single-user macOS setup with multiple local Git repositories and Codex and Claude Code using your existing subscriptions. Projects can live in different folders anywhere on the Mac. Open a **Global Board** for oversight and a **Project Board** when working in one project's VS Code window. **Max Concurrent Agents** defaults to **5** across all projects. The runner uses its project registry to keep working while the editor is closed and the Mac is awake.

On the Global Board, each project has a collapsible swimlane with **TODO**, **In Progress**, **Review**, and **Done** columns. A collapsed lane still shows its column counts. TODO cards show waiting prerequisites by ID or indicate that they are ready and waiting for a slot. The global header shows confirmed active sessions, including work started outside the board, and the runner's dispatch capacity.

Each card shows run status and provides access to its Git diff and available test results. Clicking it focuses the existing session in the agent's native UI wherever the launcher supports it. A new run uses the project's default agent unless the task specifies one. Follow-ups continue with that run's agent and session.

Later versions can add a browser dashboard, a remote runner for work while the Mac is off, shared review, and issue tracker integration. Cross-project dependencies that require artifact transfer and additional coding agents can follow once the local workflow is proven.

## Design choice

| Approach | Benefit | Cost |
| --- | --- | --- |
| VS Code extension only | One install and a quick prototype. | Queue execution is tied to the extension host's lifetime. |
| **VS Code extension with a local runner** | Editor-native board plus a queue that runs independently of the editor. The runner can serve another UI later. | Adds a local process and requires reconnect and recovery handling. |
| Standalone web dashboard with a runner | Works across editors and provides a route to shared access. | Adds a separate UI and delivery path from the start. |

Use the extension and local runner. The extension renders the board and provides navigation to agent sessions. The runner owns scheduling, Git worktrees, review state, and discovery. SQLite stores task state and run records. Symphony's polling, dispatch, and recovery flow is a reference for the runner. [VS Code Webview API](https://code.visualstudio.com/api/extension-guides/webview) · [Symphony specification](https://github.com/openai/symphony/blob/main/SPEC.md)

```mermaid
flowchart LR
    Plan["Project PLAN.md"] -->|Publish| Runner["Local runner"]
    Board["Global and Project Boards"] <-->|Task state and review| Runner
    Runner <--> State[("SQLite")]
    Runner <-->|Dispatch and session events| Agents["Codex and Claude Code"]
    External["Sessions started outside the board"] -->|Discovery| Runner
    Runner --> Global["Global plan"]
```

### Concurrency

The runner fills every available slot with ready work. Set **Max Concurrent Agents** in the extension and save the effective value in the runner so the same limit applies across VS Code windows and after the editor closes. The ceiling limits new starts when several sessions are using subscription quota or running builds and tests on the same Mac.

Count confirmed active top-level sessions, including discovered sessions, when deciding whether to start another task. Show sessions waiting for input separately in the header. If manual starts, review replies, or a lower setting put the count over the ceiling, let those sessions continue and hold further automatic starts until a slot opens. TODO cards can show **Ready · waiting for a slot**.

### Global and project boards

Use `Dashboard.code-workspace` as the master workspace. It can start with an empty Explorer. The **Global Board** has every registered project and the **Unassigned** swimlane. The **Project Board** shows one project's tasks, planning chat, counts, and review actions. Both are views of the same task records and use the same runner and dispatch limit. A review in either view updates the same card. [VS Code workspaces, including saved workspaces without folders](https://code.visualstudio.com/docs/editing/workspaces/workspaces)

**Open Board** uses the window context. Match the saved `workspace.workspaceFile` URI to the master workspace to open the Global Board, regardless of which folders are in its Explorer. In a single-folder window, resolve the folder against the runner's registered project paths and known worktrees to open the Project Board. Other windows default to the Global Board. The **Agent Dashboard** icon in the Activity Bar opens the Global Board in the current window. **Open Global Board** is also available from the Command Palette. [VS Code workspace API](https://code.visualstudio.com/api/references/vscode-api#workspace)

### Session navigation

Open each board as a center editor tab. In a project window, the **Explorer** on the left is rooted at the project or worktree you opened. Clicking a card focuses its existing conversation in the **right-hand Secondary Side Bar** where the native extension supports it. [VS Code Webview API](https://code.visualstudio.com/api/extension-guides/webview) · [VS Code layout](https://code.visualstudio.com/docs/configure/custom-layout#_secondary-side-bar)

A **managed** session was started by the runner, which tracks its lifecycle and worktree. An **imported** session was started elsewhere, and the runner observes it through the source agent. Both use the same **Open Session** action. For a live session, preserve the client that owns it or attach to the same running backend. A saved transcript can provide history when the running session's client cannot be reached. [VS Code external session ownership](https://code.visualstudio.com/docs/agents/run/sessions/manage-sessions#_view-sessions-from-other-applications)

| Agent | Native window and live fallback |
| --- | --- |
| Codex | Opt in with **Connect or Disconnect Codex Sidebar**. Both the sidebar and the runner connect to the same Codex App Server, which owns the conversation. Clicking a card opens that thread beside the board. **Review** shows history, replies, and acceptance. **Open in Terminal** connects to the same thread. The native sidebar setup uses the official extension's experimental CLI setting and applies as VS Code windows reload. [Codex extension commands](https://learn.chatgpt.com/docs/developer-commands#extension-commands) · [Codex terminal connection](https://learn.chatgpt.com/docs/app-server#connect-the-cli-terminal-ui) |
| Claude Code | The native VS Code extension documents a session-ID link and a sidebar preference. Test opening a worktree session from the Global Board and from its project or worktree window. For a running background job, `claude attach` is the documented live path. Use it in a VS Code terminal beside the board when the native pane cannot attach to the live job. [Claude VS Code session links](https://code.claude.com/docs/en/vs-code#launch-a-vs-code-tab-from-other-tools) · [Claude background sessions](https://code.claude.com/docs/en/agent-view#manage-sessions-from-the-shell) · [VS Code terminal editors](https://code.visualstudio.com/docs/terminal/basics#_terminals-in-editor-area) |

If a managed Codex approval stays with the runner's App Server connection, show the pending request on the card and send the decision through that connection. If opening a Claude session requires its folder in the active workspace, use its project or worktree window for that link. Verify the requested session opens before routing review there. [App Server approvals](https://learn.chatgpt.com/docs/app-server#approvals) · [Claude VS Code session links](https://code.claude.com/docs/en/vs-code#launch-a-vs-code-tab-from-other-tools)

### Project planning and file access

Give each registered project one pinned **Planning Chat**, accessible from its swimlane and its Project Board. Start it in the project's folder with Codex or Claude Code, or pin an existing session for that project. Save the agent and native session ID with the project so the shortcut returns to the same conversation across windows and restarts. You can replace the pinned session and pick up from the project's `PLAN.md`. Other chats with access to the project can also contribute to that draft. Verify project-scoped launch and reopen from both board views for each agent. When needed, use the project window or show the saved session name for selection in the native picker.

**New Project Plan** in the Global Board prompts you to select an existing folder or choose a parent folder and name for a new one. It registers that path, opens the existing `PLAN.md` or creates a draft from the template, and opens the project's planning chat. Selecting a registered project returns to its plan and chat. You can draft in a new folder immediately. The runner can dispatch code tasks once the repository has an integration branch and you explicitly publish the plan. [VS Code folder picker and workspace API](https://code.visualstudio.com/api/references/vscode-api)

When creating a project in the master workspace, offer **Add to Master Explorer**, off by default. The master workspace can reference the project's absolute path and display it as an Explorer root. You can also use VS Code's **File > Add Folder to Workspace** in the master window later. The runner registry determines which projects appear on the board. The workspace folder list determines which files appear in the master Explorer. [VS Code multi-root workspace paths and Explorer](https://code.visualstudio.com/docs/editing/workspaces/multi-root-workspaces)

| Where you click | What opens |
| --- | --- |
| Project name in a swimlane | Its `PLAN.md` in the editor. |
| **Open Project Window** in a swimlane | The registered project folder in a dedicated VS Code window with its Explorer and Source Control. Run **Open Board** there when you want its Project Board. |
| **View Changes** on a card | Files and diffs from the agent's actual Git worktree, available from the board with any recorded test evidence. |
| **Open Worktree** on a card | The task's checkout in its own VS Code window, with its files, Source Control, and terminals rooted there. Show this action when the worktree exists. |
| **Open Board** in the Command Palette | The Project Board in a project or worktree window, or the Global Board in the master workspace and other windows. |
| **Open Global Board** in the Command Palette | The Global Board in the current window. |
| **Open Master Workspace** in the Command Palette | The saved master workspace for a dedicated Global Board window. |

A file opened from **View Changes** uses the worktree path for that run, so you see the changes on the task's branch from either board. [VS Code file, diff, and folder commands](https://code.visualstudio.com/api/references/commands) · [Git worktrees](https://git-scm.com/docs/git-worktree)

### Agent integration and subscription usage

Use each vendor's installed tool and native login flow. The runner starts work in the task's worktree, observes status, and opens the existing session for review. It records the agent, native session ID, worktree, and task revision for each run.

For Codex approval routing, read the pinned planning thread’s latest saved turn settings and fall back to effective Codex configuration for the project folder. A per-project reviewer choice can select Auto-review or Manual approval. Apply the resolved policy and reviewer to new workers and runner-managed follow-ups in their worktrees. Verify that a saved Auto-review preference reaches the worker RPC, the project default covers a blank planning chat, and clarification and final validation still reach Review. [Codex Auto-review](https://learn.chatgpt.com/docs/sandboxing/auto-review)

- **Codex.** Launch the built-in App Server from the installed `codex` executable under the local ChatGPT sign-in. Use it for live events and review responses. Check the active account through `account/read`. Pin a tested Codex version for the pilot because the App Server command is experimental. [Codex authentication](https://learn.chatgpt.com/docs/auth) · [App Server authentication](https://learn.chatgpt.com/docs/app-server#auth-endpoints) · [App Server support status](https://learn.chatgpt.com/docs/mcp-server#use-the-codex-app-server)
- **Claude Code.** Run the installed `claude` binary under your Claude subscription. Dispatch with `claude --bg`, track status and wait reasons with `claude agents --json`, and open the session with `claude attach` in a VS Code terminal. Anthropic documents that Agent View background sessions draw from your subscription quota. Verify background launch and workspace trust on the pilot's worktrees. [Claude Code Agent View](https://code.claude.com/docs/en/agent-view) · [Claude Code authentication](https://code.claude.com/docs/en/authentication)

Require verified subscription authentication for automatic dispatch and keep runs queued when login needs attention or the provider reports a quota limit. Accept only the native subscription sign-ins for runner-managed work, including when an environment or profile supplies a different credential. Check the effective credentials in the worktree and background process during the pilot. [Claude Code CLI reference](https://code.claude.com/docs/en/cli-reference) · [App Server account methods](https://learn.chatgpt.com/docs/app-server#auth-endpoints)

Saving a positive **Runner token limit** allows signed-in Codex tasks to follow the workspace's billing rules across projects. The runner checks the ChatGPT sign-in and applies reported usage and spending limits. A limit of `0` requires verified included usage. [Business workspace spend controls](https://help.openai.com/en/articles/20001155-managing-credits-and-spend-controls-in-chatgpt-business)

**Runner token limit** sets one budget for the input and output tokens reported by dashboard-managed Codex sessions across all projects. Keep the counter in the runner database and increment it from advances in each native thread's cumulative total. On exhaustion, hold queued work and interrupt active managed turns. In-flight model requests can overshoot before usage arrives. A manual reset clears the shared counter and preserves per-run usage. With a positive limit, hold automatic work from unmetered agents. Planning and imported sessions run independently. [Codex App Server turn events](https://learn.chatgpt.com/docs/app-server#turn-events) · [Interrupt a turn](https://learn.chatgpt.com/docs/app-server#interrupt-a-turn)

Check the accounts' paid usage settings before unattended dispatch. Business Standard and Premium seats use the included allowance first, then eligible Codex usage can draw on shared workspace credits. Existing credits can be spent with automatic reload off. For included-allowance-only validation, use Claude with Usage credits disabled and verify that Codex has automatic reload off and zero spendable usage credits. [Claude usage credits](https://support.claude.com/en/articles/12429409-manage-usage-credits-for-paid-claude-plans) · [ChatGPT Business credits and spend controls](https://help.openai.com/en/articles/20001155-managing-credits-and-spend-controls-in-chatgpt-business)

## Installation and storage

Ship one `darwin-arm64` `.vsix` for the pilot. It bundles the VS Code extension and the local runner executable. Use **Extensions: Install from VSIX** or `code --install-extension <file>.vsix`. VS Code puts the package in its normal per-user extension directory, `~/.vscode/extensions/` by default. [Install from VSIX](https://code.visualstudio.com/docs/configure/extensions/extension-marketplace#_install-from-a-vsix) · [Platform-specific extensions](https://code.visualstudio.com/api/working-with-extensions/publishing-extension#platformspecific-extensions)

On first use, **Start Runner** places the bundled executable in the app's data directory and starts it as an independent user process. Opening another VS Code window reconnects to that runner. **Stop Runner** lets you shut it down explicitly. Launch at login can be an opt-in later. The pilot uses the installed Codex and Claude Code binaries and their own sign-in and session storage. Enabling optional discovery hooks is a separate setup action.

The runner's data directory on macOS is `~/Library/Application Support/Agent Dashboard/`. Keep it separate from the versioned extension package so an extension update can reuse the same data. [macOS application support directory](https://developer.apple.com/library/archive/documentation/FileManagement/Conceptual/FileSystemProgrammingGuide/MacOSXDirectories/MacOSXDirectories.html)

| Item | Location and ownership |
| --- | --- |
| Project plan | `<repo>/PLAN.md` is the editable Markdown draft for that project. |
| Project registry, pinned planning sessions, published revisions, task state, and review records | `dashboard.sqlite` in the app data directory. The runner owns database writes. |
| Master VS Code workspace | `Dashboard.code-workspace` in the app data directory. It stores the optional folders added to its Explorer. |
| Global Markdown plan | `GLOBAL_PLAN.md` in the app data directory. The runner regenerates this readable view of the SQLite records, including discovered tasks. |
| Runner files | `bin/`, `logs/`, and `worktrees/` in the app data directory. Each managed worktree belongs to its project's Git repository. |

## Plan format and publishing

Ship a small Markdown template and point project `AGENTS.md` guidance at it. Use one consistent structure for tasks and let the rest of the plan hold product and design notes. A drafting skill could guide planning across repositories and run the same checks. The pilot can use repository guidance and the template directly. [Codex project guidance](https://learn.chatgpt.com/docs/agent-configuration/agents-md) · [Codex skills](https://learn.chatgpt.com/docs/build-skills)

Proposed task format for project plans:

```markdown
## Tasks

### REPORT-01 Export reports as CSV

- Depends on: none
- Agent: codex

Add a CSV export action to the report screen.

#### Acceptance criteria

- The CSV includes the visible columns in the same order as the report.
- An empty report exports the headers and zero data rows.
```

The runner's validator checks that each task has a unique project-scoped ID, a description, acceptance criteria, valid prerequisite IDs, and a supported agent override if one is set. It rejects cycles and reports errors by file line and task. **Check Plan** and **Publish Plan** call the same validator. The review is where you confirm that the tasks, dependencies, and acceptance criteria make sense for the project.

1. **Edit and check.** Refine `PLAN.md` in the planning chat. Saving or checking refreshes the draft preview. The preview shows which cards would be added, changed, or removed and which tasks would be eligible to start.
2. **Publish the reviewed revision.** Click **Publish Plan** in VS Code after reviewing the preview. The action targets that project's exact saved revision. The runner rechecks it and activates the validated snapshot in a single database transaction. If the file changed since preview, refresh the preview before publishing. Publishing the same revision again returns the existing result.
3. **Dispatch automatically.** The runner picks up eligible tasks from the published snapshot when dispatch is enabled. You can keep editing the next draft while agents work from the published version.

The pilot uses the VS Code command as the explicit publish action. A later chat integration can invoke the same action through a connected tool when you explicitly ask it to publish a specific plan. Ordinary feedback such as “looks good” is part of draft review. [Connecting tools to Codex](https://learn.chatgpt.com/docs/extend/mcp)

## From plan to Done

1. **Publish.** Activate a reviewed revision. For the MVP, dependencies are within a project. An active run keeps the task revision it started with.
2. **Dispatch.** The runner checks for eligible work after a publish, a prerequisite clears, or an agent frees a slot. A periodic check catches missed events. It claims each eligible task once, creates a feature branch and isolated worktree from the project's integration branch, and moves the card to **In Progress** when the run starts. [Git worktree documentation](https://git-scm.com/docs/git-worktree)
3. **Ask or validate.** Questions, permission requests, and work ready for validation appear in **Review** with the reason visible. Open the existing Codex or Claude Code session to answer a live request or send feedback. The card returns to **In Progress** as work resumes. Final review shows the result, acceptance criteria, diff, and test evidence where available.
4. **Approve.** Click **Approve** to integrate the task's committed result and save its handoff. The runner closes successful, clean task worktrees whose commits are already on the integration branch and whose requests are resolved. A dependent code task starts from a revision that contains its approved prerequisites and receives a saved copy of their handoffs.

## Work started outside the board

Discover local sessions under your account on startup and periodically. Claude Code provides a documented JSON inventory with activity and wait reasons. Codex App Server lists stored threads and reports live state for threads on its connected server. Use the running local Codex daemon, when present, to read its loaded threads and open their original sessions. For clients on other servers, use lifecycle hooks when supported. Display **Status unknown** with the last activity when only history is available. [Claude Code session inventory](https://code.claude.com/docs/en/agent-view#read-session-state-from-a-script) · [Codex thread status](https://learn.chatgpt.com/docs/app-server#track-thread-status-changes) · [Codex hooks](https://learn.chatgpt.com/docs/hooks)

- Match a pinned planning session to its project and show its activity in the swimlane header. Include it in the active count while it is working. For worker sessions, match an explicit task ID when available or create one global plan entry for an identifiable task with evidence of current work or a pending request. Use the agent and native session ID to avoid duplicate cards. Derive an editable title from the session title or the user's request.
- Match the working directory or worktree to a registered project. Place unmatched work in an **Unassigned** swimlane so it is still visible. Allow an imported card to be linked to an existing task during review.
- A confirmed working session appears in **In Progress**. An observed request for input or a completed run goes to **Review**. The original client owns the session and receives replies. A turn ending, a terminal closing, or a process disappearing can prompt review of the result before **Done**.
- Show imported cards in the global plan as soon as they are discovered. Generate `GLOBAL_PLAN.md` in local runner storage from the board's task records so it includes both published and imported work.

## Failure cases and cost

| Case | Expected behavior |
| --- | --- |
| Missing dependency, duplicate ID, or cycle | Report the affected task IDs and keep the previously published revision active. |
| The draft changes after preview, or Publish is retried | Refresh a stale preview. Reuse the published revision on a duplicate submission. |
| Plan changes during a run | Preserve the run's published revision. Apply valid edits to subsequent dispatches. |
| The folder is already registered | Reopen its existing plan and swimlane. |
| A pinned planning session is unavailable | Offer to pin a replacement for that project. |
| VS Code reloads while adding the first workspace folder | Reconnect and continue project setup from the saved registration. |
| A project folder is removed from the master Explorer | Update file browsing in that window. The Global Board reads the project and tasks from the runner registry. |
| Concurrent scheduler ticks or a runner restart | Use a transactional claim per task and record the native session ID when available. Reconcile uncertain launches with the agent before retrying. |
| The active count exceeds Max Concurrent Agents | Let active sessions continue. Hold new automatic starts until there is capacity. |
| Agent is interrupted or stops reporting | Recover the saved session when possible. Use the latest confirmed activity and surface interrupted work in Review when it needs a decision. |
| A prerequisite succeeds in its worktree but is still awaiting integration | Keep its successors blocked until the approved work is available on the integration branch. |
| Permission or clarification expires while a run is disconnected | Show the current request state and continue in the saved session when possible. |
| Subscription sign-in expires or the plan reaches its limit | Pause automatic dispatch for that agent. Show the sign-in or quota reason, and resume when the provider reports that work can continue under the subscription. |

Graph validation takes `O(tasks + dependency links)` time and space per publish. A full eligibility pass has the same time bound. At this scale, use one dispatcher and avoid rescanning complete transcripts at every tick. Agent runs, worktree setup, and project tests dominate the cost. Limit automatic starts and reuse the same session and worktree for follow-ups.

## Implementation phases

### 1. Verify the integration

- [x] **ADE-01** Prove Codex start, activity streaming, questions and approvals, and resume by ID under ChatGPT subscription sign-in. Test opening the original managed thread in the native right pane while work is active. Verify the same-server terminal path and effective auth in a disposable Git repository. Test starting and reopening a project's planning chat from its own window and the master workspace.
- [ ] **ADE-02** Prove Claude Code's native subscription flow. Dispatch a background run from a worktree, read its wait state, test the native VS Code session link and right pane, and verify `claude attach` can answer in the original live job and reconnect after a runner restart. Check effective auth inside the worker session. Test starting and reopening a project's planning chat from its own window and the master workspace.
- [x] **ADE-03** Test external discovery for Codex CLI, the Codex VS Code extension, and Claude Code. Verify which sessions already in flight are visible after runner startup, which expose live status, and which can be focused in their original client. Record Desktop coverage where available.

### 2. Build the local runner and queue

- [x] **ADE-04** Initialize the project repository and scaffold the VS Code extension, independent runner, and app data directory. Verify that the extension reconnects to the same runner after reloading VS Code.
- [x] **ADE-05** Add project registration, pinned planning session records, the Markdown template, the shared validator, explicit publishing, and persistent task and run state. Depends on `ADE-04`. Verify two repositories, reuse of an existing project and its plan, draft-only edits, rejection of invalid or stale drafts, idempotent publishing, and a task blocked by a valid prerequisite.
- [ ] **ADE-06** Create worktrees and launch agent runs through the native tools. Depends on `ADE-01`, `ADE-02`, and `ADE-05`. Verify two independent tasks run at the same time on separate branches with tracked session IDs and subscription sign-in.
- [x] **ADE-07** Implement event-driven dispatch, periodic reconciliation, a configurable five-slot default, subscription checks, and restart recovery. Depends on `ADE-06`. Verify one run per claim across repeated ticks and restart, an eligible successor after a Done prerequisite, and that changing the limit affects new starts. Check that recognized outside activity consumes available capacity and test the quota and sign-in holds.

### 3. Build the board and review flow

- [x] **ADE-08** Build the center editor Kanban board with per-project collapse, column counts, blocked reasons, Max Concurrent Agents, and the active-agent header. Add the master workspace, Global and Project Board scopes, folder selection for New Project Plan, optional Explorer folders, and the window and board commands. Depends on `ADE-05` and `ADE-07`. Verify board scope and shared updates from the master, project, and worktree windows in a VS Code Extension Development Host.
- [x] **ADE-09** Add native session navigation, the compatible live fallback, a pinned Planning Chat per swimlane, worktree diffs and windows, and final validation. Depends on `ADE-07` and `ADE-08`. Verify that planning shortcuts return to the right project, worker replies reach the correct session, and files open from the task's worktree.
- [x] **ADE-15** Explain when dispatch is paused or held on the board. Depends on `ADE-08`.

### 4. Import outside work

- [x] **ADE-10** Connect the discovery sources, map worktrees to projects, and create or link global plan tasks. Depends on `ADE-03`, `ADE-05`, and `ADE-08`. Verify that existing work appears once, even after a restart, pinned planning activity appears in its swimlane header, and unregistered folders appear in **Unassigned**.
- [x] **ADE-11** Add original-session links, a history view where supported, and the global Markdown projection. Verify that an imported card can display available history, launch the fixture's original native session, and appear once in the global plan. Live launcher coverage depends on `ADE-03` and `ADE-09`.

### 5. Validate and package the pilot

- [x] **ADE-12** Run the Codex workflow below in VS Code under ChatGPT subscription sign-in. Depends on `ADE-01`, `ADE-07`, `ADE-09`, `ADE-11`, and `ADE-14`. Record effective auth, results for supported launchers, and reconnect and restart behavior. The signed-in Claude Code and simultaneous two-agent checks are tracked in `ADE-02` and `ADE-06`.
- [x] **ADE-13** Package the extension and runner in one Apple silicon VSIX. Verify installation in a fresh VS Code profile, one task from publish to Done with a simulated worker, and reuse of the same data directory and task history after a package update. Live pilot acceptance depends on `ADE-12`.
- [x] **ADE-14** Move a previously discovered session into its project when its folder is registered. Depends on `ADE-10`. Validate it with the Codex conversation implementing this plan.

### 6. Task usage, handoffs, and planning setup

- [x] **ADE-16** Show provider-reported token usage and available cost on task cards.
- [x] **ADE-17** Record a handoff alongside the accepted result in Review.
- [x] **ADE-18** Include accepted handoffs when starting dependent work. Depends on `ADE-17`.
- [x] **ADE-19** Give each new planning chat the project task-writing instructions.
- [x] **ADE-20** Roll up recorded task usage at the project level. Depends on `ADE-16`.
- [x] **ADE-21** Enforce a shared token budget for managed Codex work. Depends on `ADE-07` and `ADE-08`.

### 7. Finish reviews and release successors

- [x] **Queue.** Show how many published TODOs are eligible and keep their specific hold reasons visible. Verify an open slot with unfinished prerequisites reports zero ready tasks.
- [x] **Approval.** Use the committed result in the task worktree when the reviewer clicks **Approve**. Verify fast-forward and parallel changes, preserve drafts, and keep conflicted or uncommitted work in Review.
- [x] **Reconciliation.** Close clean, successful runs whose commits are already integrated. Keep results and handoffs tied to the original run and release successors from the accepted branch. Verify on disposable repositories and reconcile already completed work on the live board.

The 0.1.23 VSIX exercised **Approve** in an isolated workbench. The runner merged the task's commit and persisted its handoff across a restart. Runner tests cover parallel branches, conflicts, a separate integration checkout, uncommitted changes, and an already merged prerequisite with an unanswered question. On the live board, every queued Codex task initially had unfinished prerequisites. Recording the merged results released the newer published revision of ADE-01.

### Implementation verification

- ADE-01 rechecked the live Global Board with runner `0.1.22` and Codex App Server `0.174.0-alpha.17`. The runner's App Server reported ChatGPT Business sign-in. The ADE-01 card ran in its own Git worktree and showed assistant and command activity while usage increased against the shared 100,000,000-token limit. The earlier authorized Business pilot supplied the hosted launch, final Review, and Done evidence from one model turn.
- The native App Server replayed ADE-01 review in an isolated VS Code profile with a loopback model and simulated Business account status. The Review drawer answered a structured clarification and approved a harmless command on the original turn. A text reply resumed the original thread ID for a second completed turn, and the card was accepted into Done. The official Codex sidebar `26.1201.41126` attached while the clarification was pending using the runner's App Server. The native terminal attached to that same thread over the original Unix socket. [Codex App Server](https://learn.chatgpt.com/docs/app-server#connect-the-cli-terminal-ui)
- The loopback worker recorded 492 tokens. With the shared limit set to that total, a task in a second project stayed in TODO. The Global Board and Project Board reopened the same pinned native planning thread in separate VS Code windows. The App Server reported the registered project directory and zero model turns for the planning thread.
- Runner tests cover invalid and stale drafts, idempotent publishing, concurrent worktree creation with simulated agents, shared slots, discovery, restart recovery, and Git acceptance before a dependent starts. Before a prepared worktree launches, the runner rechecks dispatch settings, available slots, and the published task definition. Tests cover pausing before and after authorization, retrying a saved Codex session, and zero worker starts over repeated polls with an empty queue or a prerequisite in Review.
- The installed Codex App Server created a blank project-scoped thread. A second native protocol client read and resumed the same ID over the private Unix socket. The signed-in Codex CLI at `0.173.0-alpha.4.1` also resumed the exact ID of a disposable saved thread over its App Server socket during a navigation check with model calls blocked. The App Server transport tests exercise routing a simulated permission request back through its owning connection.
- With ChatGPT sign-in, the Global Board opened distinct blank Codex planning chats for two projects. The Project Board reopened the exact chat pinned for its project. The App Server verified both native IDs, project directories, and zero model turns.
- The installed v0.1.5 VSIX exercised managed review through the native Codex App Server with a scripted loopback model endpoint. A structured question stayed pending after closing VS Code and reopening the board from a fresh profile. Review sent the answer and the subsequent approval for a harmless command back through the owning connection. A text clarification resumed the exact same thread and the result was accepted into Done.
- The installed Codex App Server `0.174.0-alpha.17` kept a managed thread alive while the dashboard runner restarted during a pending question. The replacement runner subscribed to the original thread, received the pending request, and routed the answer and subsequent command approval over the new connection. The original task reached final Review with no duplicate thread or turn. This check used a loopback model and a simulated account-status response. [Codex App Server thread resume](https://learn.chatgpt.com/docs/app-server#start-or-resume-a-thread)
- The installed Codex terminal joined the same App Server socket after a question was already pending. It received the question and the subsequent command approval, and both replies reached the original managed turn. A text follow-up from that terminal completed the same thread and the dashboard accepted the task into Done. [Codex terminal connection](https://learn.chatgpt.com/docs/app-server#connect-the-cli-terminal-ui)
- A Codex-only pilot published a task from VS Code and ran one authorized turn using the installed Codex executable and ChatGPT Business sign-in. The runner created a disposable worktree, recorded the native session, and moved the task through TODO and In Progress to Review with the expected output. The pilot used a separate test runner that allowed a single turn with shared workspace credits if needed. A follow-up restored the saved thread in the packaged runner with dispatch paused, opened its exact session in a native Codex terminal editor from the card, and accepted the result into Done. A second App Server client verified that the thread contained one completed turn. That runner version held automatic starts under the included-only setting because the usage response reported workspace credits and omitted included-usage status.
- The installed Codex App Server `0.174.0-alpha.17` leaves billing to the signed-in account and its workspace controls. Under the included-only setting, the eligible Codex cards stayed in TODO with automatic dispatch enabled. ADE-01 rechecked the pilot runner's socket and confirmed ChatGPT Business sign-in. The usage response still reported `hasCredits` and `unlimited` as true, with `ordinaryUsageAllowed`, both usage windows, and the individual spend cap set to null. The response established the reason for the included-usage hold in that test. [Codex App Server protocol](https://learn.chatgpt.com/docs/app-server) · [Business workspace spend controls](https://help.openai.com/en/articles/20001155-managing-credits-and-spend-controls-in-chatgpt-business)
- A Codex protocol fixture reproduced the Business usage response. Included-only dispatch kept every task queued. Enabling workspace credits started one eligible worker, filled its configured slot, and kept the dependent task queued. The same fixture verified that turning the setting off held new work and that API-key sign-in and reported spend limits remained ineligible.
- With a limit of 100 tokens, the native Codex App Server reported 123 from a loopback model. The runner interrupted the original turn and held the next card in TODO. Resetting the counter kept the run's 123 tokens. A targeted scheduler test verified that two projects share the counter, repeated updates count once, imported and planning threads are excluded, the limit survives reopening SQLite, and the queue resumes after reset.
- In an isolated VS Code profile, the v0.1.18 VSIX saved and displayed a 1,000-token limit. Canceling workspace credit authorization kept the previous setting. Confirming authorization saved it, and resetting the counter kept the limit. The profile used no real agent account.
- On the live project board, five eligible tasks launched through the signed-in Codex App Server at once. All five moved to Review when the first shared 1,000,000-token budget was reached. The runner recorded 1,080,588 tokens after the in-flight requests completed.
- ADE-16 resumed in its original Codex session and added the reported run tokens to cards. A focused browser check verified the counts on completed and budget-interrupted cards. The detailed usage breakdown remains on ADE-16.
- In a disposable project, the native App Server saved Auto-review on the pinned planning turn and on the dispatched worker. The worker’s clarification appeared in Review. The packaged VS Code picker saved project Auto-review and restored Match Planning Chat.
- The packaged runner discovered the saved test thread from a separate native Codex App Server. Its Unassigned card exposed the original history and appeared once in the global plan after a runner restart.
- In isolated VS Code, a standalone shell turn on a native Codex daemon was already active when the runner started. The correct project showed one active card and four available slots. Clicking the card launched the native Codex terminal with the original socket and thread ID. The original output appeared in Review and the global plan kept one entry after restart.
- The installed Codex App Server accepted the generated discovery hook configuration in a fresh profile, including the SessionEnd hook.
- The installed Codex CLI also ran outside the dashboard with the generated hooks, an isolated profile, and a loopback model endpoint. The prompt hook created one In Progress card in the registered project. The completion hook moved that same external session to Review and released its slot.
- The official Codex extension `26.1123.101703` opened the exact saved conversation in the right sidebar while its original App Server was running a standalone shell turn. The original server completed the turn. The same-server terminal is the verified live navigation path for runner-owned Codex sessions.
- The official Codex extension `26.1201.41126` read the exact runner-owned planning thread and reported it as unloaded on its own App Server while the runner's original server reported an active shell turn. The IDE's resume request returned an active-writer error. The project's Planning Chat action opened a terminal beside the board on the original socket with that same thread ID. The original App Server completed the shell turn. The ADE-01 recheck on runner `0.1.18` reproduced this behavior in a disposable Git repository. The Global Board and Project Board opened the same planning ID and project directory in separate VS Code windows. The isolated profiles directed model traffic to a loopback server that rejected every request. [Codex terminal connection](https://learn.chatgpt.com/docs/app-server#connect-the-cli-terminal-ui)
- An isolated VS Code window sent the saved Review thread to the installed Codex sidebar with that window's ID. Repeated clicks kept the board visible and opened no terminal. Explicit terminal clicks on a live Review reused one terminal and kept the original App Server and thread ID. A separate native client continued a managed thread using a loopback model, and the same card moved from Review to In Progress before the next inventory poll and returned to Review at completion.
- The Codex sidebar showed a writer conflict for a saved conversation held by the runner. The updated Review click opened a runner-owned card directly in the board with its original transcript, change and acceptance actions, and an explicit terminal action. The isolated VS Code test accepted an integration commit and moved the same card to Done while its session stayed on the runner's App Server.
- The official Codex extension `26.1201.41126` and the runner shared one App Server in a disposable VS Code profile. Clicking the card opened its exact thread beside the board. Continuing in the native sidebar moved the original card to In Progress and back to Review. A second card click during the turn reused the same native thread. The loopback model reported 123 tokens per turn, and the runner recorded 246 across both turns.
- The sidebar setup command saved the experimental Codex connection in the disposable VS Code profile. Reopening VS Code connected to the same backend. Before the sidebar follow-up, the runner restarted and subscribed to the idle thread while the sidebar stayed open. The follow-up and both usage updates remained on the original run.
- The live Project Board and Global Board show the same ADE-14 run for the Codex conversation implementing this plan. The projected Markdown contains one entry with its original thread ID. A runner test verifies the move from Unassigned during registration.
- A live usage read confirmed the ChatGPT Business account and matched the requested ADE-01 thread to Codex's reported US-dollar amount and estimated credits. These are Codex usage fields. The posted workspace credit charges require the workspace's billing records.
- The dependency handoff test accepted two Git commits and edited handoffs on separate worktrees. The successor stayed in TODO while a prerequisite was in Review. After a runner restart, it started once with both commits in its checkout and both handoffs in its first prompt. Republishing a revised prerequisite kept the successor's saved inputs.
- The browser usage test confirmed the same project total on both board views, including earlier attempts. It exercised missing data and separate cost units. When Codex reports both a dollar amount and an estimate for the same attempt, the card and project totals use the reported amount.
- With discovery hooks enabled, the official Codex VS Code extension started a turn before the dashboard runner came up. That chat appeared as one In Progress card in its registered project. Clicking the card reopened the live conversation in the right sidebar while the center board stayed visible. When the loopback model finished, the same card moved to Review with its conversation history and one global plan entry.
- The installed Codex desktop app `26.1120.50957` started a turn before the runner came up. The trusted hooks produced one In Progress card in the registered project. The runner read the recorded desktop origin, and the documented thread link reopened that exact live chat from a different draft in the disposable app profile. The turn used a loopback model and ended with the original card in Review, one global plan entry, and the completed conversation available from the card. An extension unit test checks that the card passes the exact thread link to VS Code. [Codex desktop thread links](https://learn.chatgpt.com/docs/app/commands#chats)
- Claude Code `2.1.337` started a background job before the runner came up. The real Agent View inventory yielded one In Progress card in the registered project. `claude attach` opened the original job by its short ID and stayed connected across a runner restart. A loopback model supplied the assistant response and the end-of-turn summary. The same card moved to final Review with its conversation history and one global plan entry. The disposable test profile had fixture workspace trust and a local-only credential. [Claude Code Agent View inventory](https://code.claude.com/docs/en/agent-view#read-session-state-from-a-script)
- In a second native Claude loopback test, an unanswered question moved the original card to Review. Answering in the attached terminal returned the same card to In Progress, then the completed response moved it to final Review.
- A foreground Claude Code chat on the loopback model was already running at runner startup. It appeared once in In Progress, kept its original terminal and session ID across runner restart, and moved to Review when the turn ended. Clicking the card during a live terminal turn showed details. The original terminal received its reply from the single request to the local fixture.
- The official Claude Code VS Code extension `2.1.337` started a chat before the runner launched. Clicking the discovered card focused the exact live conversation in the right sidebar. The scripted reply appeared there while the center board stayed visible. A separate card for a saved chat from a sibling Git worktree opened the exact transcript in a second editor group beside the Global Board in its project window. [Claude Code session links](https://code.claude.com/docs/en/vs-code#launch-a-vs-code-tab-from-other-tools)
- The native Claude background launcher assigned its own job ID. Tests verify that the managed task starts tracking that ID, uses the full session ID when inventory reports it, and keeps the same terminal. Recovery tests cover a missing launch receipt, an older dashboard-assigned placeholder, and a job that completed before the runner restarted.
- A published Claude task used the real background launcher, a simulated account-status response, and a loopback model. The native trust check sent the task to Review before a model request. After approving trust for the disposable repository, retry reused the worktree and branch. The native job ID survived a runner restart and a clarification answered through `claude attach`. The successor stayed queued until the reviewer integrated and accepted a Git fixture commit, then launched on its own branch from that commit.
- Closing a pinned native Claude planning chat during a loopback turn removed it from Agent View. The runner freed its dispatch slot on the next successful inventory and kept the same project planning ID. A scheduler regression test verifies that a failed inventory preserves observed activity and a successful inventory can release the slot to a queued task.
- The packaged VS Code board published two plans in separate disposable repositories against native Codex and Claude Code with loopback model endpoints. An incompatible Claude sign-in response held its own card while native Codex started. After the fixture restored Claude access, both jobs ran at once on distinct branches and opened their original sessions beside the Global Board. Closing VS Code and restarting the runner preserved both run IDs and both native session IDs. The Codex successor stayed queued until the Project Board accepted the integrated prerequisite commit, then started from that commit.
- The two-agent pilot exposed lost spaces in Claude's rendered terminal output. Review now reads the recent saved transcript for the exact native session ID, with terminal output available as a fallback. The transcript test verifies assistant replies, tool calls, tool results, and test evidence. [Claude Code transcript paths](https://code.claude.com/docs/en/hooks#common-input-fields)
- A loopback quota response left the native Claude job waiting with no reason in Agent View. The runner used the structured saved error to show the usage limit in Review and hold new Claude work in TODO across a runner restart. Retrying the original job kept the hold in place until Claude responded. Then the queued task started once and both jobs kept their own native session IDs. The scheduler test also checked that Codex remains eligible during the Claude hold.
- The VS Code Extension Development Host opened the Global Board with zero and one Explorer roots, the Project Board from the project and worktree windows, and the same runner after closing and reopening VS Code.
- The real VS Code folder picker exercised New Project Plan with an existing draft, a canceled picker, and a new folder under a different parent. Adding the new folder to the master Explorer and later removing it left both swimlanes on the Global Board. Both planning chats reopened by ID, and registering the same folder again reused its draft and swimlane. This check used a simulated planning agent.
- The installed VSIX passed workbench checks in an isolated VS Code profile. The board rejected invalid plans and stale previews, published the refreshed revision, showed test evidence, opened a native diff from the worker's checkout, accepted the integrated commit, and showed the Done count in a collapsed swimlane. The test used a simulated worker.
- The installed VSIX kept a dismissed review drawer closed when a delayed session refresh arrived.
- The installed VSIX exposed an **Agent Dashboard** button in the VS Code status bar. Clicking it brought the Kanban board into the center editor from an open plan file.
- The v0.1.7 VSIX exposed an **Agent Dashboard** icon in the left Activity Bar. Clicking **Open Board** in its sidebar brought the Global Board into the center editor from an open plan file.
- The Global Board showed history for the imported fixture and launched `claude attach` with its original session ID. The Planning Chat shortcut started a fixture session in the registered project folder and reopened the same session from the project window.
- Upgrading from 0.1.0 to 0.1.1 and then from 0.1.1 to 0.1.2 loaded the bundled runner for each upgrade with accepted work, settings, and the single imported card intact.
- The 0.1.10 to 0.1.11 upgrade passed the packaged workbench flow with the same accepted work, settings, and discovered card after switching runner versions.
- Command approval with a ChatGPT-hosted model remains open. Signed-in Claude Code validation and the paired subscription run are deferred.

## End-to-end validation

Run the Codex steps for the current pilot. Test both agents together once a signed-in Claude Code installation is available.

1. From an empty master workspace, use **New Project Plan** for an existing repository and for a new folder under a different parent. Confirm both swimlanes appear. Add one project to the master Explorer and check that it points to the chosen location. Remove the project from the Explorer. Verify **Open Board** opens the Global Board with both swimlanes at zero or one Explorer roots. Create an initial commit in the new project's Git repo. Visit both **Planning Chat** shortcuts and verify the saved sessions and `PLAN.md` paths. Check that canceling the folder picker leaves the board as it was and selecting the same folder reuses its plan and swimlane.
2. Save and check valid drafts for both repositories. Confirm they appear in preview while the queue stays on the prior revisions. Click **Publish Plan** for each. Two independent tasks start automatically, one on Codex and one on Claude Code, under their subscription sign-ins. An explicit successor stays in TODO with its prerequisite visible.
3. Open each active session from its card while keeping the board visible. Verify the native right pane or side-by-side fallback and that replying to a question resumes the exact session. Check **View Changes** against a file that differs between the registered checkout and the task's worktree. Verify **Open Board** in a project window and one of its worktrees shows that project's tasks. Use **Open Global Board** from the project window and confirm it shows all projects and reflects a review made in the Project Board.
4. Close VS Code while an agent is working. Reopen the board and verify that the run continued and the card reconnects. Restart the runner in a controlled check and verify it recovers the task and session without a duplicate launch.
5. Validate and integrate the prerequisite. Confirm that the successor starts automatically with the accepted change in its worktree.
6. With the runner stopped, start work manually in Codex and Claude Code. Start the runner and verify that both tasks appear once in the global plan, with an accurate project, status, and session link or history view. Repeat discovery after a restart. Check the **Unassigned** lane with a session outside the registered projects.
7. Simulate a quota limit and an incompatible sign-in. Verify that the affected provider's tasks stay queued with the reason visible. Check the usage dashboards after the signed-in runs to confirm plan usage and whether any paid credits were used.
8. With simulated workers, queue more than five eligible tasks. Verify that all five slots fill, recognized outside activity reduces how many new runs can launch, and changing the limit applies to subsequent starts.

Develop each feature on its own branch and commit it. Test in the relevant environment and validate the flow end to end before merging to `dev` if present, then follow the repository's workflow for `main`.

### ADE-12 pilot evidence

On December 6, 2026, the packaged dashboard `0.1.23`, Codex App Server `0.174.0-alpha.17`, and Codex VS Code extension `26.1201.41126` ran in isolated VS Code profiles with disposable Git repositories. All four supplied integration commits were ancestors of the ADE-12 checkout at `c634571`. The live board retained ADE-14's accepted run `4029ff23-854e-41a1-a8fb-0080e4039569`, and its original native ID appeared once in the global plan.

- Native `account/read` reported `chatgpt` and `business`. The rate-limit response reported available workspace credits and left included usage unknown. With dispatch enabled and a zero-token limit, the published prerequisite stayed in TODO with a free slot, a workspace-credit hold, and no run. With a positive limit, simulated API-key sign-in and a reported spending limit each kept an otherwise eligible card in TODO with its reason visible and zero launch attempts.
- **New Project Plan** opened the saved draft for an existing repository and created a draft under a different parent. Canceling the folder picker kept the project count, and choosing the same folder reused its draft, swimlane, and planning ID. Both native planning shortcuts reopened their saved IDs. The Global Board retained both swimlanes after adding and removing an Explorer root. The new repository accepted an initial commit.
- The Global Board previewed the second draft without queuing it and published the first draft. The official Codex sidebar and the same-server terminal attached to the prerequisite's original native thread `01a24f0f-0e8f-70e0-b5e2-e62bb0e50305` while its hosted question was pending. Reopening VS Code kept the same run and turn. After restarting the runner, the Project Board replayed the question, and its answer completed that same turn. Both board scopes reopened the pinned planning thread. **View Changes** opened the diff from the original task worktree, and **Open Board** in that worktree showed the correct project.
- The prerequisite reported 57,027 tokens against the initial 100,000-token limit. After the reviewer committed the worker's fixture file, **Approve** integrated `ec641570748f11653efe07cb75911a4def595588`, saved the edited handoff, and showed Done on both boards. At a limit of 57,027 tokens, the successor stayed queued after approval. Resetting the counter kept the prerequisite's recorded usage and released the successor. The successor's base and Git HEAD matched the approved commit, and its single hosted turn received the handoff and read the accepted file. Its 28,448 tokens persisted through restart and held a new task in a second project when the limit was set to that total.
- Two standalone native Codex shell turns started while the runner was stopped. On startup, one appeared in the registered project and one in **Unassigned**. Both moved from In Progress to Review and retained their original runs, saved history, and one `GLOBAL_PLAN.md` entry per native ID after restart. The imported card opened the original session through its daemon socket in the native terminal.
- The native usage read matched both hosted threads and returned USD 0 in native usage and 1.416568 estimated credits in total. Personal analytics returned no daily row for the matching UTC date. Posted workspace credit charges remain unverified.
- `go test ./...`, `npm run test:extension`, and `npm run test:vscode -- dist/agent-dashboard-darwin-arm64.vsix` passed. The seven-task scheduler fixture filled five slots with four managed starts and one outside session. Reopening the store produced no duplicate starts, and raising capacity to six released one more task. The protocol fixture verified a single interrupt when reported usage reached the token cap.

### ADE-30 existing-project verification

The December 8, 2026 check started from ADE-29 integration commit `d64684c`. It used Agent Dashboard `0.1.28` installed from the arm64 VSIX, the official Codex VS Code extension `26.1201.41126`, and its native App Server with a loopback model. Two independent disposable Git repositories shared one runner.

- The Global Board discovered the shipping chat in Unassigned. Its adoption link offered the same native thread. Pinning that thread as the Planning Chat removed its standalone card. The reporting repository kept its existing `PLAN.md` prose and `ROADMAP.md`. Its pinned chat received a feature request and a bug report in natural language and returned two card IDs, with the bug held on the feature as requested. The Global Board and the two folder windows opened the correct saved Codex threads in the right sidebar. The reporting card linked to its original intake chat.
- The live runner reported ChatGPT Business sign-in, workspace credits enabled, a 10,000,000,000-token limit, and a 10-agent concurrency limit. Codex reported available workspace credits and left included usage unknown. The isolated runner used the same account response shape. At a zero-token limit the feature stayed in TODO with the workspace-credit hold and no run. Initial billing settings went through the isolated runner because VS Code suppresses modal confirmations in extension tests.
- The installed Review drawer answered a native clarification from `CHAT-008386FCCE9F5B51`. The original run, thread, and turn resumed and the card went back to In Progress. **View Changes** opened `export.txt` in the worker's checkout while the registered checkout still lacked that file. The Planning Chat recorded `git diff --check` and a file-content check against `319f48f18cbe`. Approval integrated that exact commit and both boards showed Done.
- With 984 tokens used and the shared cap set to 984, the successor stayed in TODO after the prerequisite reached Done. Raising the cap to 5,000 through the board released `CHAT-8E87BF89A5C1EB62` from the accepted commit with the reviewed handoff. The Planning Chat recorded checks against `bd9ca9c2f601`, which reached Done on both boards after approval. The runner recorded 1,968 managed tokens across the sequence.
- No coordinator turn started over two reconciliation intervals while the worker awaited an answer. After the final handoff, both the finished reporting project and the shipping project held for a delivery date left the coordinator idle over two more intervals. The review replay submitted intake through the native App Server after the separate official-sidebar intake check.
- The installed runner kept adopted chats active after Codex reported them idle when another client owned the completed turn. Accounting for the idle status notification releases the planning slot and allows assignment. The coordinator regression test reproduces the stall with the previous handler.
- `npm test`, `npm run test:local-runner`, and `npm run test:vscode:package -- dist/agent-dashboard-darwin-arm64.vsix` passed. The arm64 archive passed `scripts/verify-vsix.py`.

## Decisions for review

| Decision | Proposed default |
| --- | --- |
| What activates a draft? | An explicit **Publish Plan** action on the reviewed revision. Automatic dispatch starts eligible tasks thereafter when enabled. |
| Where does ongoing planning happen? | In the project's pinned **Planning Chat**, with decisions and tasks in its `PLAN.md`. |
| Which board opens in a window? | The master workspace opens the Global Board. A registered project folder or known worktree opens its Project Board. Open Global Board is available from any window. |
| Where can project folders live? | You choose the location for each project. Add those folders to the master Explorer as needed. |
| How do you browse project and task files? | Use the project's VS Code window for its checkout, card-level files and diffs for a task, and dedicated worktree windows on demand. |
| What opens when you click a card? | Focus the native session on the right whenever verified. Use the same live session through the agent's terminal for a supported fallback beside the board. |
| How many agents may run in parallel? | **5** by default, adjustable in the extension. Confirmed outside activity counts toward the limit on new automatic starts. |
| When is a code task Done? | After you validate the outcome and its change is available on the integration branch. |
| Which agents are required for the MVP? | Prove Codex first, then validate Claude Code against the same session and discovery checks before calling the two-agent MVP complete. |

### ADE-24 project-agent rollout defaults

The project owner approved these defaults in the ADE-24 review on December 7, 2026. The first rollout covers enrolled projects using local Codex with a subscription in VS Code. ADE-25 and ADE-26 require acceptance of ADE-24 before onboarding implementation starts.

| Decision | Approved default |
| --- | --- |
| Adopt an existing project | Let the owner choose the repository and confirm a matching planning chat. Reuse a valid task list and preserve existing prose and IDs. For a missing, empty, or invalid plan, draft tasks or repairs from the chosen chat and repository documents. Use **Check Plan** to review the draft and **Publish Plan** to activate imported work. |
| Capture and queue work | Capture actionable requests automatically in supported chats for enrolled projects. Show the card ID and reuse it for follow-ups. Hold unclear work for clarification and answer status questions in chat. A clear request to proceed can queue a ready card. Automatic dispatch starts disabled and the runner starts work once the owner enables it and the card is eligible. |
| Assign and run work | The pinned project agent selects eligible cards, assigns workers, reviews results, and requests integration. The runner enforces prerequisites, single claims, subscription sign-in, shared capacity, and the configured budget. Workers use isolated sessions and worktrees and report changes, tests, blockers, and handoffs. The board shows progress and hold reasons. |
| Integrate reviewed work | Allow the runner to merge automatically into the configured integration branch after the project agent verifies the card's acceptance criteria and required tests against the exact committed result. Honor repository rules and per-project manual approval. A changed commit, conflict, missing required approval, or unresolved decision keeps the card in **Review**. Release successors after integration. |

## Task usage, handoffs, and planning setup

**Task usage.** Persist provider-reported native session usage for each attributable run. Start with Codex's thread usage events and display the task total on the card, with the breakdown and attempts in its details. Track cumulative counters across replay and reconnect. Roll up recorded task usage in each project's header on both boards. Show attributable cost in its reported unit, identify estimates, and indicate incomplete coverage. [Codex App Server usage events](https://learn.chatgpt.com/docs/app-server#turn-events) · [How Codex reports costs](https://help.openai.com/en/articles/20001478-reviewing-work-and-codex-usage-and-using-personal-analytics-in-chatgpt-desktop)

**Continuity across tasks.** Keep the same session for a card's follow-ups. Start each successor in its own session and Git worktree. In its normal completion response, the worker drafts a short handoff covering what changed, decisions, verification, and caveats. The reviewer can edit it before acceptance. Store the accepted handoff with that result in the runner's database and show it in the completed card's details. After the prerequisites are Done, the runner puts their handoff text and integration references in the successor's opening prompt. The successor starts with the accepted code on the integration branch.

**Planning setup.** Extend **New Project Plan** to give a new pinned **Planning Chat** the bundled project-planning instructions. Reuse the existing planning guidance for chats you pin yourself. The planner clarifies the project, drafts tasks with stable IDs, dependencies, and acceptance criteria in that project's `PLAN.md`, and directs the user to **Check Plan**. The user reviews the preview and explicitly publishes. Bundled instructions teach the workflow, and the runner validates the format and dependency graph before activating work. A reusable skill can bring the same planning workflow to chats started outside the dashboard. [Codex project instructions](https://learn.chatgpt.com/docs/agent-configuration/agents-md) · [Agent skills](https://learn.chatgpt.com/docs/build-skills)

## Tasks

The implementation phases above summarize the milestones. This section defines their board cards. Checked milestones have supporting evidence in Implementation verification. The runner records board status separately.

### ADE-01 Verify the signed-in Codex workflow

- Depends on: none
- Agent: codex

Validate managed work under the native ChatGPT sign-in with the runner's shared token budget. Use the live board and the earlier authorized Business pilot to verify launch and review. Use a local model fixture for additional protocol checks that would otherwise start separate hosted runs.

#### Acceptance criteria

- Start a scoped task with verified subscription authentication and stream its activity.
- Answer a clarification and a permission request in the original session, then resume it by ID.
- Check native right-sidebar attachment for a runner-owned thread and confirm the same-server terminal path.
- Reopen the same project planning thread from the Global Board and Project Board.

### ADE-02 Verify the signed-in Claude Code workflow

- Depends on: none
- Agent: claude

Validate subscriptions with the native Claude Code background launcher when a signed-in installation is available. This pilot check is deferred.

#### Acceptance criteria

- Verify effective subscription authentication in the worktree and background process.
- Attach to the exact native job, answer its request, and reconnect after a runner restart.
- Open native session links in the project window and reopen the same project planning chat from both boards.

### ADE-03 Verify discovery of outside sessions

- Depends on: none

Verify discovery for Codex CLI, VS Code, and Desktop and for Claude Code. Record where native clients report live activity and how the board opens the original session.

#### Acceptance criteria

- Discover an in-flight session that started before the runner and preserve its native ID.
- Observe its transition to Review and open its original conversation or available history.

### ADE-04 Scaffold the extension and local runner

- Depends on: none

Build the VS Code extension and independent local runner. Initialize the application data directory and workspace.

#### Acceptance criteria

- Start the bundled runner and reconnect to the same instance following a VS Code reload.

### ADE-05 Register projects and publish validated plans

- Depends on: ADE-04

Store projects, pinned planning sessions, plan revisions, tasks, and runs. Ship the Markdown task template and validate the exact saved revision before publishing.

#### Acceptance criteria

- Register two different repositories and preserve each existing draft when registered again.
- Keep saved drafts out of the queue until publish, reject invalid or stale drafts, and publish the same revision idempotently.
- Show a valid prerequisite blocking a queued task.

### ADE-06 Verify simultaneous signed-in worktree runs

- Depends on: ADE-01, ADE-02, ADE-05

Validate the implemented worktree and native dispatch flow with both subscription sign-ins. The concurrent launch mechanics already passed local scripted tests. This signed-in check is deferred until Claude Code is available.

#### Acceptance criteria

- Two independent tasks start in separate worktrees on different branches.
- Each task records its original native session ID and the effective subscription authentication is verified.

### ADE-07 Schedule eligible work and recover runs

- Depends on: ADE-06

Dispatch eligible tasks on events and periodic reconciliation with a configurable five-slot default. Count confirmed outside activity and hold dispatch on quota or sign-in issues.

#### Acceptance criteria

- A task is claimed once across repeated ticks and a runner restart.
- A successor can start after its prerequisite reaches Done.
- The current capacity setting and recognized outside work determine how many new tasks start.

### ADE-08 Build the Global and Project Kanban boards

- Depends on: ADE-05, ADE-07

Show both board scopes in the center editor, with collapsible swimlanes, task counts, blocked reasons, and the active-agent header. Provide project folder selection and optional master Explorer folders.

#### Acceptance criteria

- Open the board through the Activity Bar in the master, project, and worktree windows.
- Confirm the correct board scope and shared state across windows.
- Verify counts remain visible when a lane is collapsed.

### ADE-09 Add planning chats, session navigation, and review

- Depends on: ADE-07, ADE-08

Give each project a pinned planning chat and provide paths to the worker's original session, worktree files, changes, and review actions.

#### Acceptance criteria

- Both board scopes reopen the same project planning chat.
- Review replies reach the original worker session and worktree links open its checkout.
- The reviewer can validate the result and release dependent work after integration.

### ADE-10 Import sessions and map worktrees to projects

- Depends on: ADE-03, ADE-05, ADE-08

Associate new outside work with the project or worktree it uses. Show unrecognized folders in Unassigned and allow reviewers to link an outside session to a plan task.

#### Acceptance criteria

- Discover each outside session once across restarts.
- Associate pinned planning activity with the swimlane header.
- Show an outside session in Unassigned when no project matches it.

### ADE-11 Open imported sessions and update the global plan

- Depends on: ADE-03, ADE-09

Give imported cards access to their original session or saved history and project the runner's task state into `GLOBAL_PLAN.md`.

#### Acceptance criteria

- Open the exact discovered session through a supported native client and show available saved history.
- Keep one corresponding entry in the global Markdown view.

### ADE-12 Validate the Codex subscription pilot end to end

- Depends on: ADE-01, ADE-07, ADE-09, ADE-11, ADE-14

Run the Codex portion of End-to-end validation with the native ChatGPT sign-in, and record the evidence in this plan. ADE-02 covers signed-in Claude Code and ADE-06 covers the paired run.

#### Acceptance criteria

- Verify native Codex authentication and the runner's token budget, cross-window review, discovery, reconnect, and restart.
- Accept an integrated prerequisite and confirm its successor starts from that revision.
- Check the behavior of queued work when auth or quota holds apply.

### ADE-13 Package and verify the Apple silicon VSIX

- Depends on: ADE-08, ADE-11

Ship the extension and runner in a single Apple silicon VSIX, and verify installation and upgrades using isolated VS Code profiles.

#### Acceptance criteria

- Open the board from the installed extension and take a task from publish to Done with a simulated worker.
- Upgrade the VSIX and connect to the same task history and settings.

### ADE-14 Move an existing discovered session into its project

- Depends on: ADE-10
- Agent: codex

When a project is registered after discovery, move its existing cards out of Unassigned. Use this repository's own Codex conversation and published plan to verify the behavior.

#### Acceptance criteria

- Register this repository and find the existing Codex conversation in its project swimlane.
- Link that conversation to this task while preserving the same run and native session.
- Confirm the task appears once in both board scopes and the global plan after reconnecting.

### ADE-15 Explain why dispatch is waiting

- Depends on: ADE-08
- Agent: codex

Make the board explain why an eligible TODO card is waiting. Use the existing pause, provider, and dependency data. Keep the change focused on what the board displays.

#### Acceptance criteria

- With automatic dispatch off, the board identifies the Settings switch that pauses new starts and keeps the Codex usage hold visible.
- The Codex hold explains that ChatGPT sign-in is active and shared workspace credits may apply. The message makes the reason for waiting clear in plain language.
- A card with unfinished prerequisites continues to show their IDs.
- Verify the display with an empty queue and with ready and blocked cards, using targeted tests.

### ADE-16 Show usage on task cards

- Depends on: ADE-08
- Agent: codex

Record task-attributable usage from native Codex events. Show a token total on the card and the available input, cached input, output, and attempt breakdown in the details. Display attributable provider-reported cost in its reported unit when available.

#### Acceptance criteria

- A resumed task counts its recorded turns and attempts once across repeated events and runner restarts.
- The details identify partial or unavailable usage for old or imported sessions whose activity cannot be attributed to the card.
- Optional credits or currency retain their units and any estimate label. Tests verify token-only, cost-present, and unavailable results.

### ADE-17 Record a reviewed handoff

- Depends on: ADE-09
- Agent: codex

Ask the worker to draft a handoff in its usual completion response. Let the reviewer edit it in final Review. Save the accepted text in the runner's SQLite database with the task result, source run, and integration commit or accepted deliverable. Show it in the completed card's details.

#### Acceptance criteria

- A reviewer can verify and record decisions, changed files, test results, and open caveats.
- The completed card shows the accepted handoff and associated result after the runner restarts.
- A superseded attempt remains auditable, and the current task uses the result accepted for its current definition.

### ADE-18 Pass accepted handoffs to dependent workers

- Depends on: ADE-07, ADE-17
- Agent: codex

Assemble the successor's opening prompt from its task, the approved repository state, and a bounded handoff from each prerequisite. Include references to the source cards and their accepted commits or deliverables. For earlier Done cards, use their available acceptance evidence.

#### Acceptance criteria

- A fresh successor session receives both handoffs in its opening prompt after the two predecessor sessions close. The successor starts in a checkout that contains both accepted changes.
- A prerequisite in Review keeps the successor queued. Follow-ups to an already running card return to its existing session.
- A successor has one traceable set of prerequisite results per run. Test that recovery after restart and later plan edits preserve that record.

### ADE-19 Guide the first planning chat

- Depends on: ADE-05, ADE-09
- Agent: codex

Provide the bundled planning instructions when a user opens a new dashboard-created planning chat. Give a user who pins an existing chat access to the same instructions. Keep the chosen folder's existing project files and use its own `PLAN.md`.

#### Acceptance criteria

- A first-time user can use **New Project Plan**, open the correct pinned chat, and get the instructions before sending a planning brief.
- The planner writes valid tasks with stable IDs, dependencies, and verifiable acceptance criteria under one `## Tasks` heading.
- **Check Plan** catches an invalid dependency, shows valid draft changes for the chosen project, and leaves publication to the user's **Publish Plan** action.

### ADE-20 Roll up task usage by project

- Depends on: ADE-16
- Agent: codex

Show a total for recorded task tokens and available cost in the project's header in the Global and Project Boards. Include measured usage across the task's attempts and board columns.

#### Acceptance criteria

- Both board views display the same sum for the project, including completed tasks and retries.
- Aggregate costs by provider and unit. Label estimates and indicate when some tasks have no reported cost or usage.
- Verify that repeated updates and linked imported sessions count each attributed run once, and that usage from another project stays out of the total.

### ADE-21 Limit total tokens for managed Codex work

- Depends on: ADE-07, ADE-08
- Agent: codex

Add a shared token limit and counter to Runner Settings. Enforce the limit across projects using the usage updates from managed Codex sessions.

#### Acceptance criteria

- Save and display the budget in the Global and Project Boards. Keep the counter across runner restarts.
- Hold queued work and interrupt the runner's active Codex turns when reported usage reaches the limit. Show the reason on affected cards.
- Confirm that a budget reset clears the shared counter, preserves each managed run's measured usage, and permits eligible work to resume.

### ADE-22 Open the Global Board directly from the Activity Bar

- Depends on: ADE-08
- Agent: codex

Make the Agent Dashboard icon open the Global Board in the current VS Code window. Remove the extra launcher buttons.

#### Acceptance criteria

- Clicking the Activity Bar icon opens the Global Board in the center editor.
- Clicking again from a different editor focuses the same board tab.
- The sidebar and status bar show no extra board launcher.

### ADE-23 Queue actionable requests from the project chat

- Depends on: ADE-05, ADE-07
- Agent: codex

When the user asks this project's Codex chat to implement a change, give the planning agent a repeatable way to save a task in this repository's PLAN.md and put that specific task on the board before implementation. Document the workflow in a short project AGENTS.md. Board-dispatched workers already have a task and use their assigned card. Use the existing local runner and subscription flow.

#### Acceptance criteria

- From this repository, the planning agent can queue a named task from the saved PLAN.md through a small local command. The Global and Project Boards and GLOBAL_PLAN.md show one card, and the normal runner can dispatch it.
- The action validates the task and its prerequisite IDs, targets the saved revision, and activates the selected task. Unrelated draft additions, removals, and revisions stay in the draft. Repeating intake for an existing card preserves its status and run.
- The project instructions tell Codex to queue implementation requests before editing, reuse the card for follow-ups to the same request, and keep planning drafts available for explicit publication.
- Verify the normal submission, retry, invalid task, and unrelated draft cases with local fixtures. Keep changes focused on task intake. Use local tests for validation.
