// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestProjectCompletionPreservesHistoryAcrossDiscoveryAndRestart(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "finished project"), ClaudeAgent)
	other := registerTestProject(t, store, filepath.Join(root, "running project"), ClaudeAgent)
	engine, codex, claude := simulatedEngine(store)
	const doneID, queuedID, otherID = "APP-01", "APP-02", "TOOL-01"
	doneKey, queuedKey := projectTaskKey(project.ID, doneID), projectTaskKey(project.ID, queuedID)
	otherKey := projectTaskKey(other.ID, otherID)
	planFile := filepath.Join(project.Path, "PLAN.md")
	plan := "## Tasks\n" + taskMarkdown(doneID, "none", ClaudeAgent)
	write(t, planFile, plan)
	publishTestPlan(t, store, project)
	planning, err := engine.Planning(ctx, project.ID, ClaudeAgent, "", "", false)
	must(t, err)
	must(t, store.ConfigureCodexReviewer(ctx, project.ID, "user"))
	review, limit := true, 2
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &review, ProjectAgentLimitDefault: &limit,
		ReviewFolders: []projectPreferenceUpdate{{Path: project.Path, Folder: &review, AgentLimitFolder: &limit}}}))
	runCycle(t, engine)
	state := readState(t, store)
	run := state.Runs[state.Tasks[doneKey].RunID]
	write(t, filepath.Join(run.Worktree, "tracked.txt"), "accepted project result\n")
	gitMust(t, run.Worktree, "commit", "-am", "Finish project work")
	claude.status(run.SessionID, SessionDone)
	runCycle(t, engine)
	const handoff = "Updated the project file and checked the result."
	commit := gitMust(t, run.Worktree, "rev-parse", "HEAD")
	recordCheckedFixtureResult(t, engine, run, projectReviewManual, verifiedReview(commit, handoff))
	must(t, engine.accept(ctx, doneKey, acceptance{Approve: true, RunID: run.ID, Handoff: handoff}))
	plan += taskMarkdown(queuedID, doneID, ClaudeAgent)
	write(t, planFile, plan)
	publishTestPlan(t, store, project)
	write(t, filepath.Join(other.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown(otherID, "none", ClaudeAgent))
	publishTestPlan(t, store, other)
	before := readState(t, store)
	if before.Tasks[doneKey].Status != Done || before.Runs[run.ID].AcceptedAt == 0 || before.Projects[project.ID].Paused {
		t.Fatal("the fixture needs a running project with an accepted result")
	}
	completed, err := engine.SetProjectCompleted(ctx, project.ID, true)
	must(t, err)
	if !completed.Completed || !completed.Paused || completed.HoldNewStarts {
		t.Fatalf("completion did not use the normal project pause: %+v", completed)
	}
	if err := engine.SetProjectPaused(ctx, project.ID, false); !errors.Is(err, errProjectCompleted) {
		t.Fatalf("Run could resume a completed project: %v", err)
	}
	if _, err := store.Publish(ctx, project.ID, completed.Revision, true); !errors.Is(err, errProjectCompleted) {
		t.Fatalf("Publish and Start Working could resume a completed project: %v", err)
	}
	if _, err := store.Register(ctx, project.Path, CodexAgent); !errors.Is(err, errProjectCompleted) {
		t.Fatalf("ordinary registration could bypass restoration: %v", err)
	}
	checkHidden := func() {
		t.Helper()
		board, err := engine.Board(ctx, "")
		must(t, err)
		if len(board.Projects) != 1 || board.Projects[other.ID] == nil || board.Projects[other.ID].Paused ||
			len(board.Tasks) != 1 || board.Tasks[otherKey] == nil || board.Tasks[otherKey].Status != InProgress || len(board.Plans) != 1 {
			t.Fatalf("expected only the other running project's lane, card, and plan: %v / %v / %v", board.Projects, board.Tasks, board.Plans)
		}
	}
	runCycle(t, engine)
	checkHidden()
	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	engine = &Engine{store: reopened, providers: map[string]Provider{CodexAgent: codex, ClaudeAgent: claude}, notify: make(chan struct{}, 1)}
	claude.add(Session{ID: "external-after-restart", Agent: ClaudeAgent, Title: "Discovered in completed project",
		CWD: project.Path, Status: SessionActive, Updated: nowMillis()})
	runCycle(t, engine)
	checkHidden()
	state = readState(t, reopened)
	matched := resolveProject(ctx, state, project.Path)
	if matched == nil || matched.ID != project.ID || !matched.Completed || !matched.Paused || claude.starts != 2 {
		t.Fatalf("restart lost the completed folder or started new work: project=%+v, starts=%d", matched, claude.starts)
	}
	const discovered = "external:claude:external-after-restart"
	if task := state.Tasks[discovered]; task == nil || task.ProjectID != project.ID {
		t.Fatalf("discovery did not keep the completed project's session with its folder: %+v", task)
	}
	_, err = engine.SetProjectCompleted(ctx, matched.ID, false)
	must(t, err)
	runCycle(t, engine)
	board, err := engine.Board(ctx, "")
	must(t, err)
	want := *before.Projects[project.ID]
	want.Paused = true
	if len(board.Projects) != 2 || !reflect.DeepEqual(board.Projects[project.ID], &want) ||
		!reflect.DeepEqual(board.Tasks[doneKey], before.Tasks[doneKey]) || !reflect.DeepEqual(board.Runs[run.ID], before.Runs[run.ID]) ||
		!reflect.DeepEqual(board.Tasks[queuedKey], before.Tasks[queuedKey]) || board.Blocked[queuedKey] != projectPausedReason || claude.starts != 2 {
		t.Fatalf("restoration did not retain the project, cards, and accepted run in the paused state: %+v", board.Projects[project.ID])
	}
	restored, err := engine.Planning(ctx, project.ID, "", "", "", false)
	must(t, err)
	if restored.ID != planning.ID || board.Tasks[discovered].ProjectID != project.ID {
		t.Fatal("restoration lost the planning chat or newly discovered history")
	}
	for filename, expected := range map[string]string{planFile: plan, filepath.Join(project.Path, "tracked.txt"): "accepted project result\n"} {
		content, err := os.ReadFile(filename)
		must(t, err)
		if string(content) != expected {
			t.Fatalf("completion or restoration changed %s: %s", filename, content)
		}
	}
}
