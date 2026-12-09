// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"time"
)

type TokenBreakdown struct {
	InputTokens       *int64 `json:"inputTokens,omitempty"`
	CachedInputTokens *int64 `json:"cachedInputTokens,omitempty"`
	OutputTokens      *int64 `json:"outputTokens,omitempty"`
}

type RunUsage struct {
	TokenBreakdown
	Reported bool            `json:"reported,omitempty"`
	Partial  bool            `json:"partial,omitempty"`
	TurnIDs  map[string]bool `json:"turnIds,omitempty"`
	Costs    []UsageCost     `json:"costs,omitempty"`
}

type UsageCost struct {
	AmountMicros int64  `json:"amountMicros"`
	Unit         string `json:"unit"`
	Estimated    bool   `json:"estimated,omitempty"`
}

type codexTokenTotals struct {
	TokenBreakdown
	TotalTokens *int64 `json:"totalTokens"`
}

func (c *Codex) recordTokenUsage(threadID, turnID string, totals codexTokenTotals) {
	if c.store == nil || totals.TotalTokens == nil || *totals.TotalTokens < 0 {
		return
	}
	total := *totals.TotalTokens
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	advanced := false
	err := c.store.Change(ctx, func(state *State) error {
		for _, project := range state.Projects {
			for _, turn := range []*coordinationTurn{project.coordinationTurn(), project.reviewCodexTurn()} {
				if turn == nil || turn.SessionID != threadID || turn.Phase == coordinationReserved || turnID == "" {
					continue
				}
				if turn.NativeID == turnID {
					advanced = addCoordinationUsage(state, turn, total)
				} else if turn.NativeID == "" {
					if turn.EarlyUsage == nil {
						turn.EarlyUsage = map[string]int64{}
					}
					turn.EarlyUsage[turnID] = max(turn.EarlyUsage[turnID], total)
				}
				return nil
			}
		}
		for _, run := range state.Runs {
			if run.Agent != CodexAgent || run.Imported || run.SessionID != threadID {
				continue
			}
			if run.Usage == nil {
				run.Usage = &RunUsage{Partial: true}
			}
			usage := run.Usage
			if turnID != "" {
				if usage.TurnIDs == nil {
					usage.TurnIDs = map[string]bool{}
				}
				usage.TurnIDs[turnID] = true
			} else if total > run.TokensUsed || !usage.Reported {
				usage.Partial = true
			}

			// Codex reports the cumulative thread total. The last increment can be replayed too.
			if total >= run.TokensUsed {
				if total == run.TokensUsed {
					totals.InputTokens = cmp.Or(usage.InputTokens, totals.InputTokens)
					totals.CachedInputTokens = cmp.Or(usage.CachedInputTokens, totals.CachedInputTokens)
					totals.OutputTokens = cmp.Or(usage.OutputTokens, totals.OutputTokens)
				}
				usage.Reported, usage.TokenBreakdown = true, totals.TokenBreakdown
			}
			if total > run.TokensUsed {
				state.addBudgetTokens(total - run.TokensUsed)
				run.TokensUsed = total
				advanced = true
			}
			break
		}
		return nil
	})
	if err != nil {
		slog.Warn("record Codex token usage", "error", err)
	} else if advanced && c.signal != nil {
		c.signal()
	}
}

type codexThreadUsage struct {
	ThreadID              string `json:"threadId"`
	NativeUSDMicros       *int64 `json:"nativeUsageUsdMicros"`
	EstimatedUSDMicros    *int64 `json:"estimatedUsageUsdMicros"`
	EstimatedCreditMicros *int64 `json:"estimatedUsageCreditsMicros"`
}

func (c *Codex) refreshCompletedTaskCosts(threadID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	state, err := c.store.Read(ctx)
	if err != nil {
		return
	}
	for _, run := range state.Runs {
		if run.Agent == CodexAgent && run.SessionID == threadID && !run.Imported && run.TokensUsed > 0 {
			c.refreshTaskCosts(ctx, state, run.TaskKey)
			return
		}
	}
}

func (c *Codex) refreshTaskCosts(ctx context.Context, state State, key string) {
	var attempts []*Run
	for _, run := range state.Runs {
		if run.TaskKey != key || run.Agent != CodexAgent || run.Imported || run.SessionID == "" {
			continue
		}
		if session := state.Sessions[sessionKey(CodexAgent, run.SessionID)]; session != nil && session.Owned && session.Launcher == "codex-app-server" {
			attempts = append(attempts, run)
		}
	}
	if len(attempts) == 0 {
		return
	}
	slices.SortFunc(attempts, func(a, b *Run) int { return cmp.Compare(b.Created, a.Created) })
	read, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	client, err := c.connected(read)
	if err != nil {
		return
	}
	updates := map[*Run][]UsageCost{}
	for _, run := range attempts {
		if read.Err() != nil {
			break
		}
		var result struct {
			ThreadUsage *codexThreadUsage `json:"threadUsage"`
		}
		// Require a matching thread ID before attributing provider cost to the attempt.
		if err := client.call(read, "account/usage/read", map[string]string{"threadId": run.SessionID}, &result); err != nil ||
			result.ThreadUsage == nil || result.ThreadUsage.ThreadID != run.SessionID {
			continue
		}
		usage := result.ThreadUsage
		var costs []UsageCost
		if usage.NativeUSDMicros != nil {
			costs = append(costs, UsageCost{AmountMicros: *usage.NativeUSDMicros, Unit: "USD"})
		}
		if usage.EstimatedUSDMicros != nil {
			costs = append(costs, UsageCost{AmountMicros: *usage.EstimatedUSDMicros, Unit: "USD", Estimated: true})
		}
		if usage.EstimatedCreditMicros != nil {
			costs = append(costs, UsageCost{AmountMicros: *usage.EstimatedCreditMicros, Unit: "credits", Estimated: true})
		}
		if len(costs) > 0 {
			updates[run] = costs
		}
	}
	if len(updates) == 0 {
		return
	}
	if err := c.store.Change(ctx, func(state *State) error {
		for attempt, costs := range updates {
			run := state.Runs[attempt.ID]
			if run == nil || run.TaskKey != key || run.SessionID != attempt.SessionID || run.Imported {
				continue
			}
			if run.Usage == nil {
				run.Usage = &RunUsage{Partial: true}
			}
			run.Usage.Costs = costs
		}
		return nil
	}); err != nil {
		slog.Warn("record Codex task cost", "error", err)
	}
}
