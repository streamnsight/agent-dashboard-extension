// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestReviewRecoveryResumesPreparedReviewer(t *testing.T) {
	engine, fixture, project, _, run, source := reviewWorkerFixture(t, "auto_review", "pilot")
	ticket := prepareReviewerForRecovery(t, engine, project, run, source)
	engine = fixture.restart(t, engine)
	runCycle(t, engine)
	active := requireReviewTurn(t, engine, project, run)
	if active.Turn.ID != ticket.Turn.ID || active.Turn.SessionID != ticket.Turn.SessionID || active.Result.PreparedCommit != source ||
		len(fixture.prompts(ticket.Turn.SessionID)) != 1 {
		t.Fatal("the runner replaced the prepared attempt or its original reviewer session")
	}
}

func TestReviewRecoveryRecordsSavedReviewerTime(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		turns         []activeInterval // In seconds from the first saved start.
		lastTurnBound bool
	}{
		{name: "single completed turn", turns: []activeInterval{{0, 7}}},
		{name: "two offline answers with the last receipt saved", turns: []activeInterval{{0, 7}, {40, 44}, {50, 53}}, lastTurnBound: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			engine, fixture, project, _, run, source := reviewWorkerFixture(t, "auto_review", "pilot")
			ticket := prepareReviewerForRecovery(t, engine, project, run, source)
			session := *readState(t, engine.store).Sessions[sessionKey(CodexAgent, ticket.Turn.SessionID)]
			startedAt := time.Now().Add(-time.Minute).Unix()
			must(t, engine.store.Change(ctx, func(state *State) error {
				turn := state.Projects[project.ID].reviewCodexTurn()
				turn.Phase, turn.Started = coordinationSending, startedAt*1_000
				return nil
			}))
			codex := engine.providers[CodexAgent].(*Codex)
			client, err := codex.connected(ctx)
			must(t, err)
			approvals := codex.projectApprovals(ctx, client, &project)
			prompt := ticket.marker() + "\nCheck the worker result."
			var nativeID string
			for i := range scenario.turns {
				nativeID, err = codex.startTurn(ctx, client, session, Reply{Text: prompt}, approvals)
				must(t, err)
				if i < len(scenario.turns)-1 {
					fixture.finish(t, session.ID, blockingInputMarker+"\nWhich input should the fixture use?", 0)
					prompt = "Use the small fixture."
				}
			}
			must(t, client.conn.Close())
			finishReview(t, fixture, &ticket, verifiedReview(source, "Verified while the runner was disconnected."), 0)
			want := make([]activeInterval, len(scenario.turns))
			fixture.mu.Lock()
			thread := fixture.threads[session.ID]
			for i, interval := range scenario.turns {
				start, end := startedAt+interval.Start, startedAt+interval.End
				thread.Turns[i].StartedAt, thread.Turns[i].CompletedAt = start, end
				want[i] = activeInterval{start * 1_000, end * 1_000}
			}
			fixture.mu.Unlock()
			if scenario.lastTurnBound {
				must(t, engine.store.Change(ctx, func(state *State) error {
					turn := state.Projects[project.ID].reviewCodexTurn()
					turn.NativeID, turn.Phase = nativeID, coordinationSubmitted
					state.Sessions[sessionKey(CodexAgent, session.ID)].rememberWaitBoundary((startedAt+20)*1_000, "")
					return nil
				}))
			}

			engine = fixture.restart(t, engine)
			for range 2 {
				engine.reconcile(ctx)
				stored := readState(t, engine.store).Runs[run.ID]
				if result := stored.currentProjectReview(); result == nil || result.NativeTurn != nativeID || result.Report == nil {
					t.Fatalf("review result was not recovered: %+v", result)
				}
				log := stored.ActiveTime[reviewerTime]
				if log == nil || log.Incomplete || log.Open != nil || !slices.Equal(log.Intervals, want) {
					t.Fatalf("review timing = %+v, want saved intervals %v", log, want)
				}
			}
		})
	}
}

func prepareReviewerForRecovery(t *testing.T, engine *Engine, project Project, run *Run, source string) finishedReviewTurn {
	t.Helper()
	ctx := context.Background()
	var ticket finishedReviewTurn
	must(t, engine.store.Change(ctx, func(state *State) error {
		claims, err := engine.reserveFinishedReviews(state)
		if err == nil && len(claims) == 1 {
			ticket = claims[0]
			return nil
		}
		return fmt.Errorf("reserve reviewer: %v, %d claims", err, len(claims))
	}))
	result := &ticket.Result
	result.Commit, result.TargetBranch = source, "pilot"
	var err error
	result.WorkerTurn, err = engine.finishedWorkerTurn(ctx, readState(t, engine.store), run)
	must(t, err)
	must(t, os.MkdirAll(filepath.Dir(ticket.Turn.Directory), 0o700))
	must(t, result.prepareCheckout(ctx, project, run.Base, ticket.Turn.Directory))
	codex := engine.providers[CodexAgent].(*Codex)
	must(t, codex.Start(ctx, Launch{Directory: ticket.Turn.Directory, project: &project}, func(session Session) error {
		ticket.Turn.SessionID = session.ID
		return engine.store.Change(ctx, func(state *State) error {
			saved := state.Projects[project.ID].ReviewTurn
			saved.Result, saved.Turn.SessionID = *result, session.ID
			state.Sessions[sessionKey(CodexAgent, session.ID)] = &session
			return nil
		})
	}))
	return ticket
}

func TestReviewRecoveryResumesUnloadedReviewerAfterInterruptedSend(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _, run, source := reviewWorkerFixture(t, "auto_review", "pilot")
	ticket := prepareReviewerForRecovery(t, engine, project, run, source)
	must(t, engine.store.Change(ctx, func(state *State) error {
		turn := state.Projects[project.ID].reviewCodexTurn()
		// The runner saved its send attempt before turn/start reached Codex.
		turn.Phase, turn.Started = coordinationSending, nowMillis()-(20*time.Second).Milliseconds()
		return nil
	}))
	fixture.setStatus(ticket.Turn.SessionID, "notLoaded")
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	engine = fixture.restart(t, engine)
	runCycle(t, engine)
	state := readState(t, engine.store)
	queued := state.Projects[project.ID].reviewForTask(run.TaskKey)
	if queued == nil || queued.Turn.Phase != finishedReviewQueued || queued.Turn.ID != ticket.Turn.ID || queued.Turn.SessionID != ticket.Turn.SessionID ||
		len(state.Runs[run.ID].ProjectReviews) != 0 || len(fixture.prompts(ticket.Turn.SessionID)) != 0 {
		t.Fatal("restart did not preserve the unsent review while the project was paused")
	}
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	runCycle(t, engine)
	runCycle(t, engine)
	active := requireReviewTurn(t, engine, project, run)
	prompts := fixture.prompts(ticket.Turn.SessionID)
	if active.Turn.ID != ticket.Turn.ID || active.Turn.SessionID != ticket.Turn.SessionID || active.Turn.Directory != ticket.Turn.Directory ||
		active.Result.PreparedCommit != source || gitMust(t, active.Turn.Directory, "rev-parse", "HEAD") != source ||
		len(prompts) != 1 || !strings.HasPrefix(prompts[0], ticket.marker()) {
		t.Fatal("Run did not submit the prepared review once in the original unloaded session and checkout")
	}
}

func TestReviewRecoveryKeepsAttemptAndQueuesRepairAcrossProjects(t *testing.T) {
	ctx := context.Background()
	engine, fixture, first, _, run, source := reviewWorkerFixture(t, "auto_review", "pilot")
	second := registerTestProject(t, engine.store, filepath.Join(t.TempDir(), "approval project"), CodexAgent)
	write(t, filepath.Join(second.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("OTHER-01", "none", CodexAgent))
	publishTestPlan(t, engine.store, second)
	optional, required := false, true
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &optional,
		ReviewFolders: []projectPreferenceUpdate{{Path: second.Path, Folder: &required}}}))
	target := commitReviewFile(t, first.Path, "parallel target change\n")
	engine.dispatch(ctx)
	engine.running.Wait()
	reviewer := requireReviewTurn(t, engine, first, run)
	assertConflictedCandidate(t, fixture, reviewer, source, target)
	otherKey := projectTaskKey(second.ID, "OTHER-01")
	state := readState(t, engine.store)
	other := state.Runs[state.Tasks[otherKey].RunID]
	const handoff = "Keep the owner's accepted handoff through review and repair."
	must(t, engine.saveReviewDraft(ctx, run.TaskKey, run.ID, handoff))
	// Simulate losing the start receipt after the native server accepted it.
	must(t, engine.store.Change(ctx, func(state *State) error {
		turn := state.Projects[first.ID].reviewCodexTurn()
		turn.NativeID, turn.Phase = "", coordinationSending
		return nil
	}))
	engine = fixture.restart(t, engine)
	runCycle(t, engine)
	resumed := requireReviewTurn(t, engine, first, run)
	if resumed.Turn.NativeID != reviewer.Turn.NativeID || resumed.Turn.SessionID != reviewer.Turn.SessionID ||
		resumed.Turn.ID != reviewer.Turn.ID || len(fixture.prompts(resumed.Turn.SessionID)) != 1 {
		t.Fatal("restart did not recover the original reviewer prompt and attempt")
	}
	checkBoards := func(lane, stage, reason string, projectActive, globalActive int) {
		t.Helper()
		for scope, active := range map[string]int{"": globalActive, first.ID: projectActive} {
			board, err := engine.Board(ctx, scope)
			must(t, err)
			if board.Tasks[run.TaskKey].Status != lane || board.ReviewStage[run.TaskKey] != stage ||
				!strings.Contains(board.Blocked[run.TaskKey], reason) || board.Running != active {
				t.Fatalf("scope %q reported %s/%s with %d active and reason %q", scope, board.Tasks[run.TaskKey].Status,
					board.ReviewStage[run.TaskKey], board.Running, board.Blocked[run.TaskKey])
			}
		}
	}
	checkBoards(Review, "conflict", "tracked.txt", 1, 2)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	bad := resolveCandidate(t, resumed, "parallel target change\nincorrect result\n")
	failed := failingCandidateReview(t, resumed, bad)
	finishReview(t, fixture, resumed, failed, 11)
	runCycle(t, engine)
	checkBoards(InProgress, "changes", "Waiting for an agent slot", 0, 1)
	state = readState(t, engine.store)
	queued := state.Runs[run.ID].currentRepair()
	if queued == nil || queued.State != repairQueued || !strings.Contains(queued.Failure.Output, failed.Checks[0].Command) ||
		len(state.Runs[run.ID].ProjectReviews) != 1 || len(fixture.prompts(run.SessionID)) != 1 {
		t.Fatal("the queue omitted the evidence or sent feedback before capacity was free")
	}
	engine = fixture.restart(t, engine)
	engine.restoreApprovalRepairs(ctx)
	runCycle(t, engine)
	checkBoards(InProgress, "changes", "Waiting for an agent slot", 0, 1)
	const question = "Which setting should the second project use?"
	fixture.finish(t, other.SessionID, blockingInputMarker+"\n"+question, 0)
	runCycle(t, engine)
	checkBoards(InProgress, "changes", "Repairing in the original session", 1, 1)
	state = readState(t, engine.store)
	worker := state.Runs[state.Tasks[run.TaskKey].RunID]
	prompts := fixture.prompts(run.SessionID)
	if worker.ID != run.ID || worker.SessionID != run.SessionID || worker.Worktree != run.Worktree ||
		worker.currentRepair().ID != queued.ID || len(prompts) != 2 || !strings.Contains(prompts[1], queued.marker()) {
		t.Fatal("the original worker did not receive exactly one repair")
	}
	// Reopen again with the repair prompt present but its receipt missing.
	must(t, engine.store.Change(ctx, func(state *State) error {
		state.Runs[run.ID].Phase = phaseRepairStarting
		pending := state.Runs[run.ID].currentRepair()
		pending.State, pending.NativeTurn = repairSending, ""
		return nil
	}))
	engine = fixture.restart(t, engine)
	engine.restoreApprovalRepairs(ctx)
	runCycle(t, engine)
	checkBoards(InProgress, "changes", "Repairing in the original session", 1, 1)
	board, err := engine.Board(ctx, second.ID)
	must(t, err)
	if board.Waiting != 1 || board.Running != 0 || board.ReviewStage[otherKey] != "decision" || !strings.Contains(board.Tasks[otherKey].Reason, question) {
		t.Fatal("the second project's request or activity was lost")
	}
	fixed := commitReviewFile(t, run.Worktree, "corrected worker result\n")
	fixture.finish(t, run.SessionID, "Verified the corrected result.", 0)
	runCycle(t, engine)
	fresh := requireReviewTurn(t, engine, first, run)
	assertConflictedCandidate(t, fixture, fresh, fixed, target)
	if fresh.Turn.ID == resumed.Turn.ID || len(fixture.prompts(run.SessionID)) != 2 {
		t.Fatal("fresh review reused a previous attempt or resent the repair")
	}
	candidate := resolveCandidate(t, fresh, "parallel target change\ncorrected worker result\n")
	finishReview(t, fixture, fresh, verifiedReview(candidate, "Reviewed the repaired result."), 7)
	must(t, engine.SetProjectPaused(ctx, first.ID, true))
	runCycle(t, engine)
	checkBoards(Review, "integration", projectPausedReason, 0, 0)
	board, err = engine.Board(ctx, first.ID)
	must(t, err)
	if board.ReviewerSessions[run.TaskKey] != fresh.Turn.SessionID || gitMust(t, first.Path, "rev-parse", "pilot") != target {
		t.Fatal("Pause lost the checked result or allowed Git integration")
	}
	must(t, engine.SetProjectPaused(ctx, first.ID, false))
	runCycle(t, engine)
	state = readState(t, engine.store)
	if state.Tasks[run.TaskKey].Status != Done || state.Runs[run.ID].Integration != candidate || state.Runs[run.ID].Handoff != handoff ||
		len(state.Runs[run.ID].ProjectReviews) != 2 || gitMust(t, first.Path, "rev-parse", "pilot") != candidate {
		t.Fatal("Run did not integrate exactly the fresh result and preserve both attempts and the handoff")
	}
}

func TestReviewRecoveryFinalizesManualApprovalAfterGitUpdate(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _, run, commit := reviewWorkerFixture(t, "user", "pilot")
	runCycle(t, engine)
	reviewer := requireReviewTurn(t, engine, project, run)
	report := verifiedReview(commit, "The reviewer supplied passing checks.")
	report.ApprovalReason = "Repository requires owner sign-off."
	finishReview(t, fixture, reviewer, report, 0)
	runCycle(t, engine)
	board := assertProjectReviewHeld(t, engine, project, run, report.ApprovalReason, false)
	if board.ReviewStage[run.TaskKey] != "decision" || board.ReviewerSessions[run.TaskKey] != reviewer.Turn.SessionID ||
		gitMust(t, project.Path, "rev-parse", "pilot") != run.Base {
		t.Fatal("the verified result did not hold for the owner")
	}
	approval := acceptance{Approve: true, RunID: run.ID, RunUpdated: &board.Runs[run.ID].Updated, Handoff: "Signed off by the owner."}
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	if err := engine.accept(ctx, run.TaskKey, approval); !errors.Is(err, errProjectPaused) {
		t.Fatalf("paused approval: %v", err)
	}
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	// Interrupt only the result write so Git has applied the verified commit.
	_, err := engine.store.db.Exec(fmt.Sprintf(`CREATE TRIGGER interrupt_accept BEFORE UPDATE ON dashboard_state
WHEN json_extract(new.payload, '$.runs."%s".phase') = 'done' BEGIN SELECT RAISE(ABORT, 'interrupted acceptance'); END`, run.ID))
	must(t, err)
	if err := engine.accept(ctx, run.TaskKey, approval); err == nil || !strings.Contains(err.Error(), "interrupted acceptance") {
		t.Fatalf("expected the acceptance write to be interrupted: %v", err)
	}
	state := readState(t, engine.store)
	intent := state.Runs[run.ID].ReviewIntegration
	if intent == nil || !intent.UserApproved || intent.Handoff != approval.Handoff || state.Tasks[run.TaskKey].Status != Review ||
		gitMust(t, project.Path, "rev-parse", "HEAD") != commit || gitMust(t, project.Path, "status", "--porcelain", "--untracked-files=no") != "" {
		t.Fatal("Git did not finish before the interrupted write or owner approval was lost")
	}
	_, err = engine.store.db.Exec("DROP TRIGGER interrupt_accept")
	must(t, err)
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	advanced := commitReviewFile(t, project.Path, "an unrelated subsequent result\n")
	write(t, filepath.Join(project.Path, "tracked.txt"), "A later draft staged by the owner.\n")
	gitMust(t, project.Path, "add", "--", "tracked.txt")
	staged := gitMust(t, project.Path, "diff", "--cached", "--binary", "--", "tracked.txt")
	engine = fixture.restart(t, engine)
	runCycle(t, engine)
	state = readState(t, engine.store)
	accepted := state.Runs[run.ID]
	if state.Tasks[run.TaskKey].Status != Done || accepted.AcceptedAt == 0 || accepted.Integration != commit || accepted.Handoff != approval.Handoff ||
		accepted.ReviewIntegration != nil || accepted.currentProjectReview().Status != projectReviewAccepted ||
		gitMust(t, project.Path, "rev-parse", "pilot") != advanced {
		t.Fatal("restart did not settle the original signed-off result already on the target")
	}
	if staged == "" || gitMust(t, project.Path, "diff", "--cached", "--binary", "--", "tracked.txt") != staged {
		t.Fatal("recovery disturbed the draft staged after Git published the result")
	}
	engine = fixture.restart(t, engine)
	runCycle(t, engine)
	again := readState(t, engine.store).Runs[run.ID]
	if again.AcceptedAt != accepted.AcceptedAt || len(again.ProjectReviews) != 1 || len(fixture.prompts(reviewer.Turn.SessionID)) != 1 {
		t.Fatal("acceptance or the reviewer turn was repeated after recovery")
	}
}

func TestReviewRecoveryRetriesUndeliveredRepairInUnloadedSession(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _, run, candidate := reviewWorkerFixture(t, "auto_review", "pilot")
	runCycle(t, engine)
	reviewer := requireReviewTurn(t, engine, project, run)
	finishReview(t, fixture, reviewer, failingCandidateReview(t, reviewer, candidate), 0)
	engine.confirmFinishedReviews(ctx)
	engine.resolveProjectReviews(ctx)
	var repairID string
	must(t, engine.store.Change(ctx, func(state *State) error {
		stored := state.Runs[run.ID]
		repair := stored.currentRepair()
		if repair == nil || repair.State != repairQueued || len(fixture.prompts(run.SessionID)) != 1 {
			t.Fatal("feedback had to be queued before simulating an interrupted send")
		}
		repairID = repair.ID
		stored.Phase, repair.State = phaseRepairStarting, repairSending
		repair.WorkerTurn, repair.SendingAt = stored.currentProjectReview().WorkerTurn, nowMillis()-(20*time.Second).Milliseconds()
		return nil
	}))
	fixture.setStatus(run.SessionID, "notLoaded")
	engine = fixture.restart(t, engine)
	engine.restoreApprovalRepairs(ctx)
	runCycle(t, engine)
	state := readState(t, engine.store)
	resumed := state.Runs[run.ID]
	repair := resumed.currentRepair()
	prompts := fixture.prompts(run.SessionID)
	if repair == nil || repair.ID != repairID || repair.State != repairSent || resumed.Phase != phaseActive ||
		resumed.Worktree != run.Worktree || state.Tasks[run.TaskKey].Status != InProgress ||
		len(prompts) != 2 || !strings.Contains(prompts[1], repair.marker()) {
		t.Fatal("the undelivered repair did not resume the original unloaded session")
	}
	runCycle(t, engine)
	if len(fixture.prompts(run.SessionID)) != 2 {
		t.Fatal("the original session received the feedback more than once")
	}
}

func TestReviewRecoveryPreservesPausedRepairAndItsFindings(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _, run, candidate := reviewWorkerFixture(t, "auto_review", "pilot")
	runCycle(t, engine)
	reviewer := requireReviewTurn(t, engine, project, run)
	report := failingCandidateReview(t, reviewer, candidate)
	finishReview(t, fixture, reviewer, report, 0)
	runCycle(t, engine)
	repair := readState(t, engine.store).Runs[run.ID].currentRepair()
	if repair == nil || repair.State != repairSent {
		t.Fatal("expected a confirmed repair before pausing")
	}
	checkBoards := func(phase, reason string, projectActive, globalActive int) {
		t.Helper()
		for scope, running := range map[string]int{"": globalActive, project.ID: projectActive} {
			board, err := engine.Board(ctx, scope)
			must(t, err)
			card, worker := board.Tasks[run.TaskKey], board.Runs[run.ID]
			if card.Status != InProgress || card.RunID != run.ID || worker.Phase != phase ||
				worker.SessionID != run.SessionID || worker.Worktree != run.Worktree ||
				board.ReviewStage[run.TaskKey] != "changes" || board.Running != running ||
				board.Blocked[run.TaskKey] != reason+" · "+report.Summary {
				t.Fatalf("scope %q has %s/%s with %d active and reason %q", scope, card.Status, worker.Phase, board.Running, board.Blocked[run.TaskKey])
			}
		}
	}
	checkBoards(phaseActive, "Repairing in the original session", 1, 1)
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	runCycle(t, engine)
	runCycle(t, engine)
	checkBoards(phasePaused, projectPausedReason, 0, 0)
	engine = fixture.restart(t, engine)
	engine.restoreApprovalRepairs(ctx)
	runCycle(t, engine)
	checkBoards(phasePaused, projectPausedReason, 0, 0)

	other := registerTestProject(t, engine.store, filepath.Join(t.TempDir(), "other project"), CodexAgent)
	write(t, filepath.Join(other.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("OTHER-01", "none", CodexAgent))
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	publishTestPlan(t, engine.store, other)
	runCycle(t, engine)
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	runCycle(t, engine)
	checkBoards(phasePaused, "Waiting for an agent slot", 0, 1)
	state := readState(t, engine.store)
	otherRun := state.Runs[state.Tasks[projectTaskKey(other.ID, "OTHER-01")].RunID]
	fixture.finish(t, otherRun.SessionID, blockingInputMarker+"\nShould the other project continue?", 0)
	runCycle(t, engine)
	runCycle(t, engine)
	checkBoards(phaseActive, "Repairing in the original session", 1, 1)
	prompts := fixture.prompts(run.SessionID)
	if len(prompts) != 3 || !strings.Contains(prompts[1], repair.marker()) || strings.Contains(prompts[2], repair.marker()) {
		t.Fatal("Run did not resume the original worker without redelivering the findings")
	}
	revised := commitReviewFile(t, run.Worktree, "verified worker correction after resuming\n")
	fixture.finish(t, run.SessionID, "Finished the repair after resuming.", 0)
	runCycle(t, engine)
	fresh := requireReviewTurn(t, engine, project, run)
	if fresh.Turn.ID == reviewer.Turn.ID || fresh.Result.Commit != revised {
		t.Fatal("the resumed repair did not send the revised result through fresh review")
	}
}
