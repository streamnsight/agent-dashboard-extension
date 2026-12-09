// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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
		ticket := project.ReviewTurn
		if ticket == nil || ticket.Turn.Phase != coordinationSubmitted {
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

func (e *Engine) confirmFinishedReview(ctx context.Context, codex *Codex, project *Project, ticket *finishedReviewTurn, run *Run, session *Session) error {
	client, err := codex.connected(ctx)
	if err != nil {
		return err
	}
	if session == nil {
		session = &Session{ID: ticket.Turn.SessionID, CWD: ticket.Turn.Directory, Agent: CodexAgent, Owned: true, Managed: true}
	}
	thread, err := codex.readCoordinationThread(ctx, client, *session)
	if err != nil && (!errors.Is(err, errManagedCodexThreadMissing) || session.Input.pending() || session.Status == SessionWaiting) {
		return err
	}
	observed := session
	if err == nil {
		observed = codex.planningObservation(thread, *session)
	} else {
		copy := *session
		copy.Status = SessionUnknown
		observed = &copy
	}
	var native codexTurn
	for _, turn := range thread.Turns {
		if turn.ID == ticket.Turn.NativeID || (ticket.Turn.NativeID == "" && turnHasPrompt(turn, ticket.marker())) {
			native = turn
			break
		}
	}
	var total int64
	last := codexTurn{}
	if len(thread.Turns) > 0 {
		last = thread.Turns[len(thread.Turns)-1]
	}
	if native.ID != "" {
		if turnNeedsInput(native) {
			native = last // The user can continue a reviewer that asked a question.
		}
		total, err = rolloutTokenTotal(thread, native.ID)
		if err != nil {
			return err
		}
	}
	result := ticket.Result
	result.SessionID, result.NativeTurn = session.ID, native.ID
	result.Status = projectReviewBlocked
	retry := native.Status == "interrupted" || quotaMessage(observed.Reason)
	switch {
	case observed.Status == SessionWaiting || observed.Input.pending() || native.Status == "inProgress":
		// Keep the ticket and checkout while its turn or a question is pending.
	case native.ID == "":
		if observed.Status != SessionActive && nowMillis()-ticket.Turn.Started >= 15000 {
			result.Reason, retry = "The reviewer turn could not be confirmed.", true
		}
	case native.Status != "completed" || native.ID != last.ID:
		result.Reason = firstNonempty(observed.Reason, "The reviewer did not finish checking this result.")
	default:
		if run != nil {
			result.Report, err = readFinishedReview(native, run, result.Commit)
			if err == nil && result.Report.Decision == "integrate" {
				head, headErr := gitText(ctx, ticket.Turn.Directory, "rev-parse", "HEAD")
				if headErr != nil || head != result.Report.Commit {
					err = errors.New("The review checkout no longer matches the tested commit.")
				} else if _, diffErr := gitText(ctx, ticket.Turn.Directory, "diff", "--quiet", "HEAD", "--"); diffErr != nil {
					err = errors.New("The review checkout contains tracked changes.")
				}
			}
		} else {
			err = errCompletionChanged
		}
		switch {
		case err != nil:
			result.Reason = err.Error()
		case result.Report.Decision == "hold":
			result.Reason = result.Report.Summary
		default:
			result.Status = projectReviewPending
		}
	}
	settled := false
	err = e.store.Change(ctx, func(state *State) error {
		registered := state.Projects[project.ID]
		turn := registered.reviewCodexTurn()
		if turn == nil || turn.ID != ticket.Turn.ID {
			return nil
		}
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
		if result.Status == projectReviewBlocked && result.Reason == "" {
			return nil
		}
		task, run := state.Tasks[ticket.TaskKey], state.Runs[result.RunID]
		if run != nil {
			if !result.matches(*state, task, run) || !currentTaskDefinition(*state, task, run) {
				result.Status, result.Reason = projectReviewStale, "The task or worker result changed during review."
			} else if retry {
				result.Status, task.RetryAt = projectReviewStale, nowMillis()+4500
			}
			run.ProjectReviews = append(run.ProjectReviews, result)
		}
		registered.ReviewTurn, settled = nil, true
		return nil
	})
	if err == nil && settled {
		removeReviewCheckout(project.Path, ticket.Turn.Directory)
	}
	return err
}

func readFinishedReview(turn codexTurn, run *Run, commit string) (*projectReviewReport, error) {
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
	if report.Commit != firstNonempty(commit, run.Base) || report.Summary == "" {
		return report, errors.New("The reviewer must identify the exact tested commit and summarize the result.")
	}
	switch report.Decision {
	case "hold", "revise":
		return report, nil
	case "integrate":
		evidence := completionEvidence{RunID: run.ID, Definition: taskDefinition(run.Spec), Commit: report.Commit,
			Tests: report.Checks, Criteria: report.Criteria, NoTests: report.NoTests, Deliverable: report.Deliverable}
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
