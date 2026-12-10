// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

type reviewPreparationHold string

func (hold reviewPreparationHold) Error() string { return string(hold) }

func (review *projectReview) prepareCheckout(ctx context.Context, project Project, base, directory string) error {
	head := base
	if review.Commit != "" {
		project.IntegrationBranch = review.TargetBranch
		var err error
		head, err = integrationHead(ctx, project)
		if err != nil {
			return err
		}
		review.TargetCommit = head
		if !containsCommit(ctx, project.Path, head, base) {
			return reviewPreparationHold(fmt.Sprintf("The task's starting commit %s is missing from %s. Select an integration branch that contains it.", base, review.TargetBranch))
		}
		review.OnTarget = containsCommit(ctx, project.Path, head, review.Commit)
	}
	if _, err := gitText(ctx, project.Path, "worktree", "add", "--detach", "--", directory, head); err != nil {
		return err
	}
	if review.Commit == "" {
		return nil
	}
	commit, err := mergeReviewCheckout(ctx, directory, head, review.Commit)
	var conflict *approvalFailure
	if errors.As(err, &conflict) {
		review.Conflicts = conflict.Conflicts
		commit, err = head, nil
	}
	review.PreparedCommit = commit
	return err
}

func (review *projectReview) checkedTarget(ctx context.Context, project Project, base string) (string, error) {
	if review.TargetCommit == "" {
		if review.Commit == "" || review.Report == nil ||
			(review.Report.Decision != "integrate" && (review.Report.Decision != "revise" || review.SourceSnapshot != "")) {
			return "", nil
		}
	}
	if integrationBranch(ctx, project) != review.TargetBranch {
		return "", changedProjectResult("The configured integration branch changed. A fresh candidate must be checked.")
	}
	head, err := integrationHead(ctx, project)
	if err != nil {
		return "", changedProjectResult(err.Error())
	}
	if review.TargetCommit == "" {
		// Older reviews checked the worker commit itself. Its evidence applies
		// only if that exact commit is still the integration candidate.
		if review.Report.Commit == review.Commit && (head == review.Commit || containsCommit(ctx, project.Path, review.Commit, head)) {
			if containsCommit(ctx, project.Path, head, base) {
				return head, nil
			}
			return "", changedProjectResult("The task's starting commit is missing from the integration branch. A fresh review is required.")
		}
		return "", changedProjectResult(fmt.Sprintf("The saved review checked %s. Check a fresh candidate against %s at %s.",
			review.Commit, review.TargetBranch, head))
	}
	if head == review.TargetCommit || (review.Report != nil && review.Report.Decision == "integrate" && head == review.Report.Commit) {
		return review.TargetCommit, nil
	}
	return "", changedProjectResult(fmt.Sprintf("%s advanced from %s to %s. A fresh candidate must be checked.", review.TargetBranch, review.TargetCommit, head))
}

func (review *projectReview) checkCandidate(ctx context.Context, repo, commit string) error {
	if len(review.Conflicts) == 0 {
		if commit == review.PreparedCommit && containsCommit(ctx, repo, commit, review.TargetCommit) &&
			containsCommit(ctx, repo, commit, review.Commit) {
			return nil
		}
		return errors.New("The tested commit must match the prepared merge candidate.")
	}
	parents, err := gitText(ctx, repo, "rev-list", "--parents", "-n", "1", commit)
	if err != nil || parents != strings.Join([]string{commit, review.TargetCommit, review.Commit}, " ") {
		return errors.New("Commit the resolved merge with the recorded target and worker commits as its parents before reporting checks.")
	}
	return nil
}

type verifiedReviewIntegration struct {
	target, checkout string
	apply            func(*integrationJournal) error
}

func prepareVerifiedReviewIntegration(ctx context.Context, project Project, review *projectReview, base string) (*verifiedReviewIntegration, error) {
	if review.Report == nil || review.Report.Decision != "integrate" {
		return nil, errors.New("Approval needs a passing review of the candidate.")
	}
	head, err := review.checkedTarget(ctx, project, base)
	if err != nil {
		return nil, err
	}
	candidate := review.Report.Commit
	if review.TargetCommit != "" {
		if err := review.checkCandidate(ctx, project.Path, candidate); err != nil {
			return nil, changedProjectResult(err.Error())
		}
	}
	checkout, err := integrationCheckout(ctx, project.Path, "refs/heads/"+review.TargetBranch)
	if err != nil {
		return nil, err
	}
	return &verifiedReviewIntegration{target: head, checkout: checkout, apply: func(journal *integrationJournal) error {
		return advanceReviewIntegration(ctx, project, review.TargetBranch, head, candidate, checkout, journal)
	}}, nil
}
