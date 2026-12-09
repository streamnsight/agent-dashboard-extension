// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	projectReviewPending   = "pending"
	projectReviewManual    = "manual"
	projectReviewBlocked   = "blocked"
	projectReviewStale     = "stale"
	projectReviewWorker    = "worker"
	projectReviewRepair    = "repair"
	projectReviewGit       = "integration"
	projectReviewRecheck   = "recheck"
	projectReviewAccepted  = "accepted"
	projectReviewOperation = "Project agent review"
	finishedWorkReviewHold = "Final review is required by the VS Code setting"
)

type projectReviewReport struct {
	Decision       string   `json:"decision"`
	Commit         string   `json:"commit"`
	Summary        string   `json:"summary"`
	Tests          []string `json:"tests,omitempty"`
	Handoff        string   `json:"handoff,omitempty"`
	ApprovalReason string   `json:"approvalReason,omitempty"`
}

type projectReview struct {
	ID             string `json:"id"`
	RunID          string `json:"runId"`
	RunUpdated     int64  `json:"runUpdated"`
	SessionID      string `json:"sessionId"`
	NativeTurn     string `json:"nativeTurn,omitempty"`
	WorkerTurn     string `json:"workerTurn,omitempty"`
	Commit         string `json:"commit,omitempty"`
	TargetBranch   string `json:"targetBranch"`
	OnTarget       bool   `json:"onTarget,omitempty"`
	SourceSnapshot string `json:"sourceSnapshot,omitempty"`
	Status         string `json:"status,omitempty"`
	Reason         string `json:"reason,omitempty"`

	Report *projectReviewReport `json:"report,omitempty"`
}

func (run *Run) currentProjectReview() *projectReview {
	if run == nil || len(run.ProjectReviews) == 0 {
		return nil
	}
	return &run.ProjectReviews[len(run.ProjectReviews)-1]
}

func (review *projectReview) matches(task *Task, run *Run) bool {
	return task != nil && task.Published && task.Status == Review && task.ReviewKind == "final" &&
		hasTaskWorktree(run) && task.RunID == review.RunID && run.Updated == review.RunUpdated
}

func (e *Engine) offerProjectReview(ctx context.Context, state State, project Project, run *Run, turn coordinationTurn) *projectReview {
	review := &projectReview{ID: turn.ID, SessionID: turn.SessionID, RunID: run.ID, RunUpdated: run.Updated,
		TargetBranch: integrationBranch(ctx, project)}
	workerTurn, err := e.finishedWorkerTurn(ctx, state, run)
	if err != nil {
		review.Status, review.Reason = projectReviewWorker, err.Error()
		return review
	}
	review.WorkerTurn = workerTurn
	review.Commit, err = reviewedCommit(ctx, project, run)
	var failure *approvalFailure
	switch {
	case errors.As(err, &failure):
		review.Commit, review.SourceSnapshot, review.Reason = failure.SourceCommit, failure.snapshot, failure.Message
	case err != nil:
		review.Status, review.Reason = projectReviewWorker, err.Error()
	case review.Commit == "":
		review.Reason = "The worker has no committed changes"
	default:
		_, err := integratedCommit(ctx, project, review.Commit)
		review.OnTarget = err == nil
	}
	return review
}

func (e *Engine) finishedWorkerTurn(ctx context.Context, state State, run *Run) (string, error) {
	session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
	if session == nil || !sameDirectory(run.Worktree, session.CWD) {
		return "", errors.New("Could not verify the original worker session")
	}
	if session.Input.pending() {
		return "", errors.New(session.Input.Question)
	}
	if codex, ok := e.providers[run.Agent].(*Codex); ok {
		return codex.finishedReviewTurn(ctx, *session)
	}
	if provider := e.providers[run.Agent]; provider != nil {
		details, err := provider.Details(ctx, *session)
		if err == nil && details.Session.ID == session.ID &&
			finishedSession(details.Session) && !details.Session.Input.pending() && len(details.Requests) == 0 {
			last, _ := latestImportedResponse(details.Activity)
			if !strings.Contains(last, blockingInputMarker) {
				return fmt.Sprint(details.Session.Updated), nil
			}
			return "", errors.New("The worker needs a decision in its original session")
		}
	}
	return "", errors.New(firstNonempty(session.Reason, "Finish the worker turn and answer its pending requests"))
}

func (c *Codex) finishedReviewTurn(ctx context.Context, session Session) (string, error) {
	client, err := c.connected(ctx)
	if err != nil {
		return "", errors.New("Could not connect to the Codex session")
	}
	thread, err := c.readCoordinationThread(ctx, client, session)
	if err != nil {
		return "", errors.New("Could not verify the Codex session history")
	}
	observed := c.planningObservation(thread, session)
	if observed.Input.pending() {
		return "", errors.New(observed.Input.Question)
	}
	if len(thread.Turns) == 0 || !finishedSession(*observed) ||
		thread.Turns[len(thread.Turns)-1].Status != "completed" {
		return "", errors.New(firstNonempty(observed.Reason, "Finish the Codex turn and answer its pending requests"))
	}
	return thread.Turns[len(thread.Turns)-1].ID, nil
}

func (e *Engine) submitProjectReview(ctx context.Context, directory, sessionID, turnID, taskID string, report *projectReviewReport) (any, error) {
	if report == nil {
		return nil, errors.New("pass a review report on stdin")
	}
	report.Summary = bounded(strings.TrimSpace(report.Summary), 4000)
	report.Handoff = bounded(strings.TrimSpace(report.Handoff), 4000)
	report.ApprovalReason = bounded(strings.TrimSpace(report.ApprovalReason), 1000)
	var tests []string
	for _, test := range report.Tests[:min(len(report.Tests), 30)] {
		tests = append(tests, nonempty(bounded(strings.TrimSpace(test), 1000))...)
	}
	report.Tests = tests
	if report.Summary == "" ||
		(report.Decision != "integrate" && report.Decision != "revise" && report.Decision != "hold") ||
		(report.Decision == "integrate" && len(tests) == 0) {
		return nil, errors.New("provide a review decision and summary, and include check commands and outcomes when requesting integration")
	}
	root, err := canonicalDirectory(directory)
	if err != nil {
		return nil, err
	}
	var receipt map[string]string
	err = e.store.Change(ctx, func(state *State) error {
		for _, project := range state.Projects {
			turn := project.coordinationTurn()
			if !project.coordinates() || project.PlanningSession != sessionID || turn == nil || turn.ID != turnID ||
				turn.Phase == coordinationReserved || !sameDirectory(root, turn.Directory) {
				continue
			}
			review := turn.Reviews[taskID]
			if review == nil {
				return errors.New("choose a result offered for review in this Planning Chat turn")
			}
			receipt = map[string]string{"status": "submitted", "commit": review.Commit}
			if review.Report != nil {
				// A retry of this command returns the first recorded submission.
				receipt["decision"] = review.Report.Decision
				return nil
			}
			if (report.Decision != "hold" && report.Commit != review.Commit) ||
				(report.Decision == "integrate" && (review.Commit == "" || review.Reason != "")) {
				return errors.New("request integration only for the exact committed result offered for review")
			}
			task := state.Tasks[projectTaskKey(project.ID, taskID)]
			if !review.matches(task, state.Runs[review.RunID]) {
				return errors.New("the worker result changed during review")
			}
			review.Report = report
			receipt["decision"] = report.Decision
			return nil
		}
		return errors.New("submit the review from the pinned Planning Chat during its current review turn")
	})
	return receipt, err
}

func finishProjectReviews(state *State, project *Project, turn *coordinationTurn, nativeID, blocker string) {
	for id, review := range turn.Reviews {
		run := state.Runs[review.RunID]
		if run == nil || (run.Phase == phaseDone && run.AcceptedAt != 0) {
			continue
		}
		review.NativeTurn = nativeID
		switch {
		case blocker != "":
			review.Status, review.Reason = projectReviewBlocked, blocker
		case !review.matches(state.Tasks[projectTaskKey(project.ID, id)], run):
			review.Status, review.Reason = projectReviewStale, "The worker resumed or the card changed during review"
		case review.Status == projectReviewWorker:
			// Preserve the reason this result could not be inspected.
		case review.Report == nil:
			review.Status, review.Reason = "", firstNonempty(review.Reason, "The pinned Planning Chat finished without submitting a review")
		case review.Report.Decision == "hold":
			review.Status, review.Reason = projectReviewBlocked, review.Report.Summary
		default:
			review.Status, review.Reason = projectReviewPending, ""
		}
		run.ProjectReviews = append(run.ProjectReviews, *review)
	}
}

type changedProjectResult string

func (err changedProjectResult) Error() string { return string(err) }

func checkProjectReviewCommit(ctx context.Context, project Project, run *Run, review *projectReview) error {
	if integrationBranch(ctx, project) != review.TargetBranch {
		return changedProjectResult("The integration branch changed during project-agent review")
	}
	commit, err := reviewedCommit(ctx, project, run)
	var failure *approvalFailure
	if errors.As(err, &failure) && review.SourceSnapshot == failure.snapshot && review.Commit == failure.SourceCommit {
		return nil
	}
	if err != nil {
		return changedProjectResult("The worker checkout changed during project-agent review. " + err.Error())
	}
	if commit != review.Commit || review.SourceSnapshot != "" {
		return changedProjectResult(fmt.Sprintf("The worker result changed from %s to %s during project-agent review",
			firstNonempty(review.Commit, "an uncommitted result"), firstNonempty(commit, "an uncommitted result")))
	}
	return nil
}

func (e *Engine) checkProjectReviewWorker(ctx context.Context, state State, run *Run, review *projectReview) error {
	turn, err := e.finishedWorkerTurn(ctx, state, run)
	if err == nil && turn != review.WorkerTurn {
		return changedProjectResult("The worker finished another turn during project-agent review")
	}
	return err
}

func (e *Engine) checkProjectReviewPlanning(ctx context.Context, state State, review *projectReview) error {
	codex, ok := e.providers[CodexAgent].(*Codex)
	planning := state.Sessions[sessionKey(CodexAgent, review.SessionID)]
	if !ok || planning == nil {
		return errors.New("Open the pinned Planning Chat to verify the review")
	}
	turn, err := codex.finishedReviewTurn(ctx, *planning)
	if err == nil && turn != review.NativeTurn {
		return changedProjectResult("The pinned Planning Chat moved on before integration")
	}
	return err
}

func (e *Engine) updateProjectReview(ctx context.Context, runID, reviewID, status, reason string) error {
	return e.store.Change(ctx, func(state *State) error {
		run := state.Runs[runID]
		review := run.currentProjectReview()
		if review != nil && review.ID == reviewID && review.canApply() {
			review.Status, review.Reason = status, reason
			if status == projectReviewStale && run.Updated == review.RunUpdated {
				run.Updated = max(nowMillis(), run.Updated+1)
			}
		}
		return nil
	})
}

func (review *projectReview) canApply() bool {
	return review != nil && review.Report != nil &&
		(review.Status == projectReviewPending || review.Status == projectReviewManual || review.Status == projectReviewGit)
}

func (e *Engine) resolveProjectReviews(ctx context.Context) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	for _, task := range state.Tasks {
		run, project := state.Runs[task.RunID], state.Projects[task.ProjectID]
		review := run.currentProjectReview()
		if review == nil || project == nil || project.Paused {
			continue
		}
		if !review.canApply() {
			e.recheckIntegratedHold(ctx, state, project, task, run, review)
			continue
		}
		if planning := state.Sessions[sessionKey(CodexAgent, project.PlanningSession)]; planning != nil &&
			(planning.Status == SessionWaiting || planning.Input.pending()) {
			continue
		}
		if err := e.applyProjectReview(ctx, state, task, run, *project, review); err != nil {
			var repair *approvalRepairRequested
			if errors.As(err, &repair) || errors.Is(err, errCompletionChanged) || errors.Is(err, errProjectPaused) {
				continue
			}
			status := projectReviewBlocked
			var changed changedProjectResult
			var git *integrationFailure
			var signOff humanSignOff
			switch {
			case errors.As(err, &changed):
				status = projectReviewStale
			case errors.As(err, &git):
				status = projectReviewGit
			case errors.As(err, &signOff):
				status = projectReviewManual
			}
			_ = e.updateProjectReview(ctx, run.ID, review.ID, status, bounded(err.Error(), 1000))
		}
	}
}

func (e *Engine) recheckIntegratedHold(ctx context.Context, state State, project *Project, task *Task, run *Run, review *projectReview) {
	// A legacy project-agent hold may describe a Git problem in prose. If the exact
	// result reaches the target, ask for a fresh review of the hold before accepting.
	if review.Status != projectReviewBlocked || review.Report == nil || review.Report.Decision != "hold" ||
		review.Reason != review.Report.Summary || review.Report.ApprovalReason != "" || review.OnTarget || review.Commit == "" ||
		(review.Report.Commit != "" && review.Report.Commit != review.Commit) ||
		!review.matches(task, run) || !project.coordinates() || project.PlanningSession != review.SessionID ||
		requiresFinishedWorkReview(state, project) || planningChatHold(state.Sessions[sessionKey(CodexAgent, project.PlanningSession)]) != "" {
		return
	}
	if _, err := integratedCommit(ctx, *project, review.Commit); err != nil || checkProjectReviewCommit(ctx, *project, run, review) != nil {
		return
	}
	_ = e.store.Change(ctx, func(state *State) error {
		latest := state.Projects[project.ID]
		stored := state.Runs[run.ID]
		current := stored.currentProjectReview()
		if !latest.coordinates() || latest.Paused || latest.PlanningSession != review.SessionID ||
			latest.IntegrationBranch != project.IntegrationBranch || requiresFinishedWorkReview(*state, latest) || latest.Coordination == nil ||
			current == nil || current.ID != review.ID || current.Status != review.Status || !current.matches(state.Tasks[task.Key], stored) {
			return nil
		}
		current.Status = projectReviewRecheck
		delete(latest.Coordination.Seen, handoffEvent(task.Spec.ID))
		return nil
	})
}

func (e *Engine) applyProjectReview(ctx context.Context, state State, task *Task, run *Run, project Project, review *projectReview) error {
	if project.Paused {
		return errProjectPaused
	}
	if !review.matches(task, run) || project.PlanningSession != review.SessionID {
		return changedProjectResult("The worker run or pinned Planning Chat changed during review")
	}
	if err := checkProjectReviewCommit(ctx, project, run, review); err != nil {
		return err
	}
	if review.Status == projectReviewManual && (review.Report.ApprovalReason != "" || strings.HasPrefix(review.Reason, humanSignOffPrefix) ||
		(review.Reason == finishedWorkReviewHold && requiresFinishedWorkReview(state, &project)) ||
		(review.Reason == projectApprovalHold("user") && project.CodexApprovalReviewer == "user")) {
		return nil
	}
	if review.Status == projectReviewGit && requiresFinishedWorkReview(state, &project) {
		return nil
	}
	if err := e.checkProjectReviewWorker(ctx, state, run, review); err != nil {
		var changed changedProjectResult
		if errors.As(err, &changed) {
			return err
		}
		return e.updateProjectReview(ctx, run.ID, review.ID, projectReviewWorker, bounded(err.Error(), 1000))
	}
	if err := e.checkProjectReviewPlanning(ctx, state, review); err != nil {
		return err
	}
	if review.Report.Decision == "revise" {
		return e.queueApprovalRepair(ctx, project, task, run, nil, &approvalFailure{
			Operation: projectReviewOperation, Message: review.Report.Summary, Output: strings.Join(review.Report.Tests, "\n"),
			SourceCommit: review.Commit, ProjectReviewID: review.ID, snapshot: review.SourceSnapshot,
		}, true)
	}
	codex := e.providers[CodexAgent].(*Codex)
	client, err := codex.connected(ctx)
	if err != nil {
		return err
	}
	approval := codex.projectApprovals(ctx, client, &project)
	if reason := firstNonempty(review.Report.ApprovalReason, projectApprovalHold(approval.Reviewer)); reason != "" {
		return e.updateProjectReview(ctx, run.ID, review.ID, projectReviewManual, reason)
	}
	if requiresFinishedWorkReview(state, &project) {
		return e.updateProjectReview(ctx, run.ID, review.ID, projectReviewManual, finishedWorkReviewHold)
	}
	return e.accept(ctx, task.Key, acceptance{Approve: true, RunID: run.ID, RunUpdated: &review.RunUpdated,
		Handoff: firstNonempty(review.Report.Handoff, review.Report.Summary), projectReviewID: review.ID,
		projectReviewer: project.CodexApprovalReviewer})
}

func (e *Engine) approvalProjectReview(ctx context.Context, state State, task *Task, run *Run, project *Project, approval acceptance) (*projectReview, error) {
	review := run.currentProjectReview()
	if project.coordinates() {
		planning := state.Sessions[sessionKey(CodexAgent, project.PlanningSession)]
		turn := project.coordinationTurn()
		var offer *projectReview
		if turn != nil {
			offer = turn.Reviews[task.Spec.ID]
		}
		currentReview := review != nil && review.RunUpdated == run.Updated
		inPlanning := turn != nil && turn.Events[handoffEvent(task.Spec.ID)] != ""
		if planning != nil && (planning.Status == SessionWaiting || planning.Input.pending()) &&
			(currentReview || inPlanning || offer != nil) {
			reason := planning.Reason
			if planning.Input.pending() {
				reason = planning.Input.Question
			}
			return nil, errors.New(firstNonempty(reason, "Answer the pending request in the pinned Planning Chat"))
		}
		if offer != nil && offer.Report != nil {
			return nil, errors.New("wait for the pinned Planning Chat to finish this review")
		}
	}
	if approval.projectReviewID != "" {
		if !review.canApply() || review.ID != approval.projectReviewID || !project.coordinates() {
			return nil, errors.New("the project-agent review is no longer current")
		}
		if requiresFinishedWorkReview(state, project) {
			return nil, errCompletionChanged
		}
		if !currentTaskDefinition(state, task, run) {
			return nil, changedProjectResult("The task definition or its prerequisites changed during review")
		}
		if project.CodexApprovalReviewer != approval.projectReviewer {
			return nil, changedProjectResult("The project's approval settings changed during review")
		}
	} else if review == nil || review.RunUpdated != run.Updated || (review.Status != projectReviewManual && review.Status != projectReviewGit) {
		if review != nil && review.RunUpdated == run.Updated &&
			(review.Status == projectReviewPending || review.Status == projectReviewBlocked || review.Status == projectReviewWorker || review.Status == projectReviewRecheck) {
			return nil, errors.New(firstNonempty(review.Reason, "Wait for the project-agent review to finish"))
		}
		if !approval.automatic && project.coordinates() && task.ReviewKind == "final" && hasTaskWorktree(run) {
			_, err := e.finishedWorkerTurn(ctx, state, run)
			return nil, err
		}
		return nil, nil
	} else if !approval.Approve {
		return nil, errors.New("approve the reviewed result in Review")
	}
	if !review.matches(task, run) || project.PlanningSession != review.SessionID {
		return nil, changedProjectResult("The worker run or pinned Planning Chat changed during review")
	}
	if err := checkProjectReviewCommit(ctx, *project, run, review); err != nil {
		_ = e.updateProjectReview(ctx, run.ID, review.ID, projectReviewStale, err.Error())
		return nil, err
	}
	if err := e.checkProjectReviewWorker(ctx, state, run, review); err != nil {
		return nil, err
	}
	if approval.projectReviewID != "" {
		// A worker can also flag a repository requirement in its final report.
		session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
		if response, err := e.workerCompletion(ctx, run, *session); err == nil {
			if report, err := readCompletion(response); err == nil && strings.TrimSpace(report.HumanReview) != "" {
				return nil, humanSignOff(report.HumanReview)
			}
		}
	}
	return review, nil
}

func projectApprovalHold(reviewer string) string {
	switch reviewer {
	case "auto_review":
		return ""
	case "user":
		return "The project requires manual approval in Review"
	default:
		return "The project's approval settings could not be verified. Approve in Review."
	}
}

func projectReviewHold(state State, task *Task, run *Run, project *Project) (reason string, openPlanning bool) {
	if task.Status != Review || task.ReviewKind != "final" || !hasTaskWorktree(run) || !project.coordinates() {
		return "", false
	}
	review := run.currentProjectReview()
	planning := state.Sessions[sessionKey(CodexAgent, project.PlanningSession)]
	turn := project.coordinationTurn()
	if planning != nil && (planning.Status == SessionWaiting || planning.Input.pending()) &&
		((turn != nil && turn.Events[handoffEvent(task.Spec.ID)] != "") || review != nil) {
		if planning.Input.pending() {
			return planning.Input.Question, true
		}
		return firstNonempty(planning.Reason, "The pinned Planning Chat needs a decision about this result"), true
	}
	if review != nil && (review.RunUpdated == run.Updated || review.Status == projectReviewStale) {
		if review.Status == projectReviewPending {
			if project.Paused {
				return "Project-agent review submitted · " + projectPausedReason, true
			}
			return "Project-agent review submitted", true
		}
		if review.Status == projectReviewRecheck {
			return "The reviewed commit is on " + review.TargetBranch + ". Waiting for Planning Chat to recheck the hold.", true
		}
		if review.Status == "" && run.CompletionIssue != "" {
			return "", false
		}
		return review.Reason, review.Status != projectReviewWorker
	}
	if turn != nil && turn.Events[handoffEvent(task.Spec.ID)] != "" {
		return "The pinned Planning Chat is reviewing the worker result", true
	}
	return "", false
}
