// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFinishedReviewDrainsBacklogWithBusyAndUnavailablePlanningChat(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning := coordinationFixture(t, 3)
	must(t, engine.store.ConfigureCodexReviewer(ctx, project.ID, "auto_review"))
	optional := false
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &optional}))
	pin := func(id string) {
		t.Helper()
		must(t, engine.store.Change(ctx, func(state *State) error {
			state.Projects[project.ID].PlanningSession = id
			return nil
		}))
	}
	pin("")
	dir := project.Path
	base := gitMust(t, dir, "rev-parse", "HEAD")
	write(t, filepath.Join(dir, "AGENTS.md"), "Review instructions: check the fixture file and run the integration check.\n")
	write(t, filepath.Join(dir, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-00", "none", CodexAgent)+
		taskMarkdown("APP-01", "APP-00", CodexAgent)+taskMarkdown("APP-02", "none", CodexAgent)+
		taskMarkdown("APP-04", "none", CodexAgent)+taskMarkdown("APP-03", "APP-01", CodexAgent))
	publishTestPlan(t, engine.store, project)
	key := func(id string) string { return projectTaskKey(project.ID, id) }
	state := readState(t, engine.store)
	must(t, engine.RecordCompleted(ctx, key("APP-00"), state.Tasks[key("APP-00")].Revision, base, "Verified fixture baseline."))
	runCycle(t, engine)
	state = readState(t, engine.store)
	first, second, newWorker := state.Runs[state.Tasks[key("APP-01")].RunID], state.Runs[state.Tasks[key("APP-02")].RunID],
		state.Runs[state.Tasks[key("APP-04")].RunID]
	commit := commitReviewFile(t, first.Worktree, "completed fixture\n")
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	fixture.setStatus(newWorker.SessionID, "active", "waitingOnUserInput")
	fixture.finish(t, first.SessionID, "## Handoff\nThe worker checked the fixture.", 0)
	runCycle(t, engine)
	fixture.finish(t, second.SessionID, "## Handoff\nThe existing checkout is verified.", 0)
	runCycle(t, engine)
	assertNoReviewer := func(reason string) {
		t.Helper()
		if state := readState(t, engine.store); state.Projects[project.ID].ReviewTurn != nil ||
			state.Tasks[first.TaskKey].Status != Review || state.Tasks[second.TaskKey].Status != Review {
			t.Fatalf("expected the backlog to wait for %s", reason)
		}
	}
	assertNoReviewer("Run")

	pin(planning.ID)
	fixture.setStatus(planning.ID, "active")
	limit := 1
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &optional, ProjectAgentLimitDefault: &limit}))
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	runCycle(t, engine)
	assertNoReviewer("shared capacity")
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 2}))
	runCycle(t, engine)
	assertNoReviewer("project capacity")

	limit = 0
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &optional, ProjectAgentLimitDefault: &limit}))
	must(t, engine.store.Change(ctx, func(state *State) error {
		state.Providers[CodexAgent] = ProviderHealth{Reason: "Codex unavailable"}
		return nil
	}))
	engine.dispatch(ctx)
	assertNoReviewer("Codex availability")
	tokenLimit := int64(20)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 2, TokenLimit: &tokenLimit}))
	must(t, engine.store.Change(ctx, func(state *State) error {
		state.BudgetTokensUsed = tokenLimit
		return nil
	}))
	runCycle(t, engine)
	assertNoReviewer("token budget")
	must(t, engine.resetTokenBudget(ctx))
	runCycle(t, engine)
	reviewer := requireReviewTurn(t, engine, project, first)
	if gitMust(t, reviewer.Turn.Directory, "rev-parse", "HEAD") != commit ||
		gitMust(t, reviewer.Turn.Directory, "branch", "--show-current") != "" ||
		gitMust(t, first.Worktree, "branch", "--show-current") != first.Branch ||
		reviewer.Turn.SessionID == first.SessionID || reviewer.Turn.SessionID == planning.ID {
		t.Fatal("the dedicated reviewer did not use a separate, detached checkout of the worker commit")
	}
	gitMust(t, reviewer.Turn.Directory, "diff", "--check", base, commit, "--")
	prompts := fixture.prompts(reviewer.Turn.SessionID)
	if len(prompts) != 1 || len(fixture.prompts(planning.ID)) != 0 {
		t.Fatal("the finished result was offered to the wrong session or offered more than once")
	}
	for _, required := range []string{"check the fixture file", "git diff " + base + " " + commit, "The task passes its tests.",
		"### APP-00", "Verified fixture baseline.", "The worker checked the fixture."} {
		if !strings.Contains(prompts[0], required) {
			t.Errorf("review prompt missing %q", required)
		}
	}
	fixture.finish(t, newWorker.SessionID, "A new finished result while review is active.", 0)
	runCycle(t, engine)
	if got := requireReviewTurn(t, engine, project, first); got.Turn.ID != reviewer.Turn.ID {
		t.Fatal("a newly completed result replaced the active reviewer")
	}
	finishReview(t, fixture, reviewer, verifiedReview(commit, "Reviewed and verified the committed fixture."), 11)
	fixture.setStatus(planning.ID, "idle")
	pin("unavailable-planning-chat")
	runCycle(t, engine)
	state = readState(t, engine.store)
	if state.Tasks[first.TaskKey].Status != Done || state.BudgetTokensUsed != 11 ||
		state.Runs[first.ID].Handoff != "Reviewed and verified the committed fixture." ||
		len(prerequisites(state, state.Tasks[key("APP-03")])) != 0 ||
		gitMust(t, dir, "rev-parse", project.IntegrationBranch) != commit {
		t.Fatal("the runner did not integrate and record the accepted handoff with the Planning Chat unavailable")
	}
	if _, err := os.Stat(reviewer.Turn.Directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the settled review checkout was not cleaned up: %v", err)
	}
	next := requireReviewTurn(t, engine, project, second)
	verified := verifiedReview(second.Base, "Verified the existing checkout.")
	verified.Deliverable = "Independently checked the verification-only result."
	finishReview(t, fixture, next, verified, 5)
	runCycle(t, engine)
	if state = readState(t, engine.store); state.Tasks[second.TaskKey].Status != Done ||
		state.Runs[second.ID].Deliverable != verified.Deliverable || state.BudgetTokensUsed != 16 {
		t.Fatal("verification-only review did not record its evidence and handoff before yielding its slot")
	}
	requireReviewTurn(t, engine, project, newWorker)
}

func TestFinishedReviewRejectsStaleDraftAndCommit(t *testing.T) {
	ctx := context.Background()
	for _, change := range []string{"published definition", "worker commit", "worker turn"} {
		t.Run(change, func(t *testing.T) {
			engine, fixture, project, _, run, commit := reviewWorkerFixture(t, "auto_review", "main")
			optional := false
			must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &optional}))
			runCycle(t, engine)
			first := requireReviewTurn(t, engine, project, run)
			newCommit := commit
			switch change {
			case "published definition":
				path := filepath.Join(project.Path, "PLAN.md")
				saved, err := os.ReadFile(path)
				must(t, err)
				write(t, path, strings.Replace(string(saved), "Implement a change for APP-01.", "Check the updated requirements.", 1))
				publishTestPlan(t, engine.store, project)
			case "worker commit":
				newCommit = commitReviewFile(t, run.Worktree, "new result\n")
			case "worker turn":
				fixture.humanTurn(t, run.SessionID, 0)
			}
			finishReview(t, fixture, first, verifiedReview(commit, "Evidence for the previous result."), 0)
			runCycle(t, engine)
			state := readState(t, engine.store)
			stored := state.Runs[run.ID]
			if state.Tasks[run.TaskKey].Status == Done || stored.currentProjectReview().Status != projectReviewStale ||
				stored.currentProjectReview().Report.Handoff != "Evidence for the previous result." ||
				gitMust(t, project.Path, "rev-parse", "HEAD") != run.Base {
				t.Fatal("the stale evidence integrated or was lost")
			}
			if change == "published definition" {
				runCycle(t, engine)
				prompts := fixture.prompts(run.SessionID)
				if len(prompts) != 2 || !strings.Contains(prompts[1], "Check the updated requirements.") {
					t.Fatalf("the changed task did not return to its worker: %v", prompts)
				}
				fixture.finish(t, run.SessionID, "Completed the updated task.", 0)
				runCycle(t, engine)
			}
			next := requireReviewTurn(t, engine, project, run)
			if next.Turn.ID == first.Turn.ID || next.Result.Commit != newCommit ||
				next.Result.Definition != taskDefinition(readState(t, engine.store).Tasks[run.TaskKey].Spec) {
				t.Fatal("the queue did not offer the revised task or worker result for fresh checks")
			}
			finishReview(t, fixture, next, verifiedReview(newCommit, "Reviewed the current result."), 0)
			runCycle(t, engine)
			state = readState(t, engine.store)
			if state.Tasks[run.TaskKey].Status != Done || len(state.Runs[run.ID].ProjectReviews) != 2 {
				t.Fatal("the fresh result did not integrate or earlier evidence did not survive")
			}
		})
	}
}
