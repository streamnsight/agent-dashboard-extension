# Project chat and task intake

- Use this repository's pinned Codex **Planning Chat** with the Agent Dashboard runner started. For a new implementation request, save a task under `## Tasks` in `PLAN.md`. Use a unique `ADE-NN` ID, a title, a description, prerequisite IDs or `- Depends on: none`, and `#### Acceptance criteria` with checkable outcomes.
- Before editing implementation files, run `node scripts/queue-task.js ADE-NN` from the registered project folder with the saved task's ID. Report the card ID and let the runner dispatch it when eligible. If intake fails, resolve the reported issue before implementation.
- Reuse the same card and its conversation for follow-ups to the same request. Board-dispatched workers already have an assigned card and implement it in the prepared worktree.
- For planning requests, save draft edits for the user to open from **Review Plan** in the project's Review column. The user chooses **Publish Plan** to hold new starts until **Run**, or **Publish and Start Working** to enable eligible work immediately.
