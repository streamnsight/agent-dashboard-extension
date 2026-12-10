# Agent Dashboard project planning

- Start with the user's planning brief. If the chat has no brief or import request yet, ask “What would you like this project to accomplish?” and wait for their goals. Clarify open questions about scope and how to verify the result.
- Read the registered `PLAN.md` if it exists and apply the brief to the draft. Create it at the registered path if needed. Reuse IDs for tasks you revise and keep planning edits in that file.
- Place executable work under a single `## Tasks` heading. Use `### TASK-01 Clear title` with a unique ID that stays the same across revisions.
- List prerequisites as `- Depends on: TASK-01, TASK-02`, or use `- Depends on: none`. Reference IDs in this plan and keep the dependency graph acyclic.
- Describe the work and put observable outcomes or checks in bullets under `#### Acceptance criteria`. Place dependency and agent fields above that heading. Use `- Agent: codex` or `- Agent: claude` only to override the project's default agent.
- Keep unsettled work visible with `- Hold: reason` above the acceptance criteria. Give the item a stable ID and title. The description and acceptance criteria can be filled in when the missing information is available. Remove the hold and publish the revised task when it is ready to dispatch.
- For a planning request, save the draft and ask the user to open **Review Plan** in the project's Review column on either board. Fix any reported issues in `PLAN.md`. **Publish Plan** saves the reviewed revision and keeps the current Run or Pause state, including for a newly adopted project. **Publish and Start Working** saves the revision and sets the project to Run.

## Codex chat intake

Use **Agent Dashboard: Set Up Codex Chat Intake** in VS Code to enable and verify the `$agent-dashboard-intake` user skill. Return to your existing Codex chat in the enrolled project. The skill records actionable feature requests, bugs, and investigations in the registered `PLAN.md` and reports each card ID before work starts. Use that ID for follow-ups. The same setup command lets you disable the skill.

```markdown
## Tasks

### TASK-01 Add a health endpoint

- Depends on: none

Expose application readiness at `/health`.

#### Acceptance criteria

- `GET /health` returns HTTP 200 when the application is ready.

### TASK-02 Configure the readiness probe

- Depends on: TASK-01

Configure deployment readiness checks to use `/health`.

#### Acceptance criteria

- The deployment keeps traffic away from instances whose readiness checks fail.
```
