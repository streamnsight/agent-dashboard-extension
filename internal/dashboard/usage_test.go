// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCodexTaskUsageSurvivesReplayAndRestart(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	engine, _, _ := simulatedEngine(store)
	project := registerTestProject(t, store, filepath.Join(root, "project"), CodexAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex"))
	publishTestPlan(t, store, project)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	runCycle(t, engine)
	key := projectTaskKey(project.ID, "APP-01")
	state := readState(t, store)
	run := state.Runs[state.Tasks[key].RunID]
	if run == nil || run.Usage == nil || run.Usage.Partial || run.SessionID == "" {
		t.Fatal("expected usage capture on the new managed thread before any token event")
	}
	must(t, store.Change(ctx, func(state *State) error {
		state.Runs["earlier"] = &Run{ID: "earlier", TaskKey: key, Agent: CodexAgent, SessionID: "earlier-thread", Phase: phaseDone, TokensUsed: 9}
		state.Runs["imported"] = &Run{ID: "imported", Agent: CodexAgent, SessionID: "imported-thread", Imported: true}
		state.BudgetTokensUsed = 9
		return nil
	}))
	provider := &Codex{store: store}
	update := func(thread, turn string, total, input, cached, output int64) {
		t.Helper()
		params := fmt.Sprintf(`{"threadId":%q,"turnId":%q,"tokenUsage":{
			"total":{"totalTokens":%d,"inputTokens":%d,"cachedInputTokens":%d,"outputTokens":%d},
			"last":{"totalTokens":1000}}}`, thread, turn, total, input, cached, output)
		provider.event(nil, rpcMessage{Method: "thread/tokenUsage/updated", Params: []byte(params)})
	}
	update(run.SessionID, "turn-1", 40, 30, 0, 10)
	update(run.SessionID, "turn-1", 60, 48, 12, 12)
	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	defer reopened.Close()
	provider = &Codex{store: reopened}
	update(run.SessionID, "turn-1", 60, 48, 12, 12)
	update(run.SessionID, "turn-2", 110, 87, 24, 23)
	update(run.SessionID, "turn-1", 40, 30, 0, 10)
	update(run.SessionID, "turn-2", 110, 87, 24, 23)
	update("earlier-thread", "old-turn", 9, 8, 0, 1)
	update("imported-thread", "outside-turn", 500, 400, 0, 100)
	update("planning-thread", "planning-turn", 1000, 800, 0, 200)
	engine.store = reopened
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	saved := board.Runs[run.ID]
	usage := saved.Usage
	if saved.TokensUsed != 110 || board.BudgetTokensUsed != 119 || usage == nil || !usage.Reported || usage.Partial ||
		len(usage.TurnIDs) != 2 || !usage.TurnIDs["turn-1"] || !usage.TurnIDs["turn-2"] {
		t.Fatalf("replay changed the recorded total or turns: %+v, usage %+v, budget %d", saved, usage, board.BudgetTokensUsed)
	}
	if usage.InputTokens == nil || *usage.InputTokens != 87 || usage.CachedInputTokens == nil || *usage.CachedInputTokens != 24 ||
		usage.OutputTokens == nil || *usage.OutputTokens != 23 || len(usage.Costs) != 0 {
		t.Fatalf("expected the latest token-only breakdown, got %+v", usage)
	}
	older := board.Runs["earlier"]
	if older.TokensUsed != 9 || older.Usage == nil || !older.Usage.Partial || board.Runs["imported"].Usage != nil {
		t.Fatalf("earlier and imported runs should retain their usage limits: earlier %+v, imported %+v", older, board.Runs["imported"])
	}
}

func TestCodexTaskCostsUseNativeThreadScope(t *testing.T) {
	ctx := context.Background()
	store, _ := testStore(t)
	root, err := socketTestTemp("ade-usage-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	socket := filepath.Join(root, "codex.sock")
	requested := make(chan string, 10)
	serveCodexFixture(t, socket, func(message rpcMessage) string {
		thread := eventThread(message.Params)
		switch message.Method {
		case "account/usage/read":
			requested <- thread
			switch thread {
			case "with-cost":
				return `{"summary":{},"threadUsage":{"threadId":"with-cost","nativeUsageUsdMicros":125000,
					"estimatedUsageUsdMicros":126000,"estimatedUsageCreditsMicros":2500000}}`
			case "mismatch":
				return `{"summary":{},"threadUsage":{"threadId":"another-thread","estimatedUsageCreditsMicros":500000}}`
			default:
				return `{"summary":{"lifetimeTokens":10000},"threadUsage":null}`
			}
		case "thread/read":
			return fmt.Sprintf(`{"thread":{"id":%q}}`, thread)
		default:
			return `{}`
		}
	})
	provider := &Codex{socket: socket, version: "fixture", store: store, events: map[string]*codexEvents{}}
	engine := &Engine{store: store, providers: map[string]Provider{CodexAgent: provider}}
	api := &localAPI{engine: engine}
	must(t, store.Change(ctx, func(state *State) error {
		for _, id := range []string{"with-cost", "token-only", "mismatch", "imported"} {
			state.Tasks[id] = &Task{Key: id, RunID: id, Status: Done}
			state.Runs[id] = &Run{ID: id, TaskKey: id, Agent: CodexAgent, SessionID: id, Imported: id == "imported", TokensUsed: 50}
			state.Sessions[sessionKey(CodexAgent, id)] = &Session{ID: id, Agent: CodexAgent, Launcher: "codex-app-server", Owned: true}
		}
		return nil
	}))
	t.Cleanup(func() {
		if provider.client != nil {
			_ = provider.client.conn.Close()
		}
	})
	for _, key := range []string{"with-cost", "token-only", "mismatch", "imported", "with-cost"} {
		_, err := api.invoke(ctx, apiRequest{Action: "details", TaskKey: key, RefreshCost: true})
		must(t, err)
	}
	for _, key := range []string{"with-cost", "token-only", "mismatch", "with-cost"} {
		waitFor(t, requested, key)
	}
	if len(requested) != 0 {
		t.Fatal("the cost read queried an imported session or an unscoped account total")
	}
	completed := rpcMessage{Method: "turn/completed", Params: json.RawMessage(`{"threadId":"with-cost","turn":{"id":"second","status":"completed"}}`)}
	provider.event(nil, completed)
	provider.event(nil, completed)
	waitFor(t, requested, "with-cost")
	if len(requested) != 0 {
		t.Fatal("a replayed completion queried usage twice")
	}
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	defer reopened.Close()
	state := readState(t, reopened)
	expected := []UsageCost{{AmountMicros: 125000, Unit: "USD"}, {AmountMicros: 126000, Unit: "USD", Estimated: true},
		{AmountMicros: 2500000, Unit: "credits", Estimated: true}}
	if usage := state.Runs["with-cost"].Usage; usage == nil || !slices.Equal(usage.Costs, expected) {
		t.Fatalf("missing saved native and estimated costs in their reported units: %+v", usage)
	}
	for _, key := range []string{"token-only", "mismatch", "imported"} {
		if state.Runs[key].Usage != nil || state.Runs[key].TokensUsed != 50 {
			t.Fatalf("an unavailable cost changed the recorded usage for %s", key)
		}
	}
}
