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

func reviewedCommit(ctx context.Context, project Project, run *Run) (string, error) {
	branch, err := gitText(ctx, run.Worktree, "symbolic-ref", "--short", "HEAD")
	if err != nil || branch != run.Branch {
		return "", errors.New("open the original task branch in its worktree before approving")
	}
	common, _ := gitLocation(ctx, run.Worktree)
	projectCommon, _ := gitLocation(ctx, project.Path)
	if common == "" || common != projectCommon {
		return "", errors.New("the task worktree belongs to a different repository")
	}
	status, err := gitOutput(ctx, run.Worktree, "status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	if len(status) != 0 {
		return "", errors.New("commit the reviewed changes in the task worktree before approving")
	}
	head, err := gitText(ctx, run.Worktree, "rev-parse", "HEAD")
	if err != nil || head == run.Base {
		return "", err
	}
	if run.Base == "" || !containsCommit(ctx, run.Worktree, head, run.Base) {
		return "", errors.New("the task branch does not contain its recorded starting commit")
	}
	return head, nil
}

func integrateReview(ctx context.Context, project Project, commit, requiredParent string) error {
	head, err := integrationHead(ctx, project)
	if err != nil || containsCommit(ctx, project.Path, head, commit) {
		return err
	}
	if requiredParent != "" && !containsCommit(ctx, project.Path, head, requiredParent) {
		return errors.New("the reviewed commit's parent is no longer on the integration branch")
	}
	branch := integrationBranch(ctx, project)
	out, err := gitOutput(ctx, project.Path, "for-each-ref", "--format=%(worktreepath)", "refs/heads/"+branch)
	if err != nil {
		return err
	}
	checkout := strings.TrimSuffix(string(out), "\n")
	if checkout == "" {
		_, err := mergeInReviewWorktree(ctx, project.Path, head, commit, branch)
		return err
	}
	if !containsCommit(ctx, project.Path, commit, head) {
		// Build a merge commit away from any editor checkout. Only a fast-forward
		// updates the real integration worktree, so conflicts stay in the temporary one.
		commit, err = mergeInReviewWorktree(ctx, project.Path, head, commit, "")
		if err != nil {
			return err
		}
	}
	currentBranch, err := gitText(ctx, checkout, "symbolic-ref", "--short", "HEAD")
	currentHead, headErr := gitText(ctx, checkout, "rev-parse", "HEAD")
	if err != nil || headErr != nil || currentBranch != branch || currentHead != head {
		return errors.New("the integration checkout changed during approval. Review the result and try again")
	}
	_, err = gitText(ctx, checkout, "merge", "--ff-only", "--no-autostash", "--no-overwrite-ignore", commit)
	return err
}

func mergeInReviewWorktree(ctx context.Context, repo, head, commit, branch string) (string, error) {
	directory, err := os.MkdirTemp("", "agent-dashboard-approval-")
	if err != nil {
		return "", err
	}
	defer os.Remove(directory)
	checkout := filepath.Join(directory, "checkout")
	args := []string{"worktree", "add"}
	base := branch
	if branch == "" {
		args = append(args, "--detach")
		base = head
	}
	if _, err := gitText(ctx, repo, append(args, "--", checkout, base)...); err != nil {
		return "", err
	}
	defer func() {
		if _, err := gitText(context.WithoutCancel(ctx), repo, "worktree", "remove", "--force", "--", checkout); err != nil {
			slog.Warn("remove temporary approval worktree", "error", err)
		}
	}()
	if current, err := gitText(ctx, checkout, "rev-parse", "HEAD"); err != nil || current != head {
		return "", errors.New("the integration branch changed during approval. Review the result and try again")
	}
	if _, err := gitText(ctx, checkout, "merge", "--ff", "--no-edit", "--no-autostash", commit); err != nil {
		if files, _ := gitText(ctx, checkout, "diff", "--name-only", "--diff-filter=U"); files != "" {
			return "", fmt.Errorf("merge conflict in %s", bounded(strings.ReplaceAll(files, "\n", ", "), 300))
		}
		return "", err
	}
	return gitText(ctx, checkout, "rev-parse", "HEAD")
}

func (e *Engine) acceptIntegratedReviews(ctx context.Context) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	for _, task := range state.Tasks {
		run := state.Runs[task.RunID]
		project := state.Projects[task.ProjectID]
		if task.Status != Review || task.ReviewKind != "final" || !hasTaskWorktree(run) ||
			project == nil || run.Base == "" {
			continue
		}
		session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
		if session == nil || session.Status == SessionActive || session.Status == SessionWaiting || session.Status == SessionFailed {
			continue
		}
		integration, err := integrationHead(ctx, *project)
		if err != nil {
			continue
		}
		tip, err := gitText(ctx, project.Path, "rev-parse", "--verify", "refs/heads/"+run.Branch)
		if err != nil || tip == run.Base || !containsCommit(ctx, project.Path, integration, tip) {
			continue
		}
		commit, err := reviewedCommit(ctx, *project, run)
		if err != nil || commit != tip {
			continue
		}
		details, err := e.Details(ctx, task.Key, false)
		if err != nil || len(details.Requests) != 0 ||
			(details.Session.Status != SessionDone && details.Session.Status != SessionIdle) {
			continue
		}
		_ = e.accept(ctx, task.Key, acceptance{
			RunID: run.ID, RunUpdated: &run.Updated, Commit: commit, Handoff: details.HandoffDraft,
		})
	}
}
