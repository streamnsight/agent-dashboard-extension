<!-- Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl. -->

# Agent Dashboard

Agent Dashboard is a VS Code extension for planning, running, and reviewing local Codex and Claude Code work across projects.

- Track tasks and discovered agent sessions across projects on the **Global Board**.
- Publish tasks from `PLAN.md` on the **Project Board** and dispatch them to Git worktrees with the local runner.
- Review changes and test results before accepting completed work.

## Get started

1. Install Git and either the Codex CLI or Claude Code. Sign in to Codex with ChatGPT or to Claude Code with your Claude subscription. [Codex CLI setup](https://learn.chatgpt.com/docs/cli) · [Claude Code setup](https://code.claude.com/docs/en/setup)
2. Download the VSIX for your platform and architecture, then run **Extensions: Install from VSIX** in desktop VS Code 1.96 or later. [GitHub Releases](https://github.com/streamnsight/agent-dashboard-extension/releases)
3. Open **Agent Dashboard** from the Activity Bar and click **Start Runner** if prompted.
4. On the Global Board, choose **New Project Plan** or **Adopt Existing Project**. Draft tasks in **Planning Chat**, then open **Review Plan** and choose **Publish and Start Working**.

Managed tasks need a Git repository with an initial commit and an integration branch.

## Demo

> **Demo video coming soon.**

## Documentation

- Agent setup, planning, and task review in the [user guide](docs/user-guide.md).
- Build, test, package, and release instructions in the [development guide](docs/development.md).

## License

Agent Dashboard is licensed under the [Universal Permissive License 1.0](LICENSE.txt). The VSIX includes the full license text, [third-party notices](THIRD_PARTY_NOTICES.txt), and the license texts in `licenses/`.
