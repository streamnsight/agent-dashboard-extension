// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestQueueTaskDispatchAndRetry(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	markdown := "## Tasks\n" + taskMarkdown("APP-01", "none", CodexAgent)
	write(t, plan, markdown)
	engine, codex, _ := simulatedEngine(store)
	api := &localAPI{engine: engine}
	request := apiRequest{Action: "queueTask", ProjectID: project.ID, TaskID: "APP-01", Revision: revisionOf([]byte(markdown))}
	result, err := api.invoke(ctx, request)
	must(t, err)
	queued := result.(Task)
	if queued.Spec.ID != request.TaskID || queued.Revision != request.Revision || queued.Status != TODO || !queued.Published {
		t.Fatalf("unexpected intake receipt: %+v", queued)
	}
	select {
	case <-engine.notify:
	default:
		t.Fatal("intake did not wake the scheduler")
	}
	for _, scope := range []string{"", project.ID} {
		board, err := engine.Board(ctx, scope)
		must(t, err)
		if len(board.Tasks) != 1 || !reflect.DeepEqual(board.Tasks[queued.Key], &queued) {
			t.Fatalf("expected one matching card in scope %q, got %+v", scope, board.Tasks)
		}
	}
	global, err := os.ReadFile(filepath.Join(store.dataDir, "GLOBAL_PLAN.md"))
	must(t, err)
	if strings.Count(string(global), "- **APP-01**") != 1 {
		t.Fatalf("expected one card in the global plan: %s", global)
	}

	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	runCycle(t, engine)
	state := readState(t, store)
	task := state.Tasks[queued.Key]
	run := state.Runs[task.RunID]
	if codex.starts != 1 || task.Status != InProgress || run == nil || run.Revision != queued.Revision {
		t.Fatalf("the normal dispatcher did not start the saved task: %+v %+v", task, run)
	}

	withEdits := strings.ReplaceAll(markdown, "Implement", "Revise")
	write(t, plan, withEdits)
	request.Revision = revisionOf([]byte(withEdits))
	assertRetry := func(status string) {
		t.Helper()
		before := readState(t, store)
		result, err := api.invoke(ctx, request)
		must(t, err)
		retried := result.(Task)
		after := readState(t, store)
		if retried.Status != status || retried.RunID != run.ID || !reflect.DeepEqual(&retried, before.Tasks[queued.Key]) || !reflect.DeepEqual(after, before) {
			t.Fatalf("repeat intake altered the card or run: %+v", retried)
		}
	}
	assertRetry(InProgress)
	codex.status(run.SessionID, SessionDone)
	runCycle(t, engine)
	report := verifiedReview(run.Base, "Verified the fixture.")
	report.Deliverable = "Verified the existing fixture."
	recordCheckedFixtureResult(t, engine, run, projectReviewManual, report)
	must(t, engine.accept(ctx, queued.Key, acceptance{Approve: true, RunID: run.ID, Handoff: "Verified the fixture."}))
	assertRetry(Done)
	runCycle(t, engine)
	if codex.starts != 1 {
		t.Fatalf("repeat intake started %d sessions", codex.starts)
	}
}

func TestQueueTaskValidatesSavedTaskAndPrerequisites(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	valid := taskMarkdown("APP-01", "none", CodexAgent)
	dependent := taskMarkdown("APP-01", "APP-02", CodexAgent)
	for _, scenario := range []struct {
		name, tasks, want string
		stale             bool
	}{
		{name: "missing task", tasks: taskMarkdown("APP-02", "none", CodexAgent), want: `task "APP-01" is missing`},
		{name: "invalid task", tasks: taskMarkdown("APP-01", "none", "other"), want: "agent override"},
		{name: "repeated ID", tasks: valid + valid, want: "already used"},
		{name: "missing prerequisite", tasks: dependent, want: "Prerequisite APP-02 is missing"},
		{name: "invalid prerequisite chain", tasks: dependent + taskMarkdown("APP-02", "APP-03", CodexAgent), want: "Prerequisite APP-03 is missing"},
		{name: "cycle through prerequisite", tasks: dependent + taskMarkdown("APP-02", "APP-01", CodexAgent), want: "Dependency cycle"},
		{name: "stale revision", tasks: valid, want: "saved plan changed", stale: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			markdown := "## Tasks\n" + scenario.tasks
			selected := revisionOf([]byte(markdown))
			if scenario.stale {
				markdown = "# Edited after selection\n\n" + markdown
			}
			write(t, plan, markdown)
			if _, err := store.QueueTask(ctx, project.ID, "APP-01", selected); err == nil || !strings.Contains(err.Error(), scenario.want) {
				t.Fatalf("wanted %q, got %v", scenario.want, err)
			}
			state := readState(t, store)
			if len(state.Tasks) != 0 || state.Projects[project.ID].Revision != "" {
				t.Fatal("failed intake changed the board or published revision")
			}
		})
	}
}

func TestQueueTaskLeavesOtherDraftChangesForPublish(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	first := taskMarkdown("APP-01", "none", CodexAgent)
	original := "## Tasks\n" + first + taskMarkdown("APP-02", "none", CodexAgent)
	write(t, plan, original)
	publishTestPlan(t, store, project)
	engine, _, _ := simulatedEngine(store)
	firstKey := projectTaskKey(project.ID, "APP-01")
	commit := gitMust(t, project.Path, "rev-parse", "HEAD")
	must(t, engine.RecordCompleted(ctx, firstKey, revisionOf([]byte(original)), commit, "Verified the prerequisite."))
	before := readState(t, store)

	updated := "## Tasks\n" + strings.ReplaceAll(first, "Implement", "Revise") +
		taskMarkdown("APP-03", "none", CodexAgent) + taskMarkdown("APP-04", "APP-01, APP-03", CodexAgent) +
		taskMarkdown("APP-05", "not-written-yet", CodexAgent)
	write(t, plan, updated)
	queued, err := store.QueueTask(ctx, project.ID, "APP-04", revisionOf([]byte(updated)))
	must(t, err)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if len(board.Tasks) != 3 || board.Projects[project.ID].Revision != before.Projects[project.ID].Revision || board.Blocked[queued.Key] != "Waiting for APP-03" {
		t.Fatalf("expected one added card with a draft prerequisite still waiting: %+v", board)
	}
	for key, task := range before.Tasks {
		if !reflect.DeepEqual(board.Tasks[key], task) {
			t.Fatalf("intake changed the earlier card %s: %+v", key, board.Tasks[key])
		}
	}
	saved, err := os.ReadFile(plan)
	must(t, err)
	if string(saved) != updated {
		t.Fatal("intake edited the saved draft")
	}
	preview, err := store.Preview(ctx, project.ID)
	must(t, err)
	changes := map[string]string{}
	for _, change := range preview.Changes {
		changes[change.ID] = change.Kind
	}
	if !reflect.DeepEqual(changes, map[string]string{"APP-01": "Change", "APP-02": "Remove", "APP-03": "Add", "APP-05": "Add"}) || len(preview.Issues) != 1 {
		t.Fatalf("unexpected remaining draft changes: %+v", preview)
	}

	write(t, plan, original)
	preview, err = store.Preview(ctx, project.ID)
	must(t, err)
	if preview.Revision != preview.PublishedRevision || len(preview.Changes) != 1 || preview.Changes[0].ID != "APP-04" || preview.Changes[0].Kind != "Remove" {
		t.Fatalf("expected the earlier saved revision to offer removal of the intake card: %+v", preview)
	}
	publishTestPlan(t, store, project)
	board, err = engine.Board(ctx, project.ID)
	must(t, err)
	if !reflect.DeepEqual(board.Tasks, before.Tasks) {
		t.Fatalf("publishing the restored draft did not restore the earlier cards: %+v", board.Tasks)
	}

	revised := strings.Replace(updated, "### APP-04 Implement APP-04", "### APP-04 Reintroduced request", 1)
	write(t, plan, revised)
	requeued, err := store.QueueTask(ctx, project.ID, "APP-04", revisionOf([]byte(revised)))
	must(t, err)
	if requeued.Key != queued.Key || requeued.Spec.Title != "Reintroduced request" || requeued.Revision != revisionOf([]byte(revised)) {
		t.Fatalf("the reintroduced card did not use the current saved task: %+v", requeued)
	}
}

func TestQueueTaskRejectsCycleWithExistingCards(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	original := "## Tasks\n" + taskMarkdown("APP-01", "APP-02", CodexAgent) + taskMarkdown("APP-02", "none", CodexAgent)
	write(t, plan, original)
	_, err := store.QueueTask(ctx, project.ID, "APP-01", revisionOf([]byte(original)))
	must(t, err)
	before := readState(t, store)
	updated := "## Tasks\n" + taskMarkdown("APP-01", "none", CodexAgent) + taskMarkdown("APP-02", "APP-01", CodexAgent)
	write(t, plan, updated)
	if _, err = store.QueueTask(ctx, project.ID, "APP-02", revisionOf([]byte(updated))); err == nil || !strings.Contains(err.Error(), "dependency cycle with existing cards") {
		t.Fatalf("expected an error for the cycle with existing cards, got %v", err)
	}
	if !reflect.DeepEqual(readState(t, store), before) {
		t.Fatal("intake changed the earlier card while rejecting the cycle")
	}
}
