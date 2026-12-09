// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestApproveIntegratesParallelWorktrees(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+
		taskMarkdown("APP-01", "none", "codex")+taskMarkdown("APP-02", "none", "codex"))
	publishTestPlan(t, store, project)
	engine, codex, _ := simulatedEngine(store)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 3}))
	runCycle(t, engine)
	state := readState(t, store)
	key := func(id string) string { return projectTaskKey(project.ID, id) }
	first, second := state.Runs[state.Tasks[key("APP-01")].RunID], state.Runs[state.Tasks[key("APP-02")].RunID]
	for i, run := range []*Run{first, second} {
		filename := []string{"tracked.txt", "new.txt"}[i]
		write(t, filepath.Join(run.Worktree, filename), run.Spec.ID+" reviewed\n")
		gitMust(t, run.Worktree, "add", "--", filename)
		gitMust(t, run.Worktree, "commit", "-m", run.Spec.ID)
		codex.status(run.SessionID, SessionDone)
	}
	runCycle(t, engine)
	for _, run := range []*Run{first, second} {
		recordCheckedFixtureResult(t, engine, run, projectReviewManual, verifiedReview(gitMust(t, run.Worktree, "rev-parse", "HEAD"), "Verified the changes."))
	}
	gitMust(t, project.Path, "switch", "-c", "draft")
	approve := acceptance{Approve: true, RunID: first.ID, Handoff: "Verified the first update."}
	must(t, engine.accept(ctx, key("APP-01"), approve))
	if gitMust(t, project.Path, "branch", "--show-current") != "draft" {
		t.Fatal("approval switched the project window's checkout")
	}
	gitMust(t, project.Path, "switch", project.IntegrationBranch)
	draft := filepath.Join(project.Path, "notes.txt")
	write(t, draft, "user's uncommitted draft\n")
	must(t, engine.accept(ctx, key("APP-02"), acceptance{Approve: true, RunID: second.ID}))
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
