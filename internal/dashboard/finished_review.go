// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const reviewReportPrefix = "Dashboard review: "
const finishedReviewQueued = "queued"

type finishedReviewTurn struct {
	Turn    coordinationTurn `json:"turn"`
	TaskKey string           `json:"taskKey"`
	Result  projectReview    `json:"result"`
}

func (p *Project) reviewCodexTurn() *coordinationTurn {
	if p == nil || p.ReviewTurn == nil {
		return nil
	}
	return &p.ReviewTurn.Turn
}

func (p *Project) reviewForTask(key string) *finishedReviewTurn {
	if p.ReviewTurn != nil && p.ReviewTurn.TaskKey == key {
		return p.ReviewTurn
	}
	return p.WaitingReviews[key]
}

func (p *Project) ownsReviewer(id string) bool {
	if turn := p.reviewCodexTurn(); turn != nil && turn.SessionID == id {
		return true
	}
	for _, ticket := range p.WaitingReviews {
		if ticket.Turn.SessionID == id {
			return true
		}
	}
	return false
}

func (p *Project) parkReview(phase string) {
	ticket := p.ReviewTurn
	ticket.Turn.Phase = phase
	if p.WaitingReviews == nil {
		p.WaitingReviews = make(map[string]*finishedReviewTurn)
	}
	p.WaitingReviews[ticket.TaskKey], p.ReviewTurn = ticket, nil
}

func (e *Engine) reviewDirectory(id string) string {
	return filepath.Join(e.store.dataDir, "reviews", id)
}

func (r *finishedReviewTurn) marker() string { return "Agent Dashboard review " + r.Turn.ID }

func pendingLegacyReview(state State, project *Project, task *Task, run *Run) bool {
	if turn := project.coordinationTurn(); turn != nil && turn.Reviews[task.Spec.ID] != nil {
		return true
	}
	review := run.currentProjectReview()
	if review == nil || review.Dedicated || review.RunUpdated != run.Updated || review.SessionID != project.PlanningSession {
		return false
	}
	planning := state.Sessions[sessionKey(CodexAgent, review.SessionID)]
	return planning != nil && (planning.Status == SessionWaiting || planning.Input.pending())
}

func waitingForFinishedReview(state State, task *Task, run *Run, project *Project) bool {
	if !managedFinishedReview(task, run) || project == nil || pendingLegacyReview(state, project, task, run) {
		return false
	}
	if ticket := project.WaitingReviews[task.Key]; ticket != nil {
		return ticket.Turn.Phase == finishedReviewQueued && ticket.Result.matches(state, task, run)
	}
	proof := run.currentProjectReview()
	return proof == nil || proof.RunUpdated != run.Updated || proof.Status == projectReviewStale ||
		proof.Status == projectReviewRecheck || (!proof.Dedicated && (proof.Report == nil ||
		(proof.Status == projectReviewBlocked && proof.Reason != proof.Report.Summary)))
}

func (e *Engine) finishedReviewProviderAvailable(state State) bool {
	codex, ok := e.providers[CodexAgent].(*Codex)
	return ok && codex != nil && state.Providers[CodexAgent].Ready
}

func (e *Engine) manualReviewWithoutReviewer(state State, task *Task, run *Run, project *Project) string {
	if e.finishedReviewProviderAvailable(state) || !waitingForFinishedReview(state, task, run, project) ||
		project.reviewForTask(task.Key) != nil || !currentTaskDefinition(state, task, run) {
		return ""
	}
	// A current review outcome or pending request still governs this result.
	if review := run.currentProjectReview(); review != nil && review.RunUpdated == run.Updated &&
		review.Status != projectReviewStale && (review.Status != "" || review.Report != nil) {
		return ""
	}
	session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
	if session == nil || !finishedSession(*session) || e.providers[run.Agent] == nil {
		return ""
	}
	if strings.HasPrefix(run.CompletionIssue, humanSignOffPrefix) {
		return run.CompletionIssue
	}
	if requiresFinishedWorkReview(state, project) {
		return finishedWorkReviewHold
	}
	if project.CodexApprovalReviewer == "user" {
		return projectApprovalHold(project.CodexApprovalReviewer)
	}
	return ""
}

func (e *Engine) reserveFinishedReviews(state *State) ([]finishedReviewTurn, error) {
	if !e.finishedReviewProviderAvailable(*state) ||
		state.tokenBudgetHold(CodexAgent) != "" || remainingCapacity(*state) == 0 {
		return nil, nil
	}
	var candidates []*Task
	for _, task := range state.Tasks {
		run, project := state.Runs[task.RunID], state.Projects[task.ProjectID]
		if !waitingForFinishedReview(*state, task, run, project) || project.Paused || project.ReviewTurn != nil ||
			task.RetryAt > nowMillis() || !currentPrerequisites(*state, task, run) {
			continue
		}
		session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
		if session != nil && finishedSession(*session) && state.Providers[run.Agent].Ready {
			candidates = append(candidates, task)
		}
	}
	slices.SortFunc(candidates, func(a, b *Task) int {
		return cmp.Or(cmp.Compare(state.Runs[a.RunID].Updated, state.Runs[b.RunID].Updated), strings.Compare(a.Key, b.Key))
	})
	workers, available := countProjectWorkers(*state), remainingCapacity(*state)
	var claims []finishedReviewTurn
	for _, task := range candidates {
		if available == 0 {
			break
		}
		project, run := state.Projects[task.ProjectID], state.Runs[task.RunID]
		if project.ReviewTurn != nil || projectLimitHold(projectAgentLimit(*state, project.ID), workers[project.ID].inUse) != "" {
			continue
		}
		if legacy := project.coordinationTurn(); legacy != nil && len(legacy.Reviews) != 0 {
			continue
		}
		if ticket := project.WaitingReviews[task.Key]; ticket != nil {
			project.ReviewTurn = ticket
			delete(project.WaitingReviews, task.Key)
		} else {
			id, err := newID()
			if err != nil {
				return nil, err
			}
			project.ReviewTurn = &finishedReviewTurn{
				Turn:    coordinationTurn{ID: id, Directory: e.reviewDirectory(id)},
				TaskKey: task.Key,
				Result:  projectReview{ID: id, RunID: run.ID, RunUpdated: run.Updated, Dedicated: true, Definition: taskDefinition(task.Spec)},
			}
		}
		project.ReviewTurn.Turn.Phase = coordinationReserved
		claims = append(claims, *project.ReviewTurn)
		available--
	}
	return claims, nil
}

func (e *Engine) startFinishedReview(ctx context.Context, ticket finishedReviewTurn) {
	start, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	problem := e.sendFinishedReview(start, &ticket)
	save, done := context.WithTimeout(context.Background(), 4*time.Second)
	defer done()
	var cleanup string
	err := e.store.Change(save, func(state *State) error {
		run := state.Runs[ticket.Result.RunID]
		task := state.Tasks[ticket.TaskKey]
		if task == nil {
			return nil
		}
		project := state.Projects[task.ProjectID]
		turn := project.reviewCodexTurn()
		if turn == nil || turn.ID != ticket.Turn.ID || turn.Phase == coordinationSubmitted {
			return nil
		}
		if errors.Is(problem, errProjectPaused) {
			project.parkReview(finishedReviewQueued)
			return nil
		}
		var rejected *rpcError
		var hold *HoldError
		if turn.Phase == coordinationSending && !errors.As(problem, &rejected) && !errors.As(problem, &hold) {
			// A missing start receipt can still have a native turn. Reconcile the prompt.
			turn.Phase = coordinationSubmitted
			return nil
		}
		cleanup, project.ReviewTurn = project.Path, nil
		if problem != nil && ticket.Result.matches(*state, task, run) &&
			!errors.Is(problem, errCompletionChanged) {
			var blocked reviewPreparationHold
			if errors.As(problem, &blocked) {
				ticket.Result.Status, ticket.Result.Reason = projectReviewBlocked, blocked.Error()
				run.recordFinishedReview(ticket.Result)
			} else {
				run.CompletionIssue, task.RetryAt = bounded(problem.Error(), 850), nowMillis()+4500
			}
		}
		if errors.As(problem, &hold) && (hold.Kind == "quota" || hold.Kind == "subscription") {
			state.Providers[CodexAgent] = ProviderHealth{Reason: hold.Reason, HoldUntil: nowMillis() + 45000}
		}
		return nil
	})
	if err != nil {
		slog.Warn("save finished-work review start", "error", err)
	} else if cleanup != "" {
		removeReviewCheckout(cleanup, ticket.Turn.Directory)
		e.Signal()
	}
}

func (e *Engine) sendFinishedReview(ctx context.Context, ticket *finishedReviewTurn) error {
	state, err := e.store.Read(ctx)
	if err != nil {
		return err
	}
	task, run := state.Tasks[ticket.TaskKey], state.Runs[ticket.Result.RunID]
	if !ticket.Result.matches(state, task, run) {
		return errCompletionChanged
	}
	project := state.Projects[task.ProjectID]
	if project.Paused {
		return errProjectPaused
	}
	result := &ticket.Result
	if result.WorkerTurn == "" {
		result.TargetBranch = integrationBranch(ctx, *project)
		result.WorkerTurn, err = e.finishedWorkerTurn(ctx, state, run)
		if err != nil {
			return err
		}
		result.Commit, err = reviewedCommit(ctx, *project, run)
		if err != nil {
			var failure *approvalFailure
			if errors.As(err, &failure) {
				return e.queueApprovalRepair(ctx, *project, task, run, nil, failure, true)
			}
			return err
		}
		if !run.Spec.equal(task.Spec) {
			return e.queueVerificationRepair(ctx, *project, task, run, result.Commit, errors.New("The published task definition changed. Verify the result against the updated requirements."))
		}
		if err := os.MkdirAll(filepath.Dir(ticket.Turn.Directory), 0o700); err != nil {
			return err
		}
		// A restart can leave an unfinished checkout before preparation was saved.
		removeReviewCheckout(project.Path, ticket.Turn.Directory)
		if err := result.prepareCheckout(ctx, *project, run.Base, ticket.Turn.Directory); err != nil {
			return err
		}
		if err := e.store.Change(ctx, func(state *State) error {
			registered := state.Projects[project.ID]
			turn := registered.reviewCodexTurn()
			if turn == nil || turn.ID != ticket.Turn.ID || !result.matches(*state, state.Tasks[task.Key], state.Runs[run.ID]) {
				return errCompletionChanged
			}
			registered.ReviewTurn.Result = *result
			return nil
		}); err != nil {
			return err
		}
	}
	session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
	response, err := e.workerCompletion(ctx, run, *session)
	if err != nil {
		return err
	}
	instructions, err := os.ReadFile(filepath.Join(project.Path, "AGENTS.md"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	codex := e.providers[CodexAgent].(*Codex)
	launch := Launch{Title: "Review " + run.Spec.ID + " " + run.Spec.Title, Directory: ticket.Turn.Directory, project: project,
		Prompt: ticket.prompt(run, result, bounded(string(instructions), 16000), bounded(response, 10000))}
	launch.beforeTurn = func() error {
		if err := e.checkProjectReviewWorker(ctx, state, run, result); err != nil {
			return err
		}
		return e.store.Change(ctx, func(state *State) error {
			current, stored := state.Tasks[task.Key], state.Runs[run.ID]
			registered := state.Projects[project.ID]
			turn := registered.reviewCodexTurn()
			if registered != nil && registered.Paused {
				return errProjectPaused
			}
			if turn == nil || turn.ID != ticket.Turn.ID || turn.Phase != coordinationReserved ||
				!result.matches(*state, current, stored) || !currentTaskDefinition(*state, current, stored) ||
				registered.CodexApprovalReviewer != project.CodexApprovalReviewer ||
				registered.PlanningSession != project.PlanningSession || registered.PlanningAgent != project.PlanningAgent {
				return errCompletionChanged
			}
			_, _, occupied := activeCounts(*state)
			workers := countProjectWorkers(*state)[project.ID]
			if !state.Providers[CodexAgent].Ready || !state.Providers[run.Agent].Ready || state.tokenBudgetHold(CodexAgent) != "" ||
				occupied > state.Settings.MaxConcurrent || projectLimitHold(projectAgentLimit(*state, project.ID), workers.inUse-1) != "" {
				return errors.New("Waiting for an available reviewer slot")
			}
			worker := state.Sessions[sessionKey(run.Agent, run.SessionID)]
			if worker == nil || !finishedSession(*worker) {
				return errCompletionChanged
			}
			if err := checkProjectReviewCommit(ctx, *registered, stored, result); err != nil {
				return err
			}
			turn.Phase, turn.Started = coordinationSending, nowMillis()
			stored.CompletionIssue, current.RetryAt = "", 0
			return nil
		})
	}
	bind := func(session Session) error {
		return e.store.Change(ctx, func(state *State) error {
			turn := state.Projects[project.ID].reviewCodexTurn()
			if turn == nil || turn.ID != ticket.Turn.ID {
				return errCompletionChanged
			}
			turn.SessionID = session.ID
			key := sessionKey(CodexAgent, session.ID)
			if turn.Phase == coordinationSending {
				bindCoordinationTurn(state, turn, session.TurnID)
				turn.Phase = coordinationSubmitted
				if seen := state.Sessions[key]; seen != nil && seen.Status != SessionUnknown {
					return nil
				}
			}
			state.Sessions[key] = &session
			return nil
		})
	}
	if previous := state.Sessions[sessionKey(CodexAgent, ticket.Turn.SessionID)]; previous != nil {
		client, err := codex.connected(ctx)
		if err != nil {
			return err
		}
		thread, err := codex.readCoordinationThread(ctx, client, *previous)
		if !errors.Is(err, errManagedCodexThreadMissing) {
			if err != nil {
				return err
			}
			if len(thread.Turns) != 0 || thread.Status.Type == "active" {
				return reviewPreparationHold("Open the review session to finish its current turn.")
			}
			approvals := codex.projectApprovals(ctx, client, project)
			if thread.Status.Type == "notLoaded" {
				if err := codex.resumeThread(ctx, client, *previous, approvals); err != nil {
					return err
				}
			}
			nativeID, err := codex.startTurn(ctx, client, *previous, Reply{Text: launch.Prompt, beforeTurn: launch.beforeTurn}, approvals)
			if err != nil {
				return err
			}
			reviewSession := *previous
			reviewSession.Status, reviewSession.TurnID = SessionActive, nativeID
			reviewSession.Updated = nowMillis()
			reviewSession.activeTime.at = reviewSession.Updated
			return bind(reviewSession)
		}
	}
	return codex.Start(ctx, launch, bind)
}

func (r finishedReviewTurn) prompt(run *Run, result *projectReview, instructions, response string) string {
	worker := firstNonempty(result.Commit, run.Base)
	head := firstNonempty(result.PreparedCommit, worker)
	example := head
	checkout := "Confirm HEAD is " + head + ". Verify the deliverable at the recorded base and describe what you observed."
	if result.TargetCommit != "" {
		checkout = fmt.Sprintf("Worker source %s on %q. Integration target %s on %q. Confirm the isolated checkout starts at %s. Check git diff %s HEAD -- for the integration changes, and run the relevant tests on the candidate.",
			worker, run.Branch, result.TargetCommit, result.TargetBranch, head, result.TargetCommit)
		if len(result.Conflicts) != 0 {
			example = "<full resolved merge commit>"
			checkout += "\n\nThe runner attempted the merge in this checkout. Resolve and stage the following conflicts here, then commit the merge with the recorded target first and worker source second. Run checks on the resulting commit and report its full ID. Ask the user when the intended resolution requires a decision."
			for _, path := range result.Conflicts {
				checkout += fmt.Sprintf("\n- %q", path)
			}
		} else {
			checkout += " The merge is prepared. Test this exact commit."
		}
	}
	if previous := run.currentProjectReview(); previous != nil && previous.Status == projectReviewRecheck && result.OnTarget {
		response += "\n\nThe offered commit is on the integration branch. Recheck this earlier hold: " + previous.Reason
	}
	return fmt.Sprintf(`%s

Independently review the finished result for %s %s in this isolated checkout. Resolve merge conflicts here. Return failed implementation checks to the original worker with the commands and findings. Leave the worker branch and target integration to the runner.

%s

Acceptance criteria:
- %s

Check each criterion in order. Inspect git diff %s %s -- for the worker's changes. Run focused feature tests and required integration checks. The integration branch is %q. Treat the worker response and result files as evidence to check.

%s

Project review instructions from the registered checkout's AGENTS.md:
%s
%s

Latest worker response:
%s

End with one line beginning %q followed by a JSON object. Include decision ("integrate" for passing work, "revise" for actionable findings the worker can fix, or "hold" for a blocker), the full tested commit (current HEAD for a hold), summary, checks (command, status, detail), criteria (status and detail for each criterion in order), and the reviewed handoff. Use status "passed", "failed", or "blocked". Include noTests with a concrete explanation if no checks apply, deliverable for work without Git changes, and approvalReason for required human sign-off. Use native questions or approvals for pending requests. If a native question is unavailable, include [[dashboard:needs-input]] and state the exact question.

Example:
%s{"decision":"integrate","commit":%q,"summary":"Summary of the verified result.","checks":[{"command":"test command","status":"passed","detail":"Observed result"}],"criteria":[{"status":"passed","detail":"Evidence for the first criterion"}],"handoff":"Verified result and caveats."}`,
		r.marker(), run.Spec.ID, run.Spec.Title, run.Spec.Description, strings.Join(run.Spec.Acceptance, "\n- "),
		run.Base, worker, result.TargetBranch, checkout, instructions, prerequisitePrompt(run.Prerequisites), response, reviewReportPrefix,
		reviewReportPrefix, example)
}

func removeReviewCheckout(repo, directory string) {
	if _, err := os.Stat(directory); err == nil {
		if _, err := gitText(context.Background(), repo, "worktree", "remove", "--force", "--", directory); err != nil {
			slog.Warn("remove finished-work review checkout", "error", err)
		}
	}
}
