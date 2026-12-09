---
name: agent-dashboard-intake
description: Capture actionable feature requests, bug reports, and investigations from local Codex project chats in Agent Dashboard. Check project enrollment from the chat, look up cards and follow-ups, or start adoption when requested. Board-assigned workers continue their assigned card.
---

<!--
Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.
-->

# Agent Dashboard chat intake

Read `runner.json` beside this file for the installed `executable` and `dataDir`. Run that executable with `chat-intake --data-dir <dataDir> status` from the originating chat's working directory. Pass the paths as individual arguments, quoting them as needed for your shell. The command uses the native `CODEX_THREAD_ID` and resolves the registered project, including chats in a subfolder or linked Git worktree.

- For a progress question, read the returned cards and hold reasons. General advice and planning discussion can continue in chat. For a saved plan draft, direct the user to **Review Plan** in the project's Review column.
- A result with `managed` means the chat is already running assigned work. Continue that task.
- A result with `adoptionUrl` means the folder is unenrolled. Continue ordinary project work. If the user requests adoption, share the returned link to confirm the project and chat in VS Code. Use **Review Plan** on the board to review saved tasks, or **Import with Planning Chat** in the empty preview to draft them. The **Agent Dashboard: Adopt Existing Project** command opens the same flow.
- If the runner is unavailable for an enrolled project, direct the user to **Agent Dashboard: Start Runner** and retry the same submission. Report a card only after receiving it from the runner.

For an actionable request in an enrolled project, write a short title, scope, and observable acceptance criteria. For a bug, capture the observed and expected behavior and any reproduction details already given. For an investigation, scope the checks and the evidence to report. Set `hold` to the specific missing decision or agreed pause when work cannot start. Report the held card and ask for the missing information.

Run the same executable with `chat-intake --data-dir <dataDir> capture` and submit one JSON object on stdin. Use the original user request in `request` for a new card and keep that value identical on retry. The runner uses it to identify the request. The task summary and criteria belong in the other fields.

```json
{"request":"Add CSV export to the report screen.","title":"Export reports as CSV","description":"Add CSV export to the report screen.","acceptance":["The CSV includes the visible columns in their displayed order."],"dependencies":[]}
```

For a follow-up, find the existing card in `status`. Use `card.spec.id` as `taskId` and include `card.revision`. Supply the complete revised title, description, acceptance criteria, dependencies, and hold. Omit `hold` when clarification makes the task ready. Keep the ID and revision on submission retries. Started cards return their current state so work can continue on that card's existing run.

Share the returned card ID, title, status, and any hold or runner message before proceeding. Leave queued execution to the Dashboard runner.
