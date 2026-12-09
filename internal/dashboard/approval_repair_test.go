// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

type repairFixtureAgent struct {
	*simulator
	reply       Reply
	textTurns   int
	beforeSend  func()
	loseReceipt bool
	dropTurn    bool
}

func (a *repairFixtureAgent) Reply(ctx context.Context, session Session, reply Reply) error {
	if a.beforeSend != nil {
		a.beforeSend()
	}
	if reply.beforeTurn != nil {
		if err := reply.beforeTurn(); err != nil {
			return err
		}
	}
	if a.dropTurn {
		return errors.New("connection lost before the fixture recorded the turn")
	}
	if reply.Text != "" {
		a.reply = reply
		a.textTurns++
	}
	if err := a.simulator.Reply(ctx, session, reply); err != nil {
		return err
	}
	if a.loseReceipt {
		return errors.New("connection lost after recording the turn")
	}
	return nil
}

func (a *repairFixtureAgent) Details(ctx context.Context, session Session) (SessionDetails, error) {
	details, err := a.simulator.Details(ctx, session)
	if a.replied == session.ID && a.reply.Text != "" {
		details.Activity = []Activity{{Kind: "user", Text: a.reply.Text}}
	}
	return details, err
}

func approvalRepairFixture(t *testing.T) (*Engine, *repairFixtureAgent, *simulator, Project, *Run, string) {
	t.Helper()
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+
		taskMarkdown("FIX-01", "none", "codex")+taskMarkdown("FIX-02", "FIX-01", "codex"))
	publishTestPlan(t, store, project)
	engine, codex, claude := simulatedEngine(store)
	agent := &repairFixtureAgent{simulator: codex}
	engine.providers[CodexAgent] = agent
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	runCycle(t, engine)
	state := readState(t, store)
	run := state.Runs[state.Tasks[projectTaskKey(project.ID, "FIX-01")].RunID]
	return engine, agent, claude, project, run, projectTaskKey(project.ID, "FIX-02")
}

func conflictFixture(t *testing.T, agent *repairFixtureAgent, engine *Engine, project Project, run *Run) (source, target string, review acceptance) {
	t.Helper()
	write(t, filepath.Join(run.Worktree, "tracked.txt"), "task\n")
	gitMust(t, run.Worktree, "commit", "-am", "Task result")
	source = gitMust(t, run.Worktree, "rev-parse", "HEAD")
	write(t, filepath.Join(project.Path, "tracked.txt"), "integration\n")
	gitMust(t, project.Path, "commit", "-am", "Parallel change")
	target = gitMust(t, project.Path, "rev-parse", "HEAD")
	agent.status(run.SessionID, SessionDone)
	runCycle(t, engine)
	recordCheckedFixtureResult(t, engine, run, projectReviewManual, verifiedReview(source, "Verified the original result."))
	current := readState(t, engine.store).Runs[run.ID]
	return source, target, acceptance{Approve: true, RunID: run.ID, RunUpdated: &current.Updated, Handoff: "Review draft on the original result."}
}

func requestRepair(t *testing.T, engine *Engine, run *Run, review acceptance) *approvalRepairRequested {
	t.Helper()
	api := localAPI{engine: engine}
	result, err := api.invoke(context.Background(), apiRequest{Action: "accept", TaskKey: run.TaskKey, acceptance: review})
	must(t, err)
	outcome, ok := result.(*approvalRepairRequested)
	if !ok {
		t.Fatalf("approval should return a repair outcome, got %#v", result)
	}
	return outcome
}

func markInterruptedFixture(t *testing.T, engine *Engine, run *Run) {
	t.Helper()
	must(t, engine.store.Change(context.Background(), func(state *State) error {
		state.Tasks[run.TaskKey].ReviewKind = "interrupted"
		return nil
	}))
}

func TestApprovalRepairConflict(t *testing.T) {
	ctx := context.Background()
	engine, agent, claude, project, run, dependent := approvalRepairFixture(t)
	store := engine.store
	source, target, review := conflictFixture(t, agent, engine, project, run)
	write(t, filepath.Join(project.Path, "draft.txt"), "staged draft\n")
	gitMust(t, project.Path, "add", "draft.txt")
	write(t, filepath.Join(project.Path, "draft.txt"), "unstaged draft\n")
	write(t, filepath.Join(project.Path, "notes.txt"), "untracked draft\n")
	status := gitMust(t, project.Path, "status", "--porcelain=v1")
	staged := gitMust(t, project.Path, "diff", "--cached", "--binary")
	checkCheckout := func() {
		t.Helper()
		if gitMust(t, project.Path, "rev-parse", "HEAD") != target ||
			gitMust(t, project.Path, "status", "--porcelain=v1") != status ||
			gitMust(t, project.Path, "diff", "--cached", "--binary") != staged ||
			!strings.Contains(gitMust(t, project.Path, "diff", "--", "draft.txt"), "+unstaged draft") {
			t.Fatal("approval recovery changed the shared checkout or its drafts")
		}
		if strings.Contains(gitMust(t, project.Path, "worktree", "list", "--porcelain"), "agent-dashboard-approval-") {
			t.Fatal("the temporary conflicted worktree survived approval")
		}
	}

	settings := Settings{MaxConcurrent: 1}
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	outcome := requestRepair(t, engine, run, review)
	repairID := outcome.RepairID
	if !strings.Contains(outcome.Reason, projectPausedReason) || !strings.Contains(outcome.Reason, "merge conflict in tracked.txt") {
		t.Fatalf("approval omitted the conflict or project pause: %+v", outcome)
	}
	for range 3 {
		must(t, engine.Retry(ctx, run.TaskKey))
		if duplicate := requestRepair(t, engine, run, review); duplicate.RepairID != repairID {
			t.Fatal("duplicate approval queued a new repair")
		}
	}
	runCycle(t, engine)
	checkCheckout()

	// Reopen the persisted queue as a new runner using the same native fixtures.
	must(t, store.Change(ctx, func(state *State) error {
		state.Runs[run.ID].Phase = phaseRepairStarting
		return nil
	}))
	must(t, store.Close())
	store, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })
	engine = &Engine{store: store, providers: engine.providers, notify: make(chan struct{}, 1)}
	engine.restoreApprovalRepairs(ctx)
	occupied := Session{ID: "occupied", Agent: ClaudeAgent, Status: SessionActive, Updated: nowMillis()}
	claude.add(occupied)
	must(t, store.Change(ctx, func(state *State) error {
		state.Sessions[sessionKey(occupied.Agent, occupied.ID)] = &occupied
		return nil
	}))
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	checkHeld := func(reason string) {
		t.Helper()
		runCycle(t, engine)
		board, err := engine.Board(ctx, project.ID)
		must(t, err)
		if agent.textTurns != 0 || board.Tasks[run.TaskKey].Status != Review || board.Tasks[dependent].RunID != "" ||
			!strings.Contains(board.Blocked[run.TaskKey], reason) || !strings.Contains(board.Blocked[run.TaskKey], "merge conflict") {
			t.Fatalf("repair did not wait on %q: %+v", reason, board.Blocked)
		}
	}
	checkHeld("Waiting for an agent slot")
	claude.status(occupied.ID, SessionDone)
	limit := int64(200)
	settings.TokenLimit = &limit
	must(t, engine.Settings(ctx, settings))
	must(t, store.Change(ctx, func(state *State) error {
		state.BudgetTokensUsed = limit
		return nil
	}))
	checkHeld(tokenLimitReached)
	agent.hold = "Sign in to the fixture provider"
	must(t, engine.resetTokenBudget(ctx))
	checkHeld(agent.hold)

	agent.hold = ""
	runCycle(t, engine)
	state := readState(t, store)
	active := state.Runs[state.Tasks[run.TaskKey].RunID]
	if state.Tasks[run.TaskKey].Status != InProgress || active.ID != run.ID || active.SessionID != run.SessionID ||
		active.Worktree != run.Worktree || active.Branch != run.Branch || active.currentRepair().ID != repairID ||
		agent.textTurns != 1 || agent.replied != run.SessionID || agent.starts != 1 || len(state.Runs) != 1 {
		t.Fatalf("repair should start in the original session and worktree: %+v", active)
	}
	if active.currentRepair().ReviewDraft != review.Handoff {
		t.Fatal("the original review draft was lost")
	}
	for _, want := range []string{"git -c rerere.enabled=false merge", "CONFLICT (content)", "tracked.txt", source, target, run.Branch, project.IntegrationBranch, run.Worktree} {
		if !strings.Contains(agent.reply.Text, want) {
			t.Fatalf("the native repair prompt omitted %q:\n%s", want, agent.reply.Text)
		}
	}
	if requestRepair(t, engine, run, review).RepairID != repairID {
		t.Fatal("approval retry during the turn changed the repair")
	}
	checkCheckout()

	agent.status(run.SessionID, SessionWaiting)
	runCycle(t, engine)
	if task := readState(t, store).Tasks[run.TaskKey]; task.Status != Review || task.ReviewKind != "input" {
		t.Fatalf("repair hid a human input request: %+v", task)
	}
	must(t, engine.Reply(ctx, run.TaskKey, Reply{RequestID: "fixture-permission", Decision: "accept"}))
	if _, err := gitText(ctx, run.Worktree, "merge", "--no-edit", target); err == nil {
		t.Fatal("the original task worktree should reproduce the conflict")
	}
	write(t, filepath.Join(run.Worktree, "tracked.txt"), "tested resolution\n")
	gitMust(t, run.Worktree, "add", "tracked.txt")
	gitMust(t, run.Worktree, "diff", "--cached", "--check")
	gitMust(t, run.Worktree, "commit", "-m", "Resolve and verify conflict")
	corrected := gitMust(t, run.Worktree, "rev-parse", "HEAD")
	agent.status(run.SessionID, SessionDone)
	runCycle(t, engine)
	checkCheckout()
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if board.Blocked[dependent] != "Waiting for FIX-01" || board.Tasks[run.TaskKey].ReviewKind != "final" {
		t.Fatalf("the corrected result needs fresh approval before releasing its successor: %+v", board.Blocked)
	}
	if err := engine.accept(ctx, run.TaskKey, review); err == nil {
		t.Fatal("stale approval accepted the corrected result")
	}
	gitMust(t, project.Path, "restore", "--staged", "draft.txt")
	current := board.Runs[run.ID]
	review.RunUpdated, review.Handoff = &current.Updated, "Verified the conflict resolution."
	recordCheckedFixtureResult(t, engine, run, projectReviewManual, verifiedReview(corrected, review.Handoff))
	must(t, engine.accept(ctx, run.TaskKey, review))
	runCycle(t, engine)
	state = readState(t, store)
	next := state.Runs[state.Tasks[dependent].RunID]
	if state.Tasks[run.TaskKey].Status != Done || state.Runs[run.ID].Integration != corrected ||
		state.Runs[run.ID].Handoff != review.Handoff || next == nil || next.Base != corrected ||
		gitMust(t, project.Path, "rev-parse", "HEAD") != corrected || agent.textTurns != 1 {
		t.Fatalf("ordinary approval did not integrate the corrected result and release its successor: %+v", next)
	}
	if !strings.Contains(gitMust(t, project.Path, "status", "--porcelain"), "?? draft.txt") {
		t.Fatal("approval removed the unrelated draft")
	}
}

func TestApprovalRepairIncompleteCommit(t *testing.T) {
	ctx := context.Background()
	engine, agent, _, project, run, _ := approvalRepairFixture(t)
	write(t, filepath.Join(run.Worktree, "tracked.txt"), "unfinished task\n")
	gitMust(t, run.Worktree, "add", "tracked.txt")
	agent.status(run.SessionID, SessionDone)
	runCycle(t, engine)
	markInterruptedFixture(t, engine, run)
	current := readState(t, engine.store).Runs[run.ID]
	review := acceptance{Approve: true, RunID: run.ID, RunUpdated: &current.Updated}
	outcome := requestRepair(t, engine, run, review)
	if !strings.Contains(outcome.Reason, "commit the reviewed changes") {
		t.Fatalf("wanted the task commit error, got %+v", outcome)
	}
	runCycle(t, engine)
	if agent.textTurns != 1 || agent.replied != run.SessionID ||
		!strings.Contains(agent.reply.Text, run.Base) || !strings.Contains(agent.reply.Text, project.IntegrationBranch) ||
		gitMust(t, run.Worktree, "status", "--porcelain") != "M  tracked.txt" {
		t.Fatal("the unfinished commit was not routed to the original agent with its staging intact")
	}
	gitMust(t, run.Worktree, "commit", "-m", "Finish task change")
	agent.status(run.SessionID, SessionDone)
	runCycle(t, engine)
	current = readState(t, engine.store).Runs[run.ID]
	review.RunUpdated = &current.Updated
	recordCheckedFixtureResult(t, engine, run, projectReviewManual,
		verifiedReview(gitMust(t, run.Worktree, "rev-parse", "HEAD"), "Verified the completed commit."))
	must(t, engine.accept(ctx, run.TaskKey, review))
}

func TestApprovalRepairRecognizesTaskRebase(t *testing.T) {
	ctx := context.Background()
	engine, agent, _, project, run, _ := approvalRepairFixture(t)
	source, target, _ := conflictFixture(t, agent, engine, project, run)
	markInterruptedFixture(t, engine, run)
	gitMust(t, run.Worktree, "switch", "--detach", target)
	current := readState(t, engine.store).Runs[run.ID]
	review := acceptance{Approve: true, RunID: run.ID, RunUpdated: &current.Updated}
	if err := engine.accept(ctx, run.TaskKey, review); err == nil || !strings.Contains(err.Error(), "open the original task branch") {
		t.Fatalf("an unexplained detached HEAD should require review: %v", err)
	}
	gitMust(t, run.Worktree, "switch", run.Branch)
	if _, err := gitOutput(ctx, run.Worktree, "rebase", target); err == nil {
		t.Fatal("expected a real conflict with the rebase in progress in the task worktree")
	}
	requestRepair(t, engine, run, review)
	runCycle(t, engine)
	if agent.textTurns != 1 || !strings.Contains(agent.reply.Text, "finish the rebase") ||
		!strings.Contains(agent.reply.Text, "HEAD is detached at "+target) ||
		!strings.Contains(agent.reply.Text, run.Branch+"\" at "+source) ||
		!strings.Contains(agent.reply.Text, "tracked.txt") {
		t.Fatal("the repair should distinguish the original branch tip from the in-progress checkout")
	}
	write(t, filepath.Join(run.Worktree, "tracked.txt"), "resolved in rebase\n")
	gitMust(t, run.Worktree, "add", "tracked.txt")
	gitMust(t, run.Worktree, "-c", "core.editor=true", "rebase", "--continue")
	agent.status(run.SessionID, SessionDone)
	runCycle(t, engine)
	current = readState(t, engine.store).Runs[run.ID]
	review.RunUpdated = &current.Updated
	recordCheckedFixtureResult(t, engine, run, projectReviewManual,
		verifiedReview(gitMust(t, run.Worktree, "rev-parse", "HEAD"), "Verified the rebase."))
	must(t, engine.accept(ctx, run.TaskKey, review))
}

func TestApprovalRepairDoesNotResendUnconfirmedTurn(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name      string
		delivered bool
	}{{"native receipt", true}, {"unknown delivery", false}} {
		t.Run(test.name, func(t *testing.T) {
			engine, agent, _, project, run, _ := approvalRepairFixture(t)
			_, _, review := conflictFixture(t, agent, engine, project, run)
			id := requestRepair(t, engine, run, review).RepairID
			agent.loseReceipt, agent.dropTurn = test.delivered, !test.delivered
			engine.dispatch(ctx)
			engine.running.Wait()
			if readState(t, engine.store).Runs[run.ID].currentRepair().State != repairSending {
				t.Fatal("lost native response should leave a persistent delivery claim")
			}
			restarted := &Engine{store: engine.store, providers: engine.providers, notify: make(chan struct{}, 1)}
			restarted.restoreApprovalRepairs(ctx)
			runCycle(t, restarted)
			if requestRepair(t, restarted, run, review).RepairID != id {
				t.Fatal("restart lost the original repair")
			}
			runCycle(t, restarted)
			state := readState(t, engine.store)
			repair := state.Runs[run.ID].currentRepair()
			if test.delivered {
				if repair.State != repairSent || state.Tasks[run.TaskKey].Status != InProgress || agent.textTurns != 1 {
					t.Fatal("the native receipt should restore the original in-progress turn")
				}
			} else if repair.State != repairManual || agent.textTurns != 0 || !strings.Contains(repair.Reason, "unconfirmed") {
				t.Fatal("uncertain delivery should require inspecting the original session")
			}
		})
	}
}

func TestApprovalRepairRechecksProjectPauseBeforeTurn(t *testing.T) {
	ctx := context.Background()
	engine, agent, _, project, run, _ := approvalRepairFixture(t)
	_, _, review := conflictFixture(t, agent, engine, project, run)
	repairID := requestRepair(t, engine, run, review).RepairID
	agent.beforeSend = func() { _ = engine.SetProjectPaused(ctx, project.ID, true) }
	runCycle(t, engine)
	state := readState(t, engine.store)
	if repair := state.Runs[run.ID].currentRepair(); agent.textTurns != 0 || repair.State != repairQueued || repair.ID != repairID {
		t.Fatalf("the project was paused before the native request: %+v", repair)
	}
	agent.beforeSend = nil
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	must(t, engine.Retry(ctx, run.TaskKey))
	runCycle(t, engine)
	if agent.textTurns != 1 || agent.replied != run.SessionID {
		t.Fatal("the queued repair did not resume after the project was run")
	}
}

func TestApprovalRepairDeduplicatesCompletedRepairForSameResultAndTarget(t *testing.T) {
	ctx := context.Background()
	engine, agent, _, project, run, _ := approvalRepairFixture(t)
	_, _, review := conflictFixture(t, agent, engine, project, run)
	original := requestRepair(t, engine, run, review)
	runCycle(t, engine)
	agent.status(run.SessionID, SessionDone)
	runCycle(t, engine)
	current := readState(t, engine.store).Runs[run.ID]
	review.RunUpdated = &current.Updated
	recordCheckedFixtureResult(t, engine, run, projectReviewManual,
		verifiedReview(gitMust(t, run.Worktree, "rev-parse", "HEAD"), "Rechecked the uncorrected result."))
	if err := engine.accept(ctx, run.TaskKey, review); err == nil || !strings.Contains(err.Error(), "A repair already exists") {
		t.Fatalf("the same uncorrected result should not get a second automatic turn: %v", err)
	}
	if len(readState(t, engine.store).Runs[run.ID].ApprovalRepairs) != 1 || agent.textTurns != 1 {
		t.Fatal("the repeated approval duplicated an existing repair")
	}
	gitMust(t, project.Path, "commit", "--allow-empty", "-m", "Integration advances")
	next := requestRepair(t, engine, run, review)
	runCycle(t, engine)
	if next.RepairID == original.RepairID || agent.replied != run.SessionID || agent.textTurns != 2 {
		t.Fatal("a changed integration target should get a new repair in the same session")
	}
}

func TestApprovalRepairLeavesIntegrationBlockerForReviewer(t *testing.T) {
	ctx := context.Background()
	engine, agent, _, project, run, _ := approvalRepairFixture(t)
	write(t, filepath.Join(run.Worktree, "tracked.txt"), "task\n")
	gitMust(t, run.Worktree, "commit", "-am", "Task result")
	write(t, filepath.Join(project.Path, "tracked.txt"), "user draft\n")
	agent.status(run.SessionID, SessionDone)
	runCycle(t, engine)
	recordCheckedFixtureResult(t, engine, run, projectReviewManual,
		verifiedReview(gitMust(t, run.Worktree, "rev-parse", "HEAD"), "Verified the committed change."))
	err := engine.accept(ctx, run.TaskKey, acceptance{Approve: true, RunID: run.ID})
	state := readState(t, engine.store)
	if err == nil || !strings.Contains(err.Error(), "local changes") ||
		state.Runs[run.ID].currentRepair() != nil || state.Tasks[run.TaskKey].ReviewKind != "final" ||
		!strings.Contains(gitMust(t, project.Path, "diff"), "+user draft") {
		t.Fatalf("the user checkout conflict should remain a human review blocker: %v", err)
	}
}
