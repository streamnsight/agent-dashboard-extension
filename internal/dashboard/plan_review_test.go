// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestPlanReviewFollowsSavedDraft(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), ClaudeAgent)
	engine, _, _ := simulatedEngine(store)
	plan := filepath.Join(project.Path, "PLAN.md")
	check := func(markdown string, changes, issues int, empty, needsReview bool) string {
		t.Helper()
		preview, err := store.Preview(ctx, project.ID)
		must(t, err)
		if preview.NeedsReview != needsReview || len(preview.Changes) != changes || len(preview.Issues) != issues {
			t.Fatalf("unexpected saved draft preview: %+v", preview)
		}
		for _, scope := range []string{"", project.ID} {
			board, err := engine.Board(ctx, scope)
			must(t, err)
			summary := board.Plans[project.ID]
			if summary.Revision != revisionOf([]byte(markdown)) || summary.NeedsReview != needsReview ||
				summary.ChangeCount != changes || summary.IssueCount != issues || summary.Empty != empty {
				t.Fatalf("unexpected saved draft on board %q: %+v", scope, summary)
			}
		}
		return revisionOf([]byte(markdown))
	}
	checkMissing := func() {
		t.Helper()
		if _, err := store.Preview(ctx, project.ID); !os.IsNotExist(err) {
			t.Fatalf("a missing file should not replace a reviewed preview: %v", err)
		}
		for _, scope := range []string{"", project.ID} {
			board, err := engine.Board(ctx, scope)
			must(t, err)
			if summary := board.Plans[project.ID]; summary != (planSummary{Empty: true}) {
				t.Fatalf("a missing plan should offer Planning Chat without a saved revision: %+v", summary)
			}
		}
	}
	check(DraftTemplate, 0, 0, true, false)
	must(t, os.Remove(plan))
	checkMissing()
	if _, err := os.Stat(plan); !os.IsNotExist(err) {
		t.Fatalf("checking a missing draft changed the plan: %v", err)
	}
	write(t, plan, " \n\t\n")
	check(" \n\t\n", 0, 0, true, false)
	draft := "## Tasks\n" + taskMarkdown("APP-01", "none", ClaudeAgent)
	write(t, plan, draft)
	revision := check(draft, 1, 0, false, true)
	if len(readState(t, store).Tasks) != 0 {
		t.Fatal("an unpublished plan queued work")
	}
	must(t, os.Rename(plan, plan+".saved"))
	if _, err := store.Publish(ctx, project.ID, revision, false); !os.IsNotExist(err) {
		t.Fatalf("publishing a missing first draft returned %v", err)
	}
	checkMissing()
	must(t, os.Rename(plan+".saved", plan))
	invalid := strings.ReplaceAll(draft, "Depends on: none", "Depends on: APP-99")
	write(t, plan, invalid)
	invalidRevision := check(invalid, 1, 1, false, true)
	if _, err := store.Publish(ctx, project.ID, revision, false); err == nil || !strings.Contains(err.Error(), "changed since preview") {
		t.Fatalf("publishing the stale preview returned %v", err)
	}
	if _, err := store.Publish(ctx, project.ID, invalidRevision, false); err == nil || !strings.Contains(err.Error(), "APP-99") {
		t.Fatalf("publishing the invalid draft returned %v", err)
	}
	state := readState(t, store)
	current := state.Projects[project.ID]
	if len(state.Tasks) != 0 || current.Paused != project.Paused ||
		current.HoldNewStarts != project.HoldNewStarts || current.Revision != "" {
		t.Fatal("a failed publication changed the board or the project's run state")
	}

	write(t, plan, draft)
	// Chat intake can queue a card before the first publication.
	_, err := store.QueueTask(ctx, project.ID, "APP-01", revision)
	must(t, err)
	write(t, plan, "")
	check("", 1, 1, false, true)
	write(t, plan, draft)
	_, err = store.Publish(ctx, project.ID, revision, false)
	must(t, err)
	check(draft, 0, 0, false, false)
	// Removing all tasks is a reviewable change to a published plan.
	write(t, plan, "## Tasks\n")
	check("## Tasks\n", 1, 0, false, true)
}

func TestPublishRunChoiceSurvivesConcurrentSubmissions(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), ClaudeAgent)
	engine, _, claude := simulatedEngine(store)
	api := localAPI{engine: engine}
	markdown := "## Tasks\n" + taskMarkdown("APP-01", "none", ClaudeAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), markdown)
	revision := revisionOf([]byte(markdown))
	submit := func(start bool) {
		result, err := api.invoke(ctx, apiRequest{Action: "publish", ProjectID: project.ID, Revision: revision, Start: start})
		if err != nil || result != revision {
			t.Errorf("publish with start=%t returned %v, %v", start, result, err)
		}
	}
	var windows sync.WaitGroup
	for _, start := range []bool{false, true} {
		windows.Add(1)
		go func() {
			defer windows.Done()
			submit(start)
		}()
	}
	windows.Wait()
	state := readState(t, store)
	paused := state.Projects[project.ID].Paused
	submit(paused) // Retry the opposite choice.
	if current := readState(t, store); current.Projects[project.ID].Paused != paused || len(current.Tasks) != 1 {
		t.Fatal("another submission overrode the first publication or duplicated its cards")
	}
	var stored []byte
	must(t, store.db.QueryRow(`SELECT markdown FROM published_revisions WHERE project_id = ? AND revision = ?`, project.ID, revision).Scan(&stored))
	if string(stored) != markdown {
		t.Fatalf("publication stored different content: %q", stored)
	}
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 2}))
	runCycle(t, engine)
	if paused && claude.starts != 0 || !paused && claude.starts != 1 {
		t.Fatalf("dispatch did not honor the first publication: paused=%t starts=%d", paused, claude.starts)
	}
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	submit(false)
	runCycle(t, engine)
	if claude.starts != 1 || readState(t, store).Projects[project.ID].Paused {
		t.Fatal("Run did not release the published task or a retry overrode it")
	}
}

func TestPublishHoldLetsAnActiveCodexWorkerContinue(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _ := coordinationFixture(t, 2)
	must(t, engine.store.Change(ctx, func(state *State) error {
		state.Projects[project.ID].PlanningSession = ""
		return nil
	}))
	saveCoordinationPlan(t, engine.store, project, "APP-01")
	runCycle(t, engine)
	firstKey, nextKey := projectTaskKey(project.ID, "APP-01"), projectTaskKey(project.ID, "APP-02")
	state := readState(t, engine.store)
	active := *state.Runs[state.Tasks[firstKey].RunID]
	work := filepath.Join(active.Worktree, "tracked.txt")
	write(t, work, "in-flight changes\n")
	markdown := "## Tasks\n" + strings.ReplaceAll(taskMarkdown("APP-01", "none", CodexAgent), "Implement", "Revise") +
		taskMarkdown("APP-02", "none", CodexAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), markdown)
	_, err := engine.store.Publish(ctx, project.ID, revisionOf([]byte(markdown)), false)
	must(t, err)
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	current := board.Runs[board.Tasks[firstKey].RunID]
	content, err := os.ReadFile(work)
	must(t, err)
	if current.ID != active.ID || current.SessionID != active.SessionID || current.Phase != phaseActive ||
		!current.Spec.equal(active.Spec) || board.Tasks[firstKey].Status != InProgress ||
		string(content) != "in-flight changes\n" || fixture.interrupts() != 0 {
		t.Fatalf("publication changed the in-flight attempt: %+v", current)
	}
	if board.Tasks[nextKey].Status != TODO || board.Tasks[nextKey].RunID != "" || board.Blocked[nextKey] != projectPausedReason ||
		board.ProjectPausing[project.ID] != "" || board.Plans[project.ID].NeedsReview {
		t.Fatalf("the published plan did not hold new starts: %+v", board)
	}
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	runCycle(t, engine)
	if readState(t, engine.store).Tasks[nextKey].Status != InProgress || fixture.interrupts() != 0 {
		t.Fatal("Run did not dispatch the next task alongside the original session")
	}
}

func TestPublishPlanExplainsQueuedReviewUntilRun(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, _, run, commit := reviewWorkerFixture(t, "auto_review", "pilot")
	api := localAPI{engine: engine}
	plan := filepath.Join(project.Path, "PLAN.md")
	original, err := os.ReadFile(plan)
	must(t, err)
	publish := func(heading string) {
		t.Helper()
		markdown := "# " + heading + "\n\n" + string(original)
		write(t, plan, markdown)
		_, err := api.invoke(ctx, apiRequest{Action: "publish", ProjectID: project.ID, Revision: revisionOf([]byte(markdown))})
		must(t, err)
		runCycle(t, engine)
	}
	checkBoards := func(paused bool, stage, reason, reviewerID string) {
		t.Helper()
		for _, scope := range []string{"", project.ID} {
			board, err := engine.Board(ctx, scope)
			must(t, err)
			current, card := board.Projects[project.ID], board.Tasks[run.TaskKey]
			if current.Paused != paused || current.HoldNewStarts != paused || (reviewerID == "" && current.ReviewTurn != nil) ||
				card.Status != Review || card.RunID != run.ID || board.ReviewStage[run.TaskKey] != stage ||
				board.Blocked[run.TaskKey] != reason || board.ReviewerSessions[run.TaskKey] != reviewerID {
				t.Errorf("scope %q has pause %t/%t, stage %q, reason %q, and reviewer %q", scope, current.Paused, current.HoldNewStarts,
					board.ReviewStage[run.TaskKey], board.Blocked[run.TaskKey], board.ReviewerSessions[run.TaskKey])
			}
		}
	}

	publish("Notes for the next revision")
	checkBoards(true, "queued", "Project paused after Publish Plan. Select Run to resume review.", "")
	paused := false
	_, err = api.invoke(ctx, apiRequest{Action: "projectRunState", ProjectID: project.ID, Paused: &paused})
	must(t, err)
	runCycle(t, engine)
	reviewer := requireReviewTurn(t, engine, project, run)
	if reviewer.Result.RunID != run.ID || reviewer.Result.Commit != commit || len(fixture.prompts(reviewer.Turn.SessionID)) != 1 {
		t.Fatal("Run did not send the original result to its reviewer once")
	}
	checkBoards(false, "checking", "The reviewer is checking the worker result", reviewer.Turn.SessionID)

	const question = "Which result should the reviewer use?"
	fixture.finish(t, reviewer.Turn.SessionID, blockingInputMarker+"\n"+question, 0)
	publish("Notes while the reviewer is waiting")
	checkBoards(true, "decision", question, reviewer.Turn.SessionID)
}
