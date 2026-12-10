// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFinishedReviewRepairsChecksAndIntegratesResolvedCandidate(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning, run, source := reviewWorkerFixture(t, "auto_review", "pilot")
	optional := false
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &optional}))
	target := commitReviewFile(t, project.Path, "target change\n")
	write(t, filepath.Join(project.Path, "draft.txt"), "staged draft\n")
	gitMust(t, project.Path, "add", "draft.txt")
	write(t, filepath.Join(project.Path, "draft.txt"), "unstaged draft\n")
	write(t, filepath.Join(project.Path, "notes.txt"), "untracked draft\n")
	drafts := gitMust(t, project.Path, "diff", "--binary")
	staged := gitMust(t, project.Path, "diff", "--cached", "--binary")
	status := gitMust(t, project.Path, "status", "--porcelain")
	const handoff = "Keep the owner's edited handoff."
	must(t, engine.saveReviewDraft(ctx, run.TaskKey, run.ID, handoff))

	engine.dispatch(ctx)
	engine.running.Wait()
	reviewer := requireReviewTurn(t, engine, project, run)
	assertConflictedCandidate(t, fixture, reviewer, source, target)
	bad := resolveCandidate(t, reviewer, "target change\ninvalid worker change\n")
	failed := failingCandidateReview(t, reviewer, bad)
	finishReview(t, fixture, reviewer, failed, 0)
	engine.confirmFinishedReviews(ctx)
	state := readState(t, engine.store)
	task, stored := state.Tasks[run.TaskKey], state.Runs[run.ID]
	proof := stored.currentProjectReview()
	if !proof.canApply() {
		t.Fatalf("the reviewer did not submit its failed check: %+v", proof)
	}
	results := make(chan error, 2)
	for range cap(results) {
		go func() { results <- engine.applyProjectReview(ctx, state, task, stored, project, proof) }()
	}
	var repairID string
	for range cap(results) {
		var outcome *approvalRepairRequested
		if err := <-results; !errors.As(err, &outcome) || (repairID != "" && outcome.RepairID != repairID) {
			t.Fatalf("duplicate findings did not return the same repair: %v", err)
		}
		repairID = outcome.RepairID
	}
	runCycle(t, engine)
	board := assertProjectReviewHeld(t, engine, project, run, failed.Summary, false)
	stored = board.Runs[run.ID]
	prompts := fixture.prompts(run.SessionID)
	if len(stored.ApprovalRepairs) != 1 || stored.currentRepair().ReviewDraft != handoff ||
		len(prompts) != 2 || !strings.Contains(prompts[1], failed.Checks[0].Command) || !strings.Contains(prompts[1], bad) ||
		board.Tasks[run.TaskKey].Status != InProgress || gitMust(t, project.Path, "rev-parse", "pilot") != target ||
		gitMust(t, run.Worktree, "rev-parse", "HEAD") != source {
		t.Fatal("the failed check did not return once to the original worker with its evidence and draft intact")
	}

	fixed := commitReviewFile(t, run.Worktree, "passing worker\n")
	fixture.finish(t, run.SessionID, "Corrected the failing check.", 0)
	runCycle(t, engine)
	next := requireReviewTurn(t, engine, project, run)
	assertConflictedCandidate(t, fixture, next, fixed, target)
	const resolution = "target change\npassing worker\n"
	candidate := resolveCandidate(t, next, resolution)
	gitMust(t, next.Turn.Directory, "grep", "-q", "^target change$", candidate, "--", "tracked.txt")
	gitMust(t, next.Turn.Directory, "grep", "-q", "^passing worker$", candidate, "--", "tracked.txt")
	gitMust(t, next.Turn.Directory, "diff", "--check", target, candidate, "--")
	passed := verifiedReview(candidate, "Reviewed the corrected worker result alongside the target change.")
	passed.Checks = append(passed.Checks, completionCheck{Command: "git grep -q '^passing worker$' " + candidate + " -- tracked.txt",
		Status: "passed", Detail: "The merged file contains the corrected value."})
	finishReview(t, fixture, next, passed, 0)
	write(t, filepath.Join(project.Path, "tracked.txt"), resolution)
	gitMust(t, project.Path, "add", "--", "tracked.txt")
	write(t, filepath.Join(project.Path, "tracked.txt"), resolution+"overlapping checkout edit\n")
	overlapStage := gitMust(t, project.Path, "diff", "--cached", "--binary")
	overlapDraft := gitMust(t, project.Path, "diff", "--binary")
	runCycle(t, engine)
	assertProjectReviewHeld(t, engine, project, run, `overlaps "tracked.txt"`, false)
	if gitMust(t, project.Path, "rev-parse", "pilot") != target || gitMust(t, project.Path, "diff", "--cached", "--binary") != overlapStage ||
		gitMust(t, project.Path, "diff", "--binary") != overlapDraft {
		t.Fatal("approval changed an overlapping staged change or its unstaged draft")
	}
	gitMust(t, project.Path, "restore", "--staged", "--", "tracked.txt")
	runCycle(t, engine)
	board = assertProjectReviewHeld(t, engine, project, run, "local changes", false)
	if board.Runs[run.ID].currentProjectReview().Status != projectReviewGit ||
		gitMust(t, project.Path, "rev-parse", "pilot") != target ||
		!strings.Contains(gitMust(t, project.Path, "diff", "--", "tracked.txt"), "+overlapping checkout edit") ||
		gitMust(t, next.Turn.Directory, "rev-parse", "HEAD") != candidate {
		t.Fatal("the checked candidate or overlapping local change was lost")
	}
	gitMust(t, project.Path, "restore", "--", "tracked.txt")
	runCycle(t, engine)
	state = readState(t, engine.store)
	stored = state.Runs[run.ID]
	if state.Tasks[run.TaskKey].Status != Done || stored.Integration != candidate || stored.Handoff != handoff ||
		stored.currentProjectReview().Report.Commit != candidate || stored.currentProjectReview().Report.Checks[1] != passed.Checks[1] ||
		gitMust(t, project.Path, "rev-parse", "pilot") != candidate || gitMust(t, project.Path, "rev-parse", "main") != run.Base ||
		gitMust(t, project.Path, "status", "--porcelain") != status || gitMust(t, project.Path, "diff", "--binary") != drafts ||
		gitMust(t, project.Path, "diff", "--cached", "--binary") != staged ||
		gitMust(t, run.Worktree, "rev-parse", "HEAD") != fixed || gitMust(t, run.Worktree, "branch", "--show-current") != run.Branch {
		t.Fatal("the runner did not apply exactly the verified candidate and preserve the drafts and worker branch")
	}
	notes, err := os.ReadFile(filepath.Join(project.Path, "notes.txt"))
	must(t, err)
	if string(notes) != "untracked draft\n" {
		t.Fatal("integration changed an untracked draft")
	}
	turn := state.Projects[project.ID].coordinationTurn()
	if turn == nil {
		t.Fatal("integration did not release the successor to the Planning Chat")
	}
	receipt, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-03")
	must(t, err)
	fixture.finish(t, planning.ID, "Assigned the successor.", 0)
	runCycle(t, engine)
	state = readState(t, engine.store)
	successor := state.Runs[receipt.RunID]
	if successor.Base != candidate || state.Tasks[successor.TaskKey].Status != InProgress || len(successor.Prerequisites) != 1 ||
		successor.Prerequisites[0].Integration != candidate || successor.Prerequisites[0].Handoff != handoff {
		t.Fatalf("the successor did not start from the verified integration and its handoff: %+v", successor)
	}
}

func TestFinishedReviewYieldsForConflictDecisionAndRechecksConcurrentApproval(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning := coordinationFixture(t, 2)
	must(t, engine.store.ConfigureCodexReviewer(ctx, project.ID, "auto_review"))
	saveCoordinationPlan(t, engine.store, project, "APP-01", "APP-02", "APP-03")
	runCycle(t, engine)
	turn := readState(t, engine.store).Projects[project.ID].coordinationTurn()
	first, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-01")
	must(t, err)
	second, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-02")
	must(t, err)
	fixture.finish(t, planning.ID, "Assigned both workers.", 0)
	runCycle(t, engine)
	state := readState(t, engine.store)
	runs := []*Run{state.Runs[first.RunID], state.Runs[second.RunID]}
	source := commitReviewFile(t, runs[0].Worktree, "source change\n")
	target := commitReviewFile(t, project.Path, "target change\n")
	write(t, filepath.Join(runs[1].Worktree, "parallel.txt"), "parallel change\n")
	gitMust(t, runs[1].Worktree, "add", "parallel.txt")
	gitMust(t, runs[1].Worktree, "commit", "-m", "Parallel result")
	parallel := gitMust(t, runs[1].Worktree, "rev-parse", "HEAD")
	fixture.finish(t, runs[0].SessionID, "Completed first result.", 0)
	runCycle(t, engine)
	waiting := requireReviewTurn(t, engine, project, runs[0])
	assertConflictedCandidate(t, fixture, waiting, source, target)
	const question = "Which value should tracked.txt keep after the merge?"
	fixture.finish(t, waiting.Turn.SessionID, blockingInputMarker+"\n"+question, 0)
	fixture.finish(t, runs[1].SessionID, "Completed independent result.", 0)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	limit, required := 1, true
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &required, ProjectAgentLimitDefault: &limit}))
	runCycle(t, engine)
	board := assertProjectReviewHeld(t, engine, project, runs[0], question, false)
	next := requireReviewTurn(t, engine, project, runs[1])
	if board.ReviewerSessions[runs[0].TaskKey] != waiting.Turn.SessionID ||
		gitMust(t, waiting.Turn.Directory, "rev-parse", "MERGE_HEAD") != source || next.Result.TargetCommit != target ||
		len(next.Result.Conflicts) != 0 || next.Result.PreparedCommit == parallel {
		t.Fatal("the unanswered conflict lost its session or blocked a second candidate for the same target")
	}
	reviewer, err := engine.watchCodex(ctx, runs[0].TaskKey, waiting.Turn.SessionID)
	must(t, err)
	if reviewer.ID != waiting.Turn.SessionID || reviewer.CWD != waiting.Turn.Directory || reviewer.Input.Question != question {
		t.Fatalf("watching the reviewer lost its thread, worktree, or question: %+v", reviewer)
	}
	if _, err := engine.watchCodex(ctx, runs[0].TaskKey, next.Turn.SessionID); err == nil {
		t.Fatal("watching the review opened a different reviewer's thread")
	}
	if err := engine.accept(ctx, runs[0].TaskKey, acceptance{Approve: true, RunID: runs[0].ID}); err == nil {
		t.Fatal("approval bypassed the reviewer's pending decision")
	}
	resumed := resolveCandidate(t, waiting, "target and source change\n")
	fixture.humanTurn(t, waiting.Turn.SessionID, 0)
	gitMust(t, waiting.Turn.Directory, "diff", "--check", target, resumed, "--")
	gitMust(t, next.Turn.Directory, "diff", "--check", target, next.Result.PreparedCommit, "--")
	finishReview(t, fixture, waiting, verifiedReview(resumed, "Checked the selected resolution."), 0)
	finishReview(t, fixture, next, verifiedReview(next.Result.PreparedCommit, "Checked the independent changes on the target."), 0)
	runCycle(t, engine)
	state = readState(t, engine.store)
	candidates := []string{resumed, next.Result.PreparedCommit}
	approvals := make(chan error, len(runs))
	for _, run := range runs {
		stored := state.Runs[run.ID]
		if stored.currentProjectReview().Status != projectReviewManual {
			t.Fatal("the reviewer bypassed required approval")
		}
		go func() {
			approvals <- engine.accept(ctx, run.TaskKey, acceptance{Approve: true, RunID: run.ID, RunUpdated: &stored.Updated})
		}()
	}
	var stale int
	for range len(runs) {
		if err := <-approvals; err != nil {
			if !strings.Contains(err.Error(), "fresh candidate") {
				t.Fatal(err)
			}
			stale++
		}
	}
	state = readState(t, engine.store)
	head := gitMust(t, project.Path, "rev-parse", "HEAD")
	winner := slices.Index(candidates, head)
	if stale != 1 || winner < 0 || state.Tasks[runs[winner].TaskKey].Status != Done || state.Tasks[runs[1-winner].TaskKey].Status != Review {
		t.Fatal("both approvals used the same recorded target")
	}
	loser := runs[1-winner]
	runCycle(t, engine)
	fresh := requireReviewTurn(t, engine, project, loser)
	if fresh.Result.TargetCommit != head || fresh.Turn.ID == waiting.Turn.ID || fresh.Turn.ID == next.Turn.ID {
		t.Fatal("the stale approval did not produce a fresh review against the new target")
	}
	final := fresh.Result.PreparedCommit
	if len(fresh.Result.Conflicts) != 0 {
		final = resolveCandidate(t, fresh, "target and source change\n")
	}
	gitMust(t, fresh.Turn.Directory, "diff", "--check", head, final, "--")
	gitMust(t, fresh.Turn.Directory, "merge-base", "--is-ancestor", source, final)
	gitMust(t, fresh.Turn.Directory, "merge-base", "--is-ancestor", parallel, final)
	finishReview(t, fixture, fresh, verifiedReview(final, "Checked the candidate against the advanced target."), 0)
	runCycle(t, engine)
	stored := readState(t, engine.store).Runs[loser.ID]
	must(t, engine.accept(ctx, loser.TaskKey, acceptance{Approve: true, RunID: loser.ID, RunUpdated: &stored.Updated}))
	if gitMust(t, project.Path, "rev-parse", "HEAD") != final || readState(t, engine.store).Tasks[loser.TaskKey].Status != Done {
		t.Fatal("fresh approval did not apply the new candidate")
	}
}

func TestFinishedReviewRefreshesLegacyFailureAfterTargetAdvances(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _, run, source := reviewWorkerFixture(t, "auto_review", "pilot")
	required := true
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &required}))
	runCycle(t, engine)
	old := requireReviewTurn(t, engine, project, run)
	must(t, engine.store.Change(ctx, func(state *State) error {
		saved := &state.Projects[project.ID].ReviewTurn.Result
		saved.TargetCommit, saved.PreparedCommit = "", ""
		return nil
	}))
	const command = "git grep -q '^required-setting$'"
	if _, err := gitText(ctx, old.Turn.Directory, "grep", "-q", "^required-setting$", source); err == nil {
		t.Fatal("the legacy check should fail on the worker-only result")
	}
	failed := projectReviewReport{Decision: "revise", Commit: source, Summary: "The required setting is missing.",
		Checks: []completionCheck{{Command: command, Status: "failed", Detail: "The worker-only tree lacks the setting."}}}
	write(t, filepath.Join(project.Path, "required.conf"), "required-setting\n")
	gitMust(t, project.Path, "add", "--", "required.conf")
	gitMust(t, project.Path, "commit", "-m", "Provide the setting on the target")
	target := gitMust(t, project.Path, "rev-parse", "HEAD")

	engine = fixture.restart(t, engine)
	finishReview(t, fixture, old, failed, 0)
	runCycle(t, engine)
	state := readState(t, engine.store)
	stored := state.Runs[run.ID]
	if stored.currentRepair() != nil || len(fixture.prompts(run.SessionID)) != 1 ||
		stored.currentProjectReview().Status != projectReviewStale {
		t.Fatal("the legacy failure should become stale without sending a repair")
	}
	fresh := requireReviewTurn(t, engine, project, run)
	candidate := fresh.Result.PreparedCommit
	if fresh.Turn.ID == old.Turn.ID || fresh.Result.TargetCommit != target || candidate == source {
		t.Fatal("the advanced target should have a fresh merge candidate")
	}
	gitMust(t, fresh.Turn.Directory, "grep", "-q", "^required-setting$", candidate)
	passed := verifiedReview(candidate, "Checked the setting on the fresh candidate.")
	passed.Checks[0] = completionCheck{Command: command, Status: "passed", Detail: "The fresh merge contains the required setting."}
	finishReview(t, fixture, fresh, passed, 0)
	runCycle(t, engine)
	stored = readState(t, engine.store).Runs[run.ID]
	must(t, engine.accept(ctx, run.TaskKey, acceptance{Approve: true, RunID: run.ID, RunUpdated: &stored.Updated}))
	if gitMust(t, project.Path, "rev-parse", "pilot") != candidate || gitMust(t, run.Worktree, "rev-parse", "HEAD") != source {
		t.Fatal("approval should apply only the newly verified candidate")
	}
}

func TestFinishedReviewRechecksPreUpgradeEvidenceForDivergedTarget(t *testing.T) {
	ctx := context.Background()
	for _, stage := range []string{"in-flight", "approval-pending"} {
		t.Run(stage, func(t *testing.T) {
			engine, fixture, project, _, run, source := reviewWorkerFixture(t, "auto_review", "pilot")
			required := stage == "approval-pending"
			must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &required}))
			runCycle(t, engine)
			old := requireReviewTurn(t, engine, project, run)
			const config = "target-only.txt"
			if _, err := os.Stat(filepath.Join(old.Turn.Directory, config)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the worker-only check failed: %v", err)
			}
			report := verifiedReview(source, "Checked the worker commit before the target advanced.")
			report.Checks[0] = completionCheck{Command: "test ! -e target-only.txt", Status: "passed", Detail: "Target-only file is absent."}
			if required {
				finishReview(t, fixture, old, report, 0)
				engine.confirmFinishedReviews(ctx)
				engine.resolveProjectReviews(ctx)
			}
			// Reopen the review as saved by a runner that checked the worker commit.
			must(t, engine.store.Change(ctx, func(state *State) error {
				var saved *projectReview
				if required {
					saved = state.Runs[run.ID].currentProjectReview()
					if saved == nil || saved.Status != projectReviewManual {
						t.Fatalf("expected a review awaiting approval: %+v", saved)
					}
				} else {
					saved = &state.Projects[project.ID].ReviewTurn.Result
				}
				saved.TargetCommit, saved.PreparedCommit = "", ""
				return nil
			}))
			if required {
				removeReviewCheckout(project.Path, old.Turn.Directory)
			}
			write(t, filepath.Join(project.Path, config), "integration change\n")
			gitMust(t, project.Path, "add", "--", config)
			gitMust(t, project.Path, "commit", "-m", "Advance the target independently")
			target := gitMust(t, project.Path, "rev-parse", "pilot")
			engine = fixture.restart(t, engine)
			if required {
				stored := readState(t, engine.store).Runs[run.ID]
				if err := engine.accept(ctx, run.TaskKey, acceptance{Approve: true, RunID: run.ID, RunUpdated: &stored.Updated}); err == nil ||
					!strings.Contains(err.Error(), "fresh candidate") {
					t.Fatalf("old approval must require a new candidate immediately: %v", err)
				}
			} else {
				finishReview(t, fixture, old, report, 0)
			}
			runCycle(t, engine)
			fresh := requireReviewTurn(t, engine, project, run)
			state := readState(t, engine.store)
			saved := state.Runs[run.ID].currentProjectReview()
			if fresh.Turn.ID == old.Turn.ID || fresh.Result.TargetCommit != target || fresh.Result.Commit != source ||
				fresh.Result.PreparedCommit == source || gitMust(t, project.Path, "rev-parse", "pilot") != target ||
				state.Tasks[run.TaskKey].Status != Review || saved.Status != projectReviewStale || saved.Report.Checks[0] != report.Checks[0] {
				t.Fatal("the worker-only check was applied to the new tree or its evidence was lost")
			}
			if _, err := os.Stat(filepath.Join(fresh.Turn.Directory, config)); err != nil {
				t.Fatalf("the current candidate should fail the saved worker-only check: %v", err)
			}
		})
	}
}

func TestFinishedReviewRefreshesWaitingConflictAfterWorkerCorrection(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _, run, source := reviewWorkerFixture(t, "auto_review", "pilot")
	const targetContent = "target change\n"
	target := commitReviewFile(t, project.Path, targetContent)
	runCycle(t, engine)
	waiting := requireReviewTurn(t, engine, project, run)
	assertConflictedCandidate(t, fixture, waiting, source, target)
	const question = "Which value should tracked.txt keep for the original worker result?"
	fixture.finish(t, waiting.Turn.SessionID, blockingInputMarker+"\n"+question, 0)
	runCycle(t, engine)
	assertProjectReviewHeld(t, engine, project, run, question, false)

	fixed := commitReviewFile(t, run.Worktree, targetContent)
	fixture.humanTurn(t, run.SessionID, 0)
	fixture.finish(t, run.SessionID, "The corrected result agrees with the target.", 0)
	runCycle(t, engine)
	fresh := requireReviewTurn(t, engine, project, run)
	state := readState(t, engine.store)
	prior := state.Runs[run.ID].currentProjectReview()
	if fresh.Turn.ID == waiting.Turn.ID || fresh.Result.TargetCommit != target || fresh.Result.Commit != fixed || len(fresh.Result.Conflicts) != 0 ||
		state.Projects[project.ID].WaitingReviews[run.TaskKey] != nil || prior == nil || prior.Status != projectReviewStale || prior.Commit != source {
		t.Fatal("the corrected result did not supersede the old conflict question")
	}
	candidate := fresh.Result.PreparedCommit
	gitMust(t, fresh.Turn.Directory, "diff", "--check", target, candidate, "--")
	gitMust(t, fresh.Turn.Directory, "merge-base", "--is-ancestor", fixed, candidate)
	finishReview(t, fixture, fresh, verifiedReview(candidate, "Checked the corrected candidate."), 0)
	runCycle(t, engine)
	stored := readState(t, engine.store).Runs[run.ID]
	must(t, engine.accept(ctx, run.TaskKey, acceptance{Approve: true, RunID: run.ID, RunUpdated: &stored.Updated}))
	if gitMust(t, project.Path, "rev-parse", "pilot") != candidate || gitMust(t, run.Worktree, "rev-parse", "HEAD") != fixed {
		t.Fatal("approval did not apply the checked candidate or changed the worker's branch")
	}
}

func TestFinishedReviewRefreshesWaitingConflictAfterTargetAdvance(t *testing.T) {
	ctx := context.Background()
	for _, question := range []struct{ name, reason string }{
		{name: "dashboard", reason: "Which value should tracked.txt keep?"},
		{name: "native", reason: "Waiting for Codex input"},
	} {
		t.Run(question.name, func(t *testing.T) {
			engine, fixture, project, _, run, source := reviewWorkerFixture(t, "auto_review", "pilot")
			target := commitReviewFile(t, project.Path, "conflicting target\n")
			runCycle(t, engine)
			waiting := requireReviewTurn(t, engine, project, run)
			assertConflictedCandidate(t, fixture, waiting, source, target)
			if question.name == "native" {
				fixture.setStatus(waiting.Turn.SessionID, "active", "waitingOnUserInput")
			} else {
				fixture.finish(t, waiting.Turn.SessionID, blockingInputMarker+"\n"+question.reason, 0)
			}
			runCycle(t, engine)
			board := assertProjectReviewHeld(t, engine, project, run, question.reason, false)
			if board.ReviewerSessions[run.TaskKey] != waiting.Turn.SessionID {
				t.Fatal("the current question lost access to its review session")
			}

			advanced := commitReviewFile(t, project.Path, gitMust(t, run.Worktree, "show", source+":tracked.txt")+"\n")
			runCycle(t, engine)
			fresh := requireReviewTurn(t, engine, project, run)
			state := readState(t, engine.store)
			prior := state.Runs[run.ID].currentProjectReview()
			if fresh.Turn.ID == waiting.Turn.ID || fresh.Result.TargetCommit != advanced || len(fresh.Result.Conflicts) != 0 ||
				state.Projects[project.ID].WaitingReviews[run.TaskKey] != nil || prior == nil || prior.Status != projectReviewStale ||
				prior.TargetCommit != target || prior.SessionID != waiting.Turn.SessionID {
				t.Fatal("the obsolete question blocked a fresh review or lost its history")
			}
			if question.name == "native" {
				if gitMust(t, waiting.Turn.Directory, "rev-parse", "MERGE_HEAD") != source {
					t.Fatal("a live native request lost its original checkout")
				}
			} else if _, err := os.Stat(waiting.Turn.Directory); !errors.Is(err, os.ErrNotExist) ||
				state.Sessions[sessionKey(CodexAgent, waiting.Turn.SessionID)].Input.pending() {
				t.Fatal("the completed obsolete question or its checkout remained active")
			}
			candidate := fresh.Result.PreparedCommit
			gitMust(t, fresh.Turn.Directory, "diff", "--check", advanced, candidate, "--")
			gitMust(t, fresh.Turn.Directory, "merge-base", "--is-ancestor", source, candidate)
			finishReview(t, fixture, fresh, verifiedReview(candidate, "Checked the conflict-free candidate against the new target."), 0)
			runCycle(t, engine)
			stored := readState(t, engine.store).Runs[run.ID]
			must(t, engine.accept(ctx, run.TaskKey, acceptance{Approve: true, RunID: run.ID, RunUpdated: &stored.Updated}))
			if gitMust(t, project.Path, "rev-parse", "pilot") != candidate || readState(t, engine.store).Tasks[run.TaskKey].Status != Done {
				t.Fatal("approval did not integrate the fresh candidate")
			}
		})
	}
}

func TestFinishedReviewLimitsRepeatedCheckRepairs(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _, run, commit := reviewWorkerFixture(t, "auto_review", "main")
	longSummary := strings.Repeat("The expected fixture value is missing from the worker result. ", 20) + "The implementation still needs a correction."
	for attempt := 0; attempt <= maxReviewRepairs; attempt++ {
		engine.dispatch(ctx)
		engine.running.Wait()
		reviewer := requireReviewTurn(t, engine, project, run)
		var revision string
		switch attempt {
		case 0:
			revision = gitMust(t, reviewer.Turn.Directory, "rev-parse", "--short", commit)
		case 1:
			revision = "HEAD"
		}
		failed := failingCandidateReview(t, reviewer, revision)
		if attempt == maxReviewRepairs {
			failed.Summary = longSummary
			failed.Criteria[0] = completionCheck{Status: "passed", Detail: "Independent acceptance evidence is now present."}
			failed.Checks = append(failed.Checks, completionCheck{Command: "git grep -q '^secondary value$' " + commit + " -- tracked.txt",
				Status: "failed", Detail: "Secondary value is missing."})
		}
		finishReview(t, fixture, reviewer, failed, 0)
		runCycle(t, engine)
		if attempt < maxReviewRepairs {
			commit = commitReviewFile(t, run.Worktree, fmt.Sprintf("Still failing on attempt %d\n", attempt+1))
			fixture.finish(t, run.SessionID, "Submitted another worker result.", 0)
			engine.reconcile(ctx)
		}
	}
	for range 2 {
		runCycle(t, engine)
		board := assertProjectReviewHeld(t, engine, project, run,
			"The same check failed after 2 repair attempts. Open the original session to fix it and submit an updated result.", false)
		if review := board.Runs[run.ID].currentProjectReview(); review == nil || review.Report == nil || review.Report.Summary != longSummary {
			t.Fatal("the hold did not preserve the reviewer's full summary as evidence")
		}
		if len(board.Runs[run.ID].ApprovalRepairs) != maxReviewRepairs || len(fixture.prompts(run.SessionID)) != maxReviewRepairs+1 ||
			board.Projects[project.ID].ReviewTurn != nil || gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
			t.Fatal("an unchanged failed check retried or continued blocking the reviewer slot")
		}
	}
}

func TestFinishedReviewMatchesFailedChecksAcrossCommitAbbreviations(t *testing.T) {
	candidate := strings.Repeat("abcd", 16)
	source := strings.Repeat("e012", 16)
	target := strings.Repeat("f345", 16)
	review := projectReview{Commit: source, TargetCommit: target, Report: &projectReviewReport{
		Commit: candidate,
		Checks: []completionCheck{
			{Status: "failed", Command: "git diff " + target + ".." + candidate + " -- tracked.txt"},
			{Status: "failed", Command: "git diff F345F3..abcd -- tracked.txt"},
			{Status: "failed", Command: "git grep deadbeef e012e01 -- file_abcd.txt"},
		},
	}}
	want := []string{
		"command git diff <review input>..<review input> -- tracked.txt",
		"command git grep deadbeef <review input> -- file_abcd.txt",
	}
	if got := review.failedChecks(&Run{}, ""); !slices.Equal(got, want) {
		t.Fatalf("failed check identities = %q, want %q", got, want)
	}
}

func TestFinishedReviewMatchesGrepChecksAcrossCandidateForms(t *testing.T) {
	candidate := strings.Repeat("abcd", 10)
	source := strings.Repeat("e012", 10)
	const grep = "git grep --quiet -e '^required value$' -e '^accepted alias$'"
	const paths = " -- tracked.txt"
	review := projectReview{Commit: source, Report: &projectReviewReport{
		Commit: candidate,
		Checks: []completionCheck{
			{Status: "failed", Command: grep + paths},
			{Status: "failed", Command: grep + " " + candidate + paths},
			{Status: "failed", Command: grep + " ABCDABCD" + paths},
			{Status: "failed", Command: grep + ` "HEAD^{tree}"` + paths},
			{Status: "failed", Command: grep + " " + source + paths},
			{Status: "failed", Command: grep + " HEAD" + paths + " | grep '^HEAD:'"},
			{Status: "failed", Command: "git grep -q -e HEAD" + paths},
		},
	}}
	want := []string{
		"command " + grep + paths,
		"command " + grep + " <review input>" + paths,
		"command " + grep + " HEAD" + paths + " | grep '^HEAD:'",
		"command git grep -q -e HEAD" + paths,
	}
	if got := review.failedChecks(&Run{}, ""); !slices.Equal(got, want) {
		t.Fatalf("failed check identities = %q, want %q", got, want)
	}
}

func assertConflictedCandidate(t *testing.T, fixture *projectAgentFixture, reviewer *finishedReviewTurn, source, target string) {
	t.Helper()
	directory := reviewer.Turn.Directory
	if reviewer.Result.Commit != source || reviewer.Result.TargetCommit != target ||
		!slices.Equal(reviewer.Result.Conflicts, []string{"tracked.txt"}) ||
		gitMust(t, directory, "rev-parse", "HEAD") != target || gitMust(t, directory, "rev-parse", "MERGE_HEAD") != source ||
		gitMust(t, directory, "branch", "--show-current") != "" || len(unmergedPaths(context.Background(), directory)) != 1 {
		t.Fatalf("expected a real detached merge conflict with the exact source and target: %+v", reviewer.Result)
	}
	prompts := fixture.prompts(reviewer.Turn.SessionID)
	if len(prompts) != 1 || !strings.Contains(prompts[0], source) || !strings.Contains(prompts[0], target) ||
		!strings.Contains(prompts[0], `- "tracked.txt"`) {
		t.Fatal("the reviewer prompt did not identify the exact merge inputs and conflicting path")
	}
}

func resolveCandidate(t *testing.T, reviewer *finishedReviewTurn, contents string) string {
	t.Helper()
	directory := reviewer.Turn.Directory
	write(t, filepath.Join(directory, "tracked.txt"), contents)
	gitMust(t, directory, "add", "--", "tracked.txt")
	gitMust(t, directory, "commit", "--no-edit")
	return gitMust(t, directory, "rev-parse", "HEAD")
}

func failingCandidateReview(t *testing.T, reviewer *finishedReviewTurn, revision string) projectReviewReport {
	t.Helper()
	args := []string{"grep", "-q", "-e", "^passing worker$", "-e", "^accepted alias$"}
	command := "git grep -q -e '^passing worker$' -e '^accepted alias$'"
	if revision != "" {
		args = append(args, revision)
		command += " " + revision
	}
	args = append(args, "--", "tracked.txt")
	var exit *exec.ExitError
	if _, err := gitText(context.Background(), reviewer.Turn.Directory, args...); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("the implementation check should find neither accepted value: %v", err)
	}
	commit := gitMust(t, reviewer.Turn.Directory, "rev-parse", "--verify", firstNonempty(revision, "HEAD"))
	return projectReviewReport{Decision: "revise", Commit: commit, Summary: "The implementation check could not find the required worker value.",
		Checks:   []completionCheck{{Command: command + " -- tracked.txt", Status: "failed", Detail: "Required value is missing."}},
		Criteria: []completionCheck{{Status: "failed", Detail: "The fixture file should contain the required worker value."}}}
}
