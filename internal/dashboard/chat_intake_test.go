// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/base64"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const intakeThread = "14455504-c4ad-46b4-8bbd-2c03f0fcef00"

func TestChatIntakeFromAnExistingChat(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	other := registerTestProject(t, store, filepath.Join(root, "other"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	intro := "# Product plan\n\n## Tasks\n\nKeep this task section introduction.\n"
	remainder := taskMarkdown("APP-01", "none", CodexAgent) + "\n## Notes\n\nKeep this prose.\n"
	crlf := func(value string) string { return strings.ReplaceAll(value, "\n", "\r\n") }
	original := crlf(intro + remainder)
	write(t, plan, original)
	must(t, os.Chmod(plan, 0o644))
	originalInfo, err := os.Stat(plan)
	must(t, err)
	subfolder := filepath.Join(project.Path, "docs")
	must(t, os.Mkdir(subfolder, 0o700))
	engine, codex, _ := simulatedEngine(store)
	session := Session{Agent: CodexAgent, ID: intakeThread, CWD: subfolder, Status: SessionActive, Title: "Existing project conversation"}
	must(t, store.Change(ctx, func(state *State) error {
		state.Projects[project.ID].Paused = true
		return recordObservation(state, session, project.ID)
	}))
	api := &localAPI{engine: engine}
	request := apiRequest{Action: "chatIntake", Path: subfolder, SessionID: intakeThread}
	raw, err := api.invoke(ctx, request)
	must(t, err)
	if result := raw.(chatIntakeResult); result.Project.ID != project.ID || len(result.Cards) != 1 || result.Managed {
		t.Fatalf("the existing chat should resolve to its enrolled project: %+v", result)
	}
	select {
	case <-engine.notify:
		t.Fatal("status signaled the scheduler")
	default:
	}

	feature := chatTaskRequest{Request: "Please export the results to CSV.", Title: "Export results to CSV", Description: "Add an export action to the results view.", Acceptance: []string{"The CSV contains the visible result columns."}}
	request.Capture = &feature
	if _, err := api.invoke(ctx, request); err == nil || !strings.Contains(err.Error(), "enable Codex Chat Intake") {
		t.Fatalf("capture should require enablement, got %v", err)
	}
	manifest := filepath.Join(store.dataDir, "skills", "agent-dashboard-intake", "SKILL.md")
	must(t, os.MkdirAll(filepath.Dir(manifest), 0o700))
	write(t, manifest, "Installed Dashboard skill.")
	capture := func(input chatTaskRequest) Task {
		t.Helper()
		request.Capture = &input
		raw, err := api.invoke(ctx, request)
		must(t, err)
		card := raw.(chatIntakeResult).Card
		if card == nil || card.ProjectID != project.ID || card.Spec.OriginSession != intakeThread || card.Spec.Title == "" {
			t.Fatalf("invalid card receipt for %q: %+v", input.Title, card)
		}
		return *card
	}
	first := capture(feature)
	bug := capture(chatTaskRequest{Request: "The empty table crashes when I sort it.", Title: "Fix sorting an empty table", Description: "Sorting a table with zero rows crashes the view.", Acceptance: []string{"Sorting an empty table keeps the empty state visible."}})
	check := capture(chatTaskRequest{Request: "Investigate slow report queries.", Title: "Investigate slow report queries", Description: "Measure the report query time and report the causes with evidence.", Acceptance: []string{"The report includes measured timings and identifies the slowest query."}})
	hold := capture(chatTaskRequest{Request: "Change the report timezone.", Title: "Clarify report timezone", Hold: "Which timezone should the generated report use?"})
	must(t, store.Change(ctx, func(state *State) error { return recordObservation(state, session, project.ID) }))
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if len(board.Tasks) != 4 || !board.Projects[project.ID].Paused || board.Blocked[hold.Key] != hold.Spec.Hold || board.Ready != 0 {
		t.Fatalf("incorrect board after capture: %+v", board)
	}
	for _, receipt := range []Task{first, bug, check, hold} {
		if card := board.Tasks[receipt.Key]; card == nil || card.Status != TODO || card.RunID != "" {
			t.Fatalf("expected %s in the project's TODO column: %+v", receipt.Spec.ID, card)
		}
	}
	if _, wrong := readState(t, store).Tasks[projectTaskKey(other.ID, first.Spec.ID)]; wrong {
		t.Fatal("capture added a task to the wrong project")
	}
	saved, err := os.ReadFile(plan)
	must(t, err)
	if !strings.HasPrefix(string(saved), crlf(intro)) || !strings.HasSuffix(string(saved), crlf(remainder)) || len(ParsePlan(saved).Issues) != 0 {
		t.Fatalf("capture changed the existing task or notes, or saved invalid Markdown:\n%s", saved)
	}
	info, err := os.Stat(plan)
	must(t, err)
	if info.Mode().Perm() != originalInfo.Mode().Perm() {
		t.Fatal("capture changed the saved plan's permissions")
	}
	feature.Title = "A different generated title on retry"
	if retry := capture(feature); !reflect.DeepEqual(first, retry) {
		t.Fatalf("retry changed the card: %+v", retry)
	}
	clarification := chatTaskRequest{TaskID: hold.Spec.ID, Revision: hold.Revision, Title: "Use UTC in reports", Description: "Render report timestamps in UTC.", Acceptance: []string{"Exported timestamps are in UTC."}}
	updated := capture(clarification)
	if updated.Key != hold.Key || updated.Spec.Hold != "" || updated.Spec.Title != clarification.Title {
		t.Fatalf("clarification did not update the held card: %+v", updated)
	}
	if retry := capture(clarification); !reflect.DeepEqual(updated, retry) {
		t.Fatalf("retry of a follow-up changed the card: %+v", retry)
	}
	status := apiRequest{Action: "chatIntake", Path: subfolder, SessionID: intakeThread}
	before := readState(t, store)
	raw, err = api.invoke(ctx, status)
	must(t, err)
	if got := raw.(chatIntakeResult); len(got.Cards) != 4 || !reflect.DeepEqual(before, readState(t, store)) {
		t.Fatalf("status changed the plan or queued another card: %+v", got)
	}
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	runCycle(t, engine)
	if codex.starts != 4 {
		t.Fatalf("expected four scheduleable requests, got %d runs", codex.starts)
	}
	clarification.Revision = updated.Revision
	clarification.Title = "A follow-up while the card is running"
	running := capture(clarification)
	if running.Key != hold.Key || running.RunID == "" || running.Spec.Title != updated.Spec.Title || running.Status != InProgress {
		t.Fatalf("in-flight work was replaced by the follow-up: %+v", running)
	}
	must(t, os.Remove(manifest))
	if _, err := api.invoke(ctx, request); err == nil || !strings.Contains(err.Error(), "enable Codex Chat Intake") {
		t.Fatalf("disabling chat intake should stop cached invocations, got %v", err)
	}
}

func TestConcurrentChatIntakeUsesTheLatestSavedPlan(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	otherTask := taskMarkdown("APP-08", "none", CodexAgent)
	write(t, plan, "## Tasks\n"+otherTask)
	start := make(chan struct{})
	type response struct {
		result chatIntakeResult
		err    error
	}
	requests := []string{"Feature A", "Investigate B", "Feature A"}
	results := make(chan response, len(requests))
	for _, title := range requests {
		go func() {
			<-start
			result, _, err := store.captureChatTask(ctx, project.Path, intakeThread, chatTaskRequest{
				Request: title, Title: title, Description: "Work scoped by the request.", Acceptance: []string{"Record the observed result."},
			})
			results <- response{result, err}
		}()
	}
	close(start)
	keys := map[string]string{}
	for range requests {
		received := <-results
		must(t, received.err)
		card := received.result.Card
		if prev := keys[card.Spec.Title]; prev != "" && prev != card.Key {
			t.Fatalf("concurrent retry created %s and %s", prev, card.Key)
		}
		keys[card.Spec.Title] = card.Key
	}
	saved, err := os.ReadFile(plan)
	must(t, err)
	if draft := ParsePlan(saved); len(draft.Tasks) != 3 || len(draft.Issues) != 0 || !strings.HasSuffix(string(saved), otherTask) || len(readState(t, store).Tasks) != 2 {
		t.Fatalf("concurrent intake lost or activated another saved task:\n%s", saved)
	}
	newer := string(saved) + taskMarkdown("APP-09", "none", CodexAgent)
	write(t, plan, newer)
	if err := replaceFileRevision(plan, []byte("Old plan replacement\n"), 0o600, saved); err == nil {
		t.Fatal("a stale save overwrote a concurrent plan edit")
	}
	current, err := os.ReadFile(plan)
	must(t, err)
	if string(current) != newer {
		t.Fatal("the later saved task was lost")
	}
}

func TestChatIntakeAdoptionAndManagedWorktreeRouting(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	engine, _, _ := simulatedEngine(store)
	unenrolled := filepath.Join(root, "Unenrolled & Co")
	must(t, os.Mkdir(unenrolled, 0o700))
	gitMust(t, unenrolled, "init", "-b", "main")
	subfolder := filepath.Join(unenrolled, "docs")
	must(t, os.Mkdir(subfolder, 0o700))
	status, err := engine.chatStatus(ctx, subfolder, intakeThread)
	must(t, err)
	link, err := url.Parse(status.AdoptionURL)
	must(t, err)
	folder, err := base64.RawURLEncoding.DecodeString(link.Query().Get("folder"))
	must(t, err)
	canonical, err := canonicalDirectory(unenrolled)
	must(t, err)
	if status.Project != nil || link.Scheme != "vscode" || link.Path != "/adopt" || filepath.FromSlash(string(folder)) != canonical || link.Query().Get("session") != intakeThread {
		t.Fatalf("adoption should target the exact repository and chat: %+v", status)
	}
	if _, err := os.Stat(filepath.Join(unenrolled, "PLAN.md")); !os.IsNotExist(err) || len(readState(t, store).Projects) != 0 {
		t.Fatal("checking enrollment registered a project or wrote a plan")
	}
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	write(t, plan, "## Tasks\n"+taskMarkdown("APP-01", "none", CodexAgent))
	publishTestPlan(t, store, project)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	runCycle(t, engine)
	state := readState(t, store)
	run := state.Runs[state.Tasks[projectTaskKey(project.ID, "APP-01")].RunID]
	status, err = engine.chatStatus(ctx, run.Worktree, intakeThread)
	must(t, err)
	if !status.Managed || status.Project.ID != project.ID || len(status.Cards) != 0 {
		t.Fatalf("worker worktree should continue its assigned card: %+v", status)
	}
	result, changed, err := store.captureChatTask(ctx, run.Worktree, intakeThread, chatTaskRequest{Request: "Continue the assigned task."})
	must(t, err)
	if changed || !result.Managed || len(readState(t, store).Tasks) != 1 {
		t.Fatalf("worker request created another card: %+v", result)
	}
}
