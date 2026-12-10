// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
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

func (e *Engine) clearUnappliedReviewIntegration(ctx context.Context, run *Run, project *Project, review *projectReview) {
	if err := e.store.Change(ctx, func(state *State) error {
		if stored := state.Runs[run.ID]; stored != nil {
			if intent := stored.ReviewIntegration; intent.matches(review) && !intent.applied(ctx, *project) && ctx.Err() == nil {
				stored.ReviewIntegration = nil
			}
		}
		return nil
	}); err != nil && ctx.Err() == nil {
		slog.Warn("clear unapplied review integration", "task", run.TaskKey, "error", err)
	}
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
		if project == nil || !intent.applied(ctx, *project) {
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
			if index == -1 || !intent.applied(ctx, *registered) {
				return nil
			}
			review := &stored.ProjectReviews[index]
			target := firstNonempty(intent.Target, review.TargetCommit, stored.Base)
			if err := confirmAppliedIntegration(ctx, *registered, intent.Branch, intent.Checkout, target, intent.Commit); err != nil {
				review.Status, review.Reason = projectReviewGit, bounded(err.Error(), 1000)
				return nil
			}
			recordAcceptedResult(state.Tasks[task.Key], stored, review, intent.Commit, "", intent.Handoff)
			settled = true
			return nil
		})
		if err != nil {
			slog.Warn("recover reviewed integration", "task", task.Key, "error", err)
		} else if settled {
			removeReviewCheckout(project.Path, e.reviewDirectory(intent.ReviewID))
		}
	}
	return applied
}
