package dashboard

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"time"
)

const tokenLimitReached = "Runner token limit reached"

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
		state.BudgetTokensUsed = 0
		return nil
	})
	if err == nil {
		e.Signal()
	}
	return err
}

func (c *Codex) recordTokenUsage(threadID string, total int64) {
	if c.store == nil || total <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	recorded := false
	err := c.store.Change(ctx, func(state *State) error {
		for _, run := range state.Runs {
			if run.Agent == CodexAgent && !run.Imported && run.SessionID == threadID && total > run.TokensUsed {
				state.BudgetTokensUsed += min(total-run.TokensUsed, math.MaxInt64-state.BudgetTokensUsed)
				run.TokensUsed = total
				recorded = true
				break
			}
		}
		return nil
	})
	if err != nil {
		slog.Warn("record Codex token usage", "error", err)
	} else if recorded && c.signal != nil {
		c.signal()
	}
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
		case phaseStarting, phaseActive, phaseWaiting:
			interrupts.Add(1)
			go func() {
				defer interrupts.Done()
				stop, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				if err := codex.interruptForBudget(stop, run.SessionID); err != nil && ctx.Err() == nil {
					slog.Warn("interrupt Codex at token limit", "task", run.TaskKey, "error", err)
				}
			}()
		}
	}
	interrupts.Wait()
}

func (c *Codex) interruptForBudget(ctx context.Context, threadID string) error {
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
		if turn.ID == "" || turn.Status != "inProgress" {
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
