package dashboard

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
	if _, err = store.Publish(ctx, project.ID, preview.Revision); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("stale revision accepted: %v", err)
	}
	preview, err = store.Preview(ctx, project.ID)
	must(t, err)
	if _, err = store.Publish(ctx, project.ID, preview.Revision); err == nil {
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
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 5, DispatchEnabled: true}))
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
	if err := engine.accept(ctx, key, commit, ""); err == nil {
		t.Fatal("accepted a worktree commit before integration")
	}
	gitMust(t, first.Path, "merge", "--ff-only", firstRun.Branch)
	must(t, engine.accept(ctx, key, commit, ""))
	runCycle(t, engine)
	state = readState(t, store)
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
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 5, DispatchEnabled: true}))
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
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 6, DispatchEnabled: true}))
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

func TestPinnedPlanningAndQuotaHold(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), ClaudeAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "claude"))
	publishTestPlan(t, store, project)
	engine, _, claude := simulatedEngine(store)
	session, err := engine.Planning(ctx, project.ID, ClaudeAgent, "", false)
	must(t, err)
	claude.add(Session{ID: session.ID, Agent: ClaudeAgent, Title: "Planning session", Status: SessionActive, CWD: project.Path})
	claude.hold = "Subscription usage limit reached"
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 5, DispatchEnabled: true}))
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if len(board.Tasks) != 1 || claude.starts != 0 || board.Running != 1 || !strings.Contains(board.Blocked[projectTaskKey(project.ID, "APP-01")], "usage limit") {
		t.Fatalf("pinned session, quota hold, or scoped board incorrectly applied: %+v", board)
	}
}

func TestClosedClaudePlanningChatFreesDispatchSlot(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), ClaudeAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "claude"))
	publishTestPlan(t, store, project)
	engine, _, claude := simulatedEngine(store)
	planning, err := engine.Planning(ctx, project.ID, ClaudeAgent, "", false)
	must(t, err)
	planning.Status, planning.Launcher = SessionActive, "claude-interactive"
	claude.add(planning)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1, DispatchEnabled: true}))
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
	if claude.starts != 1 || state.Sessions[sessionKey(ClaudeAgent, planning.ID)].Status != SessionUnknown ||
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
	return project
}

func publishTestPlan(t *testing.T, store *Store, project Project) {
	t.Helper()
	preview, err := store.Preview(context.Background(), project.ID)
	must(t, err)
	if len(preview.Issues) != 0 {
		t.Fatalf("unexpected issues: %+v", preview.Issues)
	}
	_, err = store.Publish(context.Background(), project.ID, preview.Revision)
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
