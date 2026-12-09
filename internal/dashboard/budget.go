// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"time"
)

const tokenLimitReached = "Runner token limit reached"

func (state *State) addBudgetTokens(delta int64) {
	state.BudgetTokensUsed += min(delta, math.MaxInt64-state.BudgetTokensUsed)
}

func addCoordinationUsage(state *State, turn *coordinationTurn, total int64) bool {
	if total <= turn.Watermark {
		return false
	}
	state.addBudgetTokens(total - turn.Watermark)
	turn.Watermark = total
	return true
}

func bindCoordinationTurn(state *State, turn *coordinationTurn, nativeID string) {
	if turn.NativeID == "" && nativeID != "" {
		turn.NativeID = nativeID
		addCoordinationUsage(state, turn, turn.EarlyUsage[nativeID])
		turn.EarlyUsage = nil
	}
}

func (state State) tokenBudgetHold(agent string) string {
	limit := state.Settings.TokenLimit
	if limit == nil || *limit == 0 {
		return ""
	}
	if state.BudgetTokensUsed >= *limit {
		return tokenLimitReached
	}
	if agent != CodexAgent {
		return "The runner can only meter Codex work while a token limit is set"
	}
	return ""
}

func (e *Engine) resetTokenBudget(ctx context.Context) error {
	err := e.store.Change(ctx, func(state *State) error {
		if state.tokenBudgetHold(CodexAgent) != "" {
			for _, project := range state.Projects {
				if turn := project.coordinationTurn(); turn != nil {
					forgetCoordinationEvents(project.Coordination, turn)
				}
			}
		}
		state.BudgetTokensUsed = 0
		return nil
	})
	if err == nil {
		e.Signal()
	}
	return err
}

func (e *Engine) stopAtTokenLimit(ctx context.Context, state State) {
	codex, ok := e.providers[CodexAgent].(*Codex)
	if !ok {
		return
	}
	var interrupts sync.WaitGroup
	for _, task := range state.Tasks {
		run := state.Runs[task.RunID]
		if run == nil || run.Agent != CodexAgent || run.Imported || run.SessionID == "" {
			continue
		}
		switch run.Phase {
		case phaseStarting, phaseRepairStarting, phaseActive, phaseWaiting:
			interrupts.Add(1)
			go func() {
				defer interrupts.Done()
				stop, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				if err := codex.interruptForBudget(stop, run.SessionID, ""); err != nil && ctx.Err() == nil {
					slog.Warn("interrupt Codex at token limit", "task", run.TaskKey, "error", err)
				}
			}()
		}
	}
	for _, project := range state.Projects {
		for _, turn := range []*coordinationTurn{project.coordinationTurn(), project.reviewCodexTurn()} {
			if turn == nil || turn.NativeID == "" {
				continue
			}
			interrupts.Add(1)
			go func() {
				defer interrupts.Done()
				stop, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				if err := codex.interruptForBudget(stop, turn.SessionID, turn.NativeID); err != nil && ctx.Err() == nil {
					slog.Warn("interrupt managed project turn at token limit", "project", project.ID, "error", err)
				}
			}()
		}
	}
	interrupts.Wait()
}

func (c *Codex) interruptForBudget(ctx context.Context, threadID, turnID string) error {
	client, err := c.connected(ctx)
	if err != nil {
		return err
	}
	var result struct{ Thread codexThread }
	if err := client.call(ctx, "thread/read", map[string]any{"threadId": threadID, "includeTurns": true}, &result); err != nil {
		return err
	}
	if result.Thread.ID != threadID {
		return nil
	}
	for _, turn := range result.Thread.Turns {
		if turn.ID == "" || turn.Status != "inProgress" || (turnID != "" && turn.ID != turnID) {
			continue
		}
		state, err := c.store.Read(ctx)
		if err != nil || state.tokenBudgetHold(CodexAgent) == "" {
			return err
		}
		c.eventsMu.Lock()
		entry := c.threadEvents(threadID)
		if entry.budgetStopTurn == turn.ID {
			c.eventsMu.Unlock()
			return nil
		}
		entry.budgetStopTurn = turn.ID
		c.eventsMu.Unlock()
		err = client.call(ctx, "turn/interrupt", map[string]string{"threadId": threadID, "turnId": turn.ID}, nil)
		if err != nil {
			c.eventsMu.Lock()
			entry.budgetStopTurn = ""
			c.eventsMu.Unlock()
		}
		return err
	}
	return nil
}
