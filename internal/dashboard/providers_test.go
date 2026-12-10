// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCodexWebSocketKeepsRequestOnOwningConnection(t *testing.T) {
	root, err := socketTestTemp("ade-rpc-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("CODEX_HOME", root)
	socket := filepath.Join(root, "codex.sock")
	listener, err := net.Listen("unix", socket)
	must(t, err)
	defer listener.Close()
	answered := make(chan string, 1)
	turns := make(chan string, 4)
	resumed := make(chan string, 1)
	recovered := make(chan string, 6)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		upgrader := websocket.Upgrader{}
		client, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer client.Close()
		for {
			var message rpcMessage
			if client.ReadJSON(&message) != nil {
				return
			}
			if len(message.ID) == 0 {
				continue
			}
			var result any = map[string]any{}
			replay := message.Method == "turn/start"
			thread := map[string]any{"id": "exact-thread", "cwd": root, "status": map[string]string{"type": "active"}}
			switch message.Method {
			case "account/read":
				result = map[string]any{"account": map[string]string{"type": "chatgpt"}}
			case "account/rateLimits/read":
				result = map[string]any{"ordinaryUsageAllowed": true, "rateLimits": map[string]any{"primary": map[string]int{"usedPercent": 10}}}
			case "thread/start", "thread/read":
				result = map[string]any{"thread": thread}
			case "thread/list":
				result = map[string]any{"data": []any{thread,
					map[string]any{"id": "outside", "status": map[string]string{"type": "active"}},
					map[string]any{"id": "finished", "status": map[string]string{"type": "idle"}}}}
			case "thread/resume":
				var params struct {
					ExcludeTurns bool `json:"excludeTurns"`
				}
				_ = json.Unmarshal(message.Params, &params)
				if params.ExcludeTurns {
					recovered <- eventThread(message.Params)
					result, replay = map[string]any{"thread": thread}, true
				} else {
					resumed <- eventThread(message.Params)
				}
			case "turn/start":
				turns <- eventThread(message.Params)
			case "":
				var response struct{ Decision string }
				_ = json.Unmarshal(message.Result, &response)
				answered <- response.Decision
				continue
			}
			if client.WriteJSON(map[string]any{"id": message.ID, "result": result}) != nil {
				return
			}
			if replay {
				_ = client.WriteJSON(map[string]any{"id": "fixture-request", "method": "item/commandExecution/requestApproval", "params": map[string]string{
					"threadId": "exact-thread", "command": "go test ./..."}})
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	provider := &Codex{socket: socket, version: "fixture", events: map[string]*codexEvents{}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer func() {
		if provider.client != nil {
			_ = provider.client.conn.Close()
		}
	}()
	var session Session
	must(t, provider.Start(ctx, Launch{Directory: root, Title: "Fixture", Prompt: "Run the fixture"}, func(started Session) error {
		session = started
		return nil
	}))
	waitFor(t, turns, "exact-thread")
	if session.ID != "exact-thread" || !session.Owned {
		t.Fatalf("wrong bound session: %+v", session)
	}
	var details SessionDetails
	for i := 0; i < 20; i++ {
		details, err = provider.Details(ctx, session)
		must(t, err)
		if len(details.Requests) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(details.Requests) != 1 || details.Requests[0].Text != "go test ./..." {
		t.Fatalf("missing the exact request: %+v", details.Requests)
	}
	tracked := []Session{session, {ID: "outside", Status: SessionActive}, {ID: "finished", Status: SessionDone, Owned: true}}
	_, err = provider.Inventory(ctx, tracked)
	must(t, err)
	if len(recovered) != 0 {
		t.Fatal("an existing subscription should be reused")
	}
	original := provider.client
	must(t, original.conn.Close())
	select {
	case <-original.done:
	case <-ctx.Done():
		t.Fatal("the original connection did not close")
	}
	_, err = provider.Inventory(ctx, tracked)
	must(t, err)
	waitFor(t, recovered, session.ID)
	_, err = provider.Inventory(ctx, tracked)
	must(t, err)
	if len(recovered) != 0 || len(turns) != 0 || provider.client == original {
		t.Fatal("expected one subscription to the same live thread on the replacement connection and no new turn")
	}
	details, err = provider.Details(ctx, session)
	must(t, err)
	if len(details.Requests) != 1 || details.Requests[0].ID != `"fixture-request"` {
		t.Fatalf("missing the replayed approval request: %+v", details.Requests)
	}
	replies := make(chan error, 2)
	for range 2 {
		go func() {
			replies <- provider.Reply(ctx, session, Reply{RequestID: details.Requests[0].ID, Decision: "accept"})
		}()
	}
	if first, second := <-replies, <-replies; (first == nil) == (second == nil) {
		t.Fatalf("expected exactly one reply to reach the owning connection: %v, %v", first, second)
	}
	waitFor(t, answered, "accept")
	must(t, provider.Reply(ctx, session, Reply{Text: "Continue the fixture"}))
	waitFor(t, resumed, "exact-thread")
	waitFor(t, turns, "exact-thread")
}

func TestCodexPlanningSeedsPinnedThreadWithoutATurn(t *testing.T) {
	for _, scenario := range []string{"new chat", "rejected guide", "acknowledgement lost", "disconnect before save", "history unavailable"} {
		t.Run(scenario, func(t *testing.T) { checkCodexPlanningSetup(t, scenario) })
	}
}

func checkCodexPlanningSetup(t *testing.T, scenario string) {
	t.Helper()
	ctx := context.Background()
	store, root := testStore(t)
	project, err := store.Register(ctx, root, CodexAgent)
	must(t, err)
	socketDir, err := socketTestTemp("ade-planning-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socket := filepath.Join(socketDir, "codex.sock")
	listener, err := net.Listen("unix", socket)
	must(t, err)
	defer listener.Close()
	const threadID = "project-planning"
	const guide = "Draft tasks in PLAN.md.\nWait for the user's brief."
	rollout := filepath.Join(socketDir, "rollout-fixture-"+threadID+".jsonl")
	const metadata = `{"type":"session_meta","payload":{"id":"` + threadID + `"}}` + "\n"
	const priorHistory = metadata + `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Draft tasks in PLAN.md.\nWait for the user's brief."}]}}` + "\n"
	write(t, rollout, priorHistory)
	requests := make(chan rpcMessage, 8)
	var injections, reads atomic.Int32
	upgrader := websocket.Upgrader{}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		client, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer client.Close()
		for {
			var message rpcMessage
			if client.ReadJSON(&message) != nil {
				return
			}
			if len(message.ID) == 0 {
				continue
			}
			reply := rpcMessage{ID: message.ID, Result: json.RawMessage(`{}`)}
			if message.Method != "initialize" && message.Method != "config/read" {
				requests <- message
			}
			switch message.Method {
			case "thread/start", "thread/resume":
				reply.Result = json.RawMessage(`{"thread":{"id":"project-planning"}}`)
			case "thread/read":
				thread := map[string]string{"id": threadID}
				if reads.Add(1) != 1 || scenario != "history unavailable" {
					thread["path"] = rollout
				}
				reply.Result, _ = json.Marshal(map[string]any{"thread": thread})
			case "thread/inject_items":
				first := injections.Add(1) == 1
				if first && scenario == "rejected guide" {
					reply.Result = nil
					reply.Error = &rpcError{Code: -32000, Message: "fixture rejected the guide before saving it"}
					break
				}
				if first && scenario == "disconnect before save" {
					return
				}
				var params struct{ Items []json.RawMessage }
				if err := json.Unmarshal(message.Params, &params); err != nil || len(params.Items) != 1 {
					t.Errorf("fixture received invalid guide items: %s", message.Params)
					return
				}
				previous, err := os.ReadFile(rollout)
				if err != nil {
					t.Error(err)
					return
				}
				entry := `{"type":"response_item","payload":` + string(params.Items[0]) + "}\n"
				if err := os.WriteFile(rollout, append(previous, entry...), 0o600); err != nil {
					t.Error(err)
					return
				}
				if first && (scenario == "acknowledgement lost" || scenario == "history unavailable") {
					return
				}
			}
			if client.WriteJSON(reply) != nil {
				return
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	newAPI := func(store *Store) localAPI {
		provider := &Codex{socket: socket, version: "fixture", events: map[string]*codexEvents{}}
		t.Cleanup(func() {
			if provider.client != nil {
				_ = provider.client.conn.Close()
			}
		})
		return localAPI{engine: &Engine{store: store, providers: map[string]Provider{CodexAgent: provider}}}
	}
	api := newAPI(store)
	request := apiRequest{Action: "planning", ProjectID: project.ID, Instructions: guide}
	opened, err := api.invoke(ctx, request)
	if len(requests) != 3 {
		t.Fatalf("want start, name, and instructions with no model turn, got %d requests", len(requests))
	}
	start, name, inject := <-requests, <-requests, <-requests
	want := map[string]any{"threadId": threadID, "items": []map[string]any{{
		"type": "message", "role": "developer", "content": []map[string]string{{"type": "input_text", "text": request.Instructions}},
	}}}
	wantJSON, marshalErr := json.Marshal(want)
	must(t, marshalErr)
	if start.Method != "thread/start" || inject.Method != "thread/inject_items" || string(inject.Params) != string(wantJSON) || name.Method != "thread/name/set" {
		t.Fatalf("wrong planning context or request order: %s, %s %s, %s", start.Method, inject.Method, inject.Params, name.Method)
	}
	if scenario != "new chat" {
		reason := "Codex App Server disconnected"
		if scenario == "rejected guide" {
			reason = "fixture rejected the guide before saving it"
		}
		if err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("expected the initial guide injection to fail: %v", err)
		}
		projectState := readState(t, store).Projects[project.ID]
		if pending := projectState.PendingCodexPlanning; projectState.PlanningSession != "" || pending == nil || pending.Session.ID != threadID || pending.GuideUnsent {
			t.Fatalf("expected setup to record a possible delivery on the reserved thread: %+v", projectState)
		}
		if _, err := api.engine.Planning(ctx, project.ID, CodexAgent, threadID, "", false); err == nil {
			t.Fatal("selecting the pending chat by ID should not bypass its guide")
		}
		restarted, restartErr := OpenStore(store.dataDir)
		must(t, restartErr)
		t.Cleanup(func() { _ = restarted.Close() })
		api = newAPI(restarted)
		request.Instructions = ""
		opened, err = api.invoke(ctx, request)
		wantMethods := []string{"thread/resume", "thread/read"}
		if scenario == "rejected guide" || scenario == "disconnect before save" {
			wantMethods = append(wantMethods, "thread/inject_items")
		}
		if len(requests) != len(wantMethods) {
			t.Fatalf("want %v on retry, got %d requests", wantMethods, len(requests))
		}
		for _, wanted := range wantMethods {
			message := <-requests
			if message.Method != wanted || eventThread(message.Params) != threadID || wanted == "thread/inject_items" && string(message.Params) != string(wantJSON) {
				t.Fatalf("wanted %s on the same thread, received %s %s", wanted, message.Method, message.Params)
			}
		}
		if scenario == "history unavailable" {
			if err == nil || !strings.Contains(err.Error(), "confirm saved guide") {
				t.Fatalf("expected setup to wait for saved history: %v", err)
			}
			current := readState(t, restarted).Projects[project.ID]
			if current.PlanningSession != "" || current.PendingCodexPlanning == nil {
				t.Fatalf("history failure changed the pending setup: %+v", current)
			}
			opened, err = api.invoke(ctx, request)
			if len(requests) != 1 || (<-requests).Method != "thread/read" {
				t.Fatal("retry after history becomes available should only read the saved guide")
			}
		}
	}
	must(t, err)
	session := opened.(Session)
	if session.ID != threadID || session.CWD != root || !session.Owned || session.Managed {
		t.Fatalf("unexpected planning session: %+v", session)
	}
	projectState := readState(t, api.engine.store).Projects[project.ID]
	if projectState.PendingCodexPlanning != nil || projectState.PlanningSession != session.ID {
		t.Fatalf("guide delivery did not finish the pin: %+v", projectState)
	}
	contents, err := os.ReadFile(rollout)
	must(t, err)
	if !strings.HasPrefix(string(contents), priorHistory) || strings.Count(string(contents), `"role":"developer"`) != 1 {
		t.Fatalf("expected unchanged history and exactly one saved guide: %s", contents)
	}
	reopened, err := api.invoke(ctx, request)
	must(t, err)
	if reopened.(Session).ID != session.ID || len(requests) != 0 {
		t.Fatal("reopening should reuse the pinned session and its instructions")
	}
}

func TestCodexApprovalShowsOnlySupportedOfferedDecisions(t *testing.T) {
	message := rpcMessage{ID: json.RawMessage("7"), Method: "item/commandExecution/requestApproval", Params: json.RawMessage(`{
		"command":"printf fixture",
		"cwd":"/tmp/worktree",
		"availableDecisions":["decline","acceptForSession",{"acceptWithExecpolicyAmendment":{}},"cancel"]
	}`)}
	request := requestFrom(message, nil)
	if request.Type != "approval" || !slices.Equal(request.Decisions, []string{"decline", "cancel"}) ||
		request.Text != "printf fixture\nWorking directory /tmp/worktree" {
		t.Fatalf("unexpected approval controls: %+v", request)
	}
	message.Params = json.RawMessage(`{"availableDecisions":["acceptForSession"]}`)
	request = requestFrom(message, nil)
	if request.Type != "native" || len(request.Decisions) != 0 {
		t.Fatalf("a session-wide decision should be offered only by the native session: %+v", request)
	}
}

func TestCodexNativeFollowUpUpdatesReviewCardBeforeNextPoll(t *testing.T) {
	ctx := context.Background()
	store, _ := testStore(t)
	engine := NewEngine(store, ProviderConfig{})
	const thread = "worker-thread"
	const task = "project:TEST-01"
	previous := Session{ID: thread, Agent: CodexAgent, Owned: true, Managed: true, Status: SessionDone, Updated: nowMillis() - 1000}
	must(t, store.Change(ctx, func(state *State) error {
		state.Tasks[task] = &Task{Key: task, RunID: "run", Status: Review, ReviewKind: "final"}
		state.Runs["run"] = &Run{ID: "run", TaskKey: task, Agent: CodexAgent, SessionID: thread, Phase: phaseReview}
		state.Sessions[sessionKey(CodexAgent, thread)] = &previous
		return nil
	}))
	codex := engine.providers[CodexAgent].(*Codex)
	codex.event(nil, rpcMessage{Method: "turn/started", Params: json.RawMessage(`{"threadId":"worker-thread","turn":{"id":"native-follow-up","status":"inProgress"}}`)})
	if state := readState(t, store); state.Tasks[task].Status != InProgress || state.Runs["run"].Phase != phaseActive {
		t.Fatal("the native turn should make the original card In Progress before the next inventory check")
	}
	must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{previous}}))
	if state := readState(t, store); state.Tasks[task].Status != InProgress {
		t.Fatal("an inventory response from before the turn started should not move it back to Review")
	}
}

func TestProviderSubscriptionAndClaudeInventory(t *testing.T) {
	var credits, exhausted, available codexQuota
	must(t, json.Unmarshal([]byte(`{"rateLimits":{"credits":{"hasCredits":true}}}`), &credits))
	must(t, json.Unmarshal([]byte(`{"rateLimits":{"secondary":{"usedPercent":100}}}`), &exhausted))
	must(t, json.Unmarshal([]byte(`{"ordinaryUsageAllowed":true,"rateLimits":{"primary":{"usedPercent":12}}}`), &available))
	if credits.holdReason(false) == "" || exhausted.holdReason(false) == "" || available.holdReason(false) != "" {
		t.Fatal("unexpected included usage verification")
	}
	var row claudeSession
	must(t, json.Unmarshal([]byte(`{"id":"short-id","sessionId":"full-native-id","cwd":"/repo","kind":"background","name":"Run task","state":"blocked","waitingFor":"permission prompt"}`), &row))
	session := row.session()
	if session.ID != "full-native-id" || session.Token != "short-id" || session.Status != SessionWaiting || session.Reason != "permission prompt" {
		t.Fatalf("incorrect Claude Agent View session: %+v", session)
	}
}

func TestCodexWorkspaceCreditLimits(t *testing.T) {
	for _, test := range []struct {
		name, response string
		allowed        bool
		ready          bool
	}{
		{"credits held by default", `{"ordinaryUsageAllowed":null,"rateLimits":{"credits":{"hasCredits":true,"unlimited":true}}}`, false, false},
		{"authorized workspace credits", `{"ordinaryUsageAllowed":null,"rateLimits":{"credits":{"hasCredits":true,"unlimited":true}}}`, true, true},
		{"workspace limit", `{"rateLimits":{"credits":{"hasCredits":true},"spendControlReached":true}}`, true, false},
		{"reported limit", `{"rateLimits":{"credits":{"hasCredits":true},"rateLimitReachedType":"workspace_member_usage_limit_reached"}}`, true, false},
		{"included allowance exhausted", `{"ordinaryUsageAllowed":false,"rateLimits":{"credits":{"hasCredits":true},"primary":{"usedPercent":100}}}`, true, true},
		{"no credits or quota data with a budget", `{"rateLimits":{}}`, true, true},
		{"no usage response with a budget", `{}`, true, true},
		{"no usage response without a budget", `{}`, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var quota codexQuota
			must(t, json.Unmarshal([]byte(test.response), &quota))
			if reason := quota.holdReason(test.allowed); (reason == "") != test.ready {
				t.Fatalf("ready = %t, reason = %q", reason == "", reason)
			}
		})
	}
}

func TestCodexDispatchWithTokenBudget(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	socketDir, err := socketTestTemp("ade-billing-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	t.Setenv("CODEX_HOME", socketDir)
	listener, err := net.Listen("unix", filepath.Join(socketDir, "codex.sock"))
	must(t, err)
	defer listener.Close()
	var turns atomic.Int32
	var interrupts atomic.Int32
	interrupted := make(chan map[string]string, 2)
	var apiKey atomic.Bool
	upgrader := websocket.Upgrader{}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer connection.Close()
		for {
			var message rpcMessage
			if connection.ReadJSON(&message) != nil {
				return
			}
			if len(message.ID) == 0 {
				continue
			}
			result := json.RawMessage(`{}`)
			switch message.Method {
			case "account/read":
				result = json.RawMessage(`{"account":{"type":"chatgpt","planType":"business"}}`)
				if apiKey.Load() {
					result = json.RawMessage(`{"account":{"type":"apikey"}}`)
				}
			case "account/rateLimits/read":
				result = json.RawMessage(`{"ordinaryUsageAllowed":null,"rateLimits":{"primary":null,"secondary":null,"credits":{"hasCredits":true,"unlimited":true},"spendControlReached":false}}`)
			case "thread/start":
				result = json.RawMessage(`{"thread":{"id":"fixture-worker"}}`)
			case "thread/read":
				result = json.RawMessage(`{"thread":{"id":"fixture-worker","status":{"type":"active"},"turns":[{"id":"fixture-turn","status":"inProgress"}]}}`)
			case "turn/start":
				turns.Add(1)
			case "turn/interrupt":
				var params map[string]string
				_ = json.Unmarshal(message.Params, &params)
				if interrupts.Add(1) == 1 {
					interrupted <- params
				}
			}
			if connection.WriteJSON(map[string]any{"id": message.ID, "result": result}) != nil {
				return
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	engine := NewEngine(store, ProviderConfig{DataDir: store.dataDir, SocketDir: socketDir})
	delete(engine.providers, ClaudeAgent)
	codex := engine.providers[CodexAgent].(*Codex)
	codex.version = "fixture"
	defer func() {
		if codex.client != nil {
			_ = codex.client.conn.Close()
		}
	}()
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	runCycle(t, engine)
	empty, err := engine.Board(ctx, project.ID)
	must(t, err)
	health := empty.Providers[CodexAgent]
	if len(empty.Tasks) != 0 || !empty.Projects[project.ID].Paused || health.Ready ||
		!strings.Contains(health.Reason, "signed in with ChatGPT") || !strings.Contains(health.Reason, "shared workspace credits") ||
		!strings.Contains(health.Reason, "Runner token limit") {
		t.Fatalf("the paused empty board should explain the Codex hold: %+v", health)
	}

	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex")+
		taskMarkdown("APP-02", "none", "codex")+taskMarkdown("APP-03", "APP-01", "codex"))
	publishTestPlan(t, store, project)
	must(t, engine.SetProjectPaused(ctx, project.ID, true))
	first := projectTaskKey(project.ID, "APP-01")
	second := projectTaskKey(project.ID, "APP-02")
	dependent := projectTaskKey(project.ID, "APP-03")
	paused, err := engine.Board(ctx, project.ID)
	must(t, err)
	if paused.Providers[CodexAgent] != health || paused.Blocked[first] != projectPausedReason || paused.Blocked[dependent] != "Waiting for APP-01" {
		t.Fatalf("the paused board should retain the hold and both card reasons: %+v", paused.Blocked)
	}

	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	must(t, engine.SetProjectPaused(ctx, project.ID, false))
	runCycle(t, engine)
	held, err := engine.Board(ctx, project.ID)
	must(t, err)
	if held.Blocked[first] != health.Reason || len(held.Runs) != 0 || turns.Load() != 0 {
		t.Fatalf("the eligible card should explain the hold without starting a worker: %+v", held.Blocked)
	}

	limit := int64(100)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1, TokenLimit: &limit}))
	runCycle(t, engine)
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	if turns.Load() != 1 || board.Tasks[first].Status != InProgress ||
		board.Blocked[second] != "Ready · waiting for a slot" || board.Blocked[dependent] != "Waiting for APP-01" {
		t.Fatalf("saving a budget should start one eligible task and preserve queue limits: turns=%d blocked=%v", turns.Load(), board.Blocked)
	}

	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	if !readState(t, store).Settings.codexWorkspaceCreditsAllowed() {
		t.Fatal("an older client updating concurrency should preserve the saved billing choice")
	}
	apiKey.Store(true)
	if codex.Check(ctx, "").Ready {
		t.Fatal("workspace credits must still require a ChatGPT sign-in")
	}
	apiKey.Store(false)
	zero := int64(0)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 2, TokenLimit: &zero}))
	runCycle(t, engine)
	if state := readState(t, store); state.Providers[CodexAgent].Ready || state.Tasks[second].RunID != "" || turns.Load() != 1 {
		t.Fatal("removing the limit should hold new work even with a free slot")
	}

	t.Run("token budget interrupts the active turn once", func(t *testing.T) {
		must(t, engine.Settings(ctx, Settings{MaxConcurrent: 2, TokenLimit: &limit}))
		codex.event(nil, rpcMessage{Method: "thread/tokenUsage/updated", Params: json.RawMessage(`{
			"threadId":"fixture-worker","turnId":"fixture-turn","tokenUsage":{"total":{"totalTokens":123}}
		}`)})
		engine.dispatch(ctx)
		engine.dispatch(ctx)
		select {
		case params := <-interrupted:
			if params["threadId"] != "fixture-worker" || params["turnId"] != "fixture-turn" || interrupts.Load() != 1 {
				t.Fatalf("expected one interruption on the managed turn, got %v after %d calls", params, interrupts.Load())
			}
		default:
			t.Fatal("reaching the budget did not interrupt the managed turn")
		}
	})
}

func TestClaudeVSCodeOriginRequiresTheMatchingNativePIDRecord(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", directory)
	sessions := filepath.Join(directory, "sessions")
	must(t, os.Mkdir(sessions, 0o700))
	file := filepath.Join(sessions, "1234.json")
	for _, test := range []struct {
		name, record string
		want         bool
	}{
		{"owning editor", `{"pid":1234,"sessionId":"known-session","entrypoint":"claude-vscode"}`, true},
		{"original terminal", `{"pid":1234,"sessionId":"known-session","entrypoint":"cli"}`, false},
		{"stale record", `{"pid":1234,"sessionId":"other-session","entrypoint":"claude-vscode"}`, false},
		{"different process", `{"pid":5678,"sessionId":"known-session","entrypoint":"claude-vscode"}`, false},
		{"missing record", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.record == "" {
				must(t, os.Remove(file))
			} else {
				must(t, os.WriteFile(file, []byte(test.record), 0o600))
			}
			if result := claudeVSCodeSession(1234, "known-session"); result != test.want {
				t.Errorf("Claude VS Code origin = %t, want %t", result, test.want)
			}
		})
	}
}

func TestClaudeDetailsReturnsSavedConversation(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", directory)
	project := filepath.Join(directory, "projects", "native-project-directory")
	must(t, os.MkdirAll(project, 0o700))
	id := "3d374df4-5cec-42ba-9db2-4c3f1bba9a76"
	transcript := `{"type":"user","message":{"content":"Check the example project."}}
{"type":"assistant","isSidechain":true,"message":{"content":[{"type":"text","text":"A subagent message"}]}}
{"type":"assistant","sessionId":"unrelated-session","message":{"content":[{"type":"text","text":"An unrelated message"}]}}
{"type":"assistant","sessionId":"` + id + `","message":{"content":[{"type":"thinking","thinking":"Private scratch content"},{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","content":[{"type":"text","text":"ok example"}]}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"The example project passed.\nTests: go test ./..."}]}}
{"type":"assistant","message":`
	must(t, os.WriteFile(filepath.Join(project, id+".jsonl"), []byte(transcript), 0o600))
	provider := newClaude(filepath.Join(directory, "unavailable-cli"))
	details, err := provider.Details(context.Background(), Session{Agent: ClaudeAgent, ID: id,
		CWD: filepath.Join(directory, "Example worktree"), Launcher: "claude-background", Token: id[:8]})
	must(t, err)
	want := []Activity{{Kind: "user", Text: "Check the example project."}, {Kind: "command", Text: "go test ./..."},
		{Kind: "output", Text: "ok example"}, {Kind: "assistant", Text: "The example project passed.\nTests: go test ./..."}}
	if !slices.Equal(details.Activity, want) || len(details.Tests) != 2 {
		t.Fatalf("expected the exact saved activity and its test evidence, got %+v", details)
	}
}

func TestClaudeBindsTheJobIDAssignedByNativeLauncher(t *testing.T) {
	directory := t.TempDir()
	binary := nativeAgentFixture(t)
	var bindings []Session
	provider := newClaude(binary)
	must(t, provider.Start(context.Background(), Launch{
		RunID: "run-id", Token: "local-launch-token", Directory: directory, Title: "Fixture", Prompt: "Finish the fixture",
	}, func(session Session) error {
		bindings = append(bindings, session)
		return nil
	}))
	if len(bindings) != 2 || bindings[0].ID != "" || bindings[1].ID != "0b94fdbb" || bindings[1].Token != "0b94fdbb" {
		t.Fatalf("expected an unbound claim followed by the native job ID, got %+v", bindings)
	}
}

func TestClaudeRecoversManagedLaunchFromNativeInventory(t *testing.T) {
	const runID = "queued-run"
	for _, test := range []struct {
		name      string
		sessionID string
		phase     string
		native    string
		want      string
	}{
		{"lost receipt", "", phaseStarting, "working", InProgress},
		{"prior release placeholder", "old-local-token", phaseUncertain, "working", InProgress},
		{"completed before restart", "", phaseStarting, "done", Review},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := initialState()
			task := &Task{Key: "task", RunID: runID, Status: TODO}
			state.Tasks[task.Key] = task
			run := &Run{ID: runID, Agent: ClaudeAgent, Worktree: "/worktree", SessionID: test.sessionID,
				Token: "old-local-token", Phase: test.phase, StartRequested: true, Updated: nowMillis()}
			state.Runs[runID] = run
			if test.sessionID != "" {
				state.Sessions[sessionKey(ClaudeAgent, test.sessionID)] = &Session{ID: test.sessionID, Agent: ClaudeAgent}
			}
			native := claudeSession{ID: "0b94fdbb", SessionID: "native-thread", CWD: run.Worktree,
				Name: "Dashboard queued-run Task", Kind: "background", State: test.native}.session()
			must(t, recordObservation(&state, native, ""))
			if run.SessionID != native.ID || task.Status != test.want || len(state.Tasks) != 1 ||
				len(state.Sessions) != 1 || state.Sessions[sessionKey(ClaudeAgent, native.ID)] == nil {
				t.Fatalf("failed to restore the scheduled task and native session: %+v %+v %+v", run, task, state.Sessions)
			}
			if test.native == "done" && task.ReviewKind != "final" {
				t.Fatalf("the completed job must be ready for final review: %+v", task)
			}
		})
	}
}

func TestClaudeKeepsIndependentWorkInTheSameCheckoutSeparate(t *testing.T) {
	state := initialState()
	task := &Task{Key: "queued-task", RunID: "queued-run", Status: TODO}
	run := &Run{ID: task.RunID, Agent: ClaudeAgent, Worktree: "/worktree", Phase: phaseStarting, StartRequested: true}
	state.Tasks[task.Key], state.Runs[run.ID] = task, run
	native := claudeSession{ID: "outside-id", SessionID: "outside-thread", CWD: run.Worktree,
		Name: "Independent work", Kind: "background", State: "working"}.session()
	must(t, recordObservation(&state, native, ""))
	if run.SessionID != "" || task.Status != TODO || state.Tasks["external:claude:outside-thread"] == nil {
		t.Fatalf("unrelated native work must keep its own card: %+v %+v %+v", run, task, state.Tasks)
	}
}

func TestCodexReadsOriginOfActiveHookSessionsMissingFromList(t *testing.T) {
	ctx := context.Background()
	store, _ := testStore(t)
	root, err := socketTestTemp("ade-editor-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("CODEX_HOME", root)
	socket := filepath.Join(root, "codex.sock")
	serveCodexFixture(t, socket, func(message rpcMessage) string {
		switch message.Method {
		case "initialize":
			return "{}"
		case "thread/list":
			return `{"data":[]}`
		case "thread/read":
			switch eventThread(message.Params) {
			case "editor-session":
				return `{"thread":{"id":"editor-session","source":"vscode","originator":"codex_vscode","status":{"type":"notLoaded"}}}`
			case "desktop-session":
				return `{"thread":{"id":"desktop-session","source":"vscode","originator":"Codex Desktop","status":{"type":"notLoaded"}}}`
			default:
				t.Errorf("read unexpected thread %s", message.Params)
				return "{}"
			}
		case "account/read":
			return `{"account":null}`
		default:
			t.Errorf("unexpected Codex request %q", message.Method)
			return "{}"
		}
	})
	provider := &Codex{socket: socket, version: "fixture"}
	defer func() {
		if provider.client != nil {
			_ = provider.client.conn.Close()
		}
	}()
	engine := &Engine{store: store, providers: map[string]Provider{CodexAgent: provider}}
	must(t, SaveHook(store.dataDir, []byte(`{"session_id":"editor-session","hook_event_name":"UserPromptSubmit","prompt":"Editor work"}`)))
	must(t, SaveHook(store.dataDir, []byte(`{"session_id":"desktop-session","hook_event_name":"UserPromptSubmit","prompt":"Desktop work"}`)))
	engine.reconcile(ctx)
	state := readState(t, store)
	for id, launcher := range map[string]string{"editor-session": "codex-vscode", "desktop-session": "codex-desktop"} {
		session := state.Sessions["codex:"+id]
		if session == nil || session.Launcher != launcher || session.Status != SessionActive || !session.FromHook {
			t.Fatalf("expected %s and live hook status, got %+v", launcher, session)
		}
		if task := state.Tasks["external:codex:"+id]; task == nil || task.Status != InProgress {
			t.Fatalf("expected an active card for %s, got %+v", id, task)
		}
	}
}

func TestCodexDaemonInventoryUsesLiveStateWithoutTakingOwnership(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	root, err := socketTestTemp("ade-daemon-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("CODEX_HOME", root)
	daemon, managed := filepath.Join(root, "outside.sock"), filepath.Join(root, "codex.sock")
	must(t, os.MkdirAll(filepath.Dir(codexDaemonSocket()), 0o700))
	if runtime.GOOS == "windows" {
		daemon = codexDaemonSocket()
	} else {
		must(t, os.Symlink(daemon, codexDaemonSocket()))
	}

	serveCodexFixture(t, daemon, func(message rpcMessage) string {
		switch message.Method {
		case "initialize":
			return "{}"
		case "thread/loaded/list":
			if string(message.Params) != "{}" {
				t.Error("the native Codex daemon requires an empty params object")
			}
			return `{"data":["external","question","child","owned"]}`
		case "thread/read":
			switch eventThread(message.Params) {
			case "external":
				return `{"thread":{"id":"external","name":"Outside build","source":"cli","status":{"type":"active"},"turns":[{"status":"inProgress","items":[{"id":"activity","type":"agentMessage","text":"Live daemon activity"}]}]}}`
			case "question":
				return `{"thread":{"id":"question","name":"Outside question","source":"cli","status":{"type":"active","activeFlags":["waitingOnUserInput"]}}}`
			case "child":
				return `{"thread":{"id":"child","name":"Subagent","source":{"subAgent":"review"},"status":{"type":"active"}}}`
			}
		}
		t.Errorf("unexpected passive Codex daemon request %q for %q", message.Method, eventThread(message.Params))
		return "{}"
	})
	serveCodexFixture(t, managed, func(message rpcMessage) string {
		switch message.Method {
		case "initialize":
			return "{}"
		case "thread/list":
			return `{"data":[{"id":"external","name":"Outside build","source":"cli","status":{"type":"notLoaded"}},{"id":"owned","name":"Managed work","source":"appServer","status":{"type":"active"}}]}`
		case "thread/resume":
			if eventThread(message.Params) != "owned" {
				t.Errorf("resumed an outside thread: %s", message.Params)
			}
			return `{"thread":{"id":"owned","status":{"type":"active"}}}`
		default:
			t.Errorf("unexpected managed Codex request %q", message.Method)
			return "{}"
		}
	})

	provider := &Codex{socket: managed, version: "fixture", events: map[string]*codexEvents{}}
	defer func() {
		if provider.client != nil {
			_ = provider.client.conn.Close()
		}
	}()
	owned := Session{ID: "owned", Agent: CodexAgent, Launcher: "codex-app-server", Owned: true}
	sessions, err := provider.Inventory(ctx, []Session{owned})
	must(t, err)
	snapshot := make(map[string]Session)
	for _, session := range sessions {
		snapshot[session.ID] = session
	}
	if len(sessions) != 3 || snapshot["external"].Status != SessionActive || snapshot["external"].Launcher != codexDaemonLauncher ||
		snapshot["external"].Owned || snapshot["question"].Status != SessionWaiting || !snapshot["owned"].Owned {
		t.Fatalf("wrong native daemon and managed inventory: %+v", sessions)
	}
	details, err := provider.Details(ctx, snapshot["external"])
	must(t, err)
	if len(details.Activity) != 1 || details.Activity[0].Text != "Live daemon activity" {
		t.Fatalf("missing the original session activity: %+v", details)
	}

	must(t, os.Remove(codexDaemonSocket()))
	sessions, err = provider.Inventory(ctx, []Session{owned, snapshot["external"]})
	must(t, err)
	if len(sessions) != 2 || sessions[0].ID != "external" || sessions[0].Status != SessionUnknown || sessions[0].Launcher != "codex-cli" {
		t.Fatalf("missing saved history after the outside daemon disconnected: %+v", sessions)
	}
}

func serveCodexFixture(t *testing.T, socket string, respond func(rpcMessage) string) {
	t.Helper()
	listener, err := net.Listen("unix", socket)
	must(t, err)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		upgrader := websocket.Upgrader{}
		client, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer client.Close()
		for {
			var message rpcMessage
			if client.ReadJSON(&message) != nil {
				return
			}
			if len(message.ID) == 0 {
				continue
			}
			if client.WriteJSON(rpcMessage{ID: message.ID, Result: json.RawMessage(respond(message))}) != nil {
				return
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
}

func eventThread(params json.RawMessage) string {
	var payload struct {
		ThreadID string `json:"threadId"`
	}
	_ = json.Unmarshal(params, &payload)
	return payload.ThreadID
}

func waitFor(t *testing.T, ch <-chan string, expected string) {
	t.Helper()
	select {
	case value := <-ch:
		if value != expected {
			t.Fatalf("got %q, expected %q", value, expected)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %q", expected)
	}
}
