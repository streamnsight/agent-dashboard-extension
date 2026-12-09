// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
)

func TestProjectAgentAssignsAndResumesWithHandoffs(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning := coordinationFixture(t, 3)
	taskKey := func(id string) string { return projectTaskKey(project.ID, id) }
	runCycle(t, engine)
	if len(fixture.prompts(planning.ID)) != 0 {
		t.Fatal("an empty project started an assignment turn")
	}
	saveCoordinationPlan(t, engine.store, project, "APP-01", "APP-02", "APP-03")
	codex := engine.providers[CodexAgent].(*Codex)
	planningStatus := func(status string) {
		fixture.setStatus(planning.ID, status)
		// The App Server broadcasts status for chats opened elsewhere, even
		// when it only sends turn/completed to the chat's owning connection.
		codex.event(nil, rpcMessage{Method: "thread/status/changed", Params: json.RawMessage(fmt.Sprintf(
			`{"threadId":%q,"status":{"type":%q}}`, planning.ID, status))})
	}
	planningStatus("active")
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if !strings.Contains(board.Blocked[taskKey("APP-01")], "finish its turn") ||
		board.Blocked[taskKey("APP-03")] != "Waiting for APP-01" || len(fixture.prompts(planning.ID)) != 0 {
		t.Fatalf("busy chat or prerequisites were bypassed: %+v", board.Blocked)
	}
	planningStatus("idle")
	engine.reconcile(ctx)

	var triggers sync.WaitGroup
	for range 12 {
		triggers.Add(1)
		go func() {
			defer triggers.Done()
			engine.dispatch(ctx)
		}()
	}
	triggers.Wait()
	engine.running.Wait()
	prompts := fixture.prompts(planning.ID)
	if len(prompts) != 1 || !strings.Contains(prompts[0], "APP-02") || strings.Contains(prompts[0], "APP-03") {
		t.Fatalf("expected one turn with two eligible cards, got %v", prompts)
	}
	turn := readState(t, engine.store).Projects[project.ID].coordinationTurn()
	if turn == nil || turn.NativeID == "" {
		t.Fatal("the assignment turn was not recorded")
	}
	if _, err := engine.claimAssignment(ctx, project.Path, "another-chat", turn.ID, "APP-01"); err == nil {
		t.Fatal("a different thread could claim the card")
	}
	if _, err := engine.claimAssignment(ctx, t.TempDir(), planning.ID, turn.ID, "APP-01"); err == nil {
		t.Fatal("a different checkout could claim the card")
	}
	if _, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-03"); err == nil {
		t.Fatal("the turn could claim a blocked card")
	}
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	held, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-01")
	must(t, err)
	if held.RunID != "" || held.Status != projectPausedReason {
		t.Fatalf("the active Planning Chat claimed a paused card: %+v", held)
	}
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	receipts := make(chan assignmentReceipt, 12)
	for range cap(receipts) {
		triggers.Add(1)
		go func() {
			defer triggers.Done()
			receipt, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-01")
			if err != nil {
				t.Error(err)
			}
			receipts <- receipt
		}()
	}
	triggers.Wait()
	close(receipts)
	firstID := ""
	for receipt := range receipts {
		if firstID == "" {
			firstID = receipt.RunID
		}
		if receipt.RunID == "" || receipt.RunID != firstID {
			t.Fatalf("duplicate claims returned different runs: %+v", receipt)
		}
	}
	second, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-02")
	must(t, err)

	// Reopen the database after a send whose native reply was lost. The
	// transcript carries the same ticket, and both assignment receipts survive.
	must(t, engine.store.Change(ctx, func(state *State) error {
		pending := state.Projects[project.ID].coordinationTurn()
		pending.NativeID, pending.Phase = "", coordinationSending
		return nil
	}))
	engine = fixture.restart(t, engine)
	runCycle(t, engine)
	state := readState(t, engine.store)
	if state.Projects[project.ID].coordinationTurn().NativeID != turn.NativeID || len(fixture.prompts(planning.ID)) != 1 {
		t.Fatal("restart did not find the original assignment turn")
	}
	replayed, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-01")
	must(t, err)
	firstRun, secondRun := state.Runs[firstID], state.Runs[second.RunID]
	if replayed.RunID != firstID || len(state.Runs) != 2 || firstRun.SessionID == "" ||
		secondRun.SessionID == "" || firstRun.SessionID == secondRun.SessionID || remainingCapacity(state) != 0 {
		t.Fatalf("assignments did not launch distinct workers within capacity: %+v %+v", firstRun, secondRun)
	}
	for _, run := range []*Run{firstRun, secondRun} {
		if branch := gitMust(t, run.Worktree, "branch", "--show-current"); branch != run.Branch {
			t.Fatalf("worker %s started in the wrong checkout", run.ID)
		}
	}
	fixture.finish(t, planning.ID, "Assigned two tasks.", 0)
	write(t, filepath.Join(firstRun.Worktree, "tracked.txt"), "accepted prerequisite\n")
	gitMust(t, firstRun.Worktree, "commit", "-am", "Implement APP-01")
	fixture.finish(t, firstRun.SessionID, "## Handoff\nThe worker ran its checks.", 0)
	runCycle(t, engine)
	reviewer := requireReviewTurn(t, engine, project, firstRun)
	reviewPrompts := fixture.prompts(reviewer.Turn.SessionID)
	prompts = fixture.prompts(planning.ID)
	if len(prompts) != 1 || len(reviewPrompts) != 1 || !strings.Contains(reviewPrompts[0], "The worker ran its checks.") || strings.Contains(reviewPrompts[0], "APP-03") {
		t.Fatalf("worker completion did not reach the reviewer while keeping its dependent held: %v", reviewPrompts)
	}
	finishReview(t, fixture, reviewer, verifiedReview(reviewer.Result.Commit, "Verified the accepted prerequisite."), 0)
	runCycle(t, engine)
	must(t, engine.accept(ctx, taskKey("APP-01"), acceptance{Approve: true, RunID: firstRun.ID, Handoff: "The accepted prerequisite is available."}))
	runCycle(t, engine)
	state = readState(t, engine.store)
	prompts = fixture.prompts(planning.ID)
	commit := state.Tasks[taskKey("APP-01")].Integration
	if len(prompts) != 2 || commit == "" || !strings.Contains(prompts[1], commit) ||
		!strings.Contains(prompts[1], "The accepted prerequisite is available.") || !strings.Contains(prompts[1], "APP-03") {
		t.Fatalf("the accepted result did not wake the agent with its successor: %v", prompts)
	}
	turn = state.Projects[project.ID].coordinationTurn()
	successor, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-03")
	must(t, err)
	runCycle(t, engine)
	successorRun := readState(t, engine.store).Runs[successor.RunID]
	workerPrompt := fixture.prompts(successorRun.SessionID)
	if successorRun.Base != commit || len(workerPrompt) != 1 ||
		!strings.Contains(workerPrompt[0], "The accepted prerequisite is available.") {
		t.Fatalf("the successor did not start on the accepted change with its handoff: %+v", successorRun)
	}
}

func TestProjectAgentWaitsForCapacityBudgetAndInput(t *testing.T) {
	ctx := context.Background()
	engine, fixture, project, planning := coordinationFixture(t, 1)
	saveCoordinationPlan(t, engine.store, project, "APP-01", "APP-02")
	must(t, engine.store.Change(ctx, func(state *State) error {
		state.Sessions["claude:outside"] = &Session{Agent: ClaudeAgent, ID: "outside", Status: SessionActive}
		return nil
	}))
	for range 3 {
		runCycle(t, engine)
	}
	if len(fixture.prompts(planning.ID)) != 0 {
		t.Fatal("a full pool started a planning turn")
	}
	limit := int64(100)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1, TokenLimit: &limit}))
	must(t, engine.store.Change(ctx, func(state *State) error {
		delete(state.Sessions, "claude:outside")
		state.BudgetTokensUsed = limit
		return nil
	}))
	for range 3 {
		runCycle(t, engine)
	}
	if len(fixture.prompts(planning.ID)) != 0 {
		t.Fatal("an exhausted budget started a planning turn")
	}
	must(t, engine.resetTokenBudget(ctx))
	fixture.humanTurn(t, planning.ID, 900)
	runCycle(t, engine)
	turn := readState(t, engine.store).Projects[project.ID].coordinationTurn()
	if turn == nil || turn.Watermark != 900 || turn.Limit != 1 {
		t.Fatalf("the turn did not capture the native baseline and capacity: %+v", turn)
	}
	fixture.setStatus(planning.ID, "active", "waitingOnUserInput")
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if board.Waiting != 1 || board.Available != 0 || len(fixture.prompts(planning.ID)) != 1 {
		t.Fatal("a native question should hold its original turn and slot")
	}
	fixture.setStatus(planning.ID, "active")
	codex := engine.providers[CodexAgent].(*Codex)
	report := func(turnID string, total int64) {
		codex.event(nil, rpcMessage{Method: "thread/tokenUsage/updated", Params: json.RawMessage(fmt.Sprintf(
			`{"threadId":%q,"turnId":%q,"tokenUsage":{"total":{"totalTokens":%d}}}`, planning.ID, turnID, total))})
	}
	report("unrelated-human-turn", 912)
	report(turn.NativeID, 1023)
	report(turn.NativeID, 1023)
	engine.dispatch(ctx)
	engine.dispatch(ctx)
	state := readState(t, engine.store)
	if state.BudgetTokensUsed != 123 || fixture.interrupts() != 1 {
		t.Fatalf("expected one budget interrupt and 123 attributable tokens, got %d and %d", fixture.interrupts(), state.BudgetTokensUsed)
	}
	runCycle(t, engine)
	must(t, engine.resetTokenBudget(ctx))
	runCycle(t, engine)
	fixture.finish(t, planning.ID, "Which approach should I use? [[dashboard:needs-input]]", 0)
	engine = fixture.restart(t, engine)
	for range 3 {
		runCycle(t, engine)
	}
	if len(fixture.prompts(planning.ID)) != 2 {
		t.Fatal("an unanswered planning question caused another paid turn")
	}
	fixture.humanTurn(t, planning.ID, 1023)
	runCycle(t, engine)
	state = readState(t, engine.store)
	turn = state.Projects[project.ID].coordinationTurn()
	if len(fixture.prompts(planning.ID)) != 3 || turn == nil {
		t.Fatal("a new human turn did not release the pending assignment")
	}
	receipt, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-01")
	must(t, err)
	runCycle(t, engine)
	if readState(t, engine.store).Runs[receipt.RunID].SessionID != "" {
		t.Fatal("a worker used the slot still held by Planning Chat")
	}
	if _, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-02"); err == nil {
		t.Fatal("the turn exceeded its assignment limit")
	}
	fixture.finish(t, planning.ID, "Assigned the available card.", 0)
	runCycle(t, engine)
	state = readState(t, engine.store)
	if state.Runs[receipt.RunID].SessionID == "" || remainingCapacity(state) != 0 || len(fixture.prompts(planning.ID)) != 3 {
		t.Fatal("the assigned worker did not receive the released slot")
	}
}

func TestProjectAgentDoesNotRepeatAnUnchangedOffer(t *testing.T) {
	engine, fixture, project, planning := coordinationFixture(t, 2)
	saveCoordinationPlan(t, engine.store, project, "APP-01")
	runCycle(t, engine)
	fixture.finish(t, planning.ID, "Leave this task for later.", 37)
	engine = fixture.restart(t, engine)
	for range 3 {
		runCycle(t, engine)
	}
	if len(fixture.prompts(planning.ID)) != 1 || readState(t, engine.store).BudgetTokensUsed != 37 {
		t.Fatal("restart repeated an unchanged offer or lost the completed turn's usage")
	}
	saveCoordinationPlan(t, engine.store, project, "APP-01", "APP-02")
	runCycle(t, engine)
	if len(fixture.prompts(planning.ID)) != 2 {
		t.Fatal("a newly available task did not wake the pinned chat")
	}
}

func saveCoordinationPlan(t *testing.T, store *Store, project Project, ids ...string) {
	t.Helper()
	plan := "## Tasks\n"
	for _, id := range ids {
		dependency := "none"
		if id == "APP-03" {
			dependency = "APP-01"
		}
		plan += taskMarkdown(id, dependency, CodexAgent)
	}
	write(t, filepath.Join(project.Path, "PLAN.md"), plan)
	publishTestPlan(t, store, project)
}

type projectAgentFixture struct {
	mu             sync.Mutex
	socketDir      string
	threads        map[string]*codexThread
	interrupted    int
	delayInterrupt bool
	onThreadRead   func(id string, includeTurns bool)
	configReviewer string
}

func coordinationFixture(t *testing.T, capacity int) (*Engine, *projectAgentFixture, Project, Session) {
	t.Helper()
	ctx := context.Background()
	store, root := testStore(t)
	t.Setenv("CODEX_HOME", filepath.Join(root, "isolated-codex"))
	project := registerTestProject(t, store, filepath.Join(root, "project repo"), CodexAgent)
	socketDir, err := socketTestTemp("ade28-")
	must(t, err)
	listener, err := net.Listen("unix", filepath.Join(socketDir, "codex.sock"))
	must(t, err)
	fixture := &projectAgentFixture{socketDir: socketDir, threads: map[string]*codexThread{}}
	server := &http.Server{Handler: http.HandlerFunc(fixture.serve)}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = os.RemoveAll(socketDir)
	})
	engine := fixture.engine(t, store)
	planning, err := engine.Planning(ctx, project.ID, CodexAgent, "", "", false)
	must(t, err)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: capacity}))
	return engine, fixture, project, planning
}

func (f *projectAgentFixture) engine(t *testing.T, store *Store) *Engine {
	t.Helper()
	engine := NewEngine(store, ProviderConfig{DataDir: store.dataDir, SocketDir: f.socketDir})
	engine.executable = "/test runner/agent-dashboard-runner"
	delete(engine.providers, ClaudeAgent)
	codex := engine.providers[CodexAgent].(*Codex)
	codex.version = "fixture"
	t.Cleanup(func() {
		codex.connectMu.Lock()
		defer codex.connectMu.Unlock()
		if codex.client != nil {
			_ = codex.client.conn.Close()
		}
	})
	return engine
}

func (f *projectAgentFixture) restart(t *testing.T, engine *Engine) *Engine {
	t.Helper()
	codex := engine.providers[CodexAgent].(*Codex)
	_ = codex.client.conn.Close()
	store, err := OpenStore(engine.store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })
	restarted := f.engine(t, store)
	restarted.restoreCoordination(context.Background())
	return restarted
}

func (f *projectAgentFixture) serve(w http.ResponseWriter, req *http.Request) {
	connection, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
	if err != nil {
		return
	}
	defer connection.Close()
	for {
		var message rpcMessage
		if connection.ReadJSON(&message) != nil {
			return
		}
		if len(message.ID) != 0 {
			f.mu.Lock()
			result := f.reply(message)
			err := connection.WriteJSON(map[string]any{"id": message.ID, "result": result})
			f.mu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

func (f *projectAgentFixture) reply(message rpcMessage) any {
	var params struct {
		ThreadID     string
		CWD          string
		IncludeTurns bool
		Input        []map[string]any
	}
	_ = json.Unmarshal(message.Params, &params)
	thread := f.threads[params.ThreadID]
	switch message.Method {
	case "account/read":
		return map[string]any{"account": map[string]string{"type": "chatgpt"}}
	case "account/rateLimits/read":
		return map[string]any{"ordinaryUsageAllowed": true, "rateLimits": map[string]any{}}
	case "config/read":
		return map[string]any{"config": codexApprovals{Reviewer: f.configReviewer}}
	case "thread/list":
		var threads []codexThread
		for _, known := range f.threads {
			copy := *known
			copy.Turns = nil
			threads = append(threads, copy)
		}
		return map[string]any{"data": threads}
	case "thread/start":
		id := fmt.Sprintf("native-%d", len(f.threads)+1)
		thread = &codexThread{ID: id, CWD: params.CWD, Path: filepath.Join(f.socketDir, "rollout-"+id+".jsonl")}
		thread.Status.Type = "idle"
		f.threads[id] = thread
		return map[string]any{"thread": thread}
	case "thread/read", "thread/resume":
		if message.Method == "thread/read" && f.onThreadRead != nil {
			f.onThreadRead(params.ThreadID, params.IncludeTurns)
		}
		if thread != nil {
			copy := *thread
			if !params.IncludeTurns {
				copy.Turns = nil
			}
			return map[string]any{"thread": copy}
		}
	case "turn/start":
		turn := codexTurn{ID: fmt.Sprintf("%s-turn-%d", thread.ID, len(thread.Turns)+1), Status: "inProgress",
			Items: []json.RawMessage{fixtureItem(map[string]any{"id": "user", "type": "userMessage", "content": params.Input})}}
		thread.Status.Type = "active"
		thread.Turns = append(thread.Turns, turn)
		file, err := os.OpenFile(thread.Path, os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_ = file.Close()
		}
		return map[string]any{"turn": turn}
	case "turn/interrupt":
		f.interrupted++
		if !f.delayInterrupt {
			interruptFixtureTurn(thread)
		}
	}
	return map[string]any{}
}

func (f *projectAgentFixture) setSavedReviewer(t *testing.T, threadID, reviewer string) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	path := f.threads[threadID].Path
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	must(t, err)
	_, err = fmt.Fprintf(file, "\n"+`{"type":"turn_context","payload":{"approval_policy":"on-request","approvals_reviewer":%q}}`+"\n", reviewer)
	must(t, err)
	must(t, file.Close())
	return path
}

func interruptFixtureTurn(thread *codexThread) {
	thread.Status.Type = "idle"
	thread.Turns[len(thread.Turns)-1].Status = "interrupted"
}

func fixtureItem(value map[string]any) json.RawMessage {
	raw, _ := json.Marshal(value)
	return raw
}

func (f *projectAgentFixture) setStatus(threadID, status string, flags ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.threads[threadID].Status.Type = status
	f.threads[threadID].Status.Flags = flags
}

func (f *projectAgentFixture) prompts(threadID string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var prompts []string
	for _, turn := range f.threads[threadID].Turns {
		for _, item := range turn.Items {
			activity, _ := codexItem(item)
			if activity.Kind == "user" {
				prompts = append(prompts, activity.Text)
			}
		}
	}
	return prompts
}

func (f *projectAgentFixture) humanTurn(t *testing.T, threadID string, tokens int64) {
	t.Helper()
	f.mu.Lock()
	thread := f.threads[threadID]
	thread.Turns = append(thread.Turns, codexTurn{ID: fmt.Sprintf("human-%d", len(thread.Turns)), Status: "inProgress"})
	f.mu.Unlock()
	f.finish(t, threadID, "User turn answered.", tokens)
}

func (f *projectAgentFixture) finish(t *testing.T, threadID, handoff string, tokens int64) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	thread := f.threads[threadID]
	turn := &thread.Turns[len(thread.Turns)-1]
	thread.Status.Type = "idle"
	turn.Status = "completed"
	turn.Items = append(turn.Items, fixtureItem(map[string]any{"id": "assistant", "type": "agentMessage", "text": handoff}))
	file, err := os.OpenFile(thread.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	must(t, err)
	_, err = fmt.Fprintf(file, `{"type":"event_msg","payload":{"type":"task_started","turn_id":%q}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":%d}}}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":%q}}
`, turn.ID, tokens, turn.ID)
	must(t, err)
	must(t, file.Close())
}

func (f *projectAgentFixture) interrupts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.interrupted
}
