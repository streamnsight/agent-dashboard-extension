// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDependentWorkerReceivesAcceptedHandoffsAfterRestart(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	filename := filepath.Join(project.Path, "PLAN.md")
	plan := "## Tasks\n" + taskMarkdown("APP-01", "none", "codex") +
		taskMarkdown("APP-02", "none", "codex") + taskMarkdown("APP-03", "APP-01, APP-02", "codex")
	write(t, filename, plan)
	publishTestPlan(t, store, project)
	engine, codex, _ := simulatedEngine(store)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 2}))
	runCycle(t, engine)
	state := readState(t, store)
	dependent := projectTaskKey(project.ID, "APP-03")
	var expected []PrerequisiteResult
	for _, id := range []string{"APP-01", "APP-02"} {
		key := projectTaskKey(project.ID, id)
		run := state.Runs[state.Tasks[key].RunID]
		if run == nil || run.SessionID == "" {
			t.Fatalf("prerequisite %s did not start", id)
		}
		gitMust(t, run.Worktree, "merge", "--ff-only", project.IntegrationBranch)
		write(t, filepath.Join(run.Worktree, id+".txt"), id+" accepted\n")
		gitMust(t, run.Worktree, "add", id+".txt")
		gitMust(t, run.Worktree, "commit", "-m", "Implement "+id)
		commit := gitMust(t, run.Worktree, "rev-parse", "HEAD")
		codex.status(run.SessionID, SessionDone)
		runCycle(t, engine)
		waiting := readState(t, store).Tasks[dependent]
		if waiting.Status != TODO || waiting.RunID != "" {
			t.Fatalf("a prerequisite in Review released the successor: %+v", waiting)
		}
		handoff := "Verified " + id + ".txt with the project tests."
		recordCheckedFixtureResult(t, engine, run, projectReviewManual, verifiedReview(commit, handoff))
		must(t, engine.accept(ctx, key, acceptance{Approve: true, RunID: run.ID, Handoff: handoff}))
		expected = append(expected, PrerequisiteResult{TaskID: id, RunID: run.ID, Integration: commit, Handoff: handoff})
	}

	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	defer reopened.Close()
	restarted, freshCodex, _ := simulatedEngine(reopened)
	runCycle(t, restarted)
	state = readState(t, reopened)
	run := state.Runs[state.Tasks[dependent].RunID]
	if run == nil || len(freshCodex.launches) != 1 || !slices.Equal(run.Prerequisites, expected) {
		t.Fatalf("successor did not start once with the accepted results: %+v", run)
	}
	for _, result := range expected {
		content, err := os.ReadFile(filepath.Join(run.Worktree, result.TaskID+".txt"))
		must(t, err)
		if string(content) != result.TaskID+" accepted\n" {
			t.Fatalf("successor checkout lacks %s", result.TaskID)
		}
		for _, reference := range []string{result.RunID, result.Integration, result.Handoff} {
			if !strings.Contains(freshCodex.launches[0].Prompt, reference) {
				t.Fatalf("successor prompt lacks %q", reference)
			}
		}
	}

	write(t, filename, strings.Replace(plan, "Implement a change for APP-01.", "Revise APP-01.", 1))
	publishTestPlan(t, reopened, project)
	if stored := readState(t, reopened).Runs[run.ID]; !slices.Equal(stored.Prerequisites, expected) {
		t.Fatalf("publishing a changed prerequisite rewrote the successor's input: %+v", stored.Prerequisites)
	}
}
