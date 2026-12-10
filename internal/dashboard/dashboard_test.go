// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestPlanValidation(t *testing.T) {
	for _, item := range []struct{ name, text, want string }{
		{"duplicate", taskMarkdown("APP-01", "none", "codex") + taskMarkdown("APP-01", "none", "claude"), "already used"},
		{"unknown", taskMarkdown("APP-01", "APP-02", "codex"), "missing"},
		{"cycle", taskMarkdown("APP-01", "APP-02", "codex") + taskMarkdown("APP-02", "APP-01", "claude"), "cycle"},
		{"agent", taskMarkdown("APP-01", "none", "other"), "agent override"},
		{"description", "### APP-01 Empty\n#### Acceptance criteria\n- Test it.\n", "description"},
		{"empty hold", taskMarkdown("APP-01", "none", "codex") + "\n### APP-02 Open decision\n\n- Hold: \n", "hold reason"},
	} {
		t.Run(item.name, func(t *testing.T) {
			var reasons []string
			for _, issue := range ParsePlan([]byte("## Tasks\n" + item.text)).Issues {
				if issue.Line < 2 || issue.Task == "" {
					t.Fatalf("issue lost its location: %+v", issue)
				}
				reasons = append(reasons, issue.Reason)
			}
			if !strings.Contains(strings.Join(reasons, " "), item.want) {
				t.Fatalf("wanted %q in %v", item.want, reasons)
			}
		})
	}
	if draft := ParsePlan([]byte(DraftTemplate)); len(draft.Tasks) != 0 || len(draft.Issues) != 0 {
		t.Fatalf("the template should be an empty valid draft: %+v", draft)
	}
	valid := "# Heading\n```markdown\n## Tasks\n### IGNORED-1 Example\n```\n## Tasks\n" + taskMarkdown("APP-01", "none", "codex") + taskMarkdown("APP-02", "APP-01", "claude")
	if draft := ParsePlan([]byte(valid)); len(draft.Tasks) != 2 || len(draft.Issues) != 0 {
		t.Fatalf("valid or fenced examples parsed incorrectly: %+v", draft)
	}
}

func TestBundledPlanningExample(t *testing.T) {
	guide, err := os.ReadFile("../../templates/AGENTS.md")
	must(t, err)
	_, example, found := strings.Cut(string(guide), "```markdown\n")
	markdown, _, closed := strings.Cut(example, "\n```")
	if !found || !closed {
		t.Fatal("the planning guide needs a fenced example")
	}
	draft := ParsePlan([]byte(markdown))
	if len(draft.Issues) != 0 || len(draft.Tasks) != 2 {
		t.Fatalf("the example should describe two valid tasks: %+v", draft)
	}
	first, second := draft.Tasks[0], draft.Tasks[1]
	if len(first.Dependencies) != 0 || len(second.Dependencies) != 1 || second.Dependencies[0] != first.ID {
		t.Fatalf("the example should show a prerequisite: %+v", draft.Tasks)
	}
}

func TestRegisterUsesSelectedFolderInsideRepository(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	repo := registerTestProject(t, store, filepath.Join(root, "repository"), CodexAgent)
	folder := filepath.Join(repo.Path, "project with spaces")
	must(t, os.Mkdir(folder, 0o700))
	want := "## Tasks\n" + taskMarkdown("LOCAL-01", "none", "claude")
	write(t, filepath.Join(folder, "PLAN.md"), want)
	project, err := store.Register(ctx, folder, ClaudeAgent)
	must(t, err)
	if project.Path != folder || project.ID == repo.ID || project.IntegrationBranch != "main" {
		t.Fatalf("the selected folder should register within its repository: %+v", project)
	}
	preview, err := store.Preview(ctx, project.ID)
	must(t, err)
	if preview.Revision != revisionOf([]byte(want)) || len(preview.Changes) != 1 || preview.Changes[0].ID != "LOCAL-01" {
		t.Fatalf("the preview should use the selected folder's existing PLAN.md: %+v", preview)
	}
	parent, err := store.Preview(ctx, repo.ID)
	must(t, err)
	state := readState(t, store)
	resolved := resolveProject(ctx, state, folder)
	if len(parent.Changes) != 0 || resolved == nil || resolved.ID != project.ID {
		t.Fatal("the parent project and selected folder should keep separate plans")
	}
	delete(state.Projects, repo.ID)
	if resolveProject(ctx, state, repo.Path) != nil {
		t.Fatal("the selected folder should not claim the entire repository")
	}
}

func TestPublishRequiresExactValidRevision(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "first"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	write(t, plan, "## Tasks\n"+taskMarkdown("APP-01", "none", "codex"))
	preview, err := store.Preview(ctx, project.ID)
	must(t, err)
	if len(preview.Changes) != 1 || !preview.Changes[0].Ready || len(readState(t, store).Tasks) != 0 {
		t.Fatalf("draft preview queued work or omitted eligibility: %+v", preview)
	}
	write(t, plan, "## Tasks\n"+taskMarkdown("APP-02", "APP-02", "codex"))
	if _, err = store.Publish(ctx, project.ID, preview.Revision, false); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("stale revision accepted: %v", err)
	}
	preview, err = store.Preview(ctx, project.ID)
	must(t, err)
	if _, err = store.Publish(ctx, project.ID, preview.Revision, false); err == nil {
		t.Fatal("invalid revision accepted")
	}
	write(t, plan, "## Tasks\n"+taskMarkdown("APP-01", "none", "codex"))
	publishTestPlan(t, store, project)
	publishTestPlan(t, store, project)
	if state := readState(t, store); len(state.Tasks) != 1 || state.Tasks[projectTaskKey(project.ID, "APP-01")].Status != TODO {
		t.Fatalf("publish duplicated or dispatched cards: %+v", state.Tasks)
	}
	var revisions int
	must(t, store.db.QueryRow("SELECT COUNT(*) FROM published_revisions").Scan(&revisions))
	if revisions != 1 {
		t.Fatalf("publish should be idempotent, got %d stored revisions", revisions)
	}
	duplicate, err := store.Register(ctx, project.Path, ClaudeAgent)
	must(t, err)
	if duplicate.ID != project.ID || duplicate.DefaultAgent != CodexAgent {
		t.Fatal("registering the same folder altered its project")
	}
}

func TestRecordCompletedWorkReleasesDependencyWithoutStartingARun(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex")+taskMarkdown("APP-02", "APP-01", "codex"))
	publishTestPlan(t, store, project)
	engine, _, _ := simulatedEngine(store)
	key, dependency := projectTaskKey(project.ID, "APP-01"), projectTaskKey(project.ID, "APP-02")
	before, err := engine.Board(ctx, project.ID)
	must(t, err)
	revision := before.Tasks[key].Revision
	if before.Blocked[dependency] != "Waiting for APP-01" {
		t.Fatalf("the dependent started eligible: %+v", before.Blocked)
	}
	integrated := gitMust(t, project.Path, "rev-parse", "HEAD")
	gitMust(t, project.Path, "checkout", "-b", "unmerged")
	gitMust(t, project.Path, "commit", "--allow-empty", "-m", "Unmerged work")
	unmerged := gitMust(t, project.Path, "rev-parse", "HEAD")
	if err := engine.RecordCompleted(ctx, key, revision, unmerged, "Earlier test passed"); err == nil {
		t.Fatal("recorded work outside the integration branch")
	}
	if err := engine.RecordCompleted(ctx, key, "older-revision", integrated, "Earlier test passed"); err == nil {
		t.Fatal("recorded work against an older task revision")
	}
	must(t, engine.RecordCompleted(ctx, key, revision, integrated, "Earlier test passed"))
	publishTestPlan(t, store, project)
	after, err := engine.Board(ctx, project.ID)
	must(t, err)
	task := after.Tasks[key]
	if task.Status != Done || task.Integration != integrated || task.Deliverable != "Earlier test passed" || len(after.Runs) != 0 {
		t.Fatalf("incorrect completion record: %+v", task)
	}
	if after.Blocked[dependency] != "Checking agent sign-in" {
		t.Fatalf("the verified prerequisite did not unblock its successor: %+v", after.Blocked)
	}
}

func TestEmptyOrBlockedQueueStartsNoWorkers(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	engine, codex, _ := simulatedEngine(store)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 5}))
	for range 3 {
		runCycle(t, engine)
	}
	if codex.starts != 0 || len(readState(t, store).Runs) != 0 {
		t.Fatal("the empty queue started a worker")
	}

	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex")+taskMarkdown("APP-02", "APP-01", "codex"))
	publishTestPlan(t, store, project)
	codex.add(Session{ID: "manual", Agent: CodexAgent, Title: "Work awaiting review", CWD: project.Path, Status: SessionWaiting})
	engine.reconcile(ctx)
	must(t, engine.LinkImported(ctx, "external:codex:manual", projectTaskKey(project.ID, "APP-01")))
	for range 3 {
		runCycle(t, engine)
	}
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	dependent := projectTaskKey(project.ID, "APP-02")
	if codex.starts != 0 || board.Tasks[dependent].RunID != "" || board.Blocked[dependent] != "Waiting for APP-01" || board.Available != 5 {
		t.Fatalf("the queue should stay idle while the prerequisite is in Review: %+v", board.Blocked)
	}
}

func TestDispatchReviewAndIntegration(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	first := registerTestProject(t, store, filepath.Join(root, "site"), CodexAgent)
	second := registerTestProject(t, store, filepath.Join(root, "elsewhere", "docs"), ClaudeAgent)
	write(t, filepath.Join(first.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex")+taskMarkdown("APP-02", "APP-01", "codex"))
	write(t, filepath.Join(second.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("DOC-01", "none", "claude"))
	publishTestPlan(t, store, first)
	publishTestPlan(t, store, second)
	engine, codex, claude := simulatedEngine(store)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 5}))
	runCycle(t, engine)
	state := readState(t, store)
	dependent := projectTaskKey(first.ID, "APP-02")
	key := projectTaskKey(first.ID, "APP-01")
	firstRun := state.Runs[state.Tasks[key].RunID]
	secondRun := state.Runs[state.Tasks[projectTaskKey(second.ID, "DOC-01")].RunID]
	if firstRun == nil || secondRun == nil || firstRun.Worktree == secondRun.Worktree || firstRun.SessionID == "" || secondRun.SessionID == "" {
		t.Fatalf("independent tasks did not start on separate worktrees and sessions: %+v %+v", firstRun, secondRun)
	}
	if codex.starts != 1 || claude.starts != 1 || state.Tasks[dependent].RunID != "" {
		t.Fatal("dispatch skipped an independent task or started a blocked task")
	}
	codex.status(firstRun.SessionID, SessionWaiting)
	runCycle(t, engine)
	if task := readState(t, store).Tasks[key]; task.Status != Review || task.ReviewKind != "input" {
		t.Fatalf("question did not go to review: %+v", task)
	}
	must(t, engine.Reply(ctx, key, Reply{RequestID: "native-request", Decision: "accept"}))
	if task := readState(t, store).Tasks[key]; task.Status != Review {
		t.Fatalf("a native reply changed the task before the provider reported its state: %+v", task)
	}
	runCycle(t, engine)
	if task := readState(t, store).Tasks[key]; task.Status != InProgress || codex.replied != firstRun.SessionID {
		t.Fatalf("the provider's update did not resume the original session: %+v", task)
	}
	codex.status(firstRun.SessionID, SessionWaiting)
	runCycle(t, engine)
	must(t, engine.Reply(ctx, key, Reply{Text: "Go ahead"}))
	if task := readState(t, store).Tasks[key]; task.Status != InProgress || codex.replied != firstRun.SessionID {
		t.Fatalf("reply did not resume the original session: %+v", task)
	}
	write(t, filepath.Join(firstRun.Worktree, "tracked.txt"), "accepted result\n")
	gitMust(t, firstRun.Worktree, "add", "tracked.txt")
	gitMust(t, firstRun.Worktree, "commit", "-m", "Accept the prerequisite")
	changes, err := engine.Changes(ctx, key)
	must(t, err)
	if len(changes) != 1 || changes[0].Path != "tracked.txt" || changes[0].Status != "M" {
		t.Fatalf("changes did not come from the run's checkout: %+v", changes)
	}
	original, err := originalFile(ctx, *firstRun, "tracked.txt")
	must(t, err)
	if original != "original\n" {
		t.Fatalf("incorrect original file: %q", original)
	}
	codex.status(firstRun.SessionID, SessionDone)
	runCycle(t, engine)
	commit := gitMust(t, firstRun.Worktree, "rev-parse", "HEAD")
	review := acceptance{RunID: firstRun.ID, Commit: commit, Handoff: "Updated tracked.txt. Repository check passed."}
	if err := engine.accept(ctx, key, review); err == nil {
		t.Fatal("accepted a worktree commit before integration")
	}
	if run := readState(t, store).Runs[firstRun.ID]; run.Handoff != "" || run.AcceptedAt != 0 {
		t.Fatalf("a failed acceptance recorded a handoff: %+v", run)
	}
	gitMust(t, first.Path, "merge", "--ff-only", firstRun.Branch)
	must(t, engine.accept(ctx, key, review))
	runCycle(t, engine)
	state = readState(t, store)
	if run := state.Runs[firstRun.ID]; run.Handoff != review.Handoff || run.Integration != commit || run.AcceptedAt == 0 {
		t.Fatalf("the reviewed run lost its accepted result: %+v", run)
	}
	successor := state.Runs[state.Tasks[dependent].RunID]
	if state.Tasks[key].Status != Done || successor == nil || successor.Base != commit {
		t.Fatalf("accepted prerequisite did not unlock the successor from the accepted revision: %+v", successor)
	}
	content, err := os.ReadFile(filepath.Join(successor.Worktree, "tracked.txt"))
	must(t, err)
	if string(content) != "accepted result\n" {
		t.Fatal("dependent worktree lacks the accepted file")
	}
}

func TestDiscoveryAndSharedCapacityAfterRestart(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	var plan strings.Builder
	plan.WriteString("## Tasks\n")
	for i := 1; i <= 7; i++ {
		plan.WriteString(taskMarkdown(fmt.Sprintf("APP-%02d", i), "none", "codex"))
	}
	write(t, filepath.Join(project.Path, "PLAN.md"), plan.String())
	publishTestPlan(t, store, project)
	engine, codex, claude := simulatedEngine(store)
	claude.add(Session{ID: "manual-session", Agent: ClaudeAgent, Title: "Unassigned local work", CWD: root, Status: SessionActive, Updated: nowMillis()})
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 5}))
	runCycle(t, engine)
	state := readState(t, store)
	if codex.starts != 4 || len(state.Tasks) != 8 || state.Tasks["external:claude:manual-session"].ProjectID != "" {
		t.Fatalf("discovery and five shared slots not applied: starts=%d cards=%d", codex.starts, len(state.Tasks))
	}
	runCycle(t, engine)
	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	engine = &Engine{store: reopened, providers: map[string]Provider{CodexAgent: codex, ClaudeAgent: claude}, notify: make(chan struct{}, 1)}
	runCycle(t, engine)
	if codex.starts != 4 || len(readState(t, reopened).Tasks) != 8 {
		t.Fatal("restart duplicated an imported card or managed launch")
	}
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 6}))
	runCycle(t, engine)
	if codex.starts != 5 {
		t.Fatalf("new limit did not apply to subsequent starts: %d", codex.starts)
	}
	global, err := os.ReadFile(filepath.Join(store.dataDir, "GLOBAL_PLAN.md"))
	must(t, err)
	if count := strings.Count(string(global), "Unassigned local work"); count != 1 {
		t.Fatalf("expected one imported global-plan entry, found %d", count)
	}
}

func TestRegisterMovesPreviouslyDiscoveredCardToProject(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	directory := filepath.Join(root, "app")
	must(t, os.Mkdir(directory, 0o700))
	engine, codex, _ := simulatedEngine(store)
	key := "external:codex:existing-chat"
	codex.add(Session{ID: "existing-chat", Agent: CodexAgent, Title: "Already discovered", CWD: directory, Status: SessionUnknown, Updated: nowMillis()})
	codex.add(Session{ID: "outside-chat", Agent: CodexAgent, Title: "Outside project", CWD: root, Status: SessionUnknown, Updated: nowMillis()})
	runCycle(t, engine)
	before := readState(t, store).Tasks[key]
	if before == nil || before.ProjectID != "" || before.Status != Review {
		t.Fatalf("expected an unassigned review card, got %+v", before)
	}
	delete(codex.sessions, "existing-chat")

	project, err := store.Register(ctx, directory, CodexAgent)
	must(t, err)
	scoped, err := engine.Board(ctx, project.ID)
	must(t, err)
	task := scoped.Tasks[key]
	if len(scoped.Tasks) != 1 || task == nil || task.ProjectID != project.ID || task.RunID != before.RunID || task.Status != before.Status {
		t.Fatalf("registration should move the existing card without restarting it: %+v", scoped.Tasks)
	}
	codex.add(Session{ID: "existing-chat", Agent: CodexAgent, Title: "Already discovered", CWD: directory, Status: SessionActive})
	runCycle(t, engine)
	state := readState(t, store)
	if len(state.Tasks) != 2 || state.Tasks[key].Status != InProgress || state.Tasks["external:codex:outside-chat"].ProjectID != "" {
		t.Fatal("the next live event should update the same card and leave unrelated work unassigned")
	}
}

func TestPinnedPlanningAndQuotaHold(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), ClaudeAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "claude"))
	publishTestPlan(t, store, project)
	engine, _, claude := simulatedEngine(store)
	session, err := engine.Planning(ctx, project.ID, ClaudeAgent, "", "", false)
	must(t, err)
	claude.add(Session{ID: session.ID, Agent: ClaudeAgent, Title: "Planning session", Status: SessionActive, CWD: project.Path})
	claude.hold = "Subscription usage limit reached"
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 5}))
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if len(board.Tasks) != 1 || claude.starts != 0 || board.Running != 1 || !strings.Contains(board.Blocked[projectTaskKey(project.ID, "APP-01")], "usage limit") {
		t.Fatalf("pinned session, quota hold, or scoped board incorrectly applied: %+v", board)
	}
}

func TestClaudeUsageLimitHoldsNewClaudeWorkUntilTheOriginalSessionResponds(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	profile := filepath.Join(root, "claude-profile")
	t.Setenv("CLAUDE_CONFIG_DIR", profile)
	transcripts := filepath.Join(profile, "projects", "native-project")
	must(t, os.MkdirAll(transcripts, 0o700))
	binary := nativeAgentFixture(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), ClaudeAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+
		taskMarkdown("APP-01", "none", "claude")+taskMarkdown("APP-02", "none", "claude")+taskMarkdown("APP-03", "none", "codex"))
	publishTestPlan(t, store, project)
	engine, _, _ := simulatedEngine(store)
	engine.providers[ClaudeAgent] = newClaude(binary)
	key := projectTaskKey(project.ID, "APP-01")
	queued := projectTaskKey(project.ID, "APP-02")
	codex := projectTaskKey(project.ID, "APP-03")
	id := "360a75a8-f00f-4872-99ce-fef731d74d9f"
	session := Session{ID: id, Token: id[:8], Agent: ClaudeAgent, CWD: project.Path, Managed: true, Status: SessionActive}
	must(t, store.Change(ctx, func(state *State) error {
		state.Runs["run-1"] = &Run{ID: "run-1", Agent: ClaudeAgent, SessionID: id, TaskKey: key, Phase: phaseActive}
		state.Tasks[key].RunID, state.Tasks[key].Status = "run-1", InProgress
		state.Sessions[sessionKey(ClaudeAgent, id)] = &session
		return nil
	}))
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 5}))
	inventory := filepath.Join(profile, "inventory.json")
	writeStatus := func(state string) {
		write(t, inventory, `[{"id":"`+id[:8]+`","sessionId":"`+id+`","name":"Dashboard run-1 Fixture","kind":"background","state":"`+state+`"}]`)
	}
	transcript := filepath.Join(transcripts, id+".jsonl")
	limit := `{"type":"assistant","isApiErrorMessage":true,"error":"rate_limit","message":{"content":[{"type":"text","text":"API usage limit reached"}]}}` + "\n"
	writeStatus("blocked")
	write(t, transcript, limit)
	engine.reconcile(ctx)
	observed := readState(t, store)
	if observed.Tasks[key].Status != Review || !strings.Contains(observed.Tasks[key].Reason, "usage limit") ||
		observed.Runs["run-1"].SessionID != id || taskReady(observed, observed.Tasks[queued]) || !taskReady(observed, observed.Tasks[codex]) {
		t.Fatalf("expected the original job in Review and only Claude dispatch held: %+v %+v", observed.Tasks[key], observed.Providers)
	}
	must(t, os.Remove(inventory))
	engine.reconcile(ctx)
	if readState(t, store).Providers[ClaudeAgent].Ready {
		t.Fatal("a failed inventory cleared the observed usage limit")
	}
	writeStatus("working")
	write(t, transcript, limit+`{"type":"user","message":{"content":"Try the same job again"}}`+"\n")
	engine.reconcile(ctx)
	if readState(t, store).Providers[ClaudeAgent].Ready {
		t.Fatal("a retry cleared the usage limit before any Claude response")
	}
	writeStatus("blocked")
	write(t, transcript, limit+`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"AskUserQuestion"}]}}`+"\n")
	engine.reconcile(ctx)
	recovered := readState(t, store)
	if !taskReady(recovered, recovered.Tasks[queued]) || recovered.Tasks[key].Status != Review || strings.Contains(recovered.Tasks[key].Reason, "usage limit") {
		t.Fatalf("a new Claude response should clear the limit and preserve its ordinary wait: %+v %+v", recovered.Tasks[key], recovered.Providers)
	}
}

func TestClosedClaudePlanningChatFreesDispatchSlot(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), ClaudeAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "claude"))
	publishTestPlan(t, store, project)
	engine, _, claude := simulatedEngine(store)
	planning, err := engine.Planning(ctx, project.ID, ClaudeAgent, "", "", false)
	must(t, err)
	planning.Status, planning.Launcher = SessionActive, "claude-interactive"
	planning.PID = 1234
	claude.add(planning)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	runCycle(t, engine)
	if claude.starts != 0 {
		t.Fatal("a live planning chat should hold the only slot")
	}
	must(t, engine.applySnapshot(ctx, providerSnapshot{agent: ClaudeAgent, err: fmt.Errorf("inventory unavailable")}))
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if board.Running != 1 || board.Available != 0 {
		t.Fatal("a failed inventory should preserve the last known activity")
	}

	delete(claude.sessions, planning.ID)
	runCycle(t, engine)
	state := readState(t, store)
	closed := state.Sessions[sessionKey(ClaudeAgent, planning.ID)]
	if claude.starts != 1 || closed.Status != SessionUnknown || closed.PID != 0 ||
		state.Projects[project.ID].PlanningSession != planning.ID {
		t.Fatal("a successful inventory without the closed chat should release its slot and preserve its pin")
	}
}

func runCycle(t *testing.T, engine *Engine) {
	t.Helper()
	engine.reconcile(context.Background())
	engine.dispatch(context.Background())
	engine.running.Wait()
}

func simulatedEngine(store *Store) (*Engine, *simulator, *simulator) {
	codex := &simulator{agent: CodexAgent, sessions: map[string]Session{}}
	claude := &simulator{agent: ClaudeAgent, sessions: map[string]Session{}}
	return &Engine{store: store, providers: map[string]Provider{CodexAgent: codex, ClaudeAgent: claude}, notify: make(chan struct{}, 1)}, codex, claude
}

type simulator struct {
	agent    string
	mu       sync.Mutex
	sessions map[string]Session
	starts   int
	launches []Launch
	replied  string
	hold     string
}

func (s *simulator) Check(_ context.Context, _ string) ProviderHealth {
	return ProviderHealth{Ready: s.hold == "", Reason: s.hold}
}

func (s *simulator) Inventory(_ context.Context, _ []Session) ([]Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []Session
	for _, session := range s.sessions {
		all = append(all, session)
	}
	return all, nil
}

func (s *simulator) Start(_ context.Context, launch Launch, bind func(Session) error) error {
	session := Session{ID: launch.Token, Agent: s.agent, Title: launch.Title, CWD: launch.Directory,
		Status: SessionUnknown, Managed: true, Owned: true, Updated: nowMillis()}
	if err := bind(session); err != nil {
		return err
	}
	session.Status = SessionActive
	s.mu.Lock()
	s.starts++
	s.launches = append(s.launches, launch)
	s.mu.Unlock()
	s.add(session)
	return bind(session)
}

func (s *simulator) Details(_ context.Context, session Session) (SessionDetails, error) {
	return SessionDetails{Session: session}, nil
}

func (s *simulator) Reply(_ context.Context, session Session, _ Reply) error {
	s.replied = session.ID
	s.status(session.ID, SessionActive)
	return nil
}

func (s *simulator) add(session Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[session.ID] = session
}

func (s *simulator) status(id, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session := s.sessions[id]
	session.Status, session.Updated = status, nowMillis()
	s.sessions[id] = session
}

func taskMarkdown(id, dep, agent string) string {
	return fmt.Sprintf("\n### %s Implement %s\n\n- Depends on: %s\n- Agent: %s\n\nImplement a change for %s.\n\n#### Acceptance criteria\n\n- The task passes its tests.\n", id, id, dep, agent, id)
}

func testStore(t *testing.T) (*Store, string) {
	t.Helper()
	root, err := canonicalDirectory(t.TempDir())
	must(t, err)
	store, err := OpenStore(filepath.Join(root, "dashboard"))
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store, root
}

func nativeAgentFixture(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "Claude fixture")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", binary, "../../test/fixtures/native-agent").CombinedOutput(); err != nil {
		t.Fatalf("build agent fixture: %v\n%s", err, out)
	}
	return binary
}

func socketTestTemp(prefix string) (string, error) {
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = os.TempDir()
	}
	return os.MkdirTemp(root, prefix)
}

func registerTestProject(t *testing.T, store *Store, directory, agent string) Project {
	t.Helper()
	must(t, os.MkdirAll(directory, 0o700))
	gitMust(t, directory, "init", "-b", "main")
	gitMust(t, directory, "config", "user.name", "Agent Dashboard test")
	gitMust(t, directory, "config", "user.email", "dashboard-test@example.invalid")
	gitMust(t, directory, "config", "commit.gpgsign", "false")
	write(t, filepath.Join(directory, "tracked.txt"), "original\n")
	gitMust(t, directory, "add", "tracked.txt")
	gitMust(t, directory, "commit", "-m", "Initial commit")
	project, err := store.Register(context.Background(), directory, agent)
	must(t, err)
	// Tests using this fixture exercise projects whose owners have enabled managed work.
	must(t, NewEngine(store, ProviderConfig{}).SetProjectPaused(context.Background(), project.ID, false))
	project.Paused = false
	return project
}

func publishTestPlan(t *testing.T, store *Store, project Project) {
	t.Helper()
	preview, err := store.Preview(context.Background(), project.ID)
	must(t, err)
	if len(preview.Issues) != 0 {
		t.Fatalf("unexpected issues: %+v", preview.Issues)
	}
	_, err = store.Publish(context.Background(), project.ID, preview.Revision, true)
	must(t, err)
}

func gitMust(t *testing.T, dir string, args ...string) string {
	t.Helper()
	result, err := gitText(context.Background(), dir, args...)
	must(t, err)
	return result
}

func readState(t *testing.T, store *Store) State {
	t.Helper()
	state, err := store.Read(context.Background())
	must(t, err)
	return state
}

func write(t *testing.T, path, value string) {
	t.Helper()
	must(t, os.WriteFile(path, []byte(value), 0o600))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
