// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	Decision       string            `json:"decision"`
	Commit         string            `json:"commit"`
	Summary        string            `json:"summary"`
	Tests          []string          `json:"tests,omitempty"`
	Checks         []completionCheck `json:"checks,omitempty"`
	Criteria       []completionCheck `json:"criteria,omitempty"`
	NoTests        string            `json:"noTests,omitempty"`
	Deliverable    string            `json:"deliverable,omitempty"`
	Handoff        string            `json:"handoff,omitempty"`
	ApprovalReason string            `json:"approvalReason,omitempty"`
}

type projectReview struct {
	ID             string `json:"id"`
	RunID          string `json:"runId"`
	RunUpdated     int64  `json:"runUpdated"`
	Dedicated      bool   `json:"dedicated,omitempty"`
	Definition     string `json:"definition,omitempty"`
	SessionID      string `json:"sessionId"`
	NativeTurn     string `json:"nativeTurn,omitempty"`
	WorkerTurn     string `json:"workerTurn,omitempty"`
	Commit         string `json:"commit,omitempty"`
	TargetBranch   string `json:"targetBranch"`
	TargetCommit   string `json:"targetCommit,omitempty"`
	PreparedCommit string `json:"preparedCommit,omitempty"`
	OnTarget       bool   `json:"onTarget,omitempty"`
	SourceSnapshot string `json:"sourceSnapshot,omitempty"`
	Status         string `json:"status,omitempty"`
	Reason         string `json:"reason,omitempty"`

	Report    *projectReviewReport `json:"report,omitempty"`
	Conflicts []string             `json:"conflicts,omitempty"`
}

func (run *Run) currentProjectReview() *projectReview {
	if run == nil || len(run.ProjectReviews) == 0 {
		return nil
	}
	return &run.ProjectReviews[len(run.ProjectReviews)-1]
}

func (run *Run) recordFinishedReview(result projectReview) {
	if !slices.ContainsFunc(run.ProjectReviews, func(review projectReview) bool { return review.ID == result.ID }) {
		run.ProjectReviews = append(run.ProjectReviews, result)
	}
}

func (review *projectReview) matches(state State, task *Task, run *Run) bool {
	return managedFinishedReview(task, run) && task.RunID == review.RunID && run.Updated == review.RunUpdated &&
		(!review.Dedicated || (review.Definition == taskDefinition(task.Spec) && currentPrerequisites(state, task, run)))
}

func (review *projectReview) belongsTo(project *Project) bool {
	return project != nil && (review.Dedicated || (project.coordinates() && project.PlanningSession == review.SessionID))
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
			sameDirectory(run.Worktree, details.Session.CWD) && finishedSession(details.Session) && len(details.Requests) == 0 {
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
			if !review.matches(*state, task, state.Runs[review.RunID]) {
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
		case !review.matches(*state, state.Tasks[projectTaskKey(project.ID, id)], run):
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
		_, err := review.checkedTarget(ctx, project, run.Base)
		return err
	}
	if err != nil {
		return changedProjectResult("The worker checkout changed during project-agent review. " + err.Error())
	}
	if commit != review.Commit || review.SourceSnapshot != "" {
		return changedProjectResult(fmt.Sprintf("The worker result changed from %s to %s during project-agent review",
			firstNonempty(review.Commit, "an uncommitted result"), firstNonempty(commit, "an uncommitted result")))
	}
	_, err = review.checkedTarget(ctx, project, run.Base)
	return err
}

func (e *Engine) checkProjectReviewWorker(ctx context.Context, state State, run *Run, review *projectReview) error {
	turn, err := e.finishedWorkerTurn(ctx, state, run)
	if err == nil && turn != review.WorkerTurn {
		return changedProjectResult("The worker finished another turn during project-agent review")
	}
	return err
}

func (e *Engine) checkProjectReviewPlanning(ctx context.Context, state State, review *projectReview) error {
	if review.Dedicated {
		return nil // The dedicated turn was confirmed before its report was recorded.
	}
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
	var cleanup string
	err := e.store.Change(ctx, func(state *State) error {
		run := state.Runs[runID]
		review := run.currentProjectReview()
		if review != nil && review.ID == reviewID && (review.canApply() ||
			(status == projectReviewStale && (review.Status == projectReviewBlocked || review.Status == projectReviewWorker))) {
			review.Status, review.Reason = status, reason
			if status == projectReviewStale {
				if run.Updated == review.RunUpdated {
					run.Updated = max(nowMillis(), run.Updated+1)
				}
				if task := state.Tasks[run.TaskKey]; task != nil {
					if project := state.Projects[task.ProjectID]; project != nil {
						if review.Dedicated {
							cleanup = project.Path
						}
						if intent := run.ReviewIntegration; intent.matches(review) && !intent.applied(ctx, *project) {
							if found, err := e.integrationJournal(intent).load(); !found && err == nil {
								run.ReviewIntegration = nil
							}
						}
					}
				}
			}
		}
		return nil
	})
	if err == nil && cleanup != "" {
		removeReviewCheckout(cleanup, e.reviewDirectory(reviewID))
	}
	return err
}

func (review *projectReview) canApply() bool {
	return review != nil && review.Report != nil &&
		(review.Status == projectReviewPending || review.Status == projectReviewManual || review.Status == projectReviewGit)
}

func (e *Engine) resolveProjectReviews(ctx context.Context) {
	settling := e.recoverReviewIntegrations(ctx)
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	for _, task := range state.Tasks {
		run, project := state.Runs[task.RunID], state.Projects[task.ProjectID]
		review := run.currentProjectReview()
		if review == nil || project == nil || settling[run.ID] || (project.Paused && (!review.canApply() || review.Report.Decision != "revise")) {
			continue
		}
		if !review.canApply() {
			if review.RunUpdated == run.Updated && (review.Status == projectReviewBlocked || review.Status == projectReviewWorker) {
				if !review.matches(state, task, run) || !currentTaskDefinition(state, task, run) {
					_ = e.updateProjectReview(ctx, run.ID, review.ID, projectReviewStale, "The task or its prerequisites changed during review.")
					continue
				}
				if review.Dedicated {
					if err := checkProjectReviewCommit(ctx, *project, run, review); err != nil {
						_ = e.updateProjectReview(ctx, run.ID, review.ID, projectReviewStale, err.Error())
						continue
					}
				}
			}
			e.recheckIntegratedHold(ctx, state, project, task, run, review)
			continue
		}
		if !review.Dedicated && pendingLegacyReview(state, project, task, run) {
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
			var reviewerHold projectReviewerHold
			switch {
			case errors.As(err, &changed):
				status = projectReviewStale
			case errors.As(err, &git):
				status = projectReviewGit
			case errors.As(err, &signOff) || errors.As(err, &reviewerHold):
				status = projectReviewManual
			}
			_ = e.updateProjectReview(ctx, run.ID, review.ID, status, bounded(err.Error(), 1000))
		}
	}
}

func (e *Engine) recheckIntegratedHold(ctx context.Context, state State, project *Project, task *Task, run *Run, review *projectReview) {
	// A review hold may describe a Git problem in prose. If the exact
	// result reaches the target, ask for a fresh review of the hold before accepting.
	if review.TargetCommit != "" || review.Status != projectReviewBlocked || review.Report == nil || review.Report.Decision != "hold" ||
		review.Reason != review.Report.Summary || review.Report.ApprovalReason != "" || review.OnTarget || review.Commit == "" ||
		(review.Report.Commit != "" && review.Report.Commit != review.Commit) ||
		!review.matches(state, task, run) || !review.belongsTo(project) ||
		requiresFinishedWorkReview(state, project) || (!review.Dedicated && pendingLegacyReview(state, project, task, run)) {
		return
	}
	if _, err := integratedCommit(ctx, *project, review.Commit); err != nil || checkProjectReviewCommit(ctx, *project, run, review) != nil {
		return
	}
	_ = e.store.Change(ctx, func(state *State) error {
		latest := state.Projects[project.ID]
		stored := state.Runs[run.ID]
		current := stored.currentProjectReview()
		if !review.belongsTo(latest) || latest.Paused ||
			latest.IntegrationBranch != project.IntegrationBranch || requiresFinishedWorkReview(*state, latest) ||
			current == nil || current.ID != review.ID || current.Status != review.Status || !current.matches(*state, state.Tasks[task.Key], stored) {
			return nil
		}
		current.Status = projectReviewRecheck
		return nil
	})
}

func (e *Engine) applyProjectReview(ctx context.Context, state State, task *Task, run *Run, project Project, review *projectReview) error {
	if project.Paused && review.Report.Decision != "revise" {
		return errProjectPaused
	}
	if !review.matches(state, task, run) || !currentTaskDefinition(state, task, run) || !review.belongsTo(&project) {
		return changedProjectResult("The worker run, task definition, or prerequisites changed during review")
	}
	if err := checkProjectReviewCommit(ctx, project, run, review); err != nil {
		return err
	}
	if err := e.checkProjectReviewWorker(ctx, state, run, review); err != nil {
		var changed changedProjectResult
		if errors.As(err, &changed) {
			return err
		}
		return errCompletionChanged
	}
	if intent := run.ReviewIntegration; intent.matches(review) && intent.UserApproved {
		return e.accept(ctx, task.Key, acceptance{Approve: true, RunID: run.ID, RunUpdated: &review.RunUpdated, Handoff: intent.Handoff})
	}
	if review.Status == projectReviewManual && (review.Report.ApprovalReason != "" || strings.HasPrefix(review.Reason, humanSignOffPrefix) ||
		(review.Reason == finishedWorkReviewHold && requiresFinishedWorkReview(state, &project)) ||
		(review.Reason == projectApprovalHold("user") && project.CodexApprovalReviewer == "user")) {
		return nil
	}
	if review.Status == projectReviewGit && requiresFinishedWorkReview(state, &project) {
		return nil
	}
	if err := e.checkProjectReviewPlanning(ctx, state, review); err != nil {
		return err
	}
	if review.Report.Decision == "revise" {
		evidence := slices.Clone(review.Report.Tests)
		for _, check := range review.Report.Checks {
			evidence = append(evidence, fmt.Sprintf("%s (%s) %s", check.Command, check.Status, check.Detail))
		}
		for i, criterion := range review.Report.Criteria {
			if criterion.Status != "passed" {
				evidence = append(evidence, fmt.Sprintf("Criterion %d (%s) %s", i+1, criterion.Status, criterion.Detail))
			}
		}
		failure := &approvalFailure{
			Operation: projectReviewOperation, Message: review.Report.Summary, Output: strings.Join(evidence, "\n"),
			SourceCommit: review.Commit, TargetBranch: review.TargetBranch, TargetCommit: review.TargetCommit,
			ProjectReviewID: review.ID, snapshot: review.SourceSnapshot,
		}
		if review.Dedicated {
			checks := review.failedChecks(run, e.reviewDirectory(review.ID))
			failure.CheckSignature = revisionOf([]byte(review.Definition + "\x00" + strings.Join(checks, "\x00")))
			failure.Output = fmt.Sprintf("Checked candidate %s\n%s", review.Report.Commit, failure.Output)
		}
		return e.queueApprovalRepair(ctx, project, task, run, nil, failure, true)
	}
	if reason := review.Report.ApprovalReason; reason != "" {
		return e.updateProjectReview(ctx, run.ID, review.ID, projectReviewManual, reason)
	}
	if requiresFinishedWorkReview(state, &project) {
		return e.updateProjectReview(ctx, run.ID, review.ID, projectReviewManual, finishedWorkReviewHold)
	}
	if err := e.checkProjectReviewer(ctx, &project); err != nil {
		return err
	}
	return e.accept(ctx, task.Key, acceptance{Approve: true, RunID: run.ID, RunUpdated: &review.RunUpdated,
		Handoff: firstNonempty(review.Report.Handoff, review.Report.Summary), projectReviewID: review.ID,
		projectReviewer: project.CodexApprovalReviewer})
}

func (e *Engine) approvalProjectReview(ctx context.Context, state State, task *Task, run *Run, project *Project, approval acceptance) (*projectReview, error) {
	if !managedFinishedReview(task, run) || project == nil {
		return nil, nil
	}
	review := run.currentProjectReview()
	if pendingLegacyReview(state, project, task, run) {
		planning := state.Sessions[sessionKey(CodexAgent, project.PlanningSession)]
		if planning != nil && planning.Input.pending() {
			return nil, errors.New(planning.Input.Question)
		}
		return nil, errors.New("wait for the pinned Planning Chat to finish its review and answer any pending requests")
	}
	if project.reviewForTask(task.Key) != nil {
		return nil, errors.New("wait for the reviewer to finish and answer any pending requests")
	}
	if !approval.Approve {
		return nil, nil
	}
	if approval.projectReviewID != "" {
		if !review.canApply() || review.ID != approval.projectReviewID {
			return nil, errors.New("the project-agent review is no longer current")
		}
		if requiresFinishedWorkReview(state, project) {
			return nil, errCompletionChanged
		}
		if project.CodexApprovalReviewer != approval.projectReviewer {
			return nil, changedProjectResult("The project's approval settings changed during review")
		}
	} else if !review.canApply() || (review.Status != projectReviewManual && review.Status != projectReviewGit) {
		if e.manualReviewWithoutReviewer(state, task, run, project) != "" {
			return nil, nil
		}
		return nil, errors.New("wait for a checked result from the reviewer before approving")
	}
	if !review.matches(state, task, run) || !currentTaskDefinition(state, task, run) || !review.belongsTo(project) {
		return nil, changedProjectResult("The worker run, task definition, or prerequisites changed during review")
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
		} else {
			return nil, errCompletionChanged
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

func finishedReviewStage(state State, task *Task, run *Run, project *Project, manual string) (stage, sessionID string) {
	if ticket := project.reviewForTask(task.Key); ticket != nil {
		sessionID = ticket.Turn.SessionID
		if session := state.Sessions[sessionKey(CodexAgent, sessionID)]; session != nil && session.taskStatus() == SessionWaiting {
			return "decision", sessionID
		}
		if ticket.Turn.Phase == finishedReviewQueued || ticket.Turn.Phase == coordinationReserved {
			return "queued", sessionID
		}
		if len(ticket.Result.Conflicts) != 0 {
			return "conflict", sessionID
		}
		return "checking", sessionID
	}
	if pendingLegacyReview(state, project, task, run) {
		if session := state.Sessions[sessionKey(CodexAgent, project.PlanningSession)]; session != nil && session.taskStatus() == SessionWaiting {
			return "decision", ""
		}
		return "checking", ""
	}
	if review := run.currentProjectReview(); review != nil && review.RunUpdated == run.Updated {
		if review.Dedicated {
			sessionID = review.SessionID
		}
		switch review.Status {
		case projectReviewPending:
			if review.Report != nil && review.Report.Decision == "revise" {
				return "changes", sessionID
			}
			return "integration", sessionID
		case projectReviewGit, projectReviewManual, projectReviewWorker, projectReviewBlocked:
			return "decision", sessionID
		}
	}
	if manual != "" {
		return "decision", ""
	}
	return "queued", ""
}

func projectReviewHold(state State, task *Task, run *Run, project *Project) (reason string, openPlanning bool) {
	if !managedFinishedReview(task, run) || project == nil {
		return "", false
	}
	var publishPauseReason string
	if project.Paused && project.HoldNewStarts {
		publishPauseReason = projectPausedReason + " after Publish Plan. Select Run to resume review."
	}
	if ticket := project.reviewForTask(task.Key); ticket != nil {
		reviewer := state.Sessions[sessionKey(CodexAgent, ticket.Turn.SessionID)]
		if reviewer != nil {
			if reviewer.Input.pending() {
				return reviewer.Input.Question, false
			}
			if reviewer.Status == SessionWaiting {
				return firstNonempty(reviewer.Reason, "The reviewer needs input"), false
			}
		}
		if ticket.Turn.Phase == finishedReviewQueued || ticket.Turn.Phase == coordinationReserved {
			if project.Paused {
				return firstNonempty(publishPauseReason, projectPausedReason+" · Waiting for the reviewer"), false
			}
			if ticket.Turn.Phase == finishedReviewQueued {
				return "", false // The board displays the current capacity or provider hold.
			}
			return "Preparing the candidate for the reviewer", false
		}
		if paths := ticket.Result.Conflicts; len(paths) != 0 {
			return "The reviewer is resolving a merge conflict in " + bounded(strings.Join(paths, ", "), 300), false
		}
		return "The reviewer is checking the worker result", false
	}
	review := run.currentProjectReview()
	if pendingLegacyReview(state, project, task, run) {
		planning := state.Sessions[sessionKey(CodexAgent, project.PlanningSession)]
		if planning != nil && planning.Input.pending() {
			return planning.Input.Question, true
		}
		if planning != nil && planning.Status == SessionWaiting {
			return firstNonempty(planning.Reason, "The pinned Planning Chat needs a decision about this result"), true
		}
		return "The pinned Planning Chat is finishing its review", true
	}
	if review != nil && (review.RunUpdated == run.Updated || review.Status == projectReviewStale) {
		if review.Status == projectReviewPending {
			if review.Report != nil && review.Report.Decision == "revise" {
				return review.Report.Summary, !review.Dedicated
			}
			reason := "Waiting for integration"
			if review.TargetBranch != "" {
				reason = "Waiting to integrate into " + review.TargetBranch
			}
			if project.Paused {
				reason += " · " + projectPausedReason
			}
			return reason, !review.Dedicated
		}
		if review.Status == projectReviewRecheck {
			return "The reviewed commit is on " + review.TargetBranch + ". Waiting for the reviewer to recheck the hold.", false
		}
		if !review.Dedicated && review.Report == nil {
			return "", false
		}
		return review.Reason, !review.Dedicated && review.Status != projectReviewWorker
	}
	return publishPauseReason, false
}
