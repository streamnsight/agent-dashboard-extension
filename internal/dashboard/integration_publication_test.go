// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestReviewRecoveryPublishesIndexAfterCommittedRef(t *testing.T) {
	ctx := context.Background()
	if directory := os.Getenv("DASHBOARD_INDEX_RECOVERY_TEST_STORE"); directory != "" {
		store, err := OpenStore(directory)
		must(t, err)
		defer store.Close()
		fixture := &projectAgentFixture{socketDir: os.Getenv("DASHBOARD_INDEX_RECOVERY_TEST_SOCKET")}
		engine := fixture.engine(t, store)
		run := readState(t, store).Runs[os.Getenv("DASHBOARD_INDEX_RECOVERY_TEST_RUN")]
		must(t, engine.accept(ctx, run.TaskKey, acceptance{Approve: true, RunID: run.ID, RunUpdated: &run.Updated, Handoff: "The owner approved the reviewed result."}))
		t.Fatal("approval finished before the crash point")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the reference-transaction fixture uses a POSIX shell")
	}
	engine, fixture, project, _, run, candidate := reviewWorkerFixture(t, "user", "pilot")
	runCycle(t, engine)
	reviewer := requireReviewTurn(t, engine, project, run)
	report := verifiedReview(candidate, "Reviewed the checkout.")
	report.ApprovalReason = "Owner sign-off is required."
	finishReview(t, fixture, reviewer, report, 0)
	runCycle(t, engine)
	assertProjectReviewHeld(t, engine, project, run, report.ApprovalReason, false)
	draft := filepath.Join(project.Path, "draft.txt")
	write(t, draft, "user's staged draft\n")
	gitMust(t, project.Path, "add", "--", "draft.txt")
	write(t, draft, "user's later draft\n")
	staged := gitMust(t, project.Path, "diff", "--cached", "--binary", "--", "draft.txt")
	unstaged := gitMust(t, project.Path, "diff", "--binary", "--", "draft.txt")

	control := t.TempDir()
	entered, release := filepath.Join(control, "committed"), filepath.Join(control, "release")
	hook := filepath.Join(project.Path, ".git", "hooks", "reference-transaction")
	must(t, os.WriteFile(hook, []byte(`#!/bin/sh
[ "$1" = committed ] || exit 0
while read -r old new ref; do
    if [ "$ref" = refs/heads/pilot ]; then
        : > "$DASHBOARD_INDEX_RECOVERY_TEST_ENTERED"
        while [ ! -f "$DASHBOARD_INDEX_RECOVERY_TEST_RELEASE" ]; do sleep 0.05; done
    fi
done
`), 0o700))
	gitMust(t, project.Path, "config", "core.hooksPath", filepath.Dir(hook))
	child := exec.Command(os.Args[0], "-test.run=^TestReviewRecoveryPublishesIndexAfterCommittedRef$", "-test.v")
	child.Env = append(os.Environ(),
		"DASHBOARD_INDEX_RECOVERY_TEST_STORE="+engine.store.dataDir, "DASHBOARD_INDEX_RECOVERY_TEST_SOCKET="+fixture.socketDir,
		"DASHBOARD_INDEX_RECOVERY_TEST_RUN="+run.ID, "DASHBOARD_INDEX_RECOVERY_TEST_ENTERED="+entered,
		"DASHBOARD_INDEX_RECOVERY_TEST_RELEASE="+release)
	var output bytes.Buffer
	child.Stdout, child.Stderr = &output, &output
	must(t, child.Start())
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	waited := false
	defer func() {
		_ = os.WriteFile(release, nil, 0o600)
		if !waited {
			_ = child.Process.Kill()
			<-done
		}
	}()
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		select {
		case err := <-done:
			waited = true
			t.Fatalf("approval exited before Git committed the ref: %v\n%s", err, &output)
		case <-timer.C:
			t.Fatal("Git did not reach the committed-ref hook")
		case <-time.After(25 * time.Millisecond):
		}
	}
	if gitMust(t, project.Path, "rev-parse", "HEAD") != candidate ||
		gitMust(t, project.Path, "diff", "--cached", "--name-only", "--", "tracked.txt") != "tracked.txt" {
		t.Fatal("the ref was not committed ahead of index publication")
	}
	if err := confirmAppliedIntegration(ctx, project, "pilot", project.Path, run.Base, candidate); err == nil || !strings.Contains(err.Error(), "still working") {
		t.Fatalf("recovery interfered with the live approval: %v", err)
	}
	must(t, child.Process.Kill())
	must(t, os.WriteFile(release, nil, 0o600))
	problem := <-done
	waited = true
	if problem == nil {
		t.Fatal("approval was not interrupted")
	}
	interrupted := readState(t, engine.store)
	if interrupted.Tasks[run.TaskKey].Status != Review || interrupted.Runs[run.ID].ReviewIntegration == nil {
		t.Fatal("the approval record did not survive the interruption")
	}
	// An editor can save work after Git has written the candidate files.
	write(t, filepath.Join(project.Path, "tracked.txt"), "user's post-crash edit\n")
	engine = fixture.restart(t, engine)
	engine.resolveProjectReviews(ctx)
	accepted, err := engine.Board(ctx, project.ID)
	must(t, err)
	recovered := accepted.Runs[run.ID]
	if accepted.Tasks[run.TaskKey].Status != Done || recovered.Integration != candidate || recovered.AcceptedAt == 0 ||
		recovered.ReviewIntegration != nil || recovered.Handoff != "The owner approved the reviewed result." {
		t.Fatalf("the runner did not finish the approved candidate: %s, %q", accepted.Tasks[run.TaskKey].Status, accepted.Blocked[run.TaskKey])
	}
	if _, err := os.Stat(filepath.Join(project.Path, ".git", "index.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the recovered approval left the index locked: %v", err)
	}
	if gitMust(t, project.Path, "diff", "--cached", "--name-only", "--", "tracked.txt") != "" ||
		gitMust(t, project.Path, "diff", "--cached", "--binary", "--", "draft.txt") != staged ||
		gitMust(t, project.Path, "diff", "--binary", "--", "draft.txt") != unstaged {
		t.Fatal("recovery failed to publish the prepared index or changed a user's staged or unstaged draft")
	}
	content, err := os.ReadFile(filepath.Join(project.Path, "tracked.txt"))
	must(t, err)
	if string(content) != "user's post-crash edit\n" {
		t.Fatal("publishing the recovered index overwrote a working file")
	}
	engine.resolveProjectReviews(ctx)
	again := readState(t, engine.store).Runs[run.ID]
	if again.AcceptedAt != recovered.AcceptedAt || len(again.ProjectReviews) != 1 || again.currentProjectReview().ID != reviewer.Turn.ID {
		t.Fatal("the restart accepted the review more than once")
	}
}

func TestReviewRecoveryClearsReceiptAfterLinkedIndexPublication(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	repo := project.Path
	base := gitMust(t, repo, "rev-parse", "HEAD")
	checkout := filepath.Join(root, "target")
	gitMust(t, repo, "worktree", "add", "-b", "pilot", checkout, base)
	commit := commitReviewFile(t, repo, "verified candidate\n")
	ref := "refs/heads/pilot"
	index, lock, err := lockIntegrationIndex(ctx, checkout)
	must(t, err)
	defer lock.Close()
	oldIndex, err := os.ReadFile(index)
	must(t, err)
	directory, err := os.MkdirTemp(filepath.Dir(index), integrationIndexPrefix)
	must(t, err)
	prepared := filepath.Join(directory, "index")
	must(t, os.WriteFile(prepared, oldIndex, 0o600))
	_, err = runGitWithIndex(ctx, checkout, prepared, "read-tree", "-m", "-u", base, commit)
	must(t, err)
	must(t, saveIntegrationIndexReceipt(lock, prepared, ref, base, commit, revisionOf(oldIndex)))
	gitMust(t, checkout, "update-ref", ref, commit, base)
	must(t, os.Rename(prepared, index))
	must(t, lock.Close())
	must(t, confirmAppliedIntegration(ctx, project, "pilot", checkout, base, commit))
	for _, path := range []string{index + ".lock", directory} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the published checkout retained recovery state at %q: %v", path, err)
		}
	}
	if gitMust(t, checkout, "status", "--porcelain") != "" || gitMust(t, checkout, "rev-parse", "HEAD") != commit {
		t.Fatal("finalizing the linked checkout disturbed the published result")
	}
}

func TestReviewRecoveryHoldsUnpublishedLegacyIndex(t *testing.T) {
	ctx := context.Background()
	engine, _, project, _, run, candidate := reviewWorkerFixture(t, "user", "pilot")
	report := verifiedReview(candidate, "Checked the worker result.")
	recordCheckedFixtureResult(t, engine, run, projectReviewManual, report)
	must(t, engine.store.Change(ctx, func(state *State) error {
		stored := state.Runs[run.ID]
		stored.ReviewIntegration = &reviewIntegration{ReviewID: stored.currentProjectReview().ID, Branch: "pilot", Commit: candidate,
			UserApproved: true, Handoff: report.Handoff}
		return nil
	}))
	gitMust(t, project.Path, "update-ref", "refs/heads/pilot", candidate, run.Base)
	lock := filepath.Join(project.Path, ".git", "index.lock")
	const foreign = "an index lock without a runner receipt"
	write(t, lock, foreign)
	checkHold := func(reason string) {
		t.Helper()
		engine.resolveProjectReviews(ctx)
		board, err := engine.Board(ctx, project.ID)
		must(t, err)
		if board.Tasks[run.TaskKey].Status != Review || board.ReviewStage[run.TaskKey] != "decision" ||
			!strings.Contains(board.Blocked[run.TaskKey], reason) || board.Runs[run.ID].ReviewIntegration == nil {
			t.Fatalf("expected recovery to keep the approved result in Review for %q: %+v", reason, board.Blocked)
		}
	}
	checkHold("holding index.lock")
	contents, err := os.ReadFile(lock)
	must(t, err)
	if string(contents) != foreign {
		t.Fatal("recovery changed a Git lock it did not own")
	}
	must(t, os.Remove(lock))
	checkHold("staged changes at \"tracked.txt\"")
	gitMust(t, project.Path, "read-tree", "-m", "-u", run.Base, candidate)
	engine.resolveProjectReviews(ctx)
	if state := readState(t, engine.store); state.Tasks[run.TaskKey].Status != Done || state.Runs[run.ID].Handoff != report.Handoff {
		t.Fatal("the confirmed checkout did not recover the accepted legacy result")
	}
}
