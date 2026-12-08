package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

var codexApprovalDecisions = []string{"accept", "decline", "cancel"}

func (c *Codex) completionPending(threadID string) bool {
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	entry := c.events[threadID]
	return entry != nil && (entry.status == SessionActive || entry.status == SessionWaiting || entry.status == SessionFailed)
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
	c.eventsMu.Lock()
	entry := c.threadEvents(event.ThreadID)
	becameActive := false
	refreshCost := false
	if len(message.ID) != 0 {
		request := requestFrom(message, client)
		entry.requests[request.ID] = request
		entry.status = SessionWaiting
		entry.reason = request.Text
	} else {
		switch message.Method {
		case "turn/started":
			clear(entry.requests)
			entry.status, entry.reason = SessionActive, ""
			becameActive = true
		case "turn/completed":
			refreshCost = event.Turn.ID != "" && event.Turn.ID != entry.costTurn
			entry.costTurn = event.Turn.ID
			entry.status, entry.reason = SessionDone, ""
			if event.Turn.Status == "failed" || event.Turn.Status == "interrupted" {
				entry.status, entry.reason = SessionFailed, "Codex turn "+event.Turn.Status
				if event.Turn.Error != nil {
					entry.reason = bounded(event.Turn.Error.Message, 650)
				}
				if event.Turn.Status == "interrupted" && event.Turn.ID != "" && event.Turn.ID == entry.budgetStopTurn {
					entry.reason = tokenLimitReached
				}
			} else if len(entry.order) > 0 {
				for i := len(entry.order) - 1; i >= 0; i-- {
					activity := entry.items[entry.order[i]]
					if activity.Kind != "assistant" {
						continue
					}
					if strings.Contains(activity.Text, "[[dashboard:needs-input]]") {
						entry.status, entry.reason = SessionWaiting, bounded(strings.TrimSpace(strings.ReplaceAll(activity.Text, "[[dashboard:needs-input]]", "")), 650)
					}
					break
				}
			}
			clear(entry.items)
			entry.order = nil
		case "thread/status/changed":
			if event.Status.Type == "active" {
				entry.status, entry.reason = SessionActive, ""
				for _, flag := range event.Status.Flags {
					if flag == "waitingOnApproval" || flag == "waitingOnUserInput" {
						entry.status, entry.reason = SessionWaiting, "Waiting for Codex input"
					}
				}
			}
		case "serverRequest/resolved":
			delete(entry.requests, string(event.Request))
			if len(entry.requests) == 0 && entry.status == SessionWaiting {
				entry.status, entry.reason = SessionActive, ""
				becameActive = true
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
			}
		}
	}
	c.eventsMu.Unlock()
	if becameActive {
		c.recordTurnActive(event.ThreadID)
	}
	if refreshCost && c.store != nil {
		// The cost RPC needs the reader to keep processing App Server responses.
		go c.refreshCompletedTaskCosts(event.ThreadID)
	}
	if c.signal != nil && !strings.HasSuffix(message.Method, "/delta") && !strings.HasSuffix(message.Method, "Delta") {
		c.signal()
	}
}

func (c *Codex) recordTurnActive(threadID string) {
	if c.store == nil {
		return
	}
	updated := nowMillis()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := c.store.Change(ctx, func(state *State) error {
		session := state.Sessions[sessionKey(CodexAgent, threadID)]
		if session == nil || !session.Owned || !session.Managed || session.Updated > updated {
			return nil
		}
		session.Status, session.Reason, session.Updated = SessionActive, "", updated
		return recordObservation(state, *session, "")
	}); err != nil {
		slog.Warn("record active Codex turn", "error", err)
	}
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
	case "agentMessage", "plan":
		activity.Kind, activity.Text = "assistant", item.Text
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
