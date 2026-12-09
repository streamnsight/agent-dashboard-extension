// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const verificationPrefix = "Dashboard verification: "
const humanSignOffPrefix = "Human sign-off required: "

type humanSignOff string

func (reason humanSignOff) Error() string { return humanSignOffPrefix + string(reason) }

var errMissingVerification = errors.New("the latest worker response is missing its Dashboard verification report")

type completionCheck struct {
	Command string `json:"command,omitempty"`
	Status  string `json:"status"`
	Detail  string `json:"detail"`
}

type completionEvidence struct {
	RunID       string            `json:"runId"`
	Definition  string            `json:"definition"`
	Commit      string            `json:"commit"`
	Tests       []completionCheck `json:"tests"`
	NoTests     string            `json:"noTests,omitempty"`
	Criteria    []completionCheck `json:"criteria"`
	Deliverable string            `json:"deliverable,omitempty"`
	HumanReview string            `json:"humanReview,omitempty"`
}

func taskDefinition(spec TaskSpec) string {
	data, _ := json.Marshal(spec)
	return revisionOf(data)
}

func verificationInstructions(run Run) string {
	return fmt.Sprintf(`

For the runner to accept verified work when final review is optional, end your final response with one line using this format (fill in the values and omit inapplicable optional fields):
%s{"runId":%q,"definition":%q,"commit":"full git rev-parse HEAD output","tests":[{"command":"test or verification command","status":"passed","detail":"observed result"}],"criteria":[{"status":"passed","detail":"evidence for the first acceptance criterion"}],"deliverable":"what you verified for work with no code changes","humanReview":"reason human sign-off is required, if any"}
Report all applicable tests and repository checks, and cover each acceptance criterion in order. Give the concrete result of each check. Use status "failed" or "blocked" for anything unfinished. If no tests apply, use an empty tests array and explain why in "noTests". Provide the full tested HEAD even for verification-only work. Use "humanReview" if the task or repository requires human sign-off. For an unanswered question or pending decision, use the needs-input marker instead.`,
		verificationPrefix, run.ID, taskDefinition(run.Spec))
}

func latestWorkerResponse(activity []Activity) string {
	for i := len(activity) - 1; i >= 0; i-- {
		switch activity[i].Kind {
		case "assistant":
			if !activity[i].commentary {
				return activity[i].Text
			}
		case "user":
			return ""
		}
	}
	return ""
}

func needsInputReason(response string) string {
	if !strings.Contains(response, blockingInputMarker) {
		return ""
	}
	return firstNonempty(bounded(strings.TrimSpace(strings.ReplaceAll(response, blockingInputMarker, "")), 650), "Waiting for human input")
}

func readCompletion(response string) (completionEvidence, error) {
	var report completionEvidence
	found := false
	for _, line := range strings.Split(response, "\n") {
		if raw, ok := strings.CutPrefix(strings.TrimSpace(line), verificationPrefix); ok {
			if found || json.Unmarshal([]byte(raw), &report) != nil {
				return report, errors.New("the worker verification report must be one valid Dashboard verification line")
			}
			found = true
		}
	}
	if !found {
		return report, errMissingVerification
	}
	return report, nil
}

func (r completionEvidence) validate(run *Run, commit string) error {
	if r.RunID != run.ID || r.Definition != taskDefinition(run.Spec) {
		return errors.New("the verification report is for a different run or task definition")
	}
	if r.Commit != firstNonempty(commit, run.Base) {
		return fmt.Errorf("the verification report names commit %q, but the task worktree is at %s", bounded(r.Commit, 100), firstNonempty(commit, run.Base))
	}
	if len(r.Tests) == 0 && strings.TrimSpace(r.NoTests) == "" {
		return errors.New("report the applicable test results or explain why no tests apply")
	}
	for _, test := range r.Tests {
		if strings.TrimSpace(test.Command) == "" || strings.TrimSpace(test.Detail) == "" {
			return errors.New("each verification check needs its command and observed result")
		}
		if test.Status != "passed" {
			return fmt.Errorf("verification check %q did not pass: %s", bounded(test.Command, 200), bounded(test.Detail, 400))
		}
	}
	if len(r.Criteria) != len(run.Spec.Acceptance) {
		return errors.New("report evidence for each acceptance criterion in the published task")
	}
	for i, criterion := range r.Criteria {
		if criterion.Status != "passed" || strings.TrimSpace(criterion.Detail) == "" {
			return fmt.Errorf("acceptance criterion %q lacks passing evidence: %s", bounded(run.Spec.Acceptance[i], 200), bounded(criterion.Detail, 400))
		}
	}
	if commit == "" && strings.TrimSpace(r.Deliverable) == "" {
		return errors.New("describe the verified deliverable when the task has no code changes")
	}
	return nil
}

var errCompletionChanged = errors.New("the review policy, task, or session changed during automatic approval")

func managedFinishedReview(task *Task, run *Run) bool {
	return task != nil && task.Status == Review && task.ReviewKind == "final" && task.Published && task.Source == "plan" &&
		hasTaskWorktree(run) && run.Phase == phaseReview
}

func automaticReviewCandidate(state State, task *Task, run *Run) bool {
	if !managedFinishedReview(task, run) {
		return false
	}
	project := state.Projects[task.ProjectID]
	session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
	if project == nil || project.Paused || requiresFinishedWorkReview(state, project) || session == nil || !finishedSession(*session) ||
		(run.currentRepair() != nil && run.currentRepair().State != repairFinished) {
		return false
	}
	if !project.coordinates() {
		return true
	}
	if turn := project.coordinationTurn(); turn != nil && turn.Events[handoffEvent(task.Spec.ID)] != "" {
		return false
	}
	if review := run.currentProjectReview(); review != nil && review.RunUpdated == run.Updated {
		planning := state.Sessions[sessionKey(CodexAgent, project.PlanningSession)]
		return review.Status == "" && review.Report == nil &&
			(planning == nil || (planning.Status != SessionWaiting && !planning.Input.pending()))
	}
	return true
}

func finishedSession(session Session) bool {
	return !session.Input.pending() && (session.Status == SessionDone || session.Status == SessionIdle)
}

func (e *Engine) acceptFinishedWork(ctx context.Context) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	for _, task := range state.Tasks {
		run := state.Runs[task.RunID]
		if !automaticReviewCandidate(state, task, run) {
			continue
		}
		err := e.accept(ctx, task.Key, acceptance{Approve: true, RunID: run.ID, RunUpdated: &run.Updated, automatic: true})
		var repair *approvalRepairRequested
		if err == nil || errors.Is(err, errCompletionChanged) || errors.Is(err, errProjectPaused) || errors.As(err, &repair) {
			continue
		}
		reason := err.Error()
		var reviewerHold projectReviewerHold
		if errors.As(err, &reviewerHold) {
			reason = humanSignOff(reviewerHold).Error()
		}
		_ = e.store.Change(ctx, func(current *State) error {
			latest, stored := current.Tasks[task.Key], current.Runs[run.ID]
			if automaticReviewCandidate(*current, latest, stored) && latest.RunID == run.ID && stored.Updated == run.Updated {
				stored.CompletionIssue = bounded(reason, 850)
			}
			return nil
		})
	}
}

func currentTaskDefinition(state State, task *Task, run *Run) bool {
	return run.Spec.equal(task.Spec) && currentPrerequisites(state, task, run)
}

func currentPrerequisites(state State, task *Task, run *Run) bool {
	return task.Spec.Hold == "" && len(prerequisites(state, task)) == 0 &&
		slices.Equal(run.Prerequisites, prerequisiteResults(state, task))
}

func (e *Engine) workerCompletion(ctx context.Context, run *Run, session Session) (string, error) {
	provider := e.providers[run.Agent]
	if provider == nil {
		return "", errors.New("The original agent is unavailable")
	}
	if run.Agent == ClaudeAgent {
		// Claude's transcript supplies the response. Agent View supplies live
		// status, which can change while Git prepares a merge.
		inventory, err := provider.Inventory(ctx, []Session{session})
		if err != nil {
			return "", err
		}
		index := slices.IndexFunc(inventory, func(observed Session) bool { return observed.ID == session.ID })
		if index == -1 {
			return "", errors.New("The original Claude Code session is unavailable")
		}
		if !finishedSession(inventory[index]) {
			return "", errCompletionChanged
		}
		session = inventory[index]
	}
	details, err := provider.Details(ctx, session)
	if err != nil {
		return "", err
	}
	if !finishedSession(details.Session) || details.Session.ID != session.ID || len(details.Requests) > 0 ||
		!sameDirectory(run.Worktree, details.Session.CWD) {
		return "", errCompletionChanged
	}
	if reason := needsInputReason(details.completionResponse); reason != "" {
		return "", errors.New(reason)
	}
	if details.logOnly {
		return "", errors.New("The original session has no available final response to verify")
	}
	return details.completionResponse, nil
}

func (e *Engine) queueVerificationRepair(ctx context.Context, project Project, task *Task, run *Run, commit string, reason error) error {
	failure := &approvalFailure{
		Kind: "verification", Operation: "Worker verification", Message: reason.Error(),
		SourceCommit: firstNonempty(commit, run.Base),
	}
	return e.queueApprovalRepair(ctx, project, task, run, nil, failure, true)
}
