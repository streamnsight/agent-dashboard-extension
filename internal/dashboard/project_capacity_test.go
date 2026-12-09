// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const projectLimitMessage = "Project agent limit reached"

func syncAgentLimits(t *testing.T, engine *Engine, limit int, folders ...projectPreferenceUpdate) {
	t.Helper()
	requireReview := true
	must(t, engine.syncReviewPolicy(context.Background(), reviewPolicyUpdate{
		ReviewDefault: &requireReview, ProjectAgentLimitDefault: &limit,
		ReviewWorkspace: "file:///test.code-workspace", ReviewFolders: folders,
	}))
}

func TestProjectAgentLimitsShareCapacityAndFollowSettings(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	first := registerTestProject(t, store, filepath.Join(root, "first"), CodexAgent)
	second := registerTestProject(t, store, filepath.Join(root, "second"), CodexAgent)
	engine, codex, _ := simulatedEngine(store)
	firstLimit, secondLimit := 2, 1
	applyLimits := func(override *int) {
		syncAgentLimits(t, engine, 2,
			projectPreferenceUpdate{Path: first.Path, AgentLimitWorkspace: override},
			projectPreferenceUpdate{Path: second.Path, AgentLimitFolder: &secondLimit})
	}
	applyLimits(&firstLimit)
	saveCoordinationPlan(t, store, first, "ONE-01", "ONE-02", "ONE-03", "ONE-04")
	saveCoordinationPlan(t, store, second, "TWO-01", "TWO-02")
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 3}))

	board := func() Board {
		t.Helper()
		runCycle(t, engine)
		value, err := engine.Board(ctx, "")
		must(t, err)
		return value
	}
	firstKey := func(id string) string { return projectTaskKey(first.ID, id) }
	secondQueued := projectTaskKey(second.ID, "TWO-02")
	state := board()
	if state.Running != 3 || state.Available != 0 || state.Tasks[firstKey("ONE-01")].Status != InProgress ||
		state.Tasks[firstKey("ONE-02")].Status != InProgress || state.Tasks[projectTaskKey(second.ID, "TWO-01")].Status != InProgress ||
		!strings.Contains(state.Blocked[firstKey("ONE-03")], "2 of 2") || !strings.Contains(state.Blocked[secondQueued], "1 of 1") {
		t.Fatalf("the two project caps did not divide the shared capacity: %+v", state.Blocked)
	}
	finish := func(id string) {
		codex.status(state.Runs[state.Tasks[firstKey(id)].RunID].SessionID, SessionDone)
	}
	firstLimit = 1
	applyLimits(&firstLimit)
	state = board()
	if state.Running != 3 || !strings.Contains(state.Blocked[firstKey("ONE-03")], "2 of 1") {
		t.Fatalf("lowering the cap affected active workers or failed to hold the next task: %+v", state.Blocked)
	}
	finish("ONE-01")
	state = board()
	if state.Available != 1 || state.Tasks[firstKey("ONE-03")].RunID != "" {
		t.Fatal("a worker started while its project was still at the lowered cap")
	}
	finish("ONE-02")
	state = board()
	if state.Tasks[firstKey("ONE-03")].Status != InProgress || state.Tasks[firstKey("ONE-04")].RunID != "" {
		t.Fatal("the lowered cap did not admit exactly one worker after the active workers finished")
	}
	applyLimits(nil)
	state = board()
	if state.Tasks[firstKey("ONE-04")].Status != InProgress || state.Available != 0 ||
		state.Projects[first.ID].AgentLimit.Workspace != nil || state.Projects[first.ID].AgentLimit.WorkspacePath != "" {
		t.Fatal("clearing the workspace override did not restore the User default")
	}
	secondLimit = 0
	applyLimits(nil)
	state = board()
	if state.Tasks[secondQueued].RunID != "" || state.Blocked[secondQueued] != "Ready · waiting for a slot" {
		t.Fatalf("the shared cap did not hold a project with its own limit disabled: %q", state.Blocked[secondQueued])
	}
	finish("ONE-03")
	if state = board(); state.Tasks[secondQueued].Status != InProgress || state.Running != 3 {
		t.Fatal("the second project did not receive the shared slot released by the first project")
	}
}

func TestProjectAgentLimitSerializesConcurrentClaims(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning := coordinationFixture(t, 4)
	syncAgentLimits(t, engine, 2)
	ids := []string{"APP-01", "APP-02", "APP-04", "APP-05"}
	saveCoordinationPlan(t, engine.store, project, ids...)
	runCycle(t, engine)
	turn := readState(t, engine.store).Projects[project.ID].coordinationTurn()
	if turn == nil || turn.Limit != 2 {
		t.Fatalf("the Planning Chat offer exceeded the project cap: %+v", turn)
	}

	// Lower the cap after the offer has been sent. Concurrent claims must use
	// the current limit and account for a claim that has yet to start.
	syncAgentLimits(t, engine, 1)
	receipts := make([]assignmentReceipt, len(ids))
	var claims sync.WaitGroup
	for i, id := range ids {
		claims.Add(1)
		go func() {
			defer claims.Done()
			receipt, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, id)
			if err != nil {
				t.Error(err)
			}
			receipts[i] = receipt
		}()
	}
	claims.Wait()
	winner := -1
	for i, receipt := range receipts {
		if receipt.RunID != "" {
			if winner != -1 {
				t.Fatalf("more than one worker reserved a project slot: %+v", receipts)
			}
			winner = i
		} else if !strings.Contains(receipt.Status, projectLimitMessage) {
			t.Fatalf("the rejected claim did not explain the project limit: %+v", receipt)
		}
	}
	if winner == -1 {
		t.Fatal("no worker reserved the project slot")
	}
	assigned := receipts[winner].RunID
	replayed, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, ids[winner])
	must(t, err)
	if replayed.RunID != assigned {
		t.Fatal("retrying a successful claim did not return the original worker")
	}
	fixture.finish(t, planning.ID, "Assigned a worker.", 0)
	runCycle(t, engine)
	state := readState(t, engine.store)
	if len(state.Runs) != 1 || state.Runs[assigned].Phase != phaseActive || len(fixture.prompts(planning.ID)) != 1 {
		t.Fatal("the reserved worker did not start or the full project was offered more work")
	}
	fixture.finish(t, state.Runs[assigned].SessionID, "Worker finished.", 0)
	runCycle(t, engine)
	worker := state.Runs[assigned]
	review := verifiedReview(worker.Base, "Verified the checkout.")
	review.Deliverable = "Verified the fixture at its starting commit."
	finishReview(t, fixture, requireReviewTurn(t, engine, project, worker), review, 0)
	runCycle(t, engine)
	turn = readState(t, engine.store).Projects[project.ID].coordinationTurn()
	if turn == nil || turn.Limit != 1 || len(fixture.prompts(planning.ID)) != 2 {
		t.Fatal("the next assignments were not offered when the project slot opened")
	}
}

func TestProjectAgentLimitHoldsResumeUntilOtherWorkerFinishes(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _ := coordinationFixture(t, 3)
	must(t, engine.store.Change(ctx, func(state *State) error {
		state.Projects[project.ID].PlanningSession = ""
		return nil
	}))
	saveCoordinationPlan(t, engine.store, project, "APP-01", "APP-02")
	runCycle(t, engine)
	state := readState(t, engine.store)
	first := state.Runs[state.Tasks[projectTaskKey(project.ID, "APP-01")].RunID]
	second := state.Runs[state.Tasks[projectTaskKey(project.ID, "APP-02")].RunID]
	fixture.setStatus(second.SessionID, "active", "waitingOnUserInput")
	engine.reconcile(ctx)
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	runCycle(t, engine)
	syncAgentLimits(t, engine, 1)
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if board.Runs[first.ID].Phase != phasePaused || !strings.Contains(board.Blocked[first.TaskKey], projectLimitMessage) ||
		len(fixture.prompts(first.SessionID)) != 1 || board.Available == 0 {
		t.Fatalf("the resume should wait for a project slot while shared slots are open: %+v", board.Blocked)
	}
	fixture.finish(t, second.SessionID, "Worker finished after receiving input.", 0)
	runCycle(t, engine)
	review := verifiedReview(second.Base, "Verified the checkout.")
	review.Deliverable = "Verified the fixture at its starting commit."
	finishReview(t, fixture, requireReviewTurn(t, engine, project, second), review, 0)
	runCycle(t, engine)
	runCycle(t, engine)
	board, err = engine.Board(ctx, project.ID)
	must(t, err)
	if board.Runs[first.ID].Phase != phaseActive || len(fixture.prompts(first.SessionID)) != 2 {
		t.Fatal("the runner did not resume the original worker when its project slot opened")
	}
}

func TestProjectAgentLimitRecheckedBeforeRepair(t *testing.T) {
	ctx := context.Background()
	engine, agent, _, project, run, _ := approvalRepairFixture(t)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+
		taskMarkdown("FIX-01", "none", CodexAgent)+taskMarkdown("FIX-02", "FIX-01", CodexAgent)+taskMarkdown("FIX-03", "none", CodexAgent))
	publishTestPlan(t, engine.store, project)
	syncAgentLimits(t, engine, 2)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 3}))
	runCycle(t, engine)
	_, _, review := conflictFixture(t, agent, engine, project, run)
	requestRepair(t, engine, run, review)
	agent.beforeSend = func() { syncAgentLimits(t, engine, 1) }
	runCycle(t, engine)
	agent.beforeSend = nil
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if agent.textTurns != 0 || !strings.Contains(board.Blocked[run.TaskKey], projectLimitMessage) || board.Available == 0 {
		t.Fatalf("the repair bypassed the lowered project cap: %+v", board.Blocked)
	}
	other := board.Runs[board.Tasks[projectTaskKey(project.ID, "FIX-03")].RunID]
	agent.status(other.SessionID, SessionDone)
	runCycle(t, engine)
	if agent.textTurns != 1 || agent.replied != run.SessionID {
		t.Fatal("the repair did not resume in the original session when its project slot opened")
	}
}
