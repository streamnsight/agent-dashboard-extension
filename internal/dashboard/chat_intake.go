// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type chatTaskRequest struct {
	Request      string   `json:"request"`
	TaskID       string   `json:"taskId"`
	Revision     string   `json:"revision"`
	Title        string   `json:"title"`
	Description  string   `json:"description"`
	Acceptance   []string `json:"acceptance"`
	Dependencies []string `json:"dependencies"`
	Hold         string   `json:"hold"`
}

type chatIntakeResult struct {
	Project     *Project          `json:"project,omitempty"`
	AdoptionURL string            `json:"adoptionUrl,omitempty"`
	Managed     bool              `json:"managed,omitempty"`
	Cards       []*Task           `json:"cards,omitempty"`
	Blocked     map[string]string `json:"blocked,omitempty"`
	Card        *Task             `json:"card,omitempty"`
	Message     string            `json:"message,omitempty"`
}

func (e *Engine) chatStatus(ctx context.Context, directory, sessionID string) (chatIntakeResult, error) {
	board, err := e.Board(ctx, "")
	if err != nil {
		return chatIntakeResult{}, err
	}
	result, err := resolveChatIntake(ctx, board.State, directory, sessionID)
	if err != nil || result.Project == nil || result.Managed {
		return result, err
	}
	result.Cards = visibleTasks(board.State, result.Project.ID)
	result.Blocked = map[string]string{}
	for _, card := range result.Cards {
		if reason := board.Blocked[card.Key]; reason != "" {
			result.Blocked[card.Key] = reason
		}
	}
	return result, nil
}

func resolveChatIntake(ctx context.Context, state State, directory, sessionID string) (chatIntakeResult, error) {
	root, err := canonicalDirectory(directory)
	if err != nil {
		return chatIntakeResult{}, err
	}
	if sessionID != "" && !codexChatID.MatchString(sessionID) {
		return chatIntakeResult{}, errors.New("the Codex chat ID is invalid")
	}
	sessionID = strings.ToLower(sessionID)
	match := projectMatcher(ctx, state)
	project := match(root)
	result := chatIntakeResult{Project: project}
	if session := state.Sessions[sessionKey(CodexAgent, sessionID)]; session != nil {
		result.Managed = session.Managed
		if owner := match(session.CWD); owner != nil && (project == nil || owner.ID != project.ID) {
			return chatIntakeResult{}, errors.New("run chat intake from the originating chat's project folder")
		}
	}
	for _, run := range state.Runs {
		matchesSession := sessionID != "" && run.Agent == CodexAgent && run.SessionID == sessionID
		if (!run.Imported && inside(run.Worktree, root)) || (matchesSession && (!run.Imported || (run.ExplicitAssociation && run.Phase != phaseDone))) {
			result.Managed = true
			break
		}
	}
	if project == nil && !result.Managed {
		if top, err := gitText(ctx, root, "rev-parse", "--show-toplevel"); err == nil {
			root = top
		}
		folder := base64.RawURLEncoding.EncodeToString([]byte(root))
		result.AdoptionURL = "vscode://local-agent-tools.agent-dashboard/adopt?folder=" + folder + "&session=" + sessionID
	}
	return result, nil
}

func (s *Store) captureChatTask(ctx context.Context, directory, sessionID string, input chatTaskRequest) (chatIntakeResult, bool, error) {
	if !codexChatID.MatchString(sessionID) {
		return chatIntakeResult{}, false, errors.New("run capture in a local Codex chat with a CODEX_THREAD_ID")
	}
	sessionID = strings.ToLower(sessionID)
	var result chatIntakeResult
	var changed bool
	// Serialize captures and publishing against the latest saved draft.
	err := s.Change(ctx, func(state *State) error {
		var err error
		result, err = resolveChatIntake(ctx, *state, directory, sessionID)
		if err != nil || result.Project == nil || result.Managed {
			return err
		}
		project := result.Project
		id := strings.TrimSpace(input.TaskID)
		followUp := id != ""
		if !followUp {
			request := strings.Join(strings.Fields(input.Request), " ")
			if request == "" {
				return errors.New("include the original user request to identify this task on retry")
			}
			id = "CHAT-" + strings.ToUpper(revisionOf([]byte(sessionID + "\x00" + request))[:16])
		}
		current := state.Tasks[projectTaskKey(project.ID, id)]
		if current != nil {
			result.Card = current
			if !followUp {
				if current.Spec.OriginSession != sessionID {
					return fmt.Errorf("task ID %s is already used by a different request", id)
				}
				if !current.Published {
					result.Message = "This request already has a card. Open Review Plan on the board to review its removal."
				}
				return nil
			}
			if !current.Published || current.Status != TODO || current.RunID != "" || current.Spec.OriginSession == "" {
				result.Message = "Continue with the existing card. Updates through chat intake apply to unclaimed chat cards."
				return nil
			}
			if current.Revision != input.Revision {
				result.Message = "The card has a newer definition. Review it before updating this request."
				return nil
			}
		} else if followUp {
			return fmt.Errorf("card %s was not found in this project", id)
		}

		filename, err := filepath.EvalSymlinks(filepath.Join(project.Path, "PLAN.md"))
		if err != nil {
			return err
		}
		if !inside(project.Path, filename) {
			return errors.New("the registered PLAN.md points outside the project folder")
		}
		info, err := os.Stat(filename)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("the registered PLAN.md must be a regular file")
		}
		before, err := os.ReadFile(filename)
		if err != nil {
			return err
		}
		draft := ParsePlan(before)
		beforeRevision := draft.Revision
		if draft.tasksLine == 0 {
			return errors.New("open Review Plan on the board to repair the Tasks section before capturing a request")
		}
		previousRange, saved := draft.taskLines[id]
		after := before
		if followUp || !saved {
			origin := sessionID
			if current != nil {
				origin = current.Spec.OriginSession
			}
			spec := input.spec(id, origin)
			var previous TaskSpec
			if followUp {
				spec.Agent = current.Spec.Agent
				previous, err = draft.taskForQueue(id)
				if err != nil {
					return err
				}
				if !previous.equal(current.Spec) && !previous.equal(spec) {
					return fmt.Errorf("%s has saved draft edits. Open Review Plan on the board before updating it from chat", id)
				}
			}
			if !previous.equal(spec) {
				after = draft.writeChatTask(before, previousRange, spec)
				draft = ParsePlan(after)
				parsed, err := draft.taskForQueue(id)
				if err != nil {
					return err
				}
				if !parsed.equal(spec) {
					return errors.New("keep task metadata and headings out of the description and use single-line acceptance criteria")
				}
			}
		} else {
			previous, err := draft.taskForQueue(id)
			if err != nil {
				return err
			}
			if previous.OriginSession != sessionID {
				return fmt.Errorf("task ID %s is already used in PLAN.md", id)
			}
		}
		card, err := queueSavedTask(state, project.ID, id, draft, followUp)
		if err != nil {
			return err
		}
		if draft.Revision != beforeRevision {
			if err := replaceFileRevision(filename, after, info.Mode().Perm(), before); err != nil {
				return err
			}
		}
		if current == nil {
			// The session may have appeared in discovery while this request was being captured.
			key := "external:" + sessionKey(CodexAgent, sessionID)
			if observed := state.Tasks[key]; observed != nil && observed.Status != Done && (observed.ProjectID == "" || observed.ProjectID == project.ID) {
				if run := state.Runs[observed.RunID]; run != nil && observed.Spec.Title == run.Spec.Title {
					delete(state.Tasks, key)
				}
			}
		}
		result.Card = &card
		changed = current == nil || current.Revision != input.Revision
		return nil
	})
	return result, changed, err
}

func (input chatTaskRequest) spec(id, origin string) TaskSpec {
	dependencies := []string{}
	for _, dependency := range input.Dependencies {
		dependency = strings.TrimSpace(dependency)
		if dependency != "" && !slices.Contains(dependencies, dependency) {
			dependencies = append(dependencies, dependency)
		}
	}
	criteria := make([]string, 0, len(input.Acceptance))
	for _, criterion := range input.Acceptance {
		criteria = append(criteria, strings.TrimSpace(criterion))
	}
	return TaskSpec{ID: id, Title: strings.TrimSpace(input.Title), OriginSession: origin, Hold: strings.TrimSpace(input.Hold),
		Description: strings.TrimSpace(strings.ReplaceAll(input.Description, "\r\n", "\n")), Acceptance: criteria, Dependencies: dependencies}
}

func (d Draft) writeChatTask(content []byte, previous taskLines, spec TaskSpec) []byte {
	lines := strings.SplitAfter(string(content), "\n")
	ending := "\n"
	if strings.HasSuffix(lines[d.tasksLine-1], "\r\n") {
		ending = "\r\n"
	}
	var block strings.Builder
	fmt.Fprintf(&block, "### %s %s\n\n- Depends on: %s\n- Codex chat: %s\n", spec.ID, spec.Title,
		firstNonempty(strings.Join(spec.Dependencies, ", "), "none"), spec.OriginSession)
	if spec.Agent != "" {
		fmt.Fprintf(&block, "- Agent: %s\n", spec.Agent)
	}
	if spec.Hold != "" {
		fmt.Fprintf(&block, "- Hold: %s\n", spec.Hold)
	}
	if spec.Description != "" {
		fmt.Fprintf(&block, "\n%s\n", spec.Description)
	}
	if len(spec.Acceptance) > 0 {
		block.WriteString("\n#### Acceptance criteria\n\n")
		for _, criterion := range spec.Acceptance {
			fmt.Fprintf(&block, "- %s\n", criterion)
		}
	}
	task := strings.ReplaceAll(block.String(), "\n", ending)
	if previous.first != 0 {
		return []byte(strings.Join(lines[:previous.first-1], "") + task + strings.Join(lines[previous.last:], ""))
	}
	before := strings.Join(lines[:d.insertAfter], "")
	if !strings.HasSuffix(before, "\n") {
		before += ending
	}
	return []byte(before + ending + task + ending + strings.Join(lines[d.insertAfter:], ""))
}
