// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

func hasTaskWorktree(run *Run) bool {
	return run != nil && !run.Imported && run.Worktree != "" && run.Branch != ""
}

func containsCommit(ctx context.Context, repo, head, commit string) bool {
	_, err := gitText(ctx, repo, "merge-base", "--is-ancestor", commit, head)
	return err == nil
}

type approvalFailure struct {
	Kind            string   `json:"kind,omitempty"`
	Operation       string   `json:"operation"`
	Message         string   `json:"message"`
	Output          string   `json:"output,omitempty"`
	Conflicts       []string `json:"conflicts,omitempty"`
	SourceCommit    string   `json:"sourceCommit"`
	TargetBranch    string   `json:"targetBranch"`
	TargetCommit    string   `json:"targetCommit"`
	ProjectReviewID string   `json:"projectReviewId,omitempty"`
	CheckSignature  string   `json:"checkSignature,omitempty"`
	snapshot        string
}

func (f *approvalFailure) Error() string { return f.Message }

type integrationFailure struct{ error }

func (f *integrationFailure) Unwrap() error { return f.error }

func reviewedCommit(ctx context.Context, project Project, run *Run) (string, error) {
	common, prefix := gitLocation(ctx, run.Worktree)
	projectCommon, _ := gitLocation(ctx, project.Path)
	if common == "" || common != projectCommon || prefix != "" {
		return "", errors.New("the task worktree belongs to a different repository")
	}
	if run.Branch == integrationBranch(ctx, project) {
		return "", errors.New("the task branch is configured as the integration branch")
	}
	head, err := gitText(ctx, run.Worktree, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	gitDir, err := gitText(ctx, run.Worktree, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	if gitDir == common || inside(run.Worktree, project.Path) {
		return "", errors.New("open the runner's separate task worktree before approving")
	}
	branch, _ := gitText(ctx, run.Worktree, "symbolic-ref", "HEAD")
	start := head
	operation := ""
	output := ""
	if branch == "" {
		for _, dir := range []string{"rebase-merge", "rebase-apply"} {
			name, _ := os.ReadFile(filepath.Join(gitDir, dir, "head-name"))
			original, _ := os.ReadFile(filepath.Join(gitDir, dir, "orig-head"))
			ref, commit := strings.TrimSpace(string(name)), strings.TrimSpace(string(original))
			if ref == "refs/heads/"+run.Branch && commitID.MatchString(commit) {
				branch, start, operation = ref, commit, "rebase"
				output = "The task worktree HEAD is detached at " + head + " during the rebase."
				break
			}
		}
	}
	if branch != "refs/heads/"+run.Branch {
		return "", errors.New("open the original task branch in its worktree before approving")
	}
	if run.Base == "" || (start != run.Base && !containsCommit(ctx, run.Worktree, start, run.Base)) {
		return "", errors.New("the task branch does not contain its recorded starting commit")
	}
	for _, marker := range []struct{ file, operation string }{
		{"MERGE_HEAD", "merge"}, {"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"}, {"sequencer", "sequenced Git operation"},
	} {
		if operation != "" {
			break
		}
		if _, err := os.Stat(filepath.Join(gitDir, marker.file)); err == nil {
			operation = marker.operation
		}
	}
	status, err := gitOutput(ctx, run.Worktree, "status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	if len(status) != 0 || operation != "" {
		message := "commit the reviewed changes in the task worktree before approving"
		if operation != "" {
			message = "finish the " + operation + " in the task worktree before approving"
		}
		return "", &approvalFailure{
			Operation: "git status --porcelain -z --untracked-files=all (task commit check)",
			Message:   message, Output: output, SourceCommit: start, Conflicts: unmergedPaths(ctx, run.Worktree),
			snapshot: revisionOf([]byte(operation + "\x00" + head + "\x00" + string(status))),
		}
	}
	if head == run.Base {
		return "", nil
	}
	return head, nil
}

func integrateReview(ctx context.Context, project Project, commit, requiredParent string) error {
	apply, err := prepareReviewIntegration(ctx, project, commit, requiredParent, false)
	if err != nil {
		return err
	}
	return apply()
}

func prepareReviewIntegration(ctx context.Context, project Project, commit, requiredParent string, requireExactCommit bool) (func() error, error) {
	branch := integrationBranch(ctx, project)
	target := project
	target.IntegrationBranch = branch
	head, err := integrationHead(ctx, target)
	if err != nil {
		return nil, err
	}
	changed := errors.New("the integration branch or checkout changed during approval. Review the result and try again")
	if requireExactCommit && head == commit {
		return func() error { return advanceIntegration(ctx, project, branch, head, commit, "") }, nil
	}
	if !requireExactCommit && containsCommit(ctx, project.Path, head, commit) {
		return func() error {
			if integrationBranch(ctx, project) != branch {
				return changed
			}
			_, err := integratedCommit(ctx, target, commit)
			return err
		}, nil
	}
	if requiredParent != "" && !containsCommit(ctx, project.Path, head, requiredParent) {
		return nil, errors.New("the task's starting commit is no longer on the integration branch")
	}
	ref := "refs/heads/" + branch
	checkout, err := integrationCheckout(ctx, project.Path, ref)
	if err != nil {
		return nil, err
	}
	result := commit
	if checkout == "" || !containsCommit(ctx, project.Path, commit, head) {
		// Build a merge commit away from any editor checkout. Only a fast-forward
		// updates the real integration worktree, so conflicts stay in the temporary one.
		result, err = mergeInReviewWorktree(ctx, project.Path, head, commit)
		var failure *approvalFailure
		if errors.As(err, &failure) {
			failure.TargetBranch, failure.TargetCommit = branch, head
		}
		if err != nil {
			return nil, err
		}
	}
	if requireExactCommit && result != commit {
		return nil, errors.New("The target needs a fresh merge candidate. Open the original worker session to incorporate the current target and verify the resulting commit before approving.")
	}
	return func() error { return advanceIntegration(ctx, project, branch, head, result, checkout) }, nil
}

func advanceIntegration(ctx context.Context, project Project, branch, head, result, checkout string) error {
	return advanceReviewIntegration(ctx, project, branch, head, result, checkout, nil)
}

func advanceReviewIntegration(ctx context.Context, project Project, branch, head, result, checkout string, journal *integrationJournal) (err error) {
	changed := changedProjectResult("The integration branch or checkout changed during approval. A fresh review is required.")
	ref := "refs/heads/" + branch
	current, err := integrationHead(ctx, project)
	if err != nil || integrationBranch(ctx, project) != branch {
		return changed
	}
	if current == result {
		return confirmAppliedIntegration(ctx, project, branch, checkout, head, result)
	}
	if path, err := integrationCheckout(ctx, project.Path, ref); err != nil || path != checkout || current != head {
		return changed
	}
	if journal != nil {
		found, err := journal.load()
		if err != nil {
			return err
		}
		if !found {
			if err := journal.save(""); err != nil {
				return err
			}
		}
		defer func() {
			if journal.Phase == "" || journal.Phase == integrationPublished {
				cleanup := journal.cleanup(context.WithoutCancel(ctx), project.Path)
				if cleanup == nil && journal.Phase == "" {
					cleanup = journal.discard()
				}
				err = errors.Join(err, cleanup)
			}
		}()
		if found {
			if journal.Phase != integrationPrepared || journal.Checkout == "" {
				return errors.New("finish recovering the saved Git integration before continuing")
			}
			return journal.recoverIndex(ctx, true)
		}
	}
	if checkout != "" {
		return fastForwardIntegrationCheckout(ctx, checkout, ref, head, result, changed, journal)
	}
	err = advanceIntegrationWithoutCheckout(ctx, project.Path, branch, ref, head, result, changed, journal)
	if journal != nil {
		return err
	}
	if latest, headErr := integrationHead(ctx, project); headErr == nil && latest == result {
		return nil
	} else if headErr != nil || latest != head || err == nil {
		return changed
	}
	return err
}

func integrationCheckout(ctx context.Context, repo, ref string) (string, error) {
	out, err := gitOutput(ctx, repo, "for-each-ref", "--format=%(worktreepath)", ref)
	return strings.TrimSuffix(string(out), "\n"), err
}

func mergeInReviewWorktree(ctx context.Context, repo, head, commit string) (string, error) {
	checkout, remove, err := addApprovalWorktree(ctx, repo, head, "--detach")
	if err != nil {
		return "", err
	}
	defer remove()
	return mergeReviewCheckout(ctx, checkout, head, commit)
}

func addApprovalWorktree(ctx context.Context, repo, start string, options ...string) (string, func(), error) {
	directory, err := os.MkdirTemp("", "agent-dashboard-approval-")
	if err != nil {
		return "", nil, err
	}
	checkout := filepath.Join(directory, "checkout")
	args := append([]string{"worktree", "add"}, options...)
	if _, err := gitText(ctx, repo, append(args, "--", checkout, start)...); err != nil {
		_ = os.Remove(directory)
		return "", nil, err
	}
	return checkout, func() {
		if _, err := gitText(context.WithoutCancel(ctx), repo, "worktree", "remove", "--force", "--", checkout); err != nil {
			slog.Warn("remove temporary approval worktree", "error", err)
		}
		_ = os.Remove(directory)
	}, nil
}

func mergeReviewCheckout(ctx context.Context, checkout, head, commit string) (string, error) {
	if current, err := gitText(ctx, checkout, "rev-parse", "HEAD"); err != nil || current != head {
		return "", errors.New("the integration branch changed during approval. Review the result and try again")
	}
	merge := []string{"-c", "rerere.enabled=false", "merge", "--ff", "--no-edit", "--no-autostash", commit}
	if out, err := runGit(ctx, checkout, merge...); err != nil {
		if paths := unmergedPaths(ctx, checkout); len(paths) != 0 {
			return "", &approvalFailure{
				Operation: "git " + strings.Join(merge, " ") + " (isolated integration checkout)",
				Message:   fmt.Sprintf("merge conflict in %s", bounded(strings.Join(paths, ", "), 300)),
				Output:    bounded(firstNonempty(strings.TrimSpace(string(out)), err.Error()), 4000),
				Conflicts: paths, SourceCommit: commit, TargetCommit: head,
			}
		}
		return "", err
	}
	return gitText(ctx, checkout, "rev-parse", "HEAD")
}

func unmergedPaths(ctx context.Context, worktree string) []string {
	out, _ := gitOutput(ctx, worktree, "diff", "--name-only", "--diff-filter=U", "-z", "--")
	if len(out) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}
