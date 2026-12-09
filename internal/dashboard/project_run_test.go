// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestProjectRunStateDefaultsAndUpgrade(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	legacy := registerTestProject(t, store, filepath.Join(root, "legacy"), CodexAgent)
	var payload []byte
	must(t, store.db.QueryRow("SELECT payload FROM dashboard_state WHERE id = 1").Scan(&payload))
	old := bytes.ReplaceAll(payload, []byte(`"paused":false,`), nil)
	if bytes.Equal(old, payload) {
		t.Fatal("fixture did not remove the run state from the legacy project")
	}
	_, err := store.db.Exec("UPDATE dashboard_state SET payload = ? WHERE id = 1", old)
	must(t, err)
	directory := filepath.Join(root, "new")
	must(t, os.Mkdir(directory, 0o700))
	project, err := store.Register(ctx, directory, ClaudeAgent)
	must(t, err)
	if !project.Paused || readState(t, store).Projects[legacy.ID].Paused {
		t.Fatal("new projects should start paused and existing projects should remain enabled")
	}
	must(t, NewEngine(store, ProviderConfig{}).SetProjectPaused(ctx, project.ID, false))
	registered, err := store.Register(ctx, directory, ClaudeAgent)
	must(t, err)
	if registered.ID != project.ID || registered.Paused {
		t.Fatalf("registration reset the saved run state: %+v", registered)
	}
}

func TestLegacyDispatchMigratesBeforeScheduling(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run("legacy dispatch="+strconv.FormatBool(enabled), func(t *testing.T) {
			ctx := context.Background()
			store, root := testStore(t)
			first := registerTestProject(t, store, filepath.Join(root, "first"), CodexAgent)
			second := registerTestProject(t, store, filepath.Join(root, "second"), CodexAgent)
			engine, _, _ := simulatedEngine(store)
			for _, project := range []Project{first, second} {
				write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex"))
				publishTestPlan(t, store, project)
			}
			// With legacy dispatch on, preserve the second project's explicit pause.
			must(t, engine.SetProjectPaused(ctx, second.ID, enabled))
			limit, consent := int64(100), false
			must(t, engine.Settings(ctx, Settings{MaxConcurrent: 2, TokenLimit: &limit, AllowCodexWorkspaceCredits: &consent}))
			var payload []byte
			must(t, store.db.QueryRow("SELECT payload FROM dashboard_state WHERE id = 1").Scan(&payload))
			legacy := bytes.Replace(payload, []byte(`"settings":{`),
				[]byte(`"settings":{"dispatchEnabled":`+strconv.FormatBool(enabled)+`,`), 1)
			if bytes.Equal(legacy, payload) {
				t.Fatal("fixture did not add the legacy dispatch flag")
			}
			_, err := store.db.Exec("UPDATE dashboard_state SET payload = ? WHERE id = 1", legacy)
			must(t, err)
			must(t, store.Close())
			upgraded, err := OpenStore(store.dataDir)
			must(t, err)
			t.Cleanup(func() { _ = upgraded.Close() })
			must(t, upgraded.db.QueryRow("SELECT payload FROM dashboard_state WHERE id = 1").Scan(&payload))
			if bytes.Contains(payload, []byte(`"dispatchEnabled"`)) {
				t.Fatal("startup did not persist the migration")
			}

			engine, codex, _ := simulatedEngine(upgraded)
			runCycle(t, engine)
			board, err := engine.Board(ctx, "")
			must(t, err)
			if board.Projects[first.ID].Paused == enabled || !board.Projects[second.ID].Paused ||
				board.Settings.MaxConcurrent != 2 || board.Settings.TokenLimit == nil || *board.Settings.TokenLimit != limit ||
				board.Settings.AllowCodexWorkspaceCredits == nil || *board.Settings.AllowCodexWorkspaceCredits {
				t.Fatalf("migration changed the effective dispatch or saved settings: %+v", board.Settings)
			}
			if !enabled {
				if codex.starts != 0 || len(board.Runs) != 0 {
					t.Fatal("upgrading with legacy dispatch off started work")
				}
				must(t, engine.SetProjectPaused(ctx, first.ID, false))
				runCycle(t, engine)
			}
			state := readState(t, upgraded)
			if codex.starts != 1 || state.Tasks[projectTaskKey(first.ID, "APP-01")].Status != InProgress ||
				state.Tasks[projectTaskKey(second.ID, "APP-01")].RunID != "" {
				t.Fatal("the running project did not dispatch independently")
			}
			must(t, upgraded.Close())
			reopened, err := OpenStore(store.dataDir)
			must(t, err)
			defer reopened.Close()
			projects := readState(t, reopened).Projects
			if projects[first.ID].Paused || !projects[second.ID].Paused {
				t.Fatal("the migrated project states did not survive restart")
			}
		})
	}
}

func TestProjectPauseSharesCapacityAndResumesOriginalCodexSession(t *testing.T) {
	ctx := context.Background()
	engine, fixture, first, _ := coordinationFixture(t, 1)
	second := registerTestProject(t, engine.store, filepath.Join(filepath.Dir(first.Path), "another project"), CodexAgent)
	must(t, engine.store.Change(ctx, func(state *State) error {
		state.Projects[first.ID].PlanningSession = ""
		return nil
	}))
	saveCoordinationPlan(t, engine.store, first, "APP-01")
	runCycle(t, engine)
	firstKey, secondKey := projectTaskKey(first.ID, "APP-01"), projectTaskKey(second.ID, "APP-02")
	board, err := engine.Board(ctx, "")
	must(t, err)
	original := *board.Runs[board.Tasks[firstKey].RunID]
	write(t, filepath.Join(original.Worktree, "tracked.txt"), "in-progress work\n")
	saveCoordinationPlan(t, engine.store, second, "APP-02")
	must(t, engine.SetProjectPaused(ctx, first.ID, true))
	fixture.mu.Lock()
	fixture.delayInterrupt = true
	fixture.mu.Unlock()
	runCycle(t, engine)
	board, err = engine.Board(ctx, "")
	must(t, err)
	if fixture.interrupts() != 1 || board.Available != 0 || board.Tasks[secondKey].RunID != "" ||
		!strings.Contains(board.ProjectPausing[first.ID], "confirm") {
		t.Fatalf("the shared slot should wait for provider confirmation: %+v, %d interrupts", board.ProjectPausing, fixture.interrupts())
	}
	fixture.mu.Lock()
	interruptFixtureTurn(fixture.threads[original.SessionID])
	fixture.threads[original.SessionID].Status.Type = "notLoaded"
	fixture.mu.Unlock()
	engine = fixture.restart(t, engine)
	runCycle(t, engine)
	board, err = engine.Board(ctx, "")
	must(t, err)
	if !board.Projects[first.ID].Paused || board.Blocked[firstKey] != projectPausedReason ||
		board.Runs[original.ID].Phase != phasePaused || board.Tasks[secondKey].Status != InProgress {
		t.Fatalf("restart lost the pause or did not free the shared slot: %+v", board.Blocked)
	}
	secondRun := board.Runs[board.Tasks[secondKey].RunID]
	if len(fixture.prompts(original.SessionID)) != 1 {
		t.Fatal("the interrupted task started again while paused")
	}

	var toggles sync.WaitGroup
	for i := range 10 {
		toggles.Add(1)
		go func() {
			defer toggles.Done()
			if err := engine.SetProjectPaused(ctx, first.ID, i%2 == 0); err != nil {
				t.Error(err)
			}
			engine.dispatch(ctx)
		}()
	}
	toggles.Wait()
	must(t, engine.SetProjectPaused(ctx, first.ID, false))
	runCycle(t, engine)
	if len(fixture.prompts(original.SessionID)) != 1 {
		t.Fatal("resume bypassed the other project's occupied slot")
	}
	fixture.finish(t, secondRun.SessionID, "Other project finished.", 0)
	runCycle(t, engine)
	review := verifiedReview(secondRun.Base, "Verified the checkout.")
	review.Deliverable = "Verified the fixture at its starting commit."
	finishReview(t, fixture, requireReviewTurn(t, engine, second, secondRun), review, 0)
	runCycle(t, engine)
	runCycle(t, engine)
	board, err = engine.Board(ctx, "")
	must(t, err)
	current := board.Runs[board.Tasks[firstKey].RunID]
	content, err := os.ReadFile(filepath.Join(current.Worktree, "tracked.txt"))
	must(t, err)
	if current.ID != original.ID || current.SessionID != original.SessionID || current.Branch != original.Branch ||
		current.Worktree != original.Worktree || string(content) != "in-progress work\n" ||
		len(board.Runs) != 2 || len(fixture.prompts(original.SessionID)) != 2 || current.Phase != phaseActive {
		t.Fatalf("resume lost its original claim, session, or checkout: %+v", current)
	}
	fixture.finish(t, original.SessionID, "Resumed project finished.", 0)
	runCycle(t, engine)
	if readState(t, engine.store).Tasks[firstKey].Status != Review {
		t.Fatal("the resumed session did not reach review")
	}
}

func TestProjectPausePreservesCodexInputAndClaudeTurn(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _ := coordinationFixture(t, 1)
	must(t, engine.store.Change(ctx, func(state *State) error {
		state.Projects[project.ID].PlanningSession = ""
		return nil
	}))
	saveCoordinationPlan(t, engine.store, project, "APP-01")
	runCycle(t, engine)
	key := projectTaskKey(project.ID, "APP-01")
	state := readState(t, engine.store)
	run := state.Runs[state.Tasks[key].RunID]
	fixture.setStatus(run.SessionID, "active", "waitingOnUserInput")
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if fixture.interrupts() != 0 || board.Tasks[key].ReviewKind != "input" || board.Waiting != 1 ||
		!strings.Contains(board.Tasks[key].Reason, "Waiting for Codex input") {
		t.Fatalf("project pause changed the native request: %+v", board.Tasks[key])
	}

	store, root := testStore(t)
	claudeProject := registerTestProject(t, store, filepath.Join(root, "claude project"), ClaudeAgent)
	write(t, filepath.Join(claudeProject.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "claude"))
	publishTestPlan(t, store, claudeProject)
	claudeEngine, _, claude := simulatedEngine(store)
	must(t, claudeEngine.Settings(ctx, Settings{MaxConcurrent: 1}))
	runCycle(t, claudeEngine)
	key = projectTaskKey(claudeProject.ID, "APP-01")
	state = readState(t, store)
	run = state.Runs[state.Tasks[key].RunID]
	must(t, claudeEngine.SetProjectPaused(ctx, claudeProject.ID, true))
	runCycle(t, claudeEngine)
	board, err = claudeEngine.Board(ctx, claudeProject.ID)
	must(t, err)
	if board.Available != 0 || !strings.Contains(board.ProjectPausing[claudeProject.ID], "finishing its current turn") {
		t.Fatalf("the Claude turn released its slot early: %+v", board.ProjectPausing)
	}
	claude.status(run.SessionID, SessionDone)
	runCycle(t, claudeEngine)
	board, err = claudeEngine.Board(ctx, claudeProject.ID)
	must(t, err)
	if board.Available != 1 || board.ProjectPausing[claudeProject.ID] != "" || board.Tasks[key].Status != Review {
		t.Fatal("the completed Claude turn did not release its slot")
	}
	must(t, claudeEngine.SetProjectPaused(ctx, claudeProject.ID, false))
	runCycle(t, claudeEngine)
	if claude.starts != 1 || readState(t, store).Tasks[key].RunID != run.ID {
		t.Fatal("running the project restarted a completed Claude turn")
	}
}
