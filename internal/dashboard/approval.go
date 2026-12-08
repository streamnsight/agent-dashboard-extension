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

type approvalGitFailure struct {
	Operation       string   `json:"operation"`
	Message         string   `json:"message"`
	Output          string   `json:"output,omitempty"`
	Conflicts       []string `json:"conflicts,omitempty"`
	SourceCommit    string   `json:"sourceCommit"`
	TargetBranch    string   `json:"targetBranch"`
	TargetCommit    string   `json:"targetCommit"`
	ProjectReviewID string   `json:"projectReviewId,omitempty"`
	snapshot        string
}

func (f *approvalGitFailure) Error() string { return f.Message }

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
		return "", &approvalGitFailure{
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
	branch := integrationBranch(ctx, project)
	project.IntegrationBranch = branch
	head, err := integrationHead(ctx, project)
	if err != nil || containsCommit(ctx, project.Path, head, commit) {
		return err
	}
	if requiredParent != "" && !containsCommit(ctx, project.Path, head, requiredParent) {
		return errors.New("the reviewed commit's parent is no longer on the integration branch")
	}
	out, err := gitOutput(ctx, project.Path, "for-each-ref", "--format=%(worktreepath)", "refs/heads/"+branch)
	if err != nil {
		return err
	}
	checkout := strings.TrimSuffix(string(out), "\n")
	if checkout == "" || !containsCommit(ctx, project.Path, commit, head) {
		// Build a merge commit away from any editor checkout. Only a fast-forward
		// updates the real integration worktree, so conflicts stay in the temporary one.
		temporaryBranch := branch
		if checkout != "" {
			temporaryBranch = ""
		}
		commit, err = mergeInReviewWorktree(ctx, project.Path, head, commit, temporaryBranch)
		var failure *approvalGitFailure
		if errors.As(err, &failure) {
			failure.TargetBranch, failure.TargetCommit = branch, head
		}
		if err != nil || checkout == "" {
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
	merge := []string{"-c", "rerere.enabled=false", "merge", "--ff", "--no-edit", "--no-autostash", commit}
	if out, err := runGit(ctx, checkout, merge...); err != nil {
		if paths := unmergedPaths(ctx, checkout); len(paths) != 0 {
			return "", &approvalGitFailure{
				Operation: "git " + strings.Join(merge, " ") + " (isolated integration checkout)",
				Message:   fmt.Sprintf("merge conflict in %s", bounded(strings.Join(paths, ", "), 300)),
				Output:    bounded(firstNonempty(strings.TrimSpace(string(out)), err.Error()), 4000),
				Conflicts: paths, SourceCommit: commit,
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

func (e *Engine) acceptIntegratedReviews(ctx context.Context) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	for _, task := range state.Tasks {
		run := state.Runs[task.RunID]
		project := state.Projects[task.ProjectID]
		if task.Status != Review || task.ReviewKind != "final" || !hasTaskWorktree(run) ||
			project == nil || project.Paused || project.coordinates() || run.currentProjectReview() != nil ||
			run.Base == "" || len(run.ApprovalRepairs) != 0 {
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
			RunID: run.ID, RunUpdated: &run.Updated, Commit: commit, Handoff: details.HandoffDraft, automatic: true,
		})
	}
}
