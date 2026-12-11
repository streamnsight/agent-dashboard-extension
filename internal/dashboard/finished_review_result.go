// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
)

func (e *Engine) confirmFinishedReviews(ctx context.Context) {
	codex, ok := e.providers[CodexAgent].(*Codex)
	if !ok {
		return
	}
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	for _, project := range state.Projects {
		tickets := []*finishedReviewTurn{project.ReviewTurn}
		for _, ticket := range project.WaitingReviews {
			tickets = append(tickets, ticket)
		}
		for _, ticket := range tickets {
			if ticket == nil {
				continue
			}
			if ticket.Turn.Phase == finishedReviewQueued && !ticket.Result.matches(state, state.Tasks[ticket.TaskKey], state.Runs[ticket.Result.RunID]) {
				e.discardQueuedReview(ctx, project, ticket)
			}
			if ticket.Turn.Phase != coordinationSubmitted {
				continue
			}
			probe, cancel := context.WithTimeout(ctx, 4*time.Second)
			err := e.confirmFinishedReview(probe, codex, project, ticket, state.Runs[ticket.Result.RunID],
				state.Sessions[sessionKey(CodexAgent, ticket.Turn.SessionID)])
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Debug("check finished-work review", "task", ticket.TaskKey, "error", err)
			}
		}
	}
}

func (e *Engine) discardQueuedReview(ctx context.Context, project *Project, ticket *finishedReviewTurn) {
	removed := false
	if err := e.store.Change(ctx, func(state *State) error {
		if current := state.Projects[project.ID]; current != nil {
			waiting := current.WaitingReviews[ticket.TaskKey]
			if waiting != nil && waiting.Turn.ID == ticket.Turn.ID && waiting.Turn.Phase == finishedReviewQueued &&
				!waiting.Result.matches(*state, state.Tasks[ticket.TaskKey], state.Runs[ticket.Result.RunID]) {
				delete(current.WaitingReviews, ticket.TaskKey)
				removed = true
			}
		}
		return nil
	}); err == nil && removed {
		removeReviewCheckout(project.Path, ticket.Turn.Directory)
	}
}

func (e *Engine) confirmFinishedReview(ctx context.Context, codex *Codex, project *Project, ticket *finishedReviewTurn, run *Run, session *Session) error {
	client, err := codex.connected(ctx)
	if err != nil {
		return err
	}
	if session == nil {
		session = &Session{ID: ticket.Turn.SessionID, CWD: ticket.Turn.Directory, Agent: CodexAgent, Owned: true, Managed: true}
	}
	thread, err := codex.readCoordinationThread(ctx, client, *session)
	if err != nil && !errors.Is(err, errManagedCodexThreadMissing) {
		return err
	}
	observed := session
	if err == nil {
		observed = codex.planningObservation(thread, *session)
	} else if !session.Input.pending() && session.Status != SessionWaiting {
		copy := *session
		copy.Status = SessionUnknown
		observed = &copy
	}
	threadFound := err == nil
	nativeIndex := slices.IndexFunc(thread.Turns, func(turn codexTurn) bool {
		if ticket.Turn.NativeID != "" {
			return turn.ID == ticket.Turn.NativeID
		}
		return turnHasPrompt(turn, ticket.marker())
	})
	var native codexTurn
	var reviewTurns []codexTurn
	var total int64
	last := codexTurn{}
	if len(thread.Turns) > 0 {
		last = thread.Turns[len(thread.Turns)-1]
	}
	if nativeIndex >= 0 && thread.Turns[nativeIndex].ID != "" {
		native = thread.Turns[nativeIndex]
		first := nativeIndex
		// The persisted native ID can already point to an answer turn.
		if start := slices.IndexFunc(thread.Turns[:nativeIndex], func(turn codexTurn) bool {
			return turnHasPrompt(turn, ticket.marker())
		}); start >= 0 {
			first = start
		}
		if turnNeedsInput(native) || project.WaitingReviews[ticket.TaskKey] != nil {
			native = last // The user can continue a reviewer that asked a question.
			nativeIndex = len(thread.Turns) - 1
		}
		reviewTurns = thread.Turns[first : nativeIndex+1]
		total, err = rolloutTokenTotal(thread, native.ID)
		if err != nil {
			return err
		}
	}
	result := ticket.Result
	result.SessionID, result.NativeTurn = session.ID, native.ID
	result.Status = projectReviewBlocked
	retry := native.Status == "interrupted" || quotaMessage(observed.Reason)
	requeue := false
	switch {
	case observed.Status == SessionWaiting || observed.Input.pending() || native.Status == "inProgress":
		// Keep the ticket and checkout while its turn or a question is pending.
	case native.ID == "":
		if observed.Status != SessionActive && nowMillis()-ticket.Turn.Started >= 15000 {
			if threadFound && ticket.Turn.NativeID == "" && len(thread.Turns) == 0 &&
				(thread.Status.Type == "idle" || thread.Status.Type == "notLoaded") {
				// A saved empty thread can be resumed before submitting the review.
				requeue = true
			} else {
				result.Reason, retry = "The reviewer turn could not be confirmed.", true
			}
		}
	case native.Status != "completed" || native.ID != last.ID:
		result.Reason = firstNonempty(observed.Reason, "The reviewer did not finish checking this result.")
	default:
		result.Report, err = checkFinishedReview(ctx, ticket.Turn.Directory, native, run, &result)
		switch {
		case err != nil:
			result.Reason = err.Error()
		case result.Report.Decision == "hold":
			result.Reason = result.Report.Summary
		default:
			result.Status = projectReviewPending
		}
	}
	cleanup := false
	err = e.store.Change(ctx, func(state *State) error {
		registered := state.Projects[project.ID]
		if registered == nil {
			return nil
		}
		current := registered.reviewForTask(ticket.TaskKey)
		if current == nil || current.Turn.ID != ticket.Turn.ID {
			return nil
		}
		turn := &current.Turn
		if native.ID != "" && turn.NativeID != native.ID {
			turn.NativeID = ""
			bindCoordinationTurn(state, turn, native.ID)
		}
		addCoordinationUsage(state, turn, total)
		key := sessionKey(CodexAgent, turn.SessionID)
		if current := state.Sessions[key]; current != nil && current.Updated > observed.Updated {
			return nil
		}
		state.Sessions[key] = observed
		state.recordCompletedReviewerTime(registered, current, observed, reviewTurns)
		task, run := state.Tasks[ticket.TaskKey], state.Runs[result.RunID]
		var staleReason string
		if !result.matches(*state, task, run) || !currentTaskDefinition(*state, task, run) {
			staleReason = "The task or worker result changed during review."
		}
		if requeue && staleReason == "" && registered.ReviewTurn == current {
			registered.parkReview(finishedReviewQueued)
			return nil
		}
		if result.Status == projectReviewBlocked && result.Reason == "" {
			if observed.taskStatus() != SessionWaiting && !requeue {
				return nil
			}
			if staleReason == "" {
				if err := checkProjectReviewCommit(ctx, *registered, run, &result); err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					staleReason = err.Error()
				}
			}
			if staleReason == "" {
				if registered.ReviewTurn == current {
					// A current request keeps the original session and checkout available.
					registered.parkReview(coordinationSubmitted)
				}
				return nil
			}
			if native.ID == last.ID && native.Status == "completed" && observed.Status == SessionDone {
				observed.Input = observed.Input.resolve()
			}
		}
		if run != nil {
			if staleReason != "" {
				result.Status, result.Reason = projectReviewStale, staleReason
			} else if retry {
				result.Status, task.RetryAt = projectReviewStale, nowMillis()+4500
			}
			run.recordFinishedReview(result)
		}
		if registered.ReviewTurn == current {
			registered.ReviewTurn = nil
		} else {
			delete(registered.WaitingReviews, ticket.TaskKey)
		}
		// Keep checkouts for live native requests and merges awaiting integration.
		cleanup = observed.taskStatus() != SessionWaiting &&
			(run == nil || result.Status != projectReviewPending || result.Report.Decision != "integrate")
		return nil
	})
	if err == nil && cleanup {
		removeReviewCheckout(project.Path, ticket.Turn.Directory)
	}
	return err
}

func checkFinishedReview(ctx context.Context, directory string, turn codexTurn, run *Run, review *projectReview) (*projectReviewReport, error) {
	if run == nil {
		return nil, errCompletionChanged
	}
	head, err := gitText(ctx, directory, "rev-parse", "HEAD")
	if err != nil {
		return nil, errors.New("The review checkout is unavailable.")
	}
	if review.TargetCommit == "" && head != firstNonempty(review.Commit, run.Base) {
		return nil, errors.New("The review checkout no longer matches the offered commit.")
	}
	report, err := readFinishedReview(turn, run, head, review.Commit == "")
	if err != nil || report.Decision == "hold" {
		return report, err
	}
	if review.TargetCommit != "" {
		if err := review.checkCandidate(ctx, directory, head); err != nil {
			return report, err
		}
	}
	if status, err := gitOutput(ctx, directory, "status", "--porcelain", "-z", "--untracked-files=no"); err != nil || len(status) != 0 {
		return report, errors.New("The review checkout contains tracked changes. Test the clean candidate before reporting checks.")
	}
	return report, nil
}

func readFinishedReview(turn codexTurn, run *Run, head string, verificationOnly bool) (*projectReviewReport, error) {
	var report *projectReviewReport
	for _, line := range strings.Split(codexTurnResponse(turn), "\n") {
		if raw, ok := strings.CutPrefix(strings.TrimSpace(line), reviewReportPrefix); ok {
			if report != nil || json.Unmarshal([]byte(raw), &report) != nil || report == nil {
				return nil, errors.New("The reviewer must submit one valid Dashboard review line.")
			}
		}
	}
	if report == nil {
		return nil, errors.New("The reviewer finished without submitting evidence.")
	}
	report.Summary = bounded(strings.TrimSpace(report.Summary), 4000)
	report.Handoff = bounded(strings.TrimSpace(report.Handoff), 4000)
	report.ApprovalReason = bounded(strings.TrimSpace(report.ApprovalReason), 1000)
	if report.Commit != head || report.Summary == "" {
		return report, errors.New("The reviewer must identify the exact tested commit and summarize the result.")
	}
	switch report.Decision {
	case "hold", "revise":
		return report, nil
	case "integrate":
		evidence := completionEvidence{RunID: run.ID, Definition: taskDefinition(run.Spec), Commit: report.Commit,
			Tests: report.Checks, Criteria: report.Criteria, NoTests: report.NoTests, Deliverable: report.Deliverable}
		commit := head
		if verificationOnly {
			commit = ""
		}
		if err := evidence.validate(run, commit); err != nil {
			return report, err
		}
		if report.Handoff == "" {
			return report, errors.New("The reviewer must provide the reviewed handoff.")
		}
		return report, nil
	default:
		return report, errors.New("The reviewer must return integrate, revise, or hold.")
	}
}
