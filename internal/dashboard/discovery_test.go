// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestClaudeAgentViewMissingJob(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	engine, _, _ := simulatedEngine(store)
	job := Session{ID: "f0f95163-c4e9-4d9d-96c6-9de763817689", Agent: ClaudeAgent, CWD: root,
		Launcher: "claude-background", Token: "f0f95163", Managed: true, Status: SessionWaiting,
		Reason: "Approve the original request", PID: 1234, Updated: nowMillis()}
	newJob := job
	newJob.ID, newJob.Token = "0d61a19e-d8b0-41da-97b8-f56236f853f9", "0d61a19e"
	key, newKey := sessionKey(ClaudeAgent, job.ID), sessionKey(ClaudeAgent, newJob.ID)
	must(t, store.Change(ctx, func(state *State) error {
		state.Sessions[key], state.Sessions[newKey] = &job, &newJob
		return nil
	}))

	snapshot := providerSnapshot{agent: ClaudeAgent, tracked: []Session{job}, err: context.DeadlineExceeded}
	must(t, engine.applySnapshot(ctx, snapshot))
	if observed := readState(t, store).Sessions[key]; observed.AgentViewMissing || observed.PID != job.PID {
		t.Fatalf("failed inventory changed the last observation: %+v", observed)
	}

	snapshot.err = nil
	must(t, engine.applySnapshot(ctx, snapshot))
	state := readState(t, store)
	if observed := state.Sessions[key]; !observed.AgentViewMissing || observed.PID != 0 ||
		observed.Status != job.Status || observed.Reason != job.Reason || observed.Token != job.Token {
		t.Fatalf("successful omission did not preserve the recorded job and request: %+v", observed)
	}
	if state.Sessions[newKey].AgentViewMissing {
		t.Fatal("a poll marked a job it did not yet track as missing")
	}

	tokenOnly := job
	tokenOnly.ID = job.Token
	snapshot.sessions = []Session{tokenOnly}
	must(t, engine.applySnapshot(ctx, snapshot))
	if readState(t, store).Sessions[key].AgentViewMissing {
		t.Fatal("a job present by its Agent View token was still marked missing")
	}
}

func TestClaudeAgentViewRetiredJob(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	engine, _, claude := simulatedEngine(store)
	job := Session{ID: "f0f95163", Agent: ClaudeAgent, CWD: root,
		Launcher: "claude-background", Token: "f0f95163", Managed: true, Status: SessionDone, Updated: nowMillis()}
	key := sessionKey(ClaudeAgent, job.ID)
	must(t, store.Change(ctx, func(state *State) error {
		state.Sessions[key] = &job
		return nil
	}))
	claude.add(job)
	engine.reconcile(ctx)
	if observed := readState(t, store).Sessions[key]; observed == nil || observed.AgentViewMissing {
		t.Fatalf("a completed job still listed in Agent View should remain available: %+v", observed)
	}

	delete(claude.sessions, job.ID)
	engine.reconcile(ctx)
	want := job
	want.AgentViewMissing = true
	if observed := readState(t, store).Sessions[key]; !reflect.DeepEqual(observed, &want) {
		t.Fatalf("a successful poll must mark the completed job missing and keep its identity: %+v", observed)
	}
}

func TestClaudeAgentViewResolvesTokenOnlyObservation(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	engine, _, claude := simulatedEngine(store)
	job := Session{ID: "f0f95163-c4e9-4d9d-96c6-9de763817689", Agent: ClaudeAgent, CWD: root,
		Title: "Dashboard fixture job", Launcher: "claude-background", Token: "f0f95163",
		Managed: true, Status: SessionDone, Updated: nowMillis()}
	other := job
	other.ID, other.CWD = "f0f95163-2194-4cbe-b170-2e55c54488a4", t.TempDir()
	key, otherKey := sessionKey(ClaudeAgent, job.ID), sessionKey(ClaudeAgent, other.ID)
	run := Run{ID: "run", TaskKey: "task", Agent: ClaudeAgent, SessionID: job.ID, Worktree: root, Phase: phaseDone}
	must(t, store.Change(ctx, func(state *State) error {
		state.Sessions[key], state.Sessions[otherKey] = &job, &other
		state.Runs[run.ID] = &run
		state.Tasks[run.TaskKey] = &Task{Key: run.TaskKey, RunID: run.ID, Status: Done}
		return nil
	}))
	engine.reconcile(ctx)

	const pending = "Approve the resumed Agent View job"
	claude.add(claudeSession{ID: job.Token, Name: job.Title, CWD: root, Kind: "background",
		State: "blocked", Status: "waiting", WaitingFor: pending, PID: 1234, UpdatedAt: job.Updated + 1}.session())
	engine.reconcile(ctx)
	state := readState(t, store)
	if observed := state.Sessions[key]; observed == nil || observed.AgentViewMissing || observed.Status != SessionWaiting ||
		observed.Reason != pending || observed.PID != 1234 || observed.ID != job.ID || observed.Token != job.Token {
		t.Fatalf("a token-only observation should update the original job and its pending request: %+v", observed)
	}
	if state.Sessions[sessionKey(ClaudeAgent, job.Token)] != nil || state.Runs[run.ID].SessionID != job.ID || state.Tasks[run.TaskKey].Status != Done {
		t.Fatal("the observation changed the completed card or created a second session")
	}
	if observed := state.Sessions[otherKey]; !observed.AgentViewMissing || observed.Status != SessionDone || observed.PID != 0 {
		t.Fatalf("the same token in another worktree changed an unrelated job: %+v", observed)
	}
}

func TestLinkedADE14StaysDoneWhenOriginalChatIsReused(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	directory := filepath.Join(root, "app")
	must(t, os.Mkdir(directory, 0o700))
	engine, codex, _ := simulatedEngine(store)
	provider := &importedReviewProvider{simulator: codex}
	engine.providers[CodexAgent] = provider
	hook := HookEvent{SessionID: "planning-chat", CWD: directory, Event: "UserPromptSubmit", Prompt: "Verify discovery.", TaskID: "ADE-14"}
	observeCodexHook(t, engine, hook)
	nativeKey := sessionKey(CodexAgent, hook.SessionID)
	outsideKey := "external:" + nativeKey
	outside := readState(t, store).Tasks[outsideKey]
	if outside == nil || outside.ProjectID != "" || outside.Status != InProgress {
		t.Fatalf("the original chat was not discovered in Unassigned: %+v", outside)
	}

	project := registerTestProject(t, store, directory, CodexAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("ADE-14", "none", "codex")+taskMarkdown("ADE-15", "ADE-14", "codex"))
	publishTestPlan(t, store, project)
	if moved := readState(t, store).Tasks[outsideKey]; moved == nil || moved.ProjectID != project.ID || moved.RunID != outside.RunID {
		t.Fatalf("registration lost the original card or run: %+v", moved)
	}
	key := projectTaskKey(project.ID, "ADE-14")
	dependentKey := projectTaskKey(project.ID, "ADE-15")
	must(t, engine.LinkImported(ctx, outsideKey, key))
	hook.Event, hook.Prompt, hook.TaskID = "Stop", "", ""
	observeCodexHook(t, engine, hook)
	provider.response("Verified discovery, linkage, and reconnect in both board scopes.")
	details, err := engine.Details(ctx, key, false)
	must(t, err)
	if details.ImportedReview == nil || !details.ImportedReview.CanVerify {
		t.Fatalf("expected verification approval for ADE-14: %+v", details.ImportedReview)
	}
	must(t, engine.accept(ctx, key, acceptance{Approve: true, VerificationOnly: true, RunID: outside.RunID,
		ResultID: details.ImportedReview.ID, Handoff: details.HandoffDraft}))
	accepted := readState(t, store)
	wantTask, wantRun := accepted.Tasks[key], accepted.Runs[outside.RunID]
	if wantTask.Status != Done || wantRun.AcceptedAt == 0 || wantRun.SessionID != hook.SessionID || wantRun.Handoff == "" {
		t.Fatalf("verification did not close the original run: %+v, %+v", wantTask, wantRun)
	}

	// Older runners saved the last task ID with the session, even across turns.
	_, err = store.db.ExecContext(ctx, `UPDATE dashboard_state SET payload = json_set(CAST(payload AS TEXT), ?, ?) WHERE id = 1`,
		`$.sessions."`+nativeKey+`".taskId`, "ADE-14")
	must(t, err)
	must(t, store.Close())
	store, err = OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })
	engine.store = store
	observed := *readState(t, store).Sessions[nativeKey]
	if observed.TaskID != "" {
		t.Fatalf("the old session association survived restart: %q", observed.TaskID)
	}
	observed.FromHook, observed.Status = false, SessionUnknown
	must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{observed}}))
	if readState(t, store).Tasks[outsideKey] != nil {
		t.Fatal("recent history without a live turn created an extra card")
	}

	hook.Event, hook.Prompt = "UserPromptSubmit", "Update the planning draft for the next milestones."
	observeCodexHook(t, engine, hook)
	state := readState(t, store)
	local := state.Tasks[outsideKey]
	if local == nil || local.Status != InProgress || local.ProjectID != project.ID || local.RunID == outside.RunID {
		t.Fatalf("unrelated work did not get its own imported run: %+v", local)
	}
	observed.Status = SessionActive
	for range 3 {
		must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{observed}}))
	}
	provider.activity = append(provider.activity, Activity{Kind: "user", Text: hook.Prompt}, Activity{Kind: "assistant", Text: "Updated the planning draft."})
	hook.Event, hook.Prompt = "Stop", ""
	observeCodexHook(t, engine, hook)
	state = readState(t, store)
	if !reflect.DeepEqual(state.Tasks[key], wantTask) || !reflect.DeepEqual(state.Runs[wantRun.ID], wantRun) {
		t.Fatalf("later turns changed the accepted card or run: %+v, %+v", state.Tasks[key], state.Runs[wantRun.ID])
	}
	if len(state.Tasks) != 3 || len(state.Runs) != 2 || len(state.Sessions) != 1 || state.Tasks[outsideKey].RunID != local.RunID || state.Tasks[outsideKey].Status != Review {
		t.Fatalf("the later work was duplicated or lost: %+v, %+v", state.Tasks, state.Runs)
	}
	dependent := state.Tasks[dependentKey]
	results := prerequisiteResults(state, dependent)
	if len(prerequisites(state, dependent)) != 0 || len(results) != 1 || results[0].RunID != wantRun.ID || results[0].Handoff != wantRun.Handoff {
		t.Fatalf("later turns blocked a completed prerequisite or changed its handoff: %+v", results)
	}
	details, err = engine.Details(ctx, key, false)
	must(t, err)
	if details.ImportedReview != nil || details.Session.ID != hook.SessionID || !reflect.DeepEqual(details.Activity, provider.activity) {
		t.Fatalf("original chat is unavailable or shows later work for approval on ADE-14: %+v", details)
	}
	global, err := os.ReadFile(filepath.Join(store.dataDir, "GLOBAL_PLAN.md"))
	must(t, err)
	if strings.Count(string(global), "**ADE-14**") != 1 || strings.Count(string(global), "**"+local.Spec.ID+"**") != 1 {
		t.Fatalf("the global plan duplicated a card: %s", global)
	}
}

func TestLinkedImportedExplicitFollowUpUsesOriginalSession(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex"))
	publishTestPlan(t, store, project)
	engine, provider, outsideKey := importedReviewFixture(t, store, project.Path)
	key := projectTaskKey(project.ID, "APP-01")
	must(t, engine.LinkImported(ctx, outsideKey, key))
	provider.response("Verified the initial work.")
	details, err := engine.Details(ctx, key, false)
	must(t, err)
	acceptedID := readState(t, store).Tasks[key].RunID
	must(t, engine.accept(ctx, key, acceptance{Approve: true, VerificationOnly: true, RunID: acceptedID,
		ResultID: details.ImportedReview.ID, Handoff: details.HandoffDraft}))
	accepted := readState(t, store).Runs[acceptedID]

	hook := HookEvent{SessionID: accepted.SessionID, CWD: project.Path, Event: "UserPromptSubmit", Prompt: "Check the planning draft."}
	observeCodexHook(t, engine, hook)
	hook.Event, hook.Prompt = "Stop", ""
	observeCodexHook(t, engine, hook)
	outside := readState(t, store).Tasks[outsideKey]
	if outside == nil || outside.Status != Review {
		t.Fatalf("expected the earlier unrelated activity to have a card: %+v", outside)
	}

	hook.Event, hook.Prompt = "UserPromptSubmit", "Dashboard task APP-01\nVerify the result with additional inputs."
	observeCodexHook(t, engine, hook)
	state := readState(t, store)
	current := state.Tasks[key]
	followUp := state.Runs[current.RunID]
	if current.Status != InProgress || followUp == nil || followUp.ID == acceptedID || followUp.SessionID != accepted.SessionID {
		t.Fatalf("the task follow-up did not reuse the original chat: %+v, %+v", current, followUp)
	}

	hook.Event, hook.Prompt = "Stop", ""
	observeCodexHook(t, engine, hook)
	if state := readState(t, store); state.Tasks[key].RunID != followUp.ID || state.Tasks[key].Status != Review {
		t.Fatalf("a status-only observation lost the follow-up: %+v", state.Tasks[key])
	}
	must(t, engine.Reply(ctx, key, Reply{Text: "Include the empty input too."}))
	state = readState(t, store)
	if provider.replied != accepted.SessionID || provider.starts != 0 || state.Tasks[key].RunID != followUp.ID || state.Tasks[key].Status != InProgress {
		t.Fatalf("the unfinished card did not receive its reply in the same run: %+v", state.Tasks[key])
	}
	if !reflect.DeepEqual(state.Runs[acceptedID], accepted) || !reflect.DeepEqual(state.Tasks[outsideKey], outside) || len(state.Runs) != 3 {
		t.Fatalf("the follow-up changed separate work or accepted history: %+v", state.Runs)
	}
}

func TestRecoverReopenedLinkedTaskPreservesLaterWork(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	draft := "## Tasks\n" + taskMarkdown("ADE-14", "none", "codex") + taskMarkdown("ADE-15", "ADE-14", "codex")
	write(t, plan, draft)
	publishTestPlan(t, store, project)
	gitMust(t, project.Path, "add", "PLAN.md")
	gitMust(t, project.Path, "commit", "-m", "Discovery verification")
	commit := gitMust(t, project.Path, "rev-parse", "HEAD")
	engine, _, outsideKey := importedReviewFixture(t, store, project.Path)
	key := projectTaskKey(project.ID, "ADE-14")
	must(t, engine.LinkImported(ctx, outsideKey, key))
	must(t, engine.accept(ctx, key, acceptance{Commit: commit, Deliverable: "Verified discovery and linkage", Handoff: "The original session survived a restart."}))
	accepted := readState(t, store)
	want := accepted.Runs[accepted.Tasks[key].RunID]

	gitMust(t, project.Path, "switch", "-c", "new-planning-work")
	write(t, plan, "# Later planning changes\n\n"+draft)
	publishTestPlan(t, store, project)
	gitMust(t, project.Path, "add", "PLAN.md")
	gitMust(t, project.Path, "commit", "-m", "Later planning work")
	write(t, filepath.Join(project.Path, "tracked.txt"), "staged draft\n")
	gitMust(t, project.Path, "add", "tracked.txt")
	write(t, filepath.Join(project.Path, "tracked.txt"), "unstaged draft\n")
	notes := filepath.Join(project.Path, "notes.txt")
	write(t, notes, "untracked draft\n")
	checkout := checkoutSnapshot(t, project.Path)

	// Seed the shape left by the old resume logic, including a newer plan
	// revision with the same ADE-14 definition.
	var later *Run
	must(t, store.Change(ctx, func(state *State) error {
		task := state.Tasks[key]
		later = &Run{ID: "reopened", TaskKey: key, Spec: task.Spec, Revision: task.Revision, Agent: want.Agent,
			SessionID: want.SessionID, Worktree: want.Worktree, Imported: true, Created: want.AcceptedAt + 1, Updated: nowMillis(), Phase: phaseActive}
		resetTask(task)
		state.Runs[later.ID], task.RunID, task.Status = later, later.ID, InProgress
		return nil
	}))
	if later.Revision == want.Revision {
		t.Fatal("the fixture needs a later revision with an unchanged definition")
	}
	observeCodexHook(t, engine, HookEvent{SessionID: want.SessionID, CWD: project.Path, Event: "UserPromptSubmit", Prompt: "Continue the planning draft."})
	state := readState(t, store)
	if task := state.Tasks[key]; task.Status != Done || task.RunID != want.ID || task.Integration != want.Integration || task.Deliverable != want.Deliverable || task.Revision != later.Revision {
		t.Fatalf("the accepted result was not restored for the unchanged definition: %+v", task)
	}
	if !reflect.DeepEqual(state.Runs[want.ID], want) || !reflect.DeepEqual(state.Runs[later.ID], later) ||
		state.Tasks[outsideKey] == nil || state.Tasks[outsideKey].Status != InProgress {
		t.Fatalf("recovery lost the accepted history, later run, or ongoing work: %+v, %+v", state.Runs, state.Tasks[outsideKey])
	}
	if blocked := prerequisites(state, state.Tasks[projectTaskKey(project.ID, "ADE-15")]); len(blocked) != 0 {
		t.Fatalf("the restored result did not unblock its dependent: %v", blocked)
	}
	content, err := os.ReadFile(notes)
	must(t, err)
	if string(content) != "untracked draft\n" || !reflect.DeepEqual(checkoutSnapshot(t, project.Path), checkout) {
		t.Fatal("recovery changed branch history, the index, or local drafts")
	}
}

func TestReopenedImportRecoveryRequiresMatchingAcceptedHistory(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(later, accepted *Run)
	}{
		{"session no longer listed", nil},
		{"different definition", func(_, accepted *Run) { accepted.Spec.Description = "Earlier work" }},
		{"different session", func(_, accepted *Run) { accepted.SessionID = "another-chat" }},
		{"missing acceptance", func(_, accepted *Run) { accepted.AcceptedAt = 0 }},
		{"acceptance after later run began", func(later, accepted *Run) { accepted.AcceptedAt = later.Created + 1 }},
		{"explicit follow-up", func(later, _ *Run) { later.ExplicitAssociation = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			store, _ := testStore(t)
			engine, _, _ := simulatedEngine(store)
			task := Task{Key: "project:APP-01", Source: "plan", Status: InProgress, RunID: "later", Spec: TaskSpec{ID: "APP-01"}}
			later := Run{ID: task.RunID, TaskKey: task.Key, Spec: task.Spec, Agent: CodexAgent, Imported: true,
				SessionID: "chat", Phase: phaseActive, Created: 200, Updated: nowMillis()}
			accepted := later
			accepted.ID, accepted.Phase, accepted.AcceptedAt, accepted.Deliverable = "accepted", phaseDone, 100, "Verified result"
			if test.change != nil {
				test.change(&later, &accepted)
			}
			nativeKey := sessionKey(later.Agent, later.SessionID)
			must(t, store.Change(ctx, func(state *State) error {
				state.Tasks[task.Key], state.Runs[later.ID], state.Runs[accepted.ID] = &task, &later, &accepted
				state.Sessions[nativeKey] = &Session{ID: later.SessionID, Agent: later.Agent, Status: SessionActive}
				return nil
			}))
			must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent}))
			state := readState(t, store)
			want := task
			if test.change == nil {
				want.Status, want.RunID, want.Deliverable = Done, accepted.ID, accepted.Deliverable
				if state.Sessions[nativeKey].Status != SessionUnknown || len(state.Tasks) != 1 {
					t.Fatalf("the missing session left phantom activity: %+v", state.Sessions[nativeKey])
				}
			}
			if !reflect.DeepEqual(state.Tasks[task.Key], &want) || !reflect.DeepEqual(state.Runs[later.ID], &later) ||
				!reflect.DeepEqual(state.Runs[accepted.ID], &accepted) {
				t.Fatalf("incorrect recovery of the card or its history: %+v, %+v", state.Tasks[task.Key], state.Runs)
			}
		})
	}
}

func observeCodexHook(t *testing.T, engine *Engine, event HookEvent) {
	t.Helper()
	data, err := json.Marshal(event)
	must(t, err)
	must(t, SaveHook(engine.store.dataDir, data))
	engine.readHooks(context.Background())
}
