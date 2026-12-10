// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestApprovePreservesIgnoredDraftSavedDuringFilterPreflight(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout filter uses a POSIX shell")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	checkout := project.Path
	const name, draft = "draft.local", "user draft saved while the filter ran\n"
	write(t, filepath.Join(checkout, ".gitignore"), "/"+name+"\n")
	write(t, filepath.Join(checkout, ".gitattributes"), "tracked.txt filter=approval\n")
	gitMust(t, checkout, "add", "--", ".gitignore", ".gitattributes")
	gitMust(t, checkout, "commit", "-m", "Configure the target checkout")
	target := gitMust(t, checkout, "rev-parse", "HEAD")
	worker := filepath.Join(root, "worker")
	gitMust(t, checkout, "worktree", "add", "-b", "worker", worker, target)
	write(t, filepath.Join(worker, name), "candidate content\n")
	gitMust(t, worker, "add", "-f", "--", name)
	candidate := commitReviewFile(t, worker, "reviewed content\n")
	before := checkoutSnapshot(t, checkout)

	gate := t.TempDir()
	entered, release := filepath.Join(gate, "entered"), filepath.Join(gate, "release")
	filter := filepath.Join(gate, "smudge")
	t.Setenv("APPROVAL_DRAFT_FILTER_ENTERED", entered)
	t.Setenv("APPROVAL_DRAFT_FILTER_RELEASE", release)
	must(t, os.WriteFile(filter, []byte(`#!/bin/sh
: > "$APPROVAL_DRAFT_FILTER_ENTERED"
while [ ! -e "$APPROVAL_DRAFT_FILTER_RELEASE" ]; do sleep 0.02; done
cat
`), 0o700))
	gitMust(t, checkout, "config", "filter.approval.smudge", "'"+filter+"'")
	gitMust(t, checkout, "config", "filter.approval.clean", "cat")
	gitMust(t, checkout, "config", "filter.approval.required", "true")

	done := make(chan struct{})
	var approveErr error
	go func() {
		defer close(done)
		approveErr = advanceIntegration(ctx, project, "main", target, candidate, checkout)
	}()
	defer func() {
		_ = os.WriteFile(release, nil, 0o600)
		<-done
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		select {
		case <-done:
			t.Fatalf("approval returned before reaching the checkout filter: %v", approveErr)
		case <-ctx.Done():
			t.Fatal("approval never reached the checkout filter")
		case <-ticker.C:
		}
	}

	draftPath := filepath.Join(checkout, name)
	write(t, draftPath, draft)
	gitMust(t, checkout, "check-ignore", "--", name)
	must(t, os.WriteFile(release, nil, 0o600))
	<-done
	if approveErr == nil || !strings.Contains(approveErr.Error(), "Set aside the ignored drafts") || !strings.Contains(approveErr.Error(), name) {
		t.Fatalf("expected approval to identify the late ignored draft: %v", approveErr)
	}
	actual, err := os.ReadFile(draftPath)
	must(t, err)
	if string(actual) != draft || !reflect.DeepEqual(checkoutSnapshot(t, checkout), before) ||
		gitMust(t, worker, "rev-parse", "HEAD") != candidate {
		t.Fatal("approval changed the draft, checkout, or worker branch")
	}
	must(t, os.Rename(draftPath, filepath.Join(root, "saved draft")))
	must(t, advanceIntegration(ctx, project, "main", target, candidate, checkout))
	if gitMust(t, checkout, "rev-parse", "HEAD") != candidate {
		t.Fatal("retry did not apply the verified commit after the draft was set aside")
	}
}

func TestApproveRestoresCheckoutAfterFilterFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the checkout filter uses a POSIX shell")
	}
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	checkout := project.Path
	write(t, filepath.Join(checkout, ".gitattributes"), "tracked.txt filter=approval\n")
	write(t, filepath.Join(checkout, "a.txt"), "target content\n")
	write(t, filepath.Join(checkout, "b"), "file at the target\n")
	must(t, os.Mkdir(filepath.Join(checkout, "c"), 0o755))
	write(t, filepath.Join(checkout, "c", "original"), "directory at the target\n")
	gitMust(t, checkout, "add", "--", ".gitattributes", "a.txt", "b", "c")
	gitMust(t, checkout, "commit", "-m", "Set up filtered checkout and file transitions")
	target := gitMust(t, checkout, "rev-parse", "HEAD")
	worker := filepath.Join(root, "worker")
	gitMust(t, checkout, "worktree", "add", "-b", "worker", worker, target)
	write(t, filepath.Join(worker, "a.txt"), "candidate content\n")
	must(t, os.Remove(filepath.Join(worker, "b")))
	must(t, os.Mkdir(filepath.Join(worker, "b"), 0o755))
	write(t, filepath.Join(worker, "b", "new"), "path became a directory\n")
	must(t, os.RemoveAll(filepath.Join(worker, "c")))
	write(t, filepath.Join(worker, "c"), "path became a file\n")
	must(t, os.MkdirAll(filepath.Join(worker, "d", "nested"), 0o755))
	write(t, filepath.Join(worker, "d", "nested", "new"), "new directory\n")
	gitMust(t, worker, "add", "--", "a.txt", "b", "c", "d")
	candidate := commitReviewFile(t, worker, "reviewed content\n")
	gitMust(t, worker, "diff", "--check", target, candidate, "--")

	write(t, filepath.Join(checkout, "draft.txt"), "staged draft\n")
	gitMust(t, checkout, "add", "--", "draft.txt")
	write(t, filepath.Join(checkout, "draft.txt"), "unstaged draft\n")
	before := checkoutSnapshot(t, checkout)
	stage := gitMust(t, checkout, "diff", "--cached", "--binary")

	filterDir := t.TempDir()
	filter := filepath.Join(filterDir, "smudge")
	runLog := filepath.Join(filterDir, "calls")
	t.Setenv("APPROVAL_FILTER_CALLS", runLog)
	must(t, os.WriteFile(filter, []byte(`#!/bin/sh
if [ -e "$APPROVAL_FILTER_CALLS" ]; then
    echo "checkout filter failed after preflight" >> "$APPROVAL_FILTER_CALLS"
    exit 1
fi
echo "materialized candidate" > "$APPROVAL_FILTER_CALLS"
cat
`), 0o700))
	gitMust(t, checkout, "config", "filter.approval.clean", "cat")
	gitMust(t, checkout, "config", "filter.approval.smudge", "'"+filter+"'")
	gitMust(t, checkout, "config", "filter.approval.required", "true")

	if err := advanceIntegration(ctx, project, "main", target, candidate, checkout); err == nil || !strings.Contains(err.Error(), "smudge filter approval failed") {
		t.Fatalf("expected the live Git checkout to fail after filter preflight: %v", err)
	}
	calls, err := os.ReadFile(runLog)
	must(t, err)
	if !strings.Contains(string(calls), "checkout filter failed after preflight") {
		t.Fatal("the test did not reach a failure after the preflight")
	}
	if !reflect.DeepEqual(checkoutSnapshot(t, checkout), before) {
		t.Fatal("the failed filter left a partial update or changed the drafts")
	}
	if _, err := os.Lstat(filepath.Join(checkout, "d")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback left a new directory behind: %v", err)
	}
	gitMust(t, checkout, "config", "filter.approval.smudge", "cat")
	must(t, advanceIntegration(ctx, project, "main", target, candidate, checkout))
	if gitMust(t, checkout, "rev-parse", "HEAD") != candidate || gitMust(t, worker, "rev-parse", "HEAD") != candidate ||
		gitMust(t, checkout, "diff", "--cached", "--binary") != stage ||
		gitMust(t, checkout, "diff") != before["diff"] {
		t.Fatal("retry could not apply the verified commit with the existing drafts")
	}
}

func TestApproveHoldsForInFlightBranchSwitch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Git checkout filter uses a POSIX shell")
	}
	for _, location := range []string{"main worktree", "linked worktree"} {
		t.Run(location, func(t *testing.T) {
			store, root := testStore(t)
			project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
			project.IntegrationBranch = "pilot"
			repo := project.Path
			write(t, filepath.Join(repo, ".gitattributes"), "switch-only.txt filter=switchgate\n")
			gitMust(t, repo, "add", ".gitattributes")
			gitMust(t, repo, "commit", "-m", "Configure checkout filter")
			gitMust(t, repo, "switch", "-c", "pilot")
			write(t, filepath.Join(repo, "switch-only.txt"), "pilot file\n")
			gitMust(t, repo, "add", "switch-only.txt")
			gitMust(t, repo, "commit", "-m", "Add file to materialize during switch")
			target := gitMust(t, repo, "rev-parse", "HEAD")
			gitMust(t, repo, "switch", "main")
			worker := filepath.Join(root, "worker")
			gitMust(t, repo, "worktree", "add", "-b", "worker", worker, target)
			const staged = "same content as the verified commit\n"
			candidate := commitReviewFile(t, worker, staged)

			checkout := repo
			if location == "linked worktree" {
				checkout = filepath.Join(root, "user checkout")
				gitMust(t, repo, "worktree", "add", "-b", "user-draft", checkout, "main")
			}
			tracked := filepath.Join(checkout, "tracked.txt")
			write(t, tracked, staged)
			gitMust(t, checkout, "add", "--", "tracked.txt")
			write(t, tracked, staged+"unfinished user draft\n")
			stagedBefore := gitMust(t, checkout, "diff", "--cached", "--binary", "--", "tracked.txt")
			draftBefore := gitMust(t, checkout, "diff", "--binary", "--", "tracked.txt")

			barrier := t.TempDir()
			entered, release := filepath.Join(barrier, "enter"), filepath.Join(barrier, "release")
			filter := filepath.Join(barrier, "smudge")
			must(t, os.WriteFile(filter, []byte(`#!/bin/sh
: > "$APPROVAL_SWITCH_ENTERED"
while [ ! -e "$APPROVAL_SWITCH_RELEASE" ]; do sleep 0.02; done
cat
`), 0o700))
			t.Setenv("APPROVAL_SWITCH_ENTERED", entered)
			t.Setenv("APPROVAL_SWITCH_RELEASE", release)
			gitMust(t, repo, "config", "filter.switchgate.smudge", "'"+filter+"'")
			gitMust(t, repo, "config", "filter.switchgate.clean", "cat")
			gitMust(t, repo, "config", "filter.switchgate.required", "true")

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			review := &projectReview{TargetBranch: "pilot", TargetCommit: target, PreparedCommit: candidate,
				Commit: candidate, Report: &projectReviewReport{Decision: "integrate", Commit: candidate}}
			integration, err := prepareVerifiedReviewIntegration(ctx, project, review, target)
			must(t, err)
			switched := make(chan struct{})
			var switchErr error
			go func() {
				defer close(switched)
				_, switchErr = gitText(ctx, checkout, "switch", "pilot")
			}()
			defer func() {
				_ = os.WriteFile(release, nil, 0o600)
				<-switched
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				if _, err := os.Stat(entered); err == nil {
					break
				}
				select {
				case <-switched:
					t.Fatalf("git switch exited before reaching its checkout filter: %v", switchErr)
				case <-ctx.Done():
					t.Fatal("git switch did not reach its checkout filter")
				case <-ticker.C:
				}
			}
			if owner, err := integrationCheckout(ctx, repo, "refs/heads/pilot"); err != nil || owner != "" {
				t.Fatalf("target should still appear unchecked out during the switch: %q, %v", owner, err)
			}
			if err := integration.apply(nil); err == nil || !strings.Contains(err.Error(), "Finish the other Git operation") {
				t.Fatalf("expected a hold for the in-flight switch: %v", err)
			}
			must(t, os.WriteFile(release, nil, 0o600))
			<-switched
			must(t, switchErr)
			if gitMust(t, checkout, "branch", "--show-current") != "pilot" || gitMust(t, checkout, "rev-parse", "HEAD") != target ||
				gitMust(t, checkout, "diff", "--cached", "--binary", "--", "tracked.txt") != stagedBefore ||
				gitMust(t, checkout, "diff", "--binary", "--", "tracked.txt") != draftBefore ||
				gitMust(t, worker, "rev-parse", "HEAD") != candidate {
				t.Fatal("approval changed the target, staged patch, unstaged draft, or worker result")
			}
		})
	}
}

func TestApprovePreservesConcurrentCheckoutChanges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Git barrier uses a POSIX shell")
	}
	for _, test := range []struct {
		action, step string
		checkedOut   bool
	}{
		{"stage before lock", "index", true},
		{"switch before lock", "index", true},
		{"changes while locked", "read-tree", true},
		{"checkout before reservation", "reserve", false},
		{"checkout while reserved", "update-ref", false},
		{"checkout already in flight", "update-ref", false},
	} {
		t.Run(test.action, func(t *testing.T) {
			store, root := testStore(t)
			project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
			checkout := project.Path
			target := gitMust(t, checkout, "rev-parse", "HEAD")
			gitMust(t, checkout, "branch", "user-draft")
			worker := filepath.Join(root, "worker")
			gitMust(t, checkout, "worktree", "add", "-b", "worker", worker)
			const resolution = "reviewed candidate\n"
			candidate := commitReviewFile(t, worker, resolution)

			branch, targetCheckout := "main", checkout
			if !test.checkedOut {
				branch, targetCheckout = "pilot", ""
				gitMust(t, checkout, "branch", branch, target)
				project.IntegrationBranch = branch
			}
			release, entered := pauseIntegrationGit(t, checkout, test.step)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			done := make(chan struct{})
			var approveErr error
			go func() {
				defer close(done)
				approveErr = advanceIntegration(ctx, project, branch, target, candidate, targetCheckout)
			}()
			defer func() {
				_ = os.WriteFile(release, nil, 0o600)
				<-done
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				if _, err := os.Stat(entered); err == nil {
					break
				}
				select {
				case <-done:
					t.Fatalf("approval returned before %s: %v", test.step, approveErr)
				case <-ctx.Done():
					t.Fatalf("approval never reached %s", test.step)
				case <-ticker.C:
				}
			}

			tracked := filepath.Join(checkout, "tracked.txt")
			switch test.action {
			case "stage before lock", "checkout before reservation", "checkout already in flight":
				switch test.action {
				case "checkout before reservation":
					gitMust(t, checkout, "switch", branch)
				case "checkout already in flight":
					// Model a switch that passed Git's ownership check before the reservation.
					gitMust(t, checkout, "switch", "--ignore-other-worktrees", branch)
				}
				write(t, tracked, resolution)
				gitMust(t, checkout, "add", "--", "tracked.txt")
				write(t, tracked, resolution+"unfinished user draft\n")
			case "switch before lock":
				gitMust(t, checkout, "switch", "user-draft")
				write(t, tracked, "unfinished user draft\n")
			case "changes while locked":
				for _, args := range [][]string{
					{"add", "--", "tracked.txt"},
					{"switch", "user-draft"},
					{"symbolic-ref", "HEAD", "refs/heads/user-draft"},
					{"update-ref", "refs/heads/main", candidate, target},
				} {
					if _, err := gitText(ctx, checkout, args...); err == nil {
						t.Fatalf("git %s bypassed the approval locks", strings.Join(args, " "))
					}
				}
			case "checkout while reserved":
				for _, args := range [][]string{
					{"switch", branch},
					{"worktree", "add", "--", filepath.Join(root, "competing"), branch},
				} {
					if _, err := gitText(ctx, checkout, args...); err == nil {
						t.Fatalf("git %s took the reserved branch", strings.Join(args, " "))
					}
				}
				var changed changedProjectResult
				if err := advanceIntegration(ctx, project, branch, target, candidate, ""); !errors.As(err, &changed) {
					t.Fatalf("a concurrent approval bypassed the reservation: %v", err)
				}
				write(t, tracked, resolution)
				gitMust(t, checkout, "add", "--", "tracked.txt")
				write(t, tracked, resolution+"unfinished user draft\n")
			}

			before := checkoutSnapshot(t, checkout)
			must(t, os.WriteFile(release, nil, 0o600))
			<-done
			if strings.Contains(gitMust(t, checkout, "worktree", "list", "--porcelain"), "agent-dashboard-approval-") {
				t.Fatal("approval left its temporary branch reservation behind")
			}
			switch test.action {
			case "stage before lock":
				if approveErr == nil || !strings.Contains(approveErr.Error(), `overlaps "tracked.txt"`) {
					t.Fatalf("approval failed to preserve the overlapping stage: %v", approveErr)
				}
			case "switch before lock", "checkout before reservation", "checkout already in flight":
				var changed changedProjectResult
				if !errors.As(approveErr, &changed) {
					t.Fatalf("approval failed to detect the changed target checkout: %v", approveErr)
				}
			case "changes while locked":
				must(t, approveErr)
				if head, status := gitMust(t, checkout, "rev-parse", "HEAD"), gitMust(t, checkout, "status", "--porcelain=v1"); head != candidate || status != before["status"] {
					t.Fatalf("approval installed HEAD %s with status %q, want %s with status %q", head, status, candidate, before["status"])
				}
				return
			case "checkout while reserved":
				must(t, approveErr)
				if gitMust(t, checkout, "rev-parse", branch) != candidate {
					t.Fatal("approval did not apply the verified commit to the reserved branch")
				}
				after := checkoutSnapshot(t, checkout)
				delete(before, "refs")
				delete(after, "refs")
				if !reflect.DeepEqual(after, before) || gitMust(t, worker, "rev-parse", "HEAD") != candidate {
					t.Fatal("approval changed the shared checkout or worker commit")
				}
				return
			}
			if !reflect.DeepEqual(checkoutSnapshot(t, checkout), before) {
				t.Fatal("failed approval changed the checkout, branch heads or index")
			}
		})
	}
}

func pauseIntegrationGit(t *testing.T, checkout, step string) (release, entered string) {
	t.Helper()
	directory := t.TempDir()
	git, err := exec.LookPath("git")
	must(t, err)
	release, entered = filepath.Join(directory, "release"), filepath.Join(directory, "entered")
	must(t, os.WriteFile(filepath.Join(directory, "git"), []byte(`#!/bin/sh
if [ "$(pwd -P)" = "$APPROVAL_TEST_CHECKOUT" ]; then
	if { [ "$APPROVAL_TEST_STEP" = index ] && [ "$1" = rev-parse ] && [ "$4" = index ]; } ||
	   { [ "$APPROVAL_TEST_STEP" = read-tree ] && [ "$1" = read-tree ]; } ||
	   { [ "$APPROVAL_TEST_STEP" = reserve ] && [ "$1" = worktree ] && [ "$2" = add ] && [ "$3" = --no-checkout ]; }; then
        : > "$APPROVAL_TEST_ENTERED"
        while [ ! -e "$APPROVAL_TEST_RELEASE" ]; do sleep 0.02; done
    fi
fi
if [ "$APPROVAL_TEST_STEP" = update-ref ] && [ "$1" = update-ref ] && [ "$2" = --stdin ]; then
    : > "$APPROVAL_TEST_ENTERED"
    while [ ! -e "$APPROVAL_TEST_RELEASE" ]; do sleep 0.02; done
fi
exec "$APPROVAL_TEST_GIT" "$@"
`), 0o700))
	physical, err := filepath.EvalSymlinks(checkout)
	must(t, err)
	t.Setenv("APPROVAL_TEST_CHECKOUT", physical)
	t.Setenv("APPROVAL_TEST_STEP", step)
	t.Setenv("APPROVAL_TEST_ENTERED", entered)
	t.Setenv("APPROVAL_TEST_RELEASE", release)
	t.Setenv("APPROVAL_TEST_GIT", git)
	t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
	return release, entered
}

func TestApproveIntegratesParallelWorktrees(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _ := coordinationFixture(t, 3)
	store := engine.store
	must(t, store.Change(ctx, func(state *State) error {
		state.Projects[project.ID].PlanningSession = ""
		return nil
	}))
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+
		taskMarkdown("APP-01", "none", "codex")+taskMarkdown("APP-02", "none", "codex"))
	publishTestPlan(t, store, project)
	runCycle(t, engine)
	state := readState(t, store)
	key := func(id string) string { return projectTaskKey(project.ID, id) }
	first, second := state.Runs[state.Tasks[key("APP-01")].RunID], state.Runs[state.Tasks[key("APP-02")].RunID]
	for i, run := range []*Run{first, second} {
		filename := []string{"tracked.txt", "new.txt"}[i]
		write(t, filepath.Join(run.Worktree, filename), run.Spec.ID+" reviewed\n")
		gitMust(t, run.Worktree, "add", "--", filename)
		gitMust(t, run.Worktree, "commit", "-m", run.Spec.ID)
	}
	check := func(run *Run) string {
		t.Helper()
		fixture.finish(t, run.SessionID, "Ready for review.", 0)
		runCycle(t, engine)
		reviewer := requireReviewTurn(t, engine, project, run)
		candidate := reviewer.Result.PreparedCommit
		gitMust(t, reviewer.Turn.Directory, "diff", "--check", reviewer.Result.TargetCommit, candidate, "--")
		finishReview(t, fixture, reviewer, verifiedReview(candidate, "Verified the candidate."), 0)
		runCycle(t, engine)
		return candidate
	}
	check(first)
	gitMust(t, project.Path, "switch", "-c", "draft")
	approve := acceptance{Approve: true, RunID: first.ID, Handoff: "Verified the first update."}
	must(t, engine.accept(ctx, key("APP-01"), approve))
	if gitMust(t, project.Path, "branch", "--show-current") != "draft" {
		t.Fatal("approval switched the project window's checkout")
	}
	gitMust(t, project.Path, "switch", project.IntegrationBranch)
	draft := filepath.Join(project.Path, "notes.txt")
	write(t, draft, "user's uncommitted draft\n")
	candidate := check(second)
	must(t, engine.accept(ctx, key("APP-02"), acceptance{Approve: true, RunID: second.ID}))
	if gitMust(t, project.Path, "rev-parse", "HEAD") != candidate {
		t.Fatal("approval did not apply the second worker's checked merge candidate")
	}
	for name, text := range map[string]string{"tracked.txt": "APP-01 reviewed\n", "new.txt": "APP-02 reviewed\n", "notes.txt": "user's uncommitted draft\n"} {
		content, err := os.ReadFile(filepath.Join(project.Path, name))
		must(t, err)
		if string(content) != text {
			t.Fatalf("approval lost the contents of %s", name)
		}
	}
	must(t, engine.accept(ctx, key("APP-01"), approve))
	state = readState(t, store)
	if state.Tasks[key("APP-01")].Status != Done || state.Tasks[key("APP-02")].Status != Done ||
		state.Runs[first.ID].Handoff != approve.Handoff {
		t.Fatal("approval lost an accepted result")
	}
}

func TestIntegratedWorkStillRequiresManualApprovalByDefault(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+
		taskMarkdown("APP-01", "none", "codex")+taskMarkdown("APP-02", "APP-01", "codex"))
	publishTestPlan(t, store, project)
	engine, codex, _ := simulatedEngine(store)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 2}))
	runCycle(t, engine)
	key := projectTaskKey(project.ID, "APP-01")
	dependent := projectTaskKey(project.ID, "APP-02")
	state := readState(t, store)
	run := state.Runs[state.Tasks[key].RunID]
	write(t, filepath.Join(run.Worktree, "tracked.txt"), "integrated prerequisite\n")
	gitMust(t, run.Worktree, "add", "tracked.txt")
	gitMust(t, run.Worktree, "commit", "-m", "Complete prerequisite")
	commit := gitMust(t, run.Worktree, "rev-parse", "HEAD")
	codex.status(run.SessionID, SessionWaiting)
	gitMust(t, project.Path, "merge", "--ff-only", run.Branch)
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if board.Available == 0 || board.Ready != 0 || board.Tasks[key].ReviewKind != "input" ||
		board.Blocked[dependent] != "Waiting for APP-01" {
		t.Fatalf("the unanswered question should hold the successor despite open slots: %v", board.Blocked)
	}
	codex.status(run.SessionID, SessionDone)
	runCycle(t, engine)
	state = readState(t, store)
	if state.Tasks[key].ReviewKind != "final" || state.Tasks[dependent].RunID != "" {
		t.Fatal("an already integrated result still needs final review by default")
	}
	recordCheckedFixtureResult(t, engine, run, projectReviewManual, verifiedReview(commit, "Verified the integrated changes."))
	must(t, engine.accept(ctx, key, acceptance{Approve: true, RunID: run.ID}))
	runCycle(t, engine)
	state = readState(t, store)
	next := state.Runs[state.Tasks[dependent].RunID]
	if state.Tasks[key].Status != Done || state.Runs[run.ID].Integration != commit ||
		next == nil || next.Base != commit || state.Tasks[dependent].Status != InProgress || codex.starts != 2 {
		t.Fatalf("manual approval should release the successor once from the accepted commit: %+v", next)
	}
}

func TestApproveWithoutReviewerRequiresAnExactCommit(t *testing.T) {
	ctx := context.Background()
	engine, worker, project, run, dependent := completionFixture(t)
	required := true
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &required}))
	source := completionCommit(t, run, "verified worker change\n")
	worker.finish(run, passingEvidence(run, source))
	runCycle(t, engine)
	recordCheckedFixtureResult(t, engine, run, projectReviewManual, verifiedReview(source, "Checked the worker commit."))
	gitMust(t, project.Path, "commit", "--allow-empty", "-m", "Advance target")
	target := gitMust(t, project.Path, "rev-parse", "HEAD")
	approve := acceptance{Approve: true, RunID: run.ID, Handoff: "Reviewed the current worker commit."}
	if err := engine.accept(ctx, run.TaskKey, approve); err == nil || !strings.Contains(err.Error(), "fresh candidate") {
		t.Fatalf("the old report should require a new check: %v", err)
	}
	if err := engine.accept(ctx, run.TaskKey, approve); err == nil || !strings.Contains(err.Error(), "original worker session") {
		t.Fatalf("the manual path should explain how to verify a commit against the target: %v", err)
	}
	if gitMust(t, project.Path, "rev-parse", "HEAD") != target || readState(t, engine.store).Tasks[dependent].RunID != "" {
		t.Fatal("approval advanced the target or released the dependent without a checked commit")
	}

	gitMust(t, run.Worktree, "merge", "--no-edit", target)
	verified := gitMust(t, run.Worktree, "rev-parse", "HEAD")
	gitMust(t, run.Worktree, "diff", "--check", target, verified, "--")
	worker.finish(run, passingEvidence(run, verified))
	runCycle(t, engine)
	must(t, engine.accept(ctx, run.TaskKey, approve))
	if gitMust(t, project.Path, "rev-parse", "HEAD") != verified || readState(t, engine.store).Tasks[run.TaskKey].Status != Done {
		t.Fatal("manual approval did not accept the exact worker commit after it incorporated the target")
	}
}
