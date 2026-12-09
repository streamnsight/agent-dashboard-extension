// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentdashboard/internal/runnerplatform"
)

func TestProjectAgentReviewsRepairsAndIntegrates(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning, run, first := legacyProjectReviewFixture(t, "auto_review", "main")
	turn := readState(t, engine.store).Projects[project.ID].coordinationTurn()
	const check = "git grep -q '^passing$' "
	const draft = "Reviewed handoff edited on the original card."
	must(t, engine.saveReviewDraft(ctx, run.TaskKey, run.ID, draft))
	if _, err := gitText(ctx, run.Worktree, "grep", "-q", "^passing$", first, "--", "tracked.txt"); err == nil {
		t.Fatal("the first worker result should fail the review check")
	}
	failed := projectReviewReport{Decision: "revise", Commit: first, Summary: "tracked.txt must contain passing.",
		Tests: []string{check + first + " -- tracked.txt — failed"}}
	submitReviewCLI(t, engine, project, planning, turn.ID, run.Spec.ID, failed)
	fixture.finish(t, planning.ID, "Returned the failing check.", 0)
	runCycle(t, engine)
	board := assertProjectReviewHeld(t, engine, project, run, "tracked.txt must contain passing.", false)
	stored := board.Runs[run.ID]
	prompts := fixture.prompts(run.SessionID)
	if board.Tasks[run.TaskKey].Status != InProgress || stored.SessionID != run.SessionID || len(board.Runs) != 1 ||
		len(prompts) != 2 || !strings.Contains(prompts[1], failed.Summary) || !strings.Contains(prompts[1], failed.Tests[0]) ||
		stored.currentRepair().ReviewDraft != draft ||
		stored.currentProjectReview().Status != projectReviewRepair {
		t.Fatalf("failed review did not return to the original session: %+v %v", stored, prompts)
	}

	second := commitReviewFile(t, run.Worktree, "passing\n")
	gitMust(t, run.Worktree, "grep", "-q", "^passing$", second, "--", "tracked.txt")
	fixture.finish(t, run.SessionID, "## Handoff\nCorrected tracked.txt and reran the check.", 0)
	runCycle(t, engine)
	reviewer := requireReviewTurn(t, engine, project, run)
	passed := verifiedReview(second, "Reviewed the corrected file and reproduced the passing check.")
	passed.Checks[0].Command = check + second + " -- tracked.txt"
	engine = fixture.restart(t, engine)
	runCycle(t, engine)
	assertProjectReviewHeld(t, engine, project, run, "checking the worker result", false)
	if head := gitMust(t, project.Path, "rev-parse", "HEAD"); head != run.Base {
		t.Fatal("a review submission integrated while its Planning Chat turn was active")
	}
	finishReview(t, fixture, reviewer, passed, 0)
	engine.confirmFinishedReviews(ctx)
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	engine = fixture.restart(t, engine)
	runCycle(t, engine)
	held := readState(t, engine.store)
	if held.Tasks[run.TaskKey].Status != Review || held.Runs[run.ID].currentProjectReview().Status != projectReviewPending ||
		gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
		t.Fatal("the paused project applied or lost its pending review")
	}
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	runCycle(t, engine)
	assertProjectReviewHeld(t, engine, project, run, finishedWorkReviewHold, false)
	if head := gitMust(t, project.Path, "rev-parse", "HEAD"); head != run.Base {
		t.Fatal("the default VS Code policy let a project review integrate automatically")
	}
	requireReview := false
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &requireReview}))
	runCycle(t, engine)
	state := readState(t, engine.store)
	task, stored := state.Tasks[run.TaskKey], state.Runs[run.ID]
	proof := stored.currentProjectReview()
	if task.Status != Done || stored.Integration != second || stored.Handoff != draft || len(stored.ProjectReviews) != 2 ||
		proof.Status != projectReviewAccepted || proof.Commit != second || proof.Report.Checks[0] != passed.Checks[0] ||
		stored.ProjectReviews[0].Commit != first || stored.ProjectReviews[0].Report.Tests[0] != failed.Tests[0] {
		t.Fatalf("missing accepted commit or prior review evidence after restart: %+v %+v", task, stored.ProjectReviews)
	}
	gitMust(t, project.Path, "merge-base", "--is-ancestor", second, "main")
	turn = state.Projects[project.ID].coordinationTurn()
	receipt, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-03")
	must(t, err)
	runCycle(t, engine)
	successor := readState(t, engine.store).Runs[receipt.RunID]
	if successor.Base != second || len(successor.Prerequisites) != 1 ||
		successor.Prerequisites[0].RunID != run.ID || successor.Prerequisites[0].Handoff != draft {
		t.Fatalf("successor started without the integrated result and reviewed handoff: %+v", successor)
	}
}

func TestProjectAgentRecordsVerificationOnlyWorkerResult(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning := coordinationFixture(t, 2)
	must(t, engine.store.ConfigureCodexReviewer(ctx, project.ID, "auto_review"))
	requireReview := false
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &requireReview}))
	saveCoordinationPlan(t, engine.store, project, "APP-01", "APP-03")
	runCycle(t, engine)
	turn := readState(t, engine.store).Projects[project.ID].coordinationTurn()
	receipt, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-01")
	must(t, err)
	fixture.finish(t, planning.ID, "Assigned APP-01.", 0)
	runCycle(t, engine)
	run := readState(t, engine.store).Runs[receipt.RunID]
	report := passingEvidence(run, run.Base)
	report.Deliverable = "Verified the existing checkout at the recorded starting commit."
	evidence, err := json.Marshal(report)
	must(t, err)
	fixture.finish(t, run.SessionID, "## Handoff\nThe existing checkout passed.\n\n"+verificationPrefix+string(evidence), 0)
	runCycle(t, engine)
	reviewer := requireReviewTurn(t, engine, project, run)
	verified := verifiedReview(run.Base, "Independently checked the existing result.")
	verified.Deliverable = report.Deliverable
	finishReview(t, fixture, reviewer, verified, 0)
	runCycle(t, engine)
	state := readState(t, engine.store)
	stored := state.Runs[run.ID]
	if state.Tasks[run.TaskKey].Status != Done || stored.Deliverable != report.Deliverable ||
		stored.currentProjectReview().Report.Commit != run.Base || stored.Integration != "" {
		t.Fatalf("the verified deliverable was not accepted: %+v", stored)
	}
	if gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
		t.Fatal("verification-only acceptance changed the integration branch")
	}
}

func TestFinishedReviewQueuesUnansweredLegacyOfferWithWorkerEvidence(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning, run, commit := legacyProjectReviewFixture(t, "auto_review", "main")
	report, err := json.Marshal(passingEvidence(run, commit))
	must(t, err)
	fixture.finish(t, run.SessionID, "## Handoff\nVerified the exact worker commit.\n\n"+verificationPrefix+string(report), 0)
	fixture.finish(t, planning.ID, "No separate project review was submitted.", 0)
	runCycle(t, engine)
	reviewer := requireReviewTurn(t, engine, project, run)
	stored := readState(t, engine.store).Runs[run.ID]
	if len(stored.ProjectReviews) != 1 || !strings.Contains(stored.ProjectReviews[0].Reason, "finished without submitting") {
		t.Fatal("the runner lost the legacy attempt")
	}
	requireReview := false
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &requireReview}))
	engine = fixture.restart(t, engine)
	finishReview(t, fixture, reviewer, verifiedReview(commit, "Verified the exact worker commit."), 0)
	runCycle(t, engine)
	state := readState(t, engine.store)
	stored = state.Runs[run.ID]
	if state.Tasks[run.TaskKey].Status != Done || stored.Integration != commit || len(stored.ProjectReviews) != 2 ||
		stored.currentProjectReview().Report.Commit != commit || stored.Handoff != "Verified the exact worker commit." ||
		len(prerequisites(state, state.Tasks[projectTaskKey(project.ID, "APP-03")])) != 0 {
		t.Fatalf("the current worker evidence did not complete the card and release its successor: %+v", stored)
	}
	gitMust(t, project.Path, "merge-base", "--is-ancestor", commit, project.IntegrationBranch)
}

func TestFinishedReviewUsesInheritedReviewerForApproval(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []struct {
		name, reviewer, configReviewer, hold string
		missingRollout                       bool
	}{
		{name: "human reviewer", reviewer: "user", hold: "requires manual approval in Review"},
		{name: "automatic reviewer", reviewer: "auto_review"},
		{name: "native default", configReviewer: "auto_review"},
		{name: "unverifiable reviewer", hold: "approval settings could not be verified"},
		{name: "missing rollout", reviewer: "user", configReviewer: "auto_review", missingRollout: true, hold: "approval settings could not be verified"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			engine, fixture, project, planning, run, commit := reviewWorkerFixture(t, "", "main")
			rollout := fixture.setSavedReviewer(t, planning.ID, scenario.reviewer)
			if scenario.missingRollout {
				must(t, os.Remove(rollout))
			}
			fixture.mu.Lock()
			fixture.configReviewer = scenario.configReviewer
			fixture.mu.Unlock()
			optional := false
			must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &optional}))
			engine = fixture.restart(t, engine)
			runCycle(t, engine)
			reviewer := requireReviewTurn(t, engine, project, run)
			finishReview(t, fixture, reviewer, verifiedReview(commit, "Verified the exact worker commit."), 0)
			runCycle(t, engine)

			board, err := engine.Board(ctx, project.ID)
			must(t, err)
			if board.Projects[project.ID].CodexApprovalReviewer != "" {
				t.Fatal("the review must use the inherited policy")
			}
			if scenario.hold != "" {
				if board.Tasks[run.TaskKey].Status != Review || board.AutomaticReview[run.TaskKey] ||
					!strings.Contains(board.Blocked[run.TaskKey], scenario.hold) || gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
					t.Fatalf("expected an actionable review hold with the target untouched; task=%s reason=%q", board.Tasks[run.TaskKey].Status, board.Blocked[run.TaskKey])
				}
				must(t, engine.accept(ctx, run.TaskKey, acceptance{Approve: true, RunID: run.ID,
					RunUpdated: &board.Runs[run.ID].Updated, Handoff: "Approved the verified commit."}))
			} else if board.Runs[run.ID].currentProjectReview().Status != projectReviewAccepted || board.Runs[run.ID].Handoff != "Verified the exact worker commit." {
				t.Fatal("the inherited automatic policy did not accept the reviewed evidence and handoff")
			}
			current := readState(t, engine.store)
			if current.Tasks[run.TaskKey].Status != Done || gitMust(t, project.Path, "rev-parse", "HEAD") != commit {
				t.Fatal("the reviewed commit did not reach Done and the exact integration target")
			}
		})
	}
}

func TestProjectAgentRechecksInheritedReviewerBeforeIntegration(t *testing.T) {
	ctx := context.Background()
	for _, route := range []string{"dedicated report", "Planning Chat report"} {
		t.Run(route, func(t *testing.T) {
			engine, fixture, project, planning, run, commit := reviewWorkerFixture(t, "", "main")
			if route == "Planning Chat report" {
				turn := startLegacyReview(t, engine, project, planning, run, commit)
				_, err := engine.submitProjectReview(ctx, project.Path, planning.ID, turn.ID, run.Spec.ID, &projectReviewReport{
					Decision: "integrate", Commit: commit, Summary: "Verified the offered commit.", Tests: []string{"git diff --check passed"}})
				must(t, err)
				fixture.finish(t, planning.ID, "Finished reviewing.", 0)
				engine.confirmCoordination(ctx)
			} else {
				runCycle(t, engine)
				finishReview(t, fixture, requireReviewTurn(t, engine, project, run), verifiedReview(commit, "Verified the offered commit."), 0)
				engine.confirmFinishedReviews(ctx)
			}
			path := fixture.setSavedReviewer(t, planning.ID, "auto_review")
			rollout, err := os.ReadFile(path)
			must(t, err)
			optional := false
			must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &optional}))

			var reads int
			var changed error
			fixture.mu.Lock()
			fixture.onThreadRead = func(id string, includeTurns bool) {
				if id == planning.ID && !includeTurns {
					reads++
					if reads == 2 {
						updated := bytes.Replace(rollout, []byte(`"approvals_reviewer":"auto_review"`), []byte(`"approvals_reviewer":"user"`), 1)
						changed = os.WriteFile(path, updated, 0o600)
					}
				}
			}
			fixture.mu.Unlock()
			engine.reviewFinishedWork(ctx)
			fixture.mu.Lock()
			fixture.onThreadRead = nil
			checks, changeErr := reads, changed
			fixture.mu.Unlock()
			must(t, changeErr)

			board, err := engine.Board(ctx, project.ID)
			must(t, err)
			if checks < 2 || board.Tasks[run.TaskKey].Status != Review || board.AutomaticReview[run.TaskKey] ||
				!strings.Contains(board.Blocked[run.TaskKey], "requires manual approval in Review") || gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
				t.Fatalf("changed inherited reviewer must stop integration; reviewer checks=%d task=%s reason=%q", checks, board.Tasks[run.TaskKey].Status, board.Blocked[run.TaskKey])
			}
		})
	}
}

func TestProjectAgentRetriesLegacyIntegrationHoldOnConfiguredBranch(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning, run, commit := legacyProjectReviewFixture(t, "auto_review", "pilot")
	turn := readState(t, engine.store).Projects[project.ID].coordinationTurn()
	report := projectReviewReport{Decision: "integrate", Commit: commit, Summary: "Verified the offered commit.",
		Tests: []string{"git show verified the expected content"}, Handoff: "Verified the exact result for pilot."}
	_, err := engine.submitProjectReview(ctx, project.Path, planning.ID, turn.ID, run.Spec.ID, &report)
	must(t, err)
	fixture.finish(t, planning.ID, "Verified the offered commit.", 0)
	engine.confirmCoordination(ctx)
	const draft = "Keep this overlapping local edit.\n"
	write(t, filepath.Join(project.Path, "tracked.txt"), draft)
	gitMust(t, project.Path, "update-ref", "refs/heads/main", commit, run.Base)

	// This is the persisted shape in 0.1.32 after its approval hit a Git error.
	must(t, engine.store.Change(ctx, func(state *State) error {
		review := state.Runs[run.ID].currentProjectReview()
		review.Status, review.Reason = projectReviewManual, "git merge: Your local changes would be overwritten by merge"
		return nil
	}))
	requireReview := false
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &requireReview}))
	engine = fixture.restart(t, engine)
	runCycle(t, engine)
	board := assertProjectReviewHeld(t, engine, project, run, "would be overwritten by merge", true)
	if board.Tasks[run.TaskKey].Status != Review || gitMust(t, project.Path, "rev-parse", "pilot") != run.Base ||
		gitMust(t, project.Path, "rev-parse", "main") != commit {
		t.Fatal("a release to main satisfied the held integration into pilot")
	}
	contents, err := os.ReadFile(filepath.Join(project.Path, "tracked.txt"))
	must(t, err)
	if string(contents) != draft {
		t.Fatal("the failed integration changed the local edit")
	}
	gitMust(t, project.Path, "restore", "--", "tracked.txt")
	runCycle(t, engine)
	state := readState(t, engine.store)
	stored := state.Runs[run.ID]
	if state.Tasks[run.TaskKey].Status != Done || stored.Integration != commit || stored.Handoff != report.Handoff ||
		stored.currentProjectReview().Status != projectReviewAccepted || gitMust(t, project.Path, "rev-parse", "pilot") != commit ||
		len(prerequisites(state, state.Tasks[projectTaskKey(project.ID, "APP-03")])) != 0 {
		t.Fatalf("clearing the integration blocker did not accept the exact reviewed result: %+v", stored)
	}
}

func TestProjectAgentRechecksHeldResultOnTargetAfterHumanInput(t *testing.T) {
	ctx := context.Background()
	for _, question := range []bool{false, true} {
		name := "Git hold"
		if question {
			name = "unanswered human request"
		}
		t.Run(name, func(t *testing.T) {
			engine, fixture, project, planning, run, commit := legacyProjectReviewFixture(t, "auto_review", "pilot")
			optional := false
			must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &optional}))
			turn := readState(t, engine.store).Projects[project.ID].coordinationTurn()
			report := projectReviewReport{Decision: "hold", Commit: commit, Summary: "The integration checkout has overlapping local edits."}
			_, err := engine.submitProjectReview(ctx, project.Path, planning.ID, turn.ID, run.Spec.ID, &report)
			must(t, err)
			response := report.Summary
			if question {
				response = "May I integrate this result?\n[[dashboard:needs-input]]"
			}
			fixture.finish(t, planning.ID, response, 0)

			gitMust(t, project.Path, "update-ref", "refs/heads/main", commit, run.Base)
			runCycle(t, engine)
			board := assertProjectReviewHeld(t, engine, project, run, strings.Split(response, "\n")[0], true)
			if board.Projects[project.ID].coordinationTurn() != nil || board.Tasks[run.TaskKey].Status != Review {
				t.Fatal("releasing to main should not reopen or satisfy a hold on pilot")
			}
			gitMust(t, project.Path, "merge", "--ff-only", commit)
			runCycle(t, engine)
			if question {
				board = assertProjectReviewHeld(t, engine, project, run, "May I integrate this result?", true)
				if board.Projects[project.ID].coordinationTurn() != nil || board.Tasks[run.TaskKey].Status != Review {
					t.Fatal("the exact commit on pilot bypassed a human request")
				}
				fixture.humanTurn(t, planning.ID, 0)
				runCycle(t, engine)
			}
			state := readState(t, engine.store)
			reviewer := requireReviewTurn(t, engine, project, run)
			if reviewer.Result.Commit != commit || !reviewer.Result.OnTarget || state.Tasks[run.TaskKey].Status != Review {
				t.Fatal("the runner did not reopen the hold for the exact result on pilot")
			}
			verified := verifiedReview(commit, "Rechecked the exact result on pilot.")
			finishReview(t, fixture, reviewer, verified, 0)
			runCycle(t, engine)
			state = readState(t, engine.store)
			if state.Tasks[run.TaskKey].Status != Done || state.Runs[run.ID].Handoff != verified.Handoff ||
				len(state.Runs[run.ID].ProjectReviews) != 2 || gitMust(t, project.Path, "rev-parse", "pilot") != commit {
				t.Fatal("rechecking the hold did not record the existing result without a second integration")
			}
		})
	}
}

func TestProjectAgentRejectsAChangedWorkerCommitAndUnresolvedCandidate(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning, run, commit := legacyProjectReviewFixture(t, "auto_review", "main")
	requireReview := false
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &requireReview}))
	turn := readState(t, engine.store).Projects[project.ID].coordinationTurn()
	report := projectReviewReport{Decision: "integrate", Commit: commit, Summary: "Verified the first commit."}
	submit := func(dir, session, id string) error {
		_, err := engine.submitProjectReview(ctx, dir, session, turn.ID, id, &report)
		return err
	}
	if err := submit(project.Path, planning.ID, run.Spec.ID); err == nil {
		t.Fatal("integration without test evidence was allowed")
	}
	report.Tests = []string{"git diff --check — passed"}
	if submit(project.Path, run.SessionID, run.Spec.ID) == nil ||
		submit(run.Worktree, planning.ID, run.Spec.ID) == nil || submit(project.Path, planning.ID, "APP-03") == nil {
		t.Fatal("a different session, directory or unoffered card could submit a review")
	}
	report.Commit = run.Base
	if err := submit(project.Path, planning.ID, run.Spec.ID); err == nil {
		t.Fatal("a commit outside the review offer was allowed")
	}
	report.Commit = commit
	must(t, submit(project.Path, planning.ID, run.Spec.ID))
	newCommit := commitReviewFile(t, run.Worktree, "changed after review\n")
	fixture.finish(t, planning.ID, "Verified the first commit.", 0)
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if board.Runs[run.ID].currentProjectReview().Status != projectReviewStale || gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
		t.Fatal("a different worker commit was integrated")
	}

	oldCandidate := requireReviewTurn(t, engine, project, run)
	target := commitReviewFile(t, project.Path, "conflicting integration change\n")
	finishReview(t, fixture, oldCandidate, verifiedReview(newCommit, "Checked the old candidate before the target advanced."), 0)
	runCycle(t, engine)
	reviewer := requireReviewTurn(t, engine, project, run)
	if reviewer.Turn.ID == oldCandidate.Turn.ID || reviewer.Result.TargetCommit != target || reviewer.Result.Commit != newCommit ||
		gitMust(t, reviewer.Turn.Directory, "rev-parse", "MERGE_HEAD") != newCommit {
		t.Fatal("the reviewer did not receive the conflicting merge")
	}
	finishReview(t, fixture, reviewer, verifiedReview(target, "Attempted to submit the unresolved candidate."), 0)
	runCycle(t, engine)
	board = assertProjectReviewHeld(t, engine, project, run, "Commit the resolved merge", false)
	if board.Runs[run.ID].currentRepair() != nil ||
		gitMust(t, project.Path, "rev-parse", "HEAD") != target {
		t.Fatal("the unresolved merge reached the target or returned to the worker")
	}
	engine = fixture.restart(t, engine)
	board = assertProjectReviewHeld(t, engine, project, run, "Commit the resolved merge", false)
	if len(board.Runs[run.ID].ProjectReviews) != 3 || len(fixture.prompts(run.SessionID)) != 1 {
		t.Fatal("restart lost previous review evidence or started an unnecessary worker repair")
	}
}

func TestProjectAgentHoldsUnansweredDecisionsAndRequiredApproval(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []struct{ name, reviewer, rule, reason string }{
		{"VS Code default", "auto_review", "", finishedWorkReviewHold},
		{"Project setting", "user", "", "requires manual approval"},
		{"Repository rule", "auto_review", "Repository requires a human reviewer.", "Repository requires a human reviewer."},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			engine, fixture, project, _, run, commit := reviewWorkerFixture(t, scenario.reviewer, "main")
			if scenario.reason != finishedWorkReviewHold {
				requireReview := false
				must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &requireReview}))
			}
			report := verifiedReview(commit, "Reviewed the committed change.")
			report.ApprovalReason = scenario.rule
			runCycle(t, engine)
			reviewer := requireReviewTurn(t, engine, project, run)
			fixture.setStatus(reviewer.Turn.SessionID, "active", "waitingOnApproval")
			runCycle(t, engine)
			board := assertProjectReviewHeld(t, engine, project, run, "Waiting for Codex", false)
			if board.ReviewerSessions[run.TaskKey] != reviewer.Turn.SessionID {
				t.Fatal("the pending request did not keep a route to its reviewer session")
			}
			fixture.finish(t, reviewer.Turn.SessionID, "Which approach should we ship? [[dashboard:needs-input]]", 0)
			runCycle(t, engine)
			assertProjectReviewHeld(t, engine, project, run, "Which approach should we ship?", false)
			engine = fixture.restart(t, engine)
			runCycle(t, engine)
			assertProjectReviewHeld(t, engine, project, run, "Which approach should we ship?", false)
			if gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
				t.Fatal("the runner integrated a result with an unanswered decision")
			}
			fixture.humanTurn(t, reviewer.Turn.SessionID, 0)
			finishReview(t, fixture, reviewer, report, 0)
			runCycle(t, engine)
			board = assertProjectReviewHeld(t, engine, project, run, scenario.reason, false)
			details, err := engine.Details(ctx, run.TaskKey, false)
			must(t, err)
			if details.HandoffDraft != report.Handoff || gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
				t.Fatal("the runner failed to defer to the reviewer or lost the reviewed handoff")
			}
			// Even if something else already integrated the commit, a required
			// approval remains outstanding until an explicit Review action.
			gitMust(t, project.Path, "merge", "--ff-only", run.Branch)
			runCycle(t, engine)
			assertProjectReviewHeld(t, engine, project, run, scenario.reason, false)
			stored := board.Runs[run.ID]
			must(t, engine.accept(ctx, run.TaskKey, acceptance{Approve: true, RunID: run.ID, RunUpdated: &stored.Updated, Handoff: details.HandoffDraft}))
			state := readState(t, engine.store)
			if state.Tasks[run.TaskKey].Status != Done || state.Runs[run.ID].currentProjectReview().Status != projectReviewAccepted {
				t.Fatal("explicit approval did not accept the reviewed result")
			}
		})
	}
}

func legacyProjectReviewFixture(t *testing.T, approval, branch string) (*Engine, *projectAgentFixture, Project, Session, *Run, string) {
	t.Helper()
	engine, fixture, project, planning, run, commit := reviewWorkerFixture(t, approval, branch)
	startLegacyReview(t, engine, project, planning, run, commit)
	return engine, fixture, project, planning, run, commit
}

func reviewWorkerFixture(t *testing.T, reviewer, branch string) (*Engine, *projectAgentFixture, Project, Session, *Run, string) {
	t.Helper()
	ctx := context.Background()
	engine, fixture, project, planning := coordinationFixture(t, 2)
	must(t, engine.store.ConfigureCodexReviewer(ctx, project.ID, reviewer))
	if branch != project.IntegrationBranch {
		gitMust(t, project.Path, "switch", "-c", branch)
		must(t, engine.store.Change(ctx, func(state *State) error {
			state.Projects[project.ID].IntegrationBranch = branch
			return nil
		}))
		project.IntegrationBranch = branch
	}
	saveCoordinationPlan(t, engine.store, project, "APP-01", "APP-03")
	runCycle(t, engine)
	turn := readState(t, engine.store).Projects[project.ID].coordinationTurn()
	receipt, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-01")
	must(t, err)
	fixture.finish(t, planning.ID, "Assigned APP-01.", 0)
	runCycle(t, engine)
	run := readState(t, engine.store).Runs[receipt.RunID]
	commit := commitReviewFile(t, run.Worktree, "first result\n")
	fixture.finish(t, run.SessionID, "## Handoff\nWorker claims its result is ready.", 0)
	engine.reconcile(ctx)
	run = readState(t, engine.store).Runs[run.ID]
	return engine, fixture, project, planning, run, commit
}

func startLegacyReview(t *testing.T, engine *Engine, project Project, planning Session, run *Run, commit string) *coordinationTurn {
	t.Helper()
	ctx := context.Background()
	codex := engine.providers[CodexAgent].(*Codex)
	client, err := codex.connected(ctx)
	must(t, err)
	turnID, err := newID()
	must(t, err)
	worker := readState(t, engine.store).Sessions[sessionKey(run.Agent, run.SessionID)]
	turn := &coordinationTurn{ID: turnID, SessionID: planning.ID, Directory: planning.CWD, Phase: coordinationSubmitted, Started: nowMillis(),
		Events: map[string]string{handoffEvent(run.Spec.ID): "legacy"}, Reviews: map[string]*projectReview{
			run.Spec.ID: {ID: turnID, RunID: run.ID, RunUpdated: run.Updated, SessionID: planning.ID, Commit: commit,
				TargetBranch: project.IntegrationBranch, WorkerTurn: worker.TurnID},
		}}
	turn.NativeID, err = codex.startTurn(ctx, client, planning, Reply{Text: turn.marker() + "\nReview the offered result."}, codex.projectApprovals(ctx, client, &project))
	must(t, err)
	must(t, engine.store.Change(ctx, func(state *State) error {
		state.Projects[project.ID].Coordination = &projectCoordination{Turn: turn, Seen: turn.Events}
		return nil
	}))
	return turn
}

func requireReviewTurn(t *testing.T, engine *Engine, project Project, run *Run) *finishedReviewTurn {
	t.Helper()
	state := readState(t, engine.store)
	reviewer := state.Projects[project.ID].ReviewTurn
	if reviewer == nil || reviewer.TaskKey != run.TaskKey || reviewer.Turn.Phase != coordinationSubmitted {
		t.Fatalf("expected a dedicated reviewer for %s: ticket %+v, issue %s", run.Spec.ID, reviewer, state.Runs[run.ID].CompletionIssue)
	}
	return reviewer
}

func verifiedReview(commit, handoff string) projectReviewReport {
	return projectReviewReport{Decision: "integrate", Commit: commit, Summary: "Verified the result.",
		Handoff: handoff, Checks: []completionCheck{{Command: "git diff --check", Status: "passed", Detail: "No whitespace errors."}},
		Criteria: []completionCheck{{Status: "passed", Detail: "Verified the fixture content."}}}
}

func finishReview(t *testing.T, fixture *projectAgentFixture, reviewer *finishedReviewTurn, report projectReviewReport, tokens int64) {
	t.Helper()
	encoded, err := json.Marshal(report)
	must(t, err)
	fixture.finish(t, reviewer.Turn.SessionID, reviewReportPrefix+string(encoded), tokens)
}

// Integration unit tests supply a checked result directly. The native fixtures
// exercise receipt and settlement of reviewer turns.
func recordCheckedFixtureResult(t *testing.T, engine *Engine, run *Run, status string, report projectReviewReport) {
	t.Helper()
	ctx := context.Background()
	state := readState(t, engine.store)
	latest, task := state.Runs[run.ID], state.Tasks[run.TaskKey]
	workerTurn, err := engine.finishedWorkerTurn(ctx, state, latest)
	must(t, err)
	id, err := newID()
	must(t, err)
	review := projectReview{ID: id, RunID: run.ID, RunUpdated: latest.Updated, WorkerTurn: workerTurn, Dedicated: true,
		Definition: taskDefinition(task.Spec), TargetBranch: integrationBranch(ctx, *state.Projects[task.ProjectID]),
		Status: status, Reason: finishedWorkReviewHold, Report: &report}
	if report.Commit != run.Base {
		review.Commit = report.Commit
	}
	must(t, engine.store.Change(ctx, func(state *State) error {
		stored := state.Runs[run.ID]
		stored.ProjectReviews = append(stored.ProjectReviews, review)
		return nil
	}))
}

func commitReviewFile(t *testing.T, checkout, contents string) string {
	t.Helper()
	write(t, filepath.Join(checkout, "tracked.txt"), contents)
	gitMust(t, checkout, "commit", "-am", "Update tracked.txt")
	return gitMust(t, checkout, "rev-parse", "HEAD")
}

func assertProjectReviewHeld(t *testing.T, engine *Engine, project Project, run *Run, reason string, planning bool) Board {
	t.Helper()
	board, err := engine.Board(context.Background(), project.ID)
	must(t, err)
	successor := projectTaskKey(project.ID, "APP-03")
	if board.Tasks[run.TaskKey].Status == Done || !strings.Contains(board.Blocked[run.TaskKey], reason) ||
		board.ReviewInPlanning[run.TaskKey] != planning || board.Tasks[successor].RunID != "" || board.Blocked[successor] != "Waiting for APP-01" {
		t.Fatalf("expected review hold %q (Planning Chat %t) and a blocked successor: %+v %v", reason, planning, board.Blocked, board.ReviewInPlanning)
	}
	return board
}

func submitReviewCLI(t *testing.T, engine *Engine, project Project, planning Session, turnID, taskID string, report projectReviewReport) {
	t.Helper()
	dataDir := engine.store.dataDir
	socketDir, err := runnerplatform.SocketDirectory(dataDir)
	must(t, err)
	listener, closeEndpoint, err := runnerplatform.ListenRunner(dataDir, socketDir)
	must(t, err)
	server := &http.Server{Handler: &localAPI{engine: engine}}
	go func() { _ = server.Serve(listener) }()
	defer closeEndpoint()
	defer server.Close()
	cwd, err := os.Getwd()
	must(t, err)
	must(t, os.Chdir(project.Path))
	defer func() { must(t, os.Chdir(cwd)) }()
	t.Setenv("CODEX_THREAD_ID", planning.ID)
	input, err := json.Marshal(report)
	must(t, err)
	var receipt bytes.Buffer
	must(t, RunProjectAgent(dataDir, []string{"review", turnID, taskID}, bytes.NewReader(input), &receipt))
	if !strings.Contains(receipt.String(), `"status":"submitted"`) {
		t.Fatalf("review CLI did not record the decision: %s", receipt.String())
	}
}
