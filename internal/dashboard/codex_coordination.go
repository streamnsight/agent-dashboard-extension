// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var errManagedCodexThreadMissing = errors.New("The managed Codex session is unavailable")

func (e *Engine) startCoordination(ctx context.Context, dispatch coordinationDispatch) {
	start, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	nativeID, problem := e.sendCoordination(start, dispatch)
	save, done := context.WithTimeout(context.Background(), 4*time.Second)
	defer done()
	err := e.store.Change(save, func(state *State) error {
		project := state.Projects[dispatch.Project.ID]
		turn := project.coordinationTurn()
		if turn == nil || turn.ID != dispatch.Turn.ID {
			return nil
		}
		current := project.Coordination
		if turn.Phase == coordinationReserved {
			current.Turn = nil
			if problem != nil {
				current.Reason = bounded(problem.Error(), 650)
			}
			return nil
		}
		var rejected *rpcError
		if errors.As(problem, &rejected) && quotaMessage(rejected.Error()) {
			forgetCoordinationEvents(current, turn)
			current.Turn, current.Reason = nil, "Codex subscription usage limit reached"
			state.Providers[CodexAgent] = ProviderHealth{Reason: current.Reason, HoldUntil: nowMillis() + 45000}
			return nil
		}
		// Once sent, a missing response is reconciled against this ticket's
		// prompt in the native transcript. Never send the same event again.
		turn.Phase = coordinationSubmitted
		bindCoordinationTurn(state, turn, nativeID)
		return nil
	})
	if err != nil {
		slog.Warn("save Planning Chat turn", "error", err)
	}
	if nativeID != "" {
		e.Signal()
	}
}

func (e *Engine) sendCoordination(ctx context.Context, dispatch coordinationDispatch) (string, error) {
	c := e.providers[CodexAgent].(*Codex)
	state, err := e.store.Read(ctx)
	if err != nil {
		return "", err
	}
	session := dispatch.Session
	client, err := c.connected(ctx)
	if err != nil {
		return "", err
	}
	thread, err := c.readCoordinationThread(ctx, client, session)
	if err != nil {
		return "", err
	}
	if reason := planningChatHold(c.planningObservation(thread, session)); reason != "" {
		return "", errors.New(reason)
	}
	approvals := c.projectApprovals(ctx, client, &dispatch.Project)
	// An existing saved thread can be cold-resumed. A new, still empty
	// runner-owned thread is already loaded and may have no rollout yet.
	if !session.Owned || thread.Status.Type == "notLoaded" {
		if err := c.resumeThread(ctx, client, session, approvals); err != nil {
			return "", err
		}
	}
	handoffs := map[string]string{}
	for _, task := range dispatch.Handoffs {
		if run := state.Runs[task.RunID]; run != nil {
			handoffs[run.ID] = run.Handoff
		}
	}
	reply := Reply{Text: dispatch.prompt(e.executable, e.store.dataDir, state, handoffs)}
	reply.beforeTurn = func() error {
		thread, err := c.readCoordinationThread(ctx, client, session)
		if err != nil {
			return err
		}
		observed := c.planningObservation(thread, session)
		if reason := planningChatHold(observed); reason != "" {
			return errors.New(reason)
		}
		baseline, err := rolloutTokenTotal(thread, "")
		if err != nil {
			return errors.New("The runner could not read the Planning Chat's token baseline")
		}
		return e.store.Change(ctx, func(state *State) error {
			project := state.Projects[dispatch.Project.ID]
			turn := project.coordinationTurn()
			key := sessionKey(CodexAgent, session.ID)
			_, _, occupied := activeCounts(*state)
			if project != nil && project.Paused {
				return errProjectPaused
			}
			if turn == nil || turn.ID != dispatch.Turn.ID || turn.Phase != coordinationReserved ||
				project.PlanningSession != session.ID ||
				!state.Providers[CodexAgent].Ready || state.tokenBudgetHold(CodexAgent) != "" ||
				occupied > state.Settings.MaxConcurrent || planningChatHold(state.Sessions[key]) != "" {
				return errors.New("Waiting for the Planning Chat and an available runner slot")
			}
			if limit := projectAgentLimit(*state, project.ID); limit > 0 && turn.Limit > 0 {
				slots := countProjectWorkers(*state)[project.ID]
				if turn.Limit > limit-slots.inUse-slots.assigned {
					return errors.New("Project agent capacity changed before assignment")
				}
			}
			if !hasCoordinationEvent(*state, project, turn) {
				return errors.New("The Planning Chat assignment changed before it could start")
			}
			turn.Phase, turn.Started, turn.Watermark = coordinationSending, nowMillis(), baseline
			for key, version := range turn.Events {
				project.Coordination.Seen[key] = version
			}
			observed.Owned, observed.Launcher = true, "codex-app-server"
			state.Sessions[key] = observed
			return nil
		})
	}
	return c.startTurn(ctx, client, session, reply, approvals)
}

func hasCoordinationEvent(state State, project *Project, turn *coordinationTurn) bool {
	for _, task := range state.Tasks {
		if task.ProjectID == project.ID {
			key, version := coordinationEvent(state, task)
			if key != "" && turn.Events[key] == version && project.Coordination.Seen[key] != version {
				return true
			}
		}
	}
	return false
}

func (c *Codex) readCoordinationThread(ctx context.Context, client *rpcSocket, session Session) (codexThread, error) {
	var result struct{ Thread codexThread }
	params := map[string]any{"threadId": session.ID, "includeTurns": true}
	err := client.call(ctx, "thread/read", params, &result)
	var rpc *rpcError
	if session.Owned && errors.As(err, &rpc) &&
		(strings.Contains(rpc.Message, "list_turns is not supported yet") || strings.Contains(rpc.Message, "not materialized")) {
		params["includeTurns"] = false
		err = client.call(ctx, "thread/read", params, &result)
		if err == nil && result.Thread.Preview != "" {
			return codexThread{}, errors.New("Codex could not read the pinned Planning Chat's history")
		}
	}
	if (err == nil && result.Thread.ID == "") || missingCodexThread(err, session.ID) {
		return codexThread{}, errManagedCodexThreadMissing
	}
	if err == nil && (result.Thread.ID != session.ID || !sameDirectory(session.CWD, result.Thread.CWD)) {
		err = errors.New("Codex could not verify the pinned Planning Chat's working directory")
	}
	return result.Thread, err
}

func (c *Codex) planningObservation(thread codexThread, session Session) *Session {
	observed := c.threadSession(thread, session)
	if len(thread.Turns) > 0 && thread.Turns[len(thread.Turns)-1].Status == "inProgress" && observed.Status != SessionWaiting {
		observed.Status = SessionActive
	}
	return &observed
}

func (e *Engine) confirmCoordination(ctx context.Context) {
	c, ok := e.providers[CodexAgent].(*Codex)
	if !ok {
		return
	}
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	for _, project := range state.Projects {
		turn := project.coordinationTurn()
		if turn == nil || turn.Phase != coordinationSubmitted {
			continue
		}
		if err := e.confirmCoordinationTurn(ctx, c, project, turn); err != nil && ctx.Err() == nil {
			slog.Debug("check Planning Chat turn", "project", project.ID, "error", err)
		}
	}
}

func (e *Engine) confirmCoordinationTurn(ctx context.Context, c *Codex, project *Project, ticket *coordinationTurn) error {
	probe, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	client, err := c.connected(probe)
	if err != nil {
		return err
	}
	key := sessionKey(CodexAgent, ticket.SessionID)
	session := Session{ID: ticket.SessionID, Agent: CodexAgent, CWD: ticket.Directory, Owned: true, Launcher: "codex-app-server"}
	thread, err := c.readCoordinationThread(probe, client, session)
	if errors.Is(err, errManagedCodexThreadMissing) && len(ticket.Reviews) != 0 && nowMillis()-ticket.Started >= 15000 {
		return e.store.Change(probe, func(state *State) error {
			current := state.Projects[project.ID]
			turn := current.coordinationTurn()
			if turn == nil || turn.ID != ticket.ID {
				return nil
			}
			if planning := state.Sessions[key]; planning != nil {
				if planning.Status == SessionWaiting || planning.Input.pending() {
					return nil
				}
				planning.Status = SessionUnknown
			}
			const reason = "The old Planning Chat review could not be confirmed."
			finishProjectReviews(state, current, turn, turn.NativeID, reason)
			forgetUnclaimedAssignments(current.Coordination, turn)
			current.Coordination.Turn, current.Coordination.Reason = nil, reason
			return nil
		})
	}
	if err != nil {
		return err
	}
	observed := c.planningObservation(thread, session)
	var native codexTurn
	for _, turn := range thread.Turns {
		if turn.ID == ticket.NativeID || (ticket.NativeID == "" && turnHasPrompt(turn, ticket.marker())) {
			native = turn
			break
		}
	}
	var total int64
	if native.ID != "" {
		total, err = rolloutTokenTotal(thread, native.ID)
		if err != nil {
			return err
		}
	}
	return e.store.Change(probe, func(state *State) error {
		project := state.Projects[project.ID]
		turn := project.coordinationTurn()
		if turn == nil || turn.ID != ticket.ID {
			return nil
		}
		current := project.Coordination
		var reviewBlocker string
		if native.ID != "" {
			bindCoordinationTurn(state, turn, native.ID)
			addCoordinationUsage(state, turn, total)
			if native.Status == "inProgress" {
				return nil
			}
			needsInput := observed.Status == SessionWaiting || turnNeedsInput(native)
			if (native.Status == "interrupted" && state.tokenBudgetHold(CodexAgent) != "") || needsInput {
				forgetCoordinationEvents(current, turn)
			}
			switch {
			case needsInput:
				if len(turn.Reviews) != 0 {
					observed.Input = trackedInput(observed.Input, blockingInput(codexTurnResponse(native), native.ID))
				}
				reviewBlocker = firstNonempty(observed.Reason, "The pinned Planning Chat needs a decision about this result")
			case native.Status != "completed":
				reviewBlocker = "The pinned Planning Chat did not finish reviewing this result"
			case native.ID != thread.Turns[len(thread.Turns)-1].ID:
				reviewBlocker = "The pinned Planning Chat moved on before integration"
				forgetCoordinationEvents(current, turn)
			}
		} else {
			if observed.Status == SessionActive || observed.Status == SessionWaiting || nowMillis()-turn.Started < 15000 {
				return nil
			}
			current.Reason = "The last assignment turn could not be confirmed. Open Planning Chat to continue."
			reviewBlocker = current.Reason
		}
		if previous := state.Sessions[key]; previous != nil {
			observed.Title, observed.Updated = previous.Title, max(observed.Updated, previous.Updated)
		}
		state.Sessions[key] = observed
		finishProjectReviews(state, project, turn, native.ID, reviewBlocker)
		if limit := projectAgentLimit(*state, project.ID); limit > 0 && turn.Limit > 0 {
			slots := countProjectWorkers(*state)[project.ID]
			if len(turn.Claims) >= turn.Limit || slots.inUse+slots.assigned >= limit {
				forgetUnclaimedAssignments(current, turn)
			}
		}
		current.Turn = nil
		return nil
	})
}

func turnHasPrompt(turn codexTurn, marker string) bool {
	for _, raw := range turn.Items {
		activity, _ := codexItem(raw)
		if activity.Kind == "user" && strings.HasPrefix(activity.Text, marker+"\n") {
			return true
		}
	}
	return false
}

func turnNeedsInput(turn codexTurn) bool {
	return strings.Contains(codexTurnResponse(turn), blockingInputMarker)
}

func codexTurnResponse(turn codexTurn) string {
	for i := len(turn.Items) - 1; i >= 0; i-- {
		activity, _ := codexItem(turn.Items[i])
		if activity.Kind == "assistant" && !activity.commentary {
			return activity.Text
		}
	}
	return ""
}

func forgetCoordinationEvents(current *projectCoordination, turn *coordinationTurn) {
	for event, version := range turn.Events {
		if current.Seen[event] == version {
			delete(current.Seen, event)
		}
	}
}

// Codex's total is cumulative even across cold resumes. Read the previous
// total before dispatch and recover usage missed while disconnected by
// taking only token records inside the confirmed turn.
func rolloutTokenTotal(thread codexThread, turnID string) (int64, error) {
	if thread.Path == "" && len(thread.Turns) == 0 {
		return 0, nil
	}
	if !filepath.IsAbs(thread.Path) || !strings.HasSuffix(filepath.Base(thread.Path), "-"+thread.ID+".jsonl") {
		return 0, errors.New("Codex rollout path is unavailable")
	}
	info, err := os.Stat(thread.Path)
	if errors.Is(err, os.ErrNotExist) && len(thread.Turns) == 0 {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("Codex rollout must be a regular file")
	}
	file, err := os.Open(thread.Path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	var total int64
	var currentTurn string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 32<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.Contains(line, []byte(`"event_msg"`)) {
			continue
		}
		var item struct {
			Type    string
			Payload struct {
				Type   string
				TurnID string `json:"turn_id"`
				Info   struct {
					Total struct {
						Tokens int64 `json:"total_tokens"`
					} `json:"total_token_usage"`
				}
			}
		}
		if json.Unmarshal(line, &item) != nil || item.Type != "event_msg" {
			continue
		}
		switch item.Payload.Type {
		case "task_started":
			currentTurn = item.Payload.TurnID
		case "token_count":
			if turnID == "" || turnID == currentTurn {
				total = max(total, item.Payload.Info.Total.Tokens)
			}
		case "task_complete":
			currentTurn = ""
		}
	}
	return total, scanner.Err()
}
