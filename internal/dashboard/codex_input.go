// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

const dashboardInputPrefix = "dashboard-input:"
const blockingInputMarker = "[[dashboard:needs-input]]"

var inputMarker = regexp.MustCompile(`^\[\[dashboard:(input-request|input-resolved):([A-Za-z0-9_-]{1,100})\]\]$`)

// Keep the resolved ID so a repeated item or a saved transcript cannot reopen it.
type codexInput struct {
	ID       string `json:"id"`
	TurnID   string `json:"turnId"`
	Question string `json:"question,omitempty"`
	Blocking bool   `json:"blocking,omitempty"`
}

func (i *codexInput) pending() bool { return i != nil && i.Question != "" }

func (i *codexInput) requestID(threadID string) string {
	return dashboardInputPrefix + threadID + ":" + i.TurnID + ":" + i.ID
}

func (i *codexInput) resolve() *codexInput {
	if !i.pending() {
		return i
	}
	resolved := *i
	resolved.Question = ""
	return &resolved
}

func (s Session) taskStatus() string {
	if s.Input.pending() && (s.Input.Blocking || s.Status != SessionActive) {
		return SessionWaiting
	}
	return s.Status
}

func trackedInput(current *codexInput, signal *codexInput) *codexInput {
	if signal == nil {
		return current
	}
	if current != nil && current.ID == signal.ID {
		if signal.pending() {
			return current
		}
		return current.resolve()
	}
	if signal.pending() {
		return signal
	}
	return current
}

func inputSignal(activity Activity, turnID string) *codexInput {
	if activity.Kind != "assistant" && activity.Kind != "user" {
		return nil
	}
	line, text, _ := strings.Cut(strings.TrimSpace(activity.Text), "\n")
	match := inputMarker.FindStringSubmatch(strings.TrimSpace(line))
	if match == nil {
		return nil
	}
	if match[1] == "input-resolved" {
		return &codexInput{ID: match[2]}
	}
	if question := strings.TrimSpace(text); activity.Kind == "assistant" && question != "" {
		return &codexInput{ID: match[2], TurnID: turnID, Question: bounded(question, 5000)}
	}
	return nil
}

func blockingInput(text, turnID string) *codexInput {
	lines := strings.Split(text, "\n")
	for n, line := range lines {
		before, after, marked := strings.Cut(strings.TrimSpace(line), blockingInputMarker)
		if !marked || (before != "" && after != "") {
			continue
		}
		question := strings.TrimSpace(strings.Join(append([]string{after}, lines[n+1:]...), "\n"))
		if before != "" || question == "" {
			question = strings.TrimSpace(strings.Join(append(lines[:n:n], before), "\n"))
		}
		if question != "" && turnID != "" {
			return &codexInput{ID: "fallback-" + turnID, TurnID: turnID, Question: bounded(question, 5000), Blocking: true}
		}
	}
	return nil
}

func inputAfterTurnStart(input *codexInput, turnID string) *codexInput {
	if input.pending() && input.Blocking && turnID != "" && turnID != input.TurnID {
		return input.resolve()
	}
	return input
}

func replayCodexInput(input *codexInput, turn codexTurn) *codexInput {
	current := inputAfterTurnStart(input, turn.ID)
	// A live event can reach the runner before its item is available to thread/read.
	// In that turn, only replay signals at or after the question we already know.
	reachedCurrent := current == nil || current.TurnID != turn.ID
	lastAssistant := ""
	for _, raw := range turn.Items {
		activity, _ := codexItem(raw)
		if activity.Kind == "assistant" && !activity.commentary {
			lastAssistant = activity.Text
		}
		if signal := inputSignal(activity, turn.ID); signal != nil {
			reachedCurrent = reachedCurrent || signal.ID == current.ID
			if reachedCurrent {
				current = trackedInput(current, signal)
			}
		}
	}
	if turn.Status == "completed" {
		current = trackedInput(current, blockingInput(lastAssistant, turn.ID))
	}
	return current
}

func (c *Codex) replyToInput(ctx context.Context, session Session, reply Reply) error {
	if !session.Managed || !session.Owned || c.store == nil {
		return errors.New("the Dashboard question is no longer pending")
	}
	client, err := c.connected(ctx)
	if err != nil {
		return err
	}
	if err := c.restoreSubscription(ctx, client, session.ID); err != nil {
		return err
	}
	thread, err := readCodexThread(ctx, client, session.ID, true)
	if err != nil {
		return err
	}
	state, err := c.store.Read(ctx)
	if err != nil {
		return err
	}
	current := state.Sessions[sessionKey(CodexAgent, session.ID)]
	if current == nil {
		return errors.New("the Dashboard question is no longer pending")
	}
	input := c.threadSession(thread, *current).Input
	if !input.pending() || input.requestID(session.ID) != reply.RequestID {
		return errors.New("the Dashboard question is no longer pending")
	}
	if thread.Status.Type != "active" && thread.Status.Type != "idle" {
		return errors.New("the original Codex turn status could not be verified")
	}
	answer := strings.TrimSpace(reply.Text)
	if reply.Decision == "cancel" {
		answer = "The user canceled this question without giving an answer."
	} else if reply.Decision != "" || answer == "" {
		return errors.New("enter an answer or cancel the question")
	}
	reply.Text = "[[dashboard:input-resolved:" + input.ID + "]]\n" + answer
	startedTurn := ""
	if thread.Status.Type == "active" {
		turnID := ""
		if len(thread.Turns) != 0 {
			turnID = thread.Turns[len(thread.Turns)-1].ID
		}
		if turnID == "" {
			return errors.New("the active Codex turn could not be identified; try again after refreshing")
		}
		err = client.call(ctx, "turn/steer", map[string]any{
			"threadId": session.ID, "expectedTurnId": turnID,
			"input": []map[string]string{{"type": "text", "text": reply.Text}},
		}, nil)
	} else if reply.Decision == "cancel" {
		items := []map[string]any{{"type": "message", "role": "user", "content": []map[string]string{
			{"type": "input_text", "text": reply.Text},
		}}}
		err = client.call(ctx, "thread/inject_items", map[string]any{"threadId": session.ID, "items": items}, nil)
	} else {
		startedTurn, err = c.replyTurn(ctx, session, Reply{Text: reply.Text, project: reply.project})
	}
	if err != nil {
		return err
	}
	timing := activeTimeObservation{at: nowMillis(), confirmedTurn: startedTurn}
	return c.recordWorkerObservation(ctx, session.ID, timing, func(observation *Session) {
		latest := observation.Input
		// A poll can refresh the question's metadata while turn/start is in flight.
		stillWaiting := observation.TurnID == current.TurnID && observation.Status != SessionFailed &&
			latest.pending() && latest.requestID(session.ID) == reply.RequestID
		if startedTurn != "" && !observation.turnFinished(startedTurn) && (observation.Updated == current.Updated || stillWaiting) {
			observation.Status, observation.Reason = SessionActive, ""
			observation.TurnID, observation.TurnInterrupted = startedTurn, false
		}
		if latest == nil || latest.ID == input.ID || (current.Input != nil && *latest == *current.Input) {
			observation.Input = input.resolve()
		}
	})
}
