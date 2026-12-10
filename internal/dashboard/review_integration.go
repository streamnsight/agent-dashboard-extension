// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
)

type reviewIntegration struct {
	ReviewID     string `json:"reviewId"`
	Branch       string `json:"branch"`
	Commit       string `json:"commit"`
	Handoff      string `json:"handoff"`
	UserApproved bool   `json:"userApproved,omitempty"`
	Target       string `json:"target,omitempty"`
	Checkout     string `json:"checkout,omitempty"`
}

func (intent *reviewIntegration) matches(review *projectReview) bool {
	return intent != nil && review != nil && review.Report != nil && review.Report.Decision == "integrate" &&
		intent.ReviewID == review.ID && intent.Branch == review.TargetBranch && intent.Commit == review.Report.Commit
}

func (intent *reviewIntegration) applied(ctx context.Context, project Project) bool {
	project.IntegrationBranch = intent.Branch
	_, err := integratedCommit(ctx, project, intent.Commit)
	return err == nil
}

func recordAcceptedResult(task *Task, run *Run, review *projectReview, commit, deliverable, handoff string) {
	if review != nil {
		review.Status, review.Reason = projectReviewAccepted, ""
	}
	if run != nil {
		run.Phase = phaseDone
		run.AcceptedAt, run.Integration, run.Deliverable = nowMillis(), commit, deliverable
		run.Handoff, run.CompletionIssue, run.ReviewIntegration = handoff, "", nil
	}
	if task == nil || (run != nil && task.RunID != run.ID) {
		return
	}
	if run != nil && task.Published && task.Source == "plan" && !task.Spec.equal(run.Spec) {
		resetTask(task)
		task.Reason = "A newer task definition is queued"
		return
	}
	task.Status, task.ReviewKind, task.Reason = Done, "", ""
	task.Integration, task.Deliverable = commit, deliverable
}

func (e *Engine) reconcileReviewIntegration(ctx context.Context, project Project, intent *reviewIntegration, target string) (bool, error) {
	applied := intent.applied(ctx, project)
	journal := e.integrationJournal(intent)
	found, err := journal.load()
	if err == nil && found {
		err = journal.recover(ctx, project.Path, applied)
	}
	if err != nil {
		return applied, fmt.Errorf("Finish recovering the Git integration for %s: %w", intent.Branch, err)
	}
	if !applied || (found && journal.Phase == integrationPublished) {
		return applied, nil
	}
	return true, confirmAppliedIntegration(ctx, project, intent.Branch, intent.Checkout, target, intent.Commit)
}

func (e *Engine) recoverReviewIntegrations(ctx context.Context) map[string]bool {
	e.approvalMu.Lock()
	defer e.approvalMu.Unlock()
	state, err := e.store.Read(ctx)
	if err != nil {
		return nil
	}
	applied := make(map[string]bool)
	for _, run := range state.Runs {
		intent, task := run.ReviewIntegration, state.Tasks[run.TaskKey]
		if intent == nil || run.AcceptedAt != 0 || task == nil {
			continue
		}
		project := state.Projects[task.ProjectID]
		if project == nil {
			continue
		}
		index := slices.IndexFunc(run.ProjectReviews, func(review projectReview) bool { return intent.matches(&review) })
		if index == -1 {
			continue
		}
		target := firstNonempty(intent.Target, run.ProjectReviews[index].TargetCommit, run.Base)
		confirmed, problem := e.reconcileReviewIntegration(ctx, *project, intent, target)
		if !confirmed && problem == nil {
			continue
		}
		applied[run.ID] = true
		settled := false
		err := e.store.Change(ctx, func(state *State) error {
			stored, registered := state.Runs[run.ID], state.Projects[project.ID]
			if stored == nil || stored.AcceptedAt != 0 || registered == nil || stored.ReviewIntegration == nil ||
				*stored.ReviewIntegration != *intent {
				return nil
			}
			index := slices.IndexFunc(stored.ProjectReviews, func(review projectReview) bool { return intent.matches(&review) })
			if index == -1 {
				return nil
			}
			review := &stored.ProjectReviews[index]
			if problem != nil {
				review.Status, review.Reason = projectReviewGit, bounded(problem.Error(), 1000)
				return nil
			}
			if !intent.applied(ctx, *registered) {
				return nil
			}
			recordAcceptedResult(state.Tasks[task.Key], stored, review, intent.Commit, "", intent.Handoff)
			settled = true
			return nil
		})
		if err != nil {
			slog.Warn("recover reviewed integration", "task", task.Key, "error", err)
		} else if settled {
			if err := e.integrationJournal(intent).discard(); err != nil {
				slog.Warn("remove completed Git integration journal", "task", task.Key, "error", err)
			}
			removeReviewCheckout(project.Path, e.reviewDirectory(intent.ReviewID))
		}
	}
	return applied
}
