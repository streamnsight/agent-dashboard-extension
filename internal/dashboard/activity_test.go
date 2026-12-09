// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestBoardScopesProjectActivity(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	first := registerTestProject(t, store, filepath.Join(root, "site"), CodexAgent)
	second := registerTestProject(t, store, filepath.Join(root, "tool"), CodexAgent)
	engine, codex, claude := simulatedEngine(store)
	write(t, filepath.Join(first.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("SITE-01", "none", CodexAgent))
	publishTestPlan(t, store, first)
	planning, err := engine.Planning(ctx, second.ID, ClaudeAgent, "", "", false)
	must(t, err)
	planning.Status = SessionWaiting
	claude.add(planning)
	claude.add(Session{ID: "outside", Agent: ClaudeAgent, CWD: root, Title: "Unassigned session", Status: SessionActive})
	settings := Settings{MaxConcurrent: 2, DispatchEnabled: true}
	must(t, engine.Settings(ctx, settings))
	runCycle(t, engine)
	state := readState(t, store)
	worker := state.Runs[state.Tasks[projectTaskKey(first.ID, "SITE-01")].RunID]
	if worker == nil || worker.Phase != phaseActive || worker.Worktree == first.Path {
		t.Fatalf("the first project did not start a managed worker in a separate worktree: %+v", worker)
	}

	write(t, filepath.Join(second.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("TOOL-01", "none", CodexAgent))
	publishTestPlan(t, store, second)
	runCycle(t, engine)
	check := func(projectID string, running, waiting, ready, available int) Board {
		t.Helper()
		board, err := engine.Board(ctx, projectID)
		must(t, err)
		if board.Running != running || board.Waiting != waiting || board.Ready != ready || board.Available != available {
			t.Fatalf("board %q has activity (active=%d, waiting=%d, ready=%d, available=%d), want (%d, %d, %d, %d)",
				projectID, board.Running, board.Waiting, board.Ready, board.Available, running, waiting, ready, available)
		}
		return board
	}
	check(first.ID, 1, 0, 0, 0)
	tool := check(second.ID, 0, 1, 1, 0)
	check("", 2, 1, 1, 0)
	key := projectTaskKey(second.ID, "TOOL-01")
	if tool.Blocked[key] != "Ready · waiting for a slot" || tool.Tasks[key].RunID != "" {
		t.Fatal("the first project and unassigned session should use both shared slots")
	}

	limit := int64(100)
	settings.TokenLimit = &limit
	must(t, engine.Settings(ctx, settings))
	must(t, store.Change(ctx, func(state *State) error {
		state.addBudgetTokens(limit)
		return nil
	}))
	codex.status(worker.SessionID, SessionWaiting)
	claude.status(planning.ID, SessionIdle)
	runCycle(t, engine)
	check(first.ID, 0, 1, 0, 1)
	tool = check(second.ID, 0, 0, 0, 1)
	check("", 1, 1, 0, 1)
	if tool.Blocked[key] != tokenLimitReached || tool.BudgetTokensUsed != limit || tool.Tasks[key].RunID != "" {
		t.Fatal("the shared token limit should hold the second project's task even with a free slot")
	}

	codex.status(worker.SessionID, SessionActive)
	claude.status("outside", SessionDone)
	runCycle(t, engine)
	check(first.ID, 1, 0, 0, 1)
	check(second.ID, 0, 0, 0, 1)
	check("", 1, 0, 0, 1)
	codex.status(worker.SessionID, SessionDone)
	runCycle(t, engine)
	check(first.ID, 0, 0, 0, 2)
	check(second.ID, 0, 0, 0, 2)
	check("", 0, 0, 0, 2)
}

func TestProjectActivityUsesRecordedOwnershipAndReservations(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	first := registerTestProject(t, store, filepath.Join(root, "site"), CodexAgent)
	second := registerTestProject(t, store, filepath.Join(root, "tool"), CodexAgent)
	checkout := filepath.Join(store.dataDir, "worktrees", "site")
	must(t, os.MkdirAll(filepath.Join(checkout, "docs"), 0o700))
	engine, _, _ := simulatedEngine(store)
	must(t, store.Change(ctx, func(state *State) error {
		worker := &Run{ID: "worker", Agent: CodexAgent, SessionID: "working", Worktree: checkout, Phase: phaseStarting}
		start := &Run{ID: "start", Agent: CodexAgent, Phase: phasePreparing}
		for _, run := range []*Run{worker, start} {
			run.TaskKey = projectTaskKey(first.ID, run.ID)
			state.Runs[run.ID] = run
			state.Tasks[run.TaskKey] = &Task{Key: run.TaskKey, ProjectID: first.ID, RunID: run.ID, Status: InProgress}
		}
		project := state.Projects[second.ID]
		project.PlanningAgent, project.PlanningSession = CodexAgent, "planning"
		project.Coordination = &projectCoordination{Turn: &coordinationTurn{SessionID: "planning"}}
		for _, session := range []*Session{
			{ID: "working", Agent: CodexAgent, CWD: second.Path, Status: SessionActive},
			{ID: "working", Agent: ClaudeAgent, CWD: filepath.Join(checkout, "docs"), Status: SessionActive},
			{ID: "planning", Agent: CodexAgent, CWD: first.Path, Status: SessionActive, Input: &codexInput{Blocking: true, Question: "Approve?"}},
		} {
			state.Sessions[sessionKey(session.Agent, session.ID)] = session
		}
		return nil
	}))
	for _, check := range []struct {
		id               string
		running, waiting int
	}{
		{first.ID, 3, 0}, {second.ID, 0, 1}, {"", 3, 1},
	} {
		board, err := engine.Board(ctx, check.id)
		must(t, err)
		if board.Running != check.running || board.Waiting != check.waiting || board.Available != 1 {
			t.Fatalf("board %q has active=%d waiting=%d available=%d, want active=%d waiting=%d available=1",
				check.id, board.Running, board.Waiting, board.Available, check.running, check.waiting)
		}
	}
}
