// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

func TestTokenBudgetHoldsWorkUntilReset(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	engine, _, _ := simulatedEngine(store)
	limit := int64(100)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 2, TokenLimit: &limit}))

	first := registerTestProject(t, store, filepath.Join(root, "first"), CodexAgent)
	write(t, filepath.Join(first.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex"))
	publishTestPlan(t, store, first)
	runCycle(t, engine)
	second := registerTestProject(t, store, filepath.Join(root, "second"), CodexAgent)
	plan := "## Tasks\n" + taskMarkdown("APP-01", "none", "codex")
	write(t, filepath.Join(second.Path, "PLAN.md"), plan)
	publishTestPlan(t, store, second)
	runCycle(t, engine)
	firstKey := projectTaskKey(first.ID, "APP-01")
	secondKey := projectTaskKey(second.ID, "APP-01")
	state := readState(t, store)
	firstRun := state.Runs[state.Tasks[firstKey].RunID]
	secondRun := state.Runs[state.Tasks[secondKey].RunID]
	if firstRun == nil || secondRun == nil || firstRun.SessionID == "" || secondRun.SessionID == "" {
		t.Fatal("expected a managed Codex run in each project")
	}
	must(t, store.Change(ctx, func(state *State) error {
		state.Runs["imported"] = &Run{Agent: CodexAgent, Imported: true, SessionID: "imported-thread"}
		return nil
	}))
	meter := &Codex{store: store}
	usage := func(thread string, tokens int64) {
		params := fmt.Sprintf(`{"threadId":%q,"tokenUsage":{"total":{"totalTokens":%d}}}`, thread, tokens)
		meter.event(nil, rpcMessage{Method: "thread/tokenUsage/updated", Params: []byte(params)})
	}
	usage(firstRun.SessionID, 60)
	usage(firstRun.SessionID, 60)
	usage(firstRun.SessionID, 50)
	usage("imported-thread", 500)
	usage("planning-thread", 1000)
	if used := readState(t, store).BudgetTokensUsed; used != 60 {
		t.Fatalf("expected only the managed thread's high-water mark, got %d tokens", used)
	}
	usage(secondRun.SessionID, 40)
	write(t, filepath.Join(second.Path, "PLAN.md"), plan+taskMarkdown("APP-02", "none", "codex"))
	publishTestPlan(t, store, second)
	queued := projectTaskKey(second.ID, "APP-02")
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 3}))
	runCycle(t, engine)
	board, err := engine.Board(ctx, second.ID)
	must(t, err)
	if board.BudgetTokensUsed != 100 || board.Blocked[queued] != tokenLimitReached || board.Tasks[queued].RunID != "" {
		t.Fatalf("expected the shared budget to hold work with a free slot, got %d tokens and %q", board.BudgetTokensUsed, board.Blocked[queued])
	}
	if err := engine.Reply(ctx, firstKey, Reply{Text: "Continue"}); err == nil || err.Error() != tokenLimitReached {
		t.Fatalf("a managed follow-up bypassed the budget: %v", err)
	}

	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	defer reopened.Close()
	engine.store, meter.store = reopened, reopened
	if state := readState(t, reopened); state.BudgetTokensUsed != 100 || state.tokenBudgetHold(CodexAgent) != tokenLimitReached {
		t.Fatal("the exhausted budget did not survive reopening SQLite")
	}
	must(t, engine.resetTokenBudget(ctx))
	usage(firstRun.SessionID, 60)
	usage(secondRun.SessionID, 51)
	state = readState(t, reopened)
	if state.BudgetTokensUsed != 11 || state.Runs[firstRun.ID].TokensUsed != 60 || state.Runs[secondRun.ID].TokensUsed != 51 {
		t.Fatal("reset should start a new budget and keep each run's cumulative total")
	}
	runCycle(t, engine)
	if started := readState(t, reopened).Tasks[queued].Status; started != InProgress {
		t.Fatalf("the next card should start after resetting the budget, got %s", started)
	}
}
