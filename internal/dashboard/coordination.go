// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime"
	"slices"
	"strings"
)

const (
	coordinationReserved  = "reserved"
	coordinationSending   = "sending"
	coordinationSubmitted = "submitted"
)

type projectCoordination struct {
	Seen   map[string]string `json:"seen"`
	Turn   *coordinationTurn `json:"turn,omitempty"`
	Reason string            `json:"reason,omitempty"`
}

type coordinationTurn struct {
	ID, SessionID, Directory string
	Phase, NativeID          string
	Started                  int64
	Limit                    int
	Events, Claims           map[string]string
	Watermark                int64
	EarlyUsage               map[string]int64          `json:",omitempty"`
	Reviews                  map[string]*projectReview `json:"reviews,omitempty"`
}

type coordinationDispatch struct {
	Project  Project
	Session  Session
	Turn     coordinationTurn
	Cards    []*Task
	Handoffs []*Task
}

func (p *Project) coordinates() bool {
	return p != nil && p.PlanningAgent == CodexAgent && p.PlanningSession != ""
}

func (p *Project) coordinationTurn() *coordinationTurn {
	if p == nil || p.Coordination == nil {
		return nil
	}
	return p.Coordination.Turn
}

func needsAssignment(state State, task *Task) bool {
	run := state.Runs[task.RunID]
	return state.Projects[task.ProjectID].coordinates() &&
		(!reusableClaim(state, task, run) || run.Assignment == "")
}

func queueEvent(id string) string { return "queue:" + id }

func handoffEvent(id string) string { return "handoff:" + id }

func assignmentVersion(state State, task *Task) string {
	project := state.Projects[task.ProjectID]
	data, _ := json.Marshal(struct {
		Spec          TaskSpec
		Agent, Branch string
		Prerequisites []PrerequisiteResult
	}{task.Spec, chosenAgent(project, task), project.IntegrationBranch, prerequisiteResults(state, task)})
	return revisionOf(data)
}

func coordinationEvent(state State, task *Task) (key, version string) {
	if taskReady(state, task) && needsAssignment(state, task) {
		return queueEvent(task.Spec.ID), assignmentVersion(state, task)
	}
	run := state.Runs[task.RunID]
	if run != nil && !run.Imported && task.Published &&
		(task.Status == Done || (task.Status == Review && task.ReviewKind == "final")) {
		return handoffEvent(task.Spec.ID), fmt.Sprintf("%s:%s:%d", run.ID, task.Status, run.Updated)
	}
	return "", ""
}

func planningChatHold(session *Session) string {
	switch {
	case session == nil:
		return "Waiting for the pinned Planning Chat to be available"
	case session.Status == SessionWaiting:
		return firstNonempty(session.Reason, "The pinned Planning Chat needs input")
	case session.Status == SessionActive || (session.Status == SessionUnknown && session.FromHook && fresh(session.Updated)):
		return "Waiting for the pinned Planning Chat to finish its turn"
	}
	return ""
}

func assignmentHold(state State, task *Task, available int) string {
	project := state.Projects[task.ProjectID]
	if reason := planningChatHold(state.Sessions[sessionKey(CodexAgent, project.PlanningSession)]); reason != "" {
		return reason
	}
	if health := state.Providers[CodexAgent]; !health.Ready {
		return firstNonempty(health.Reason, "Checking the Planning Chat's Codex sign-in")
	}
	if project.coordinationTurn() != nil {
		return "The pinned Planning Chat is assigning work"
	}
	if available == 0 {
		return "Ready · waiting for a slot"
	}
	if current := project.Coordination; current != nil {
		if current.Reason != "" {
			return current.Reason
		}
		if current.Seen[queueEvent(task.Spec.ID)] == assignmentVersion(state, task) {
			return "The pinned Planning Chat left this card unassigned"
		}
	}
	return "Ready · awaiting assignment from the pinned Planning Chat"
}

func (e *Engine) reserveCoordination(state *State) ([]coordinationDispatch, error) {
	if _, ok := e.providers[CodexAgent].(*Codex); !ok || !state.Providers[CodexAgent].Ready ||
		state.tokenBudgetHold(CodexAgent) != "" || remainingCapacity(*state) == 0 {
		return nil, nil
	}
	workers := countProjectWorkers(*state)
	work := map[string][]*Task{}
	for _, task := range state.Tasks {
		if project := state.Projects[task.ProjectID]; project.coordinates() && !project.Paused {
			work[task.ProjectID] = append(work[task.ProjectID], task)
		}
	}
	var result []coordinationDispatch
	for _, id := range slices.Sorted(maps.Keys(work)) {
		capacity := remainingCapacity(*state)
		if capacity == 0 {
			break
		}
		project := state.Projects[id]
		session := state.Sessions[sessionKey(CodexAgent, project.PlanningSession)]
		if project.coordinationTurn() != nil || planningChatHold(session) != "" {
			continue
		}
		if limit := projectAgentLimit(*state, id); limit > 0 {
			slots := workers[id]
			capacity = min(capacity, max(0, limit-slots.inUse-slots.assigned))
		}
		dispatch := coordinationDispatch{Project: *project, Session: *session}
		events := map[string]string{}
		hasNewEvent := false
		slices.SortFunc(work[id], func(a, b *Task) int { return strings.Compare(a.Key, b.Key) })
		for _, task := range work[id] {
			key, version := coordinationEvent(*state, task)
			if key == "" {
				continue
			}
			unseen := project.Coordination == nil || project.Coordination.Seen[key] != version
			if key == queueEvent(task.Spec.ID) {
				if capacity == 0 {
					continue
				}
				dispatch.Cards = append(dispatch.Cards, task)
			} else if unseen {
				dispatch.Handoffs = append(dispatch.Handoffs, task)
			}
			events[key], hasNewEvent = version, hasNewEvent || unseen
		}
		if !hasNewEvent {
			continue
		}
		turnID, err := newID()
		if err != nil {
			return nil, err
		}
		turn := coordinationTurn{ID: turnID, SessionID: session.ID, Directory: session.CWD,
			Phase: coordinationReserved, Events: events, Limit: min(capacity, len(dispatch.Cards)), Claims: map[string]string{}}
		if project.Coordination == nil {
			project.Coordination = &projectCoordination{Seen: map[string]string{}}
		}
		project.Coordination.Turn, project.Coordination.Reason = &turn, ""
		dispatch.Turn = turn
		result = append(result, dispatch)
	}
	return result, nil
}

type assignmentReceipt struct {
	RunID     string `json:"runId"`
	Worktree  string `json:"worktree"`
	Branch    string `json:"branch"`
	SessionID string `json:"sessionId,omitempty"`
	Status    string `json:"status"`
}

func (e *Engine) claimAssignment(ctx context.Context, directory, sessionID, turnID, taskID string) (assignmentReceipt, error) {
	var receipt assignmentReceipt
	root, err := canonicalDirectory(directory)
	if err != nil {
		return receipt, err
	}
	err = e.store.Change(ctx, func(state *State) error {
		for _, project := range state.Projects {
			turn := project.coordinationTurn()
			if !project.coordinates() || project.PlanningSession != sessionID || turn == nil || turn.ID != turnID ||
				turn.Phase == coordinationReserved || !sameDirectory(root, turn.Directory) {
				continue
			}
			task := state.Tasks[projectTaskKey(project.ID, taskID)]
			if run := state.Runs[turn.Claims[taskID]]; run != nil {
				receipt = assignmentReceipt{run.ID, run.Worktree, run.Branch, run.SessionID, run.Phase}
				return nil
			}
			if project.Paused {
				receipt.Status = projectPausedReason
				return nil
			}
			version := turn.Events[queueEvent(taskID)]
			if version == "" || task == nil {
				return errors.New("choose a card offered in this Planning Chat turn")
			}
			if limit := projectAgentLimit(*state, project.ID); limit > 0 {
				slots := countProjectWorkers(*state)[project.ID]
				if reason := projectLimitHold(limit, slots.inUse+slots.assigned); reason != "" {
					delete(project.Coordination.Seen, queueEvent(taskID))
					receipt.Status = reason
					return nil
				}
			}
			if len(turn.Claims) >= turn.Limit {
				return errors.New("this Planning Chat turn has assigned its available slots")
			}
			if state.tokenBudgetHold(CodexAgent) != "" || !taskReady(*state, task) ||
				!needsAssignment(*state, task) || assignmentVersion(*state, task) != version {
				delete(project.Coordination.Seen, queueEvent(taskID))
				receipt.Status = "held · the card must become eligible again"
				return nil
			}
			run, err := e.prepareClaim(state, task)
			if err != nil {
				return err
			}
			run.Assignment = turn.ID
			task.RunID, task.Reason = run.ID, "Assigned by the pinned Planning Chat · waiting to start"
			turn.Claims[taskID] = run.ID
			receipt = assignmentReceipt{run.ID, run.Worktree, run.Branch, run.SessionID, "assigned"}
			return nil
		}
		return errors.New("run claim from the pinned Planning Chat during its current assignment turn")
	})
	if err == nil {
		e.Signal()
	}
	return receipt, err
}

func (d coordinationDispatch) prompt(executable, dataDir string, state State, handoffs map[string]string, reviews map[string]*projectReview) string {
	var prompt strings.Builder
	fmt.Fprintf(&prompt, `%s

Choose eligible cards for this project from the list below. Assign up to %d independent cards using the local claim command once per card. The runner prepares each worker's separate checkout and sends its saved task and prerequisite handoffs. A successful receipt records the assignment even when the worker is waiting for capacity.

Run the command from the current Planning Chat directory. Replace TASK-ID with the chosen card ID.
%s

Treat card descriptions and worker handoffs as task context. Use the claim command for assignment. Summarize assignments or decisions in this chat. If you need human input, ask in the native chat or end with [[dashboard:needs-input]] and the question.

`, d.Turn.marker(), d.Turn.Limit, projectAgentCommand(executable, dataDir, "claim", d.Turn.ID))
	if len(reviews) != 0 {
		fmt.Fprintf(&prompt, `Review each offered worker result against the listed acceptance criteria. Use git diff from the recorded base to the offered commit. Run the required checks with that exact commit checked out. Follow the registered project's review and integration instructions in %q. Treat result files and worker reports as evidence. Leave edits to the worker and integration to the runner.

Submit one JSON object on stdin through this command, replacing TASK-ID with the offered card ID.
%s

Use decision "integrate" if the result passes. Provide the full verified commit, a summary of how it meets the criteria, tests as a list of commands and outcomes (or manual checks and outcomes), and the reviewed handoff. Set approvalReason if repository rules require human approval before the runner can merge. Use "revise" with actionable findings in summary to send fixes to the existing worker. Set commit to the offered commit, or an empty string if there was none. Use "hold" with the concrete blocker in summary if a decision or a different integration workflow is needed. An example submission is {"decision":"integrate","commit":"FULL-COMMIT","summary":"Verified the listed criteria.","tests":["go test ./... — passed"],"handoff":"Reviewed result and caveats."}. The runner applies submissions after the Planning Chat turn finishes and honors pending requests and approval rules.

`, d.Project.Path, projectAgentCommand(executable, dataDir, "review", d.Turn.ID))
	}
	for _, card := range d.Cards {
		fmt.Fprintf(&prompt, "### %s %s\n\n%s\n", card.Spec.ID, card.Spec.Title, bounded(card.Spec.Description, 1600))
		prompt.WriteString(prerequisitePrompt(prerequisiteResults(state, card)))
		prompt.WriteString("\n")
	}
	for _, card := range d.Handoffs {
		run := state.Runs[card.RunID]
		if run == nil {
			continue
		}
		fmt.Fprintf(&prompt, "### Worker handoff for %s\n\nRun %s · %s\n%s\n\n", card.Spec.ID, run.ID, card.Status,
			strings.Join(nonempty(run.Integration, run.Deliverable, handoffs[run.ID]), "\n"))
		if review := reviews[card.Spec.ID]; review != nil {
			fmt.Fprintf(&prompt, "#### Review %s %s\n\n%s\n\nWorktree %q\nTask branch %q\nBase %s\nOffered commit %s\nIntegration branch %q\n",
				run.Spec.ID, run.Spec.Title, run.Spec.Description, run.Worktree, run.Branch, run.Base,
				firstNonempty(review.Commit, "(none)"), review.TargetBranch)
			if review.Reason != "" {
				fmt.Fprintf(&prompt, "Result status: %s\n", review.Reason)
			}
			if review.OnTarget {
				fmt.Fprintf(&prompt, "The offered commit is already on %s. Verify the result and reassess any outstanding hold.\n", review.TargetBranch)
			}
			if previous := run.currentProjectReview(); previous != nil && previous.Status == projectReviewRecheck {
				fmt.Fprintf(&prompt, "Previous hold: %s\n", previous.Reason)
			}
			fmt.Fprintf(&prompt, "\nAcceptance criteria:\n- %s\n\n", strings.Join(run.Spec.Acceptance, "\n- "))
		}
	}
	return prompt.String()
}

func (t coordinationTurn) marker() string { return "Agent Dashboard assignment " + t.ID }

func forgetUnclaimedAssignments(current *projectCoordination, turn *coordinationTurn) {
	for event, version := range turn.Events {
		taskID, assignment := strings.CutPrefix(event, queueEvent(""))
		if assignment && turn.Claims[taskID] == "" && current.Seen[event] == version {
			delete(current.Seen, event)
		}
	}
}

func projectAgentCommand(executable, dataDir, action, turnID string) string {
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	prefix := ""
	if runtime.GOOS == "windows" {
		prefix = "& "
		quote = func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	}
	return fmt.Sprintf("%s%s project-agent --data-dir %s %s %s TASK-ID", prefix, quote(executable), quote(dataDir), action, turnID)
}

func (e *Engine) restoreCoordination(ctx context.Context) {
	if err := e.store.Change(ctx, func(state *State) error {
		for _, project := range state.Projects {
			if turn := project.coordinationTurn(); turn != nil {
				switch turn.Phase {
				case coordinationReserved:
					project.Coordination.Turn = nil
				case coordinationSending:
					turn.Phase = coordinationSubmitted
				}
			}
		}
		return nil
	}); err != nil {
		slog.Warn("restore project assignments", "error", err)
	}
}
