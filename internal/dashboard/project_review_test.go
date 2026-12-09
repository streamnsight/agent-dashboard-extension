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
	engine, fixture, project, planning, run, first := projectReviewFixture(t, "auto_review")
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
	turn = readState(t, engine.store).Projects[project.ID].coordinationTurn()
	passed := projectReviewReport{Decision: "integrate", Commit: second, Summary: "The committed result passes the acceptance check.",
		Tests: []string{check + second + " -- tracked.txt — passed"}, Handoff: "Reviewed the corrected file and reproduced the passing check."}
	_, err := engine.submitProjectReview(ctx, project.Path, planning.ID, turn.ID, run.Spec.ID, &passed)
	must(t, err)
	engine = fixture.restart(t, engine)
	runCycle(t, engine)
	assertProjectReviewHeld(t, engine, project, run, "reviewing the worker result", true)
	if head := gitMust(t, project.Path, "rev-parse", "HEAD"); head != run.Base {
		t.Fatal("a review submission integrated while its Planning Chat turn was active")
	}
	fixture.finish(t, planning.ID, "Verified the corrected commit.", 0)
	engine.confirmCoordination(ctx)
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
	assertProjectReviewHeld(t, engine, project, run, finishedWorkReviewHold, true)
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
		proof.Status != projectReviewAccepted || proof.Commit != second || proof.Report.Tests[0] != passed.Tests[0] ||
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
	state := readState(t, engine.store)
	stored := state.Runs[run.ID]
	if state.Tasks[run.TaskKey].Status != Done || stored.Deliverable != report.Deliverable ||
		stored.Completion == nil || stored.Completion.Commit != run.Base || stored.Integration != "" {
		t.Fatalf("the verified deliverable was not accepted: %+v", stored)
	}
	if gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
		t.Fatal("verification-only acceptance changed the integration branch")
	}
}

func TestProjectAgentHoldsChangedCommitAndMergeConflict(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning, run, commit := projectReviewFixture(t, "auto_review")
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
	board := assertProjectReviewHeld(t, engine, project, run, "The worker result changed from "+commit+" to "+newCommit, true)
	if board.Runs[run.ID].currentProjectReview().Status != projectReviewStale || gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
		t.Fatal("a different worker commit was integrated")
	}

	target := commitReviewFile(t, project.Path, "conflicting integration change\n")
	report.Commit, report.Summary = newCommit, "Verified the updated worker commit."
	turn = board.Projects[project.ID].coordinationTurn()
	must(t, submit(project.Path, planning.ID, run.Spec.ID))
	fixture.finish(t, planning.ID, "Verified the new result.", 0)
	runCycle(t, engine)
	board = assertProjectReviewHeld(t, engine, project, run, "merge conflict in tracked.txt", false)
	repair := board.Runs[run.ID].currentRepair()
	if repair == nil || repair.Failure.TargetCommit != target || repair.Failure.SourceCommit != newCommit ||
		gitMust(t, project.Path, "rev-parse", "HEAD") != target {
		t.Fatalf("conflict changed the integration branch or lost its context: %+v", repair)
	}
	engine = fixture.restart(t, engine)
	board = assertProjectReviewHeld(t, engine, project, run, "merge conflict in tracked.txt", false)
	if len(board.Runs[run.ID].ProjectReviews) != 2 || len(fixture.prompts(run.SessionID)) != 2 {
		t.Fatal("restart lost previous review evidence or opened a second repair session")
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
			engine, fixture, project, planning, run, commit := projectReviewFixture(t, scenario.reviewer)
			if scenario.reason != finishedWorkReviewHold {
				requireReview := false
				must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &requireReview}))
			}
			report := projectReviewReport{Decision: "integrate", Commit: commit, Summary: "Verified the worker commit.",
				Tests: []string{"git diff --check — passed"}, Handoff: "Reviewed the committed change.", ApprovalReason: scenario.rule}
			submit := func() {
				turn := readState(t, engine.store).Projects[project.ID].coordinationTurn()
				_, err := engine.submitProjectReview(ctx, project.Path, planning.ID, turn.ID, run.Spec.ID, &report)
				must(t, err)
			}
			submit()
			fixture.setStatus(planning.ID, "active", "waitingOnApproval")
			runCycle(t, engine)
			assertProjectReviewHeld(t, engine, project, run, "Waiting for Codex", true)
			fixture.setStatus(planning.ID, "active")
			fixture.finish(t, planning.ID, "Which approach should we ship? [[dashboard:needs-input]]", 0)
			runCycle(t, engine)
			assertProjectReviewHeld(t, engine, project, run, "Which approach should we ship?", true)
			engine = fixture.restart(t, engine)
			runCycle(t, engine)
			assertProjectReviewHeld(t, engine, project, run, "Which approach should we ship?", true)
			if gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
				t.Fatal("the runner integrated a result with an unanswered decision")
			}
			fixture.humanTurn(t, planning.ID, 0)
			runCycle(t, engine)
			submit()
			fixture.finish(t, planning.ID, "Asked the runner to integrate subject to approval.", 0)
			runCycle(t, engine)
			board := assertProjectReviewHeld(t, engine, project, run, scenario.reason, true)
			details, err := engine.Details(ctx, run.TaskKey, false)
			must(t, err)
			if details.HandoffDraft != report.Handoff || gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
				t.Fatal("the runner failed to defer to the reviewer or lost the reviewed handoff")
			}
			// Even if something else already integrated the commit, a required
			// approval remains outstanding until an explicit Review action.
			gitMust(t, project.Path, "merge", "--ff-only", run.Branch)
			runCycle(t, engine)
			assertProjectReviewHeld(t, engine, project, run, scenario.reason, true)
			stored := board.Runs[run.ID]
			must(t, engine.accept(ctx, run.TaskKey, acceptance{Approve: true, RunID: run.ID, RunUpdated: &stored.Updated, Handoff: details.HandoffDraft}))
			state := readState(t, engine.store)
			if state.Tasks[run.TaskKey].Status != Done || state.Runs[run.ID].currentProjectReview().Status != projectReviewAccepted {
				t.Fatal("explicit approval did not accept the reviewed result")
			}
		})
	}
}

func projectReviewFixture(t *testing.T, reviewer string) (*Engine, *projectAgentFixture, Project, Session, *Run, string) {
	t.Helper()
	ctx := context.Background()
	engine, fixture, project, planning := coordinationFixture(t, 2)
	must(t, engine.store.ConfigureCodexReviewer(ctx, project.ID, reviewer))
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
	runCycle(t, engine)
	prompts := fixture.prompts(planning.ID)
	if len(prompts) != 2 {
		t.Fatalf("expected one assignment and one review prompt: %v", prompts)
	}
	for _, value := range []string{run.Worktree, run.Base, commit, "The task passes its tests.", "review ", "Worker claims its result is ready."} {
		if !strings.Contains(prompts[1], value) {
			t.Fatalf("review prompt was missing %q: %s", value, prompts[1])
		}
	}
	return engine, fixture, project, planning, run, commit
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
