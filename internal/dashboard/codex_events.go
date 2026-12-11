// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
)

var codexApprovalDecisions = []string{"accept", "decline", "cancel"}

type codexActivityEvents struct {
	FinishedTurns map[string]bool `json:"finishedTurns,omitempty"`
	ResolvedItems map[string]bool `json:"resolvedItems,omitempty"`
	ObservedTurns map[string]bool `json:"observedTurns,omitempty"`
	LastWaitAt    int64           `json:"lastWaitAt,omitempty"`
	LastWaitTurn  string          `json:"lastWaitTurn,omitempty"`
}

func (s Session) activityEvents() codexActivityEvents {
	if s.ActivityEvents == nil {
		return codexActivityEvents{}
	}
	return *s.ActivityEvents
}

func (s Session) turnFinished(id string) bool { return s.activityEvents().FinishedTurns[id] }

func (s Session) awaitsTurnInput(turnID string, startedAt int64) bool {
	if s.Agent != CodexAgent || s.Status != SessionWaiting {
		return false
	}
	events := s.activityEvents()
	if waitingTurn := firstNonempty(events.LastWaitTurn, s.TurnID); waitingTurn != "" && !s.turnFinished(waitingTurn) {
		return turnID == "" || turnID == waitingTurn
	}
	// Without a turn ID, a late start can only supersede a wait if it began after it.
	return startedAt == 0 || startedAt <= events.LastWaitAt
}

func (s Session) supersededTurn(id string) bool {
	return id != "" && s.TurnID != "" && id != s.TurnID &&
		(s.turnFinished(id) || s.activityEvents().ObservedTurns[id])
}

func (s *Session) rememberObservedTurn(id string) {
	if id == "" || s.Agent != CodexAgent || !s.Managed || !s.Owned {
		return
	}
	events := s.activityEvents()
	if events.ObservedTurns[id] || events.FinishedTurns[id] {
		return
	}
	events.ObservedTurns = maps.Clone(events.ObservedTurns)
	if events.ObservedTurns == nil {
		events.ObservedTurns = make(map[string]bool)
	}
	events.ObservedTurns[id] = true
	s.ActivityEvents = &events
}

func (s *Session) rememberActivityEvent(turn, item string) {
	events := s.activityEvents()
	if turn != "" {
		events.FinishedTurns = maps.Clone(events.FinishedTurns)
		if events.FinishedTurns == nil {
			events.FinishedTurns = make(map[string]bool)
		}
		events.FinishedTurns[turn] = true
	}
	if item != "" {
		events.ResolvedItems = maps.Clone(events.ResolvedItems)
		if events.ResolvedItems == nil {
			events.ResolvedItems = make(map[string]bool)
		}
		events.ResolvedItems[item] = true
	}
	s.ActivityEvents = &events
}

func (c *Codex) completionPending(threadID string) bool {
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	entry := c.events[threadID]
	if entry == nil {
		return false
	}
	status, _, _ := entry.requestStatus(false)
	return status != "" || entry.status == SessionActive || entry.status == SessionWaiting || entry.status == SessionFailed
}

func (c *Codex) event(client *rpcSocket, message rpcMessage) {
	var event struct {
		ThreadID   string          `json:"threadId"`
		Request    json.RawMessage `json:"requestId"`
		ItemID     string          `json:"itemId"`
		Item       json.RawMessage `json:"item"`
		Delta      string          `json:"delta"`
		Turn       codexTurn       `json:"turn"`
		TurnID     string          `json:"turnId"`
		TokenUsage struct {
			Total codexTokenTotals `json:"total"`
		} `json:"tokenUsage"`
		Status struct {
			Type  string   `json:"type"`
			Flags []string `json:"activeFlags"`
		} `json:"status"`
	}
	if err := json.Unmarshal(message.Params, &event); err != nil {
		return
	}
	if event.ThreadID == "" {
		if len(message.ID) != 0 {
			_ = client.send(map[string]any{"id": message.ID, "error": rpcError{Code: -32601, Message: "Unsupported Agent Dashboard client request"}})
		}
		if message.Method == "account/updated" || message.Method == "account/rateLimits/updated" {
			c.quotaMu.Lock()
			c.quotaAt = c.quotaAt.AddDate(-1, 0, 0)
			c.quotaMu.Unlock()
		}
		return
	}
	if message.Method == "thread/tokenUsage/updated" && len(message.ID) == 0 {
		c.recordTokenUsage(event.ThreadID, event.TurnID, event.TokenUsage.Total)
		return
	}
	observed := activeTimeObservation{at: nowMillis()}
	request := len(message.ID) != 0
	started := len(message.ID) == 0 && message.Method == "turn/started"
	completed := len(message.ID) == 0 && message.Method == "turn/completed"
	eventTurn := event.Turn.ID
	if request {
		eventTurn = event.TurnID
	}
	if started || completed {
		observed.nativeTurn = eventTurn
		observed.start = event.Turn.StartedAt * 1000
		if completed {
			observed.end = event.Turn.CompletedAt * 1000
			observed.nativeCompletion = event.Turn.Status
			if len(event.Turn.Items) != 0 {
				observed.addSavedTurnTimes([]codexTurn{event.Turn})
			}
		}
	}
	if (started || completed || (request && (eventTurn != "" || event.ItemID != ""))) &&
		c.replayedActivityEvent(event.ThreadID, eventTurn, event.ItemID, started, completed || request, observed) {
		if observed.hasSavedNativeTime() {
			observed.timestampsOnly = true
			c.persistWorkerObservation(event.ThreadID, observed, nil)
		}
		return
	}
	c.eventsMu.Lock()
	entry := c.threadEvents(event.ThreadID)
	updateStatus := false
	refreshCost := false
	var turnID string
	var resolvedItem string
	var interrupted bool
	var updateInput func(*codexInput) *codexInput
	if request {
		request := requestFrom(message, client)
		request.itemID = event.ItemID
		request.turnID = firstNonempty(event.TurnID, entry.turnID)
		previous, pending := entry.requests[request.ID]
		if !pending || previous.client != client || previous.itemID != request.itemID || previous.turnID != request.turnID {
			// A new request invalidates activity from before this wait.
			entry.status, entry.reason = "", ""
		}
		if item := request.timingApprovalItem(); item != "" {
			observed.waitTurn, observed.waitItem = request.turnID, item
		}
		for id, pending := range entry.requests {
			if request.itemID != "" && request.itemID == pending.itemID && pending.client != client {
				delete(entry.requests, id)
			}
		}
		entry.requests[request.ID] = request
		updateStatus = true
	} else {
		switch message.Method {
		case "turn/started":
			turnID = event.Turn.ID
			if turnID != "" {
				for id, pending := range entry.requests {
					if pending.turnID == "" {
						pending.turnID = turnID
						entry.requests[id] = pending
					} else if pending.turnID != turnID {
						delete(entry.requests, id)
					}
				}
			}
			entry.turnID, entry.lastAssistant = turnID, ""
			if len(entry.requests) == 0 {
				// A start that identifies a pending request's turn can precede the wait.
				entry.status, entry.reason = SessionActive, ""
			}
			updateStatus = true
			updateInput = func(input *codexInput) *codexInput { return inputAfterTurnStart(input, event.Turn.ID) }
		case "turn/completed":
			if entry.client == client && entry.turnID != "" && event.Turn.ID != "" && event.Turn.ID != entry.turnID {
				break
			}
			refreshCost = event.Turn.ID != "" && event.Turn.ID != entry.costTurn
			entry.costTurn = event.Turn.ID
			clear(entry.requests)
			entry.status, entry.reason = SessionDone, ""
			updateStatus = true
			turnID, interrupted = event.Turn.ID, event.Turn.Status == "interrupted"
			if event.Turn.Status == "failed" || event.Turn.Status == "interrupted" {
				entry.status, entry.reason = SessionFailed, "Codex turn "+event.Turn.Status
				if event.Turn.Error != nil {
					entry.reason = bounded(event.Turn.Error.Message, 650)
				}
				if event.Turn.Status == "interrupted" && event.Turn.ID != "" && event.Turn.ID == entry.budgetStopTurn {
					entry.reason = tokenLimitReached
				}
			} else if event.Turn.Status == "completed" {
				fallback := blockingInput(entry.lastAssistant, event.Turn.ID)
				updateInput = func(input *codexInput) *codexInput {
					if len(event.Turn.Items) != 0 {
						input = replayCodexInput(input, event.Turn)
					}
					return trackedInput(input, fallback)
				}
			}
			entry.turnID, entry.lastAssistant = "", ""
			clear(entry.items)
			entry.order = nil
		case "thread/status/changed":
			switch event.Status.Type {
			case "active":
				entry.status, entry.reason = SessionActive, ""
				updateStatus = true
				observed.waitApproval = slices.Contains(event.Status.Flags, "waitingOnApproval")
				if observed.waitApproval || slices.Contains(event.Status.Flags, "waitingOnUserInput") {
					entry.status, entry.reason = SessionWaiting, "Waiting for Codex input"
				}
			case "idle":
				// Keep confirmed idle even if a pending request still controls the card's status.
				if entry.status != SessionDone && entry.status != SessionFailed {
					entry.status, entry.reason = SessionIdle, ""
				}
				observed.status, updateStatus = SessionIdle, true
			case "systemError":
				entry.status, entry.reason = SessionFailed, codexSessionErrorReason
				observed.status, updateStatus = SessionFailed, true
			}
		case "serverRequest/resolved":
			id := string(event.Request)
			if request, exists := entry.requests[id]; exists && (request.client == client || request.client.closed()) {
				delete(entry.requests, id)
				resolvedItem = request.itemID
				if len(entry.requests) == 0 && (entry.status == "" || entry.status == SessionWaiting) {
					// Cleanup can follow cancellation. Wait for Codex to confirm work.
					entry.status, entry.reason = "", ""
					observed.status = SessionUnknown
				}
				updateStatus = true
			}
		case "item/agentMessage/delta", "item/commandExecution/outputDelta":
			if event.ItemID != "" {
				activity := entry.items[event.ItemID]
				if activity.Kind == "" {
					activity.Kind = "assistant"
					if message.Method == "item/commandExecution/outputDelta" {
						activity.Kind = "output"
					}
				}
				activity.Text = bounded(activity.Text+event.Delta, 12000)
				entry.setItem(event.ItemID, activity)
			}
		case "item/started", "item/completed":
			if activity, item := codexItem(event.Item); item != "" && activity.Text != "" {
				entry.setItem(item, activity)
				if message.Method == "item/completed" && (entry.turnID == "" || entry.turnID == event.TurnID) {
					if activity.Kind == "assistant" && !activity.commentary {
						entry.lastAssistant = activity.Text
					}
					if signal := inputSignal(activity, event.TurnID); signal != nil {
						updateInput = func(input *codexInput) *codexInput { return trackedInput(input, signal) }
					}
				}
			}
		}
	}
	status, reason := "", ""
	if updateStatus {
		entry.client = client
		status, reason = firstNonempty(entry.status, observed.status), entry.reason
		if requestStatus, requestReason, request := entry.requestStatus(true); observed.status != SessionFailed && requestStatus != "" {
			status, reason = requestStatus, requestReason
			if observed.waitItem == "" {
				observed.waitTurn, observed.waitItem = request.turnID, request.timingApprovalItem()
			}
		}
	}
	c.eventsMu.Unlock()
	if updateStatus || updateInput != nil {
		c.persistWorkerObservation(event.ThreadID, observed, func(session *Session) {
			keepWaiting := started && status == SessionActive && session.awaitsTurnInput(turnID, observed.start)
			keepConfirmed := status == SessionUnknown && session.Status != SessionWaiting
			if status != "" && !keepWaiting && !keepConfirmed {
				session.Status, session.Reason = status, reason
			}
			if turnID != "" {
				session.TurnID, session.TurnInterrupted = turnID, interrupted
				if completed {
					session.rememberActivityEvent(turnID, "")
				}
			}
			if resolvedItem != "" {
				session.rememberActivityEvent("", resolvedItem)
			}
			if updateInput != nil {
				session.Input = updateInput(session.Input)
			}
		})
	}
	if refreshCost && c.store != nil {
		// The cost RPC needs the reader to keep processing App Server responses.
		go c.refreshCompletedTaskCosts(event.ThreadID)
	}
	if c.signal != nil && !strings.HasSuffix(message.Method, "/delta") && !strings.HasSuffix(message.Method, "Delta") {
		c.signal()
	}
}

func (c *Codex) persistWorkerObservation(threadID string, timing activeTimeObservation, update func(*Session)) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := c.recordWorkerObservation(ctx, threadID, timing, update); err != nil {
		slog.Warn("record Codex worker state", "error", err)
	}
}

func (c *Codex) recordWorkerState(ctx context.Context, threadID string, update func(*Session)) error {
	return c.recordWorkerObservation(ctx, threadID, activeTimeObservation{at: nowMillis()}, update)
}

func (c *Codex) replayedActivityEvent(threadID, turnID, itemID string, started, requireCurrentTurn bool, timing activeTimeObservation) bool {
	if c.store == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	state, err := c.store.Read(ctx)
	if err != nil {
		return false
	}
	session := state.Sessions[sessionKey(CodexAgent, threadID)]
	if session == nil {
		return false
	}
	live := session.Status == SessionActive || session.Status == SessionWaiting
	if session.turnFinished(turnID) || session.supersededTurn(turnID) || session.activityEvents().ResolvedItems[itemID] ||
		(started && turnID != "" && session.TurnID == turnID) ||
		(requireCurrentTurn && turnID != "" && session.TurnID != "" && session.TurnID != turnID && live && !session.turnFinished(session.TurnID)) {
		return true
	}
	if task, run := state.codexWorkTimeRun(threadID); session.Managed && session.Owned && run != nil {
		return run.priorWorkTimeTurn(sessionKey(CodexAgent, threadID), turnID, timing) ||
			(timing.nativeTurn != "" && run.needsRetryTurnTime(task, session, turnID, timing))
	}
	return false
}

func (c *Codex) recordWorkerObservation(ctx context.Context, threadID string, timing activeTimeObservation, update func(*Session)) error {
	if c.store == nil {
		return nil
	}
	return c.store.Change(ctx, func(state *State) error {
		session := state.Sessions[sessionKey(CodexAgent, threadID)]
		if session == nil || !session.Owned || !session.Managed {
			return nil
		}
		if timing.timestampsOnly {
			if _, run := state.codexWorkTimeRun(threadID); run != nil && run.priorWorkTimeTurn(sessionKey(CodexAgent, threadID), timing.nativeTurn, timing) {
				session.rememberObservedTurn(timing.nativeTurn)
			}
			session.activeTime = timing
			return nil
		}
		observation := *session
		update(&observation)
		newWaitTurn := timing.waitTurn != "" && timing.waitTurn != session.activityEvents().LastWaitTurn
		if observation.TurnID != session.TurnID || observation.taskStatus() != session.taskStatus() ||
			timing.hasSavedNativeTime() || newWaitTurn || timing.waitItem != "" {
			observation.activeTime = timing
		}
		observation.Updated = max(timing.at, session.Updated+1)
		return recordObservation(state, observation, "")
	})
}

// A disconnected client can still have a request that will be replayed on resume.
// Prefer the live connection when both clients have reported a question.
func (e *codexEvents) requestStatus(keepDisconnected bool) (status, reason string, pending codexRequest) {
	var first, disconnected codexRequest
	for id, request := range e.requests {
		if request.client.closed() {
			if disconnected.ID == "" || id < disconnected.ID {
				disconnected = request
			}
		} else if first.ID == "" || id < first.ID {
			first = request
		}
	}
	if first.ID == "" && keepDisconnected {
		first = disconnected
	}
	if first.ID != "" {
		reason := first.Text
		if len(first.Questions) != 0 {
			reason += " · " + first.Questions[0].Text
		}
		return SessionWaiting, firstNonempty(bounded(reason, 650), "Waiting for Codex input"), first
	}
	return "", "", codexRequest{}
}

func (request codexRequest) timingApprovalItem() string {
	switch request.method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		return request.itemID
	}
	return ""
}

// The caller holds eventsMu.
func (c *Codex) threadEvents(threadID string) *codexEvents {
	entry := c.events[threadID]
	if entry == nil {
		entry = &codexEvents{items: map[string]Activity{}, requests: map[string]codexRequest{}}
		c.events[threadID] = entry
	}
	return entry
}

func (e *codexEvents) setItem(id string, activity Activity) {
	if _, exists := e.items[id]; !exists {
		e.order = append(e.order, id)
	}
	e.items[id] = activity
	if len(e.order) > 80 {
		delete(e.items, e.order[0])
		e.order = e.order[1:]
	}
}

func requestFrom(message rpcMessage, client *rpcSocket) codexRequest {
	var params struct {
		Reason                string            `json:"reason"`
		Command               string            `json:"command"`
		CWD                   string            `json:"cwd"`
		GrantRoot             string            `json:"grantRoot"`
		Permissions           json.RawMessage   `json:"permissions"`
		AdditionalPermissions json.RawMessage   `json:"additionalPermissions"`
		AvailableDecisions    []json.RawMessage `json:"availableDecisions"`
		Questions             []struct {
			ID       string `json:"id"`
			Question string `json:"question"`
			Other    bool   `json:"isOther"`
			Options  []struct {
				Label string `json:"label"`
			} `json:"options"`
		} `json:"questions"`
	}
	_ = json.Unmarshal(message.Params, &params)
	request := codexRequest{Request: Request{ID: string(message.ID)}, method: message.Method, id: message.ID, client: client}
	switch message.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval":
		request.Type = "approval"
		request.data = params.Permissions
		context := nonempty(params.Reason, params.Command)
		if params.CWD != "" {
			context = append(context, "Working directory "+params.CWD)
		}
		context = append(context, nonempty(params.GrantRoot, string(params.Permissions))...)
		if len(params.AdditionalPermissions) > 0 && string(params.AdditionalPermissions) != "null" {
			context = append(context, string(params.AdditionalPermissions))
		}
		request.Text = bounded(strings.Join(context, "\n"), 5000)
		if request.Text == "" {
			request.Text = "Codex requests permission for this task"
		}
		request.Decisions = codexApprovalDecisions
		if params.AvailableDecisions != nil {
			request.Decisions = nil
			for _, option := range params.AvailableDecisions {
				var decision string
				if json.Unmarshal(option, &decision) == nil && slices.Contains(codexApprovalDecisions, decision) {
					request.Decisions = append(request.Decisions, decision)
				}
			}
			if len(request.Decisions) == 0 {
				request.Type = "native"
				request.Text += "\nChoose a decision in the Codex session."
			}
		}
	case "item/tool/requestUserInput":
		request.Type, request.Text = "question", "Codex needs your answer"
		for _, item := range params.Questions {
			question := Question{ID: item.ID, Text: item.Question, Other: item.Other}
			for _, option := range item.Options {
				question.Options = append(question.Options, option.Label)
			}
			request.Questions = append(request.Questions, question)
		}
	default:
		request.Type = "native"
		request.Text = "Open the Codex session for " + message.Method
	}
	return request
}

func codexItem(jsonItem json.RawMessage) (Activity, string) {
	var item struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Phase    string `json:"phase"`
		Text     string `json:"text"`
		Name     string `json:"name"`
		Server   string `json:"server"`
		Tool     string `json:"tool"`
		Command  string `json:"command"`
		Status   string `json:"status"`
		ExitCode *int   `json:"exitCode"`
		Output   string `json:"aggregatedOutput"`
		Content  []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Changes []struct {
			Path string `json:"path"`
		} `json:"changes"`
	}
	if err := json.Unmarshal(jsonItem, &item); err != nil {
		return Activity{}, ""
	}
	activity := Activity{Status: item.Status}
	switch item.Type {
	case "agentMessage":
		activity.Kind, activity.Text = "assistant", item.Text
		activity.commentary = item.Phase == "commentary"
	case "plan":
		activity.Kind, activity.Text = "plan", item.Text
	case "userMessage":
		activity.Kind = "user"
		for _, entry := range item.Content {
			activity.Text += entry.Text
		}
	case "commandExecution":
		activity.Kind, activity.Text = "command", strings.TrimSpace(item.Command+"\n"+bounded(item.Output, 4000))
		if item.ExitCode != nil {
			activity.Status = fmt.Sprintf("exit %d", *item.ExitCode)
		}
	case "fileChange":
		activity.Kind = "files"
		var paths []string
		for _, edit := range item.Changes {
			paths = append(paths, edit.Path)
		}
		activity.Text = strings.Join(paths, "\n")
	case "mcpToolCall", "dynamicToolCall", "webSearch":
		activity.Kind, activity.Text = "tool", strings.Join(nonempty(item.Server, item.Tool, item.Name), " ")
	}
	activity.Text = bounded(activity.Text, 12000)
	return activity, item.ID
}

func nonempty(values ...string) []string {
	var result []string
	for _, value := range values {
		if value != "" {
			result = append(result, value)
		}
	}
	return result
}
