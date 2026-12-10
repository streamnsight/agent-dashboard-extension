# Project chat and task intake

- Use this repository's pinned Codex **Planning Chat** with the Agent Dashboard runner started. For a new implementation request, save a task under `## Tasks` in `PLAN.md`. Use a unique `ADE-NN` ID, a title, a description, prerequisite IDs or `- Depends on: none`, and `#### Acceptance criteria` with checkable outcomes.
- Before editing implementation files, run `node scripts/queue-task.js ADE-NN` from the registered project folder with the saved task's ID. Report the card ID and let the runner dispatch it when eligible. If intake fails, resolve the reported issue before implementation.
- Reuse the same card and its conversation for follow-ups to the same request. Board-dispatched workers already have an assigned card and implement it in the prepared worktree.
- For planning requests, save draft edits for the user to open from **Review Plan** in the project's Review column. **Publish Plan** saves the reviewed revision and keeps the current Run or Pause state. **Publish and Start Working** saves the revision and sets the project to Run.

## Test scope

- For feature work and card reviews, run focused tests for the changed behavior and directly affected paths.
- Run the full test suite on the merge candidate before merging into `main`.

## Local releases

- When a card reaches **Done**, check that its accepted integration commit is on local `main`. Merge verified changes that are ready for release and run the full suite on the merge candidate.
- After each feature reaches `main`, build and install a new versioned VSIX and verify that the editor connects to the matching runner.
- After verifying the release, check `git worktree list` for the feature's temporary worker and review worktrees. Verify each worktree HEAD and local feature branch tip with `git merge-base --is-ancestor <tip> main`. Check for active sessions, unfinished reviews, and saved local files or edits before removal.
- Remove clean, inactive, merged worktrees with `git worktree remove <path>` and delete their merged local feature branches with `git branch -d <branch>`. Check `git worktree list` and `git branch --list` afterward. Preserve the registered checkout, integration branches, unmerged work, and local files that cannot be recreated from the repository.

## Workbench validation

- Run automated workbench checks in an isolated, offscreen VS Code environment. Use `VSCODE_EXECUTABLE_PATH` to select the test executable when needed.
- Use focused runner and board fixtures to complete reviews. Keep test windows out of the active desktop and record any remaining interactive platform coverage separately. This policy supersedes the earlier Desktop 2 instructions on published cards.
- Use `npm run test:publication-board` for a focused headless check of plan publication on both boards.


## License instructions

make sure to include the mention below as a header for every file in this repo (as long as it doesn't discrupt its function, that is, excluding JSON or other files that cannot take comments)

```
# Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
# Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

```
Do not add the comment on AGENTS.md or PLAN.md files, or prompt files that are meant to be passed to agents.
