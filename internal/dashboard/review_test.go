// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestHandoffDraftFromCurrentReply(t *testing.T) {
	activity := []Activity{
		{Kind: "assistant", Text: "## Handoff\nAn earlier draft."},
		{Kind: "user", Text: "Check the alternate format."},
		{Kind: "command", Text: "## Handoff\nCommand output."},
		{Kind: "assistant", Text: "The alternate format works."},
	}
	if draft := handoffDraft(activity); draft != "" {
		t.Fatalf("suggested an earlier handoff: %q", draft)
	}
	want := "- Kept the alternate format.\n- Changed docs.md.\n- Tests passed.\n- Caveat: requires UTF-8."
	activity = append(activity, Activity{Kind: "assistant", Text: "Done.\n\n## Handoff\n" + want + "\n\n## Tests\nDetails here."})
	if draft := handoffDraft(activity); draft != want {
		t.Fatalf("wrong handoff draft: %q", draft)
	}
}

func TestAcceptedHandoffsTrackTaskDefinitions(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	draft := "## Tasks\n" + taskMarkdown("APP-01", "none", "codex") + taskMarkdown("APP-02", "APP-01", "codex")
	write(t, plan, draft)
	publishTestPlan(t, store, project)
	engine, codex, _ := simulatedEngine(store)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	key := projectTaskKey(project.ID, "APP-01")
	dependent := projectTaskKey(project.ID, "APP-02")
	runCycle(t, engine)
	state := readState(t, store)
	first := state.Runs[state.Tasks[key].RunID]
	codex.status(first.SessionID, SessionDone)
	runCycle(t, engine)
	state = readState(t, store)
	first = state.Runs[first.ID]

	newDraft := strings.Replace(draft, "Implement a change for APP-01.", "Review the second proposal.", 1)
	write(t, plan, newDraft)
	publishTestPlan(t, store, project)
	older := acceptance{RunID: first.ID, RunUpdated: &first.Updated, Deliverable: "First proposal", Handoff: "Reviewed first proposal.\nThe alternative is pending."}
	must(t, engine.accept(ctx, key, older))
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if task := board.Tasks[key]; task.Status != TODO || task.RunID != "" || task.Integration != "" || task.Deliverable != "" || board.Blocked[dependent] != "Waiting for APP-01" {
		t.Fatalf("the earlier result completed the new definition or unblocked its dependent: %+v, %v", task, board.Blocked)
	}

	runCycle(t, engine)
	state = readState(t, store)
	second := state.Runs[state.Tasks[key].RunID]
	if second == nil || second.ID == first.ID || second.Spec.Description != "Review the second proposal." {
		t.Fatalf("the updated definition did not get a new run: %+v", second)
	}
	codex.status(second.SessionID, SessionDone)
	runCycle(t, engine)
	state = readState(t, store)
	second = state.Runs[second.ID]
	if err := engine.accept(ctx, key, older); err == nil || !strings.Contains(err.Error(), "run changed") {
		t.Fatalf("stale review accepted the new run: %v", err)
	}
	staleUpdate := second.Updated - 1
	reviewed := acceptance{RunID: second.ID, RunUpdated: &staleUpdate, Deliverable: "Second proposal", Handoff: "Decision recorded.\nChecks passed."}
	if err := engine.accept(ctx, key, reviewed); err == nil || !strings.Contains(err.Error(), "run changed") {
		t.Fatalf("stale review accepted a newer response from the same run: %v", err)
	}
	reviewed.RunUpdated = &second.Updated
	must(t, engine.accept(ctx, key, reviewed))
	write(t, plan, "# Renamed project plan\n\n"+newDraft)
	publishTestPlan(t, store, project)

	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	engine, _, _ = simulatedEngine(reopened)
	board, err = engine.Board(ctx, project.ID)
	must(t, err)
	if task := board.Tasks[key]; task.Status != Done || task.RunID != second.ID || task.Deliverable != reviewed.Deliverable || board.Blocked[dependent] == "Waiting for APP-01" {
		t.Fatalf("the current definition lost its result after restart: %+v, %v", task, board.Blocked)
	}
	for _, want := range []acceptance{older, reviewed} {
		run := board.Runs[want.RunID]
		if run == nil || run.TaskKey != key || run.AcceptedAt == 0 || run.Handoff != want.Handoff || run.Deliverable != want.Deliverable {
			t.Fatalf("the accepted run lost its original result: %+v", run)
		}
	}
}

func TestImportedHandoffsSurviveResumeAndPlanChanges(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "report"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	draft := "## Tasks\n" + taskMarkdown("APP-01", "none", "codex")
	write(t, plan, draft)
	publishTestPlan(t, store, project)
	engine, _, _ := simulatedEngine(store)
	key := projectTaskKey(project.ID, "APP-01")
	observe := func(status string) {
		t.Helper()
		must(t, store.Change(ctx, func(state *State) error {
			session := Session{ID: "report", Agent: CodexAgent, Title: "Prepare report", TaskID: "APP-01", Status: status}
			return recordObservation(state, session, project.ID)
		}))
	}
	observe(SessionActive)
	observe(SessionDone)
	state := readState(t, store)
	firstID := state.Tasks[key].RunID
	if first := state.Runs[firstID]; first == nil || first.Revision != state.Tasks[key].Revision {
		t.Fatalf("the imported run lost its source revision: %+v", first)
	}
	must(t, engine.accept(ctx, key, acceptance{RunID: firstID, Deliverable: "First report", Handoff: "Reviewed the first report."}))
	observe(SessionActive)
	state = readState(t, store)
	task := state.Tasks[key]
	resumed := state.Runs[task.RunID]
	if task.Status != InProgress || task.RunID == firstID || task.Deliverable != "" || resumed == nil || resumed.SessionID != "report" {
		t.Fatalf("the resumed session did not get a fresh run: %+v", task)
	}
	if first := state.Runs[firstID]; first.Phase != phaseDone || first.Deliverable != "First report" || first.Handoff != "Reviewed the first report." {
		t.Fatalf("the resumed session changed its earlier result: %+v", first)
	}
	observe(SessionDone)
	write(t, plan, strings.Replace(draft, "Implement a change for APP-01.", "Review the alternative.", 1))
	publishTestPlan(t, store, project)
	must(t, engine.accept(ctx, key, acceptance{RunID: resumed.ID, Deliverable: "Updated report", Handoff: "Reviewed the updated report."}))
	observe(SessionActive)
	state = readState(t, store)
	if task := state.Tasks[key]; task.Status != TODO || task.RunID != "" || task.Deliverable != "" {
		t.Fatalf("the imported session claimed the new definition: %+v", task)
	}
	if run := state.Runs[resumed.ID]; run.Phase != phaseDone || run.Handoff != "Reviewed the updated report." {
		t.Fatalf("the imported session lost its superseded handoff: %+v", run)
	}
}
