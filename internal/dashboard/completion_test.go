// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type completionAgent struct {
	*repairFixtureAgent
	response string
	onRead   func(*SessionDetails)
}

func (a *completionAgent) Details(ctx context.Context, session Session) (SessionDetails, error) {
	details, err := a.repairFixtureAgent.Details(ctx, session)
	if a.onRead != nil {
		a.onRead(&details)
	}
	details.completionResponse = a.response
	return details, err
}

func completionFixture(t *testing.T) (*Engine, *completionAgent, Project, *Run, string) {
	t.Helper()
	engine, agent, _, project, run, dependent := approvalRepairFixture(t)
	worker := &completionAgent{repairFixtureAgent: agent}
	engine.providers[CodexAgent] = worker
	must(t, engine.store.ConfigureCodexReviewer(context.Background(), project.ID, "auto_review"))
	requireReview := false
	must(t, engine.syncReviewPolicy(context.Background(), reviewPolicyUpdate{ReviewDefault: &requireReview}))
	return engine, worker, project, run, dependent
}

func completionCommit(t *testing.T, run *Run, text string) string {
	t.Helper()
	write(t, filepath.Join(run.Worktree, "tracked.txt"), text)
	gitMust(t, run.Worktree, "commit", "-am", "Verified task result")
	return gitMust(t, run.Worktree, "rev-parse", "HEAD")
}

func passingEvidence(run *Run, commit string) completionEvidence {
	return completionEvidence{RunID: run.ID, Definition: taskDefinition(run.Spec), Commit: commit,
		Tests:    []completionCheck{{Command: "go test ./...", Status: "passed", Detail: "All packages passed."}},
		Criteria: []completionCheck{{Status: "passed", Detail: "Verified the expected content."}}}
}

func (a *completionAgent) finish(run *Run, evidence completionEvidence) {
	encoded, _ := json.Marshal(evidence)
	a.response = "## Handoff\nThe worker verified the result.\n\n" + verificationPrefix + string(encoded)
	a.status(run.SessionID, SessionDone)
}

func finishCheckedFixture(t *testing.T, engine *Engine, worker *completionAgent, run *Run, evidence completionEvidence) {
	t.Helper()
	worker.finish(run, evidence)
	engine.reconcile(context.Background())
	report := verifiedReview(evidence.Commit, "The reviewer verified the result.")
	report.Deliverable = evidence.Deliverable
	recordCheckedFixtureResult(t, engine, run, projectReviewPending, report)
}

func restartCompletionRunner(t *testing.T, engine *Engine) *Engine {
	t.Helper()
	must(t, engine.store.Close())
	store, err := OpenStore(engine.store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })
	restarted := &Engine{store: store, providers: engine.providers, notify: make(chan struct{}, 1)}
	restarted.restoreApprovalRepairs(context.Background())
	return restarted
}

func TestReviewPolicyChangeRechecksFinishedProject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine, worker, project, run, dependent := completionFixture(t)
	required, optional := true, false
	update := reviewPolicyUpdate{
		ReviewDefault: &optional, ReviewWorkspace: "file:///registered.code-workspace",
		ReviewFolders: []projectPreferenceUpdate{{Path: project.Path, Workspace: &required}},
	}
	must(t, engine.syncReviewPolicy(ctx, update))
	commit := completionCommit(t, run, "verified change\n")
	finishCheckedFixture(t, engine, worker, run, passingEvidence(run, commit))
	runCycle(t, engine)

	// Neither a different workspace with no override nor the task's worktree
	// should clear the registered workspace override.
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{
		ReviewDefault: &optional, ReviewWorkspace: "file:///other.code-workspace",
		ReviewFolders: []projectPreferenceUpdate{{Path: project.Path}, {Path: run.Worktree, Folder: &optional}},
	}))
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if board.Tasks[run.TaskKey].Status != Review || board.Blocked[run.TaskKey] != finishedWorkReviewHold ||
		board.Tasks[dependent].RunID != "" || gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
		t.Fatalf("the workspace review requirement did not hold the result: %+v", board.Blocked)
	}

	// A native single-folder Workspace setting updates the same folder override.
	engine.reviewWorkRequested.Store(false)
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{
		ReviewDefault: &optional, ReviewFolders: []projectPreferenceUpdate{{Path: project.Path, Folder: &optional}},
	}))
	if !engine.reviewWorkRequested.Swap(false) {
		t.Fatal("the changed policy did not request finished-work review")
	}
	engine.reviewFinishedWork(ctx)
	state := readState(t, engine.store)
	accepted := state.Runs[run.ID]
	if state.Tasks[run.TaskKey].Status != Done || accepted.Integration != commit ||
		accepted.Handoff != "The reviewer verified the result." || len(prerequisites(state, state.Tasks[dependent])) != 0 {
		t.Fatalf("the updated policy did not accept the verified result and release its successor: %+v", accepted)
	}
}

func TestAutomaticApprovalIntegratesRepairsAndReleasesSuccessor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine, worker, project, run, dependent := completionFixture(t)
	const handoff = "Reviewer draft from this run."
	must(t, engine.saveReviewDraft(ctx, run.TaskKey, run.ID, handoff))
	commit := completionCommit(t, run, "task change\n")
	write(t, filepath.Join(project.Path, "tracked.txt"), "parallel integration change\n")
	gitMust(t, project.Path, "commit", "-am", "Independent conflicting change")
	target := gitMust(t, project.Path, "rev-parse", "HEAD")
	write(t, filepath.Join(project.Path, "user draft.txt"), "user draft\n")
	worker.finish(run, passingEvidence(run, commit))
	engine.reconcile(ctx)
	directory := filepath.Join(t.TempDir(), "candidate")
	prepared := projectReview{Commit: commit, TargetBranch: project.IntegrationBranch}
	must(t, prepared.prepareCheckout(ctx, project, run.Base, directory))
	t.Cleanup(func() { removeReviewCheckout(project.Path, directory) })
	if prepared.TargetCommit != target || len(prepared.Conflicts) != 1 || prepared.Conflicts[0] != "tracked.txt" {
		t.Fatalf("expected a conflict against the recorded target: %+v", prepared)
	}
	candidate := resolveCandidate(t, &finishedReviewTurn{Turn: coordinationTurn{Directory: directory}}, "task change\n")
	if _, err := gitText(ctx, directory, "grep", "-q", "^task and parallel changes$", candidate); err == nil {
		t.Fatal("the resolved candidate should fail the reviewer check")
	}
	failed := projectReviewReport{Decision: "revise", Commit: candidate, Summary: "The worker result is missing required content.",
		Checks: []completionCheck{{Command: "git grep -q '^task and parallel changes$'", Status: "failed", Detail: "Expected content is missing."}}}
	recordCheckedFixtureResult(t, engine, run, projectReviewPending, failed)
	must(t, engine.store.Change(ctx, func(state *State) error {
		saved := state.Runs[run.ID].currentProjectReview()
		saved.Commit, saved.TargetCommit, saved.PreparedCommit, saved.Conflicts = commit, target, prepared.PreparedCommit, prepared.Conflicts
		return nil
	}))
	engine = restartCompletionRunner(t, engine)
	runCycle(t, engine)
	state := readState(t, engine.store)
	if state.Tasks[run.TaskKey].Status != InProgress || state.Tasks[dependent].RunID != "" ||
		worker.replied != run.SessionID || !strings.Contains(worker.reply.Text, failed.Checks[0].Command) ||
		gitMust(t, project.Path, "rev-parse", "HEAD") != target {
		t.Fatal("the failed check did not go back to its original session before successor dispatch")
	}
	if repair := state.Runs[run.ID].currentRepair(); repair.ReviewDraft != handoff || repair.Failure.SourceCommit != commit {
		t.Fatalf("repair lost the reviewed result or draft: %+v", repair)
	}
	gitMust(t, run.Worktree, "merge", "--no-commit", "-s", "ours", project.IntegrationBranch)
	write(t, filepath.Join(run.Worktree, "tracked.txt"), "task and parallel changes\n")
	gitMust(t, run.Worktree, "add", "tracked.txt")
	gitMust(t, run.Worktree, "commit", "-m", "Resolve the conflict")
	fixed := gitMust(t, run.Worktree, "rev-parse", "HEAD")
	finishCheckedFixture(t, engine, worker, run, passingEvidence(run, fixed))
	runCycle(t, engine)
	state = readState(t, engine.store)
	accepted := state.Runs[run.ID]
	if state.Tasks[run.TaskKey].Status != Done || accepted.currentProjectReview().Status != projectReviewAccepted || accepted.currentProjectReview().Commit != fixed ||
		accepted.currentProjectReview().Definition != taskDefinition(run.Spec) || accepted.Handoff != handoff || accepted.Integration != fixed {
		t.Fatalf("the repaired result was not accepted with fresh evidence and the saved draft: %+v", accepted)
	}
	next := state.Runs[state.Tasks[dependent].RunID]
	if next == nil || next.Base != fixed || len(next.Prerequisites) != 1 || next.Prerequisites[0].Handoff != handoff ||
		gitMust(t, next.Worktree, "show", "HEAD:tracked.txt") != "task and parallel changes" || worker.starts != 2 {
		t.Fatalf("the successor did not get the accepted result: %+v", next)
	}
	contents, err := os.ReadFile(filepath.Join(project.Path, "user draft.txt"))
	must(t, err)
	if string(contents) != "user draft\n" {
		t.Fatal("approval changed the shared checkout's draft")
	}
	engine = restartCompletionRunner(t, engine)
	state = readState(t, engine.store)
	if state.Runs[run.ID].currentProjectReview().Commit != fixed || state.Runs[run.ID].Handoff != handoff {
		t.Fatal("the accepted record did not survive restart")
	}
}

func TestAutomaticApprovalRetiresGitRepairWhenRecheckedCommitReachesTarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	engine, worker, project, run, dependent := completionFixture(t)
	commit := completionCommit(t, run, "verified change\n")
	write(t, filepath.Join(project.Path, "tracked.txt"), "conflicting change\n")
	gitMust(t, project.Path, "commit", "-am", "Advance the integration branch")
	required := true
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &required}))
	worker.finish(run, passingEvidence(run, commit))
	engine.reconcile(ctx)
	requestRepair(t, engine, run, acceptance{Approve: true, RunID: run.ID})
	state := readState(t, engine.store)
	if repair := state.Runs[run.ID].currentRepair(); repair == nil || repair.State != repairQueued ||
		state.Tasks[run.TaskKey].ReviewKind != "repair" || worker.textTurns != 0 {
		t.Fatal("the unresolved merge conflict should queue a repair")
	}

	gitMust(t, project.Path, "merge", "--no-edit", "-X", "theirs", commit)
	target := gitMust(t, project.Path, "rev-parse", "HEAD")
	gitMust(t, project.Path, "grep", "-q", "^verified change$", target, "--", "tracked.txt")
	engine = restartCompletionRunner(t, engine)
	engine.recheckGitRepairs(ctx)
	recordCheckedFixtureResult(t, engine, run, projectReviewPending, verifiedReview(commit, "Rechecked the existing integration."))
	must(t, engine.store.Change(ctx, func(state *State) error {
		review := state.Runs[run.ID].currentProjectReview()
		review.TargetCommit, review.PreparedCommit, review.Report.Commit = target, target, target
		return nil
	}))
	optional := false
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &optional}))
	runCycle(t, engine)
	state = readState(t, engine.store)
	stored := state.Runs[run.ID]
	if state.Tasks[run.TaskKey].Status != Done || stored.Integration != target || stored.currentRepair().State != repairFinished ||
		state.Tasks[dependent].RunID == "" || worker.textTurns != 0 || gitMust(t, project.Path, "rev-parse", "HEAD") != target {
		t.Fatalf("the runner did not accept the exact integrated commit before dispatching the obsolete repair: %+v", stored)
	}
}

func TestAutomaticApprovalRecordsVerificationOnlyDeliverable(t *testing.T) {
	t.Parallel()
	engine, worker, project, run, dependent := completionFixture(t)
	report := passingEvidence(run, run.Base)
	report.Deliverable = "Confirmed that the initial repository fixture matches its requirements."
	finishCheckedFixture(t, engine, worker, run, report)
	runCycle(t, engine)
	state := readState(t, engine.store)
	accepted, next := state.Runs[run.ID], state.Runs[state.Tasks[dependent].RunID]
	if state.Tasks[run.TaskKey].Status != Done || accepted.Integration != "" || accepted.currentProjectReview().Report.Commit != run.Base ||
		accepted.Deliverable != report.Deliverable || accepted.Handoff != "The reviewer verified the result." ||
		next == nil || len(next.Prerequisites) != 1 || next.Prerequisites[0].Deliverable != report.Deliverable ||
		gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
		t.Fatalf("verification should record a deliverable and release the successor without a merge: %+v", accepted)
	}
}

func TestWorkerVerificationRejectsFailedAndStaleEvidence(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		change       func(*completionEvidence, *Run)
	}{
		{"failed test", "did not pass", func(report *completionEvidence, _ *Run) { report.Tests[0].Status = "failed" }},
		{"blocked criterion", "lacks passing evidence", func(report *completionEvidence, _ *Run) { report.Criteria[0].Status = "blocked" }},
		{"stale commit", "but the task worktree is at", func(report *completionEvidence, run *Run) { report.Commit = run.Base }},
		{"stale definition", "different run or task definition", func(report *completionEvidence, _ *Run) { report.Definition = "earlier" }},
		{"wrong run", "different run or task definition", func(report *completionEvidence, _ *Run) { report.RunID = "another run" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := &Run{ID: "current-run", Base: "starting-commit", Spec: TaskSpec{Acceptance: []string{"Fixture result passes"}}}
			report := passingEvidence(run, "checked-commit")
			test.change(&report, run)
			if err := report.validate(run, "checked-commit"); err == nil || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("expected the evidence to be rejected for %q, got %v", test.reason, err)
			}
		})
	}
}

func TestAutomaticApprovalRechecksBeforeIntegration(t *testing.T) {
	t.Parallel()
	for _, blocker := range []string{"native question", "native tool approval", "new user default", "project paused", "new commit", "new task definition", "new default integration branch"} {
		t.Run(blocker, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			engine, worker, project, run, dependent := completionFixture(t)
			if blocker == "new default integration branch" {
				must(t, engine.store.ConfigureProject(ctx, project.ID, CodexAgent, ""))
			}
			commit := completionCommit(t, run, "verified change\n")
			finishCheckedFixture(t, engine, worker, run, passingEvidence(run, commit))
			reads := 0
			worker.onRead = func(details *SessionDetails) {
				reads++
				if reads != 3 {
					return
				}
				switch blocker {
				case "native question", "native tool approval":
					requestType := map[string]string{"native question": "question", "native tool approval": "approval"}[blocker]
					details.Requests = []Request{{ID: "pending", Type: requestType}}
				case "new user default":
					requireReview := true
					must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &requireReview}))
				case "project paused":
					must(t, engine.SetProjectPaused(ctx, project.ID, true))
				case "new commit":
					completionCommit(t, run, "changed after verification\n")
				case "new task definition":
					must(t, engine.store.Change(ctx, func(state *State) error {
						state.Tasks[run.TaskKey].Spec.Acceptance = []string{"Different acceptance criteria"}
						return nil
					}))
				case "new default integration branch":
					gitMust(t, project.Path, "branch", "dev", run.Base)
				}
			}
			engine.reviewFinishedWork(ctx)
			state := readState(t, engine.store)
			if reads < 3 || state.Tasks[run.TaskKey].Status != Review || state.Tasks[dependent].RunID != "" ||
				gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
				t.Fatal("automatic approval should stop before changing Git if a guard changes")
			}
			if blocker == "project paused" {
				worker.onRead = nil
				must(t, engine.SetProjectPaused(ctx, project.ID, false))
				runCycle(t, engine)
				current := readState(t, engine.store)
				if current.Tasks[run.TaskKey].Status != Done || current.Tasks[dependent].RunID == "" ||
					gitMust(t, project.Path, "rev-parse", "HEAD") != commit {
					t.Fatal("running the project did not apply the verified result and release its successor")
				}
			}
		})
	}
}

func TestAutomaticApprovalLeavesHumanSignOffInReview(t *testing.T) {
	t.Parallel()
	engine, worker, project, run, dependent := completionFixture(t)
	commit := completionCommit(t, run, "verified change\n")
	report := passingEvidence(run, commit)
	report.HumanReview = "The repository requires a reviewer for this change."
	finishCheckedFixture(t, engine, worker, run, report)
	runCycle(t, engine)
	state := readState(t, engine.store)
	if state.Tasks[run.TaskKey].Status != Review || state.Tasks[dependent].RunID != "" || worker.textTurns != 0 ||
		!strings.Contains(state.Runs[run.ID].currentProjectReview().Reason, report.HumanReview) || gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
		t.Fatal("a required human sign-off should stay available in Review")
	}
	must(t, engine.accept(context.Background(), run.TaskKey, acceptance{Approve: true, RunID: run.ID, Handoff: "Reviewer signed off."}))
	if state := readState(t, engine.store); state.Tasks[run.TaskKey].Status != Done {
		t.Fatal("human approval did not integrate the reviewed work")
	}
}
