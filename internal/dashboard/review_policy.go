// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
)

type projectPreference[T any] struct {
	Folder        *T     `json:"folder,omitempty"`
	Workspace     *T     `json:"workspace,omitempty"`
	WorkspacePath string `json:"workspacePath,omitempty"`
}

func (p projectPreference[T]) value(fallback T) T {
	if p.Folder != nil {
		return *p.Folder
	}
	if p.Workspace != nil {
		return *p.Workspace
	}
	return fallback
}

func (p *projectPreference[T]) sync(workspacePath string, folder, workspace *T) {
	p.Folder = folder
	if workspacePath != "" && (workspace != nil || p.WorkspacePath == workspacePath) {
		p.Workspace, p.WorkspacePath = workspace, workspacePath
		if p.Workspace == nil {
			p.WorkspacePath = ""
		}
	}
}

// Keep the reviewPolicy wire contract so older windows can still sync review settings.
type reviewPolicyUpdate struct {
	ReviewDefault            *bool                     `json:"reviewDefault"`
	ReviewWorkspace          string                    `json:"reviewWorkspace"`
	ReviewFolders            []projectPreferenceUpdate `json:"reviewFolders"`
	ProjectAgentLimitDefault *int                      `json:"projectAgentLimitDefault"`
}

type projectPreferenceUpdate struct {
	Path                string `json:"path"`
	Folder              *bool  `json:"folder"`
	Workspace           *bool  `json:"workspace"`
	AgentLimitFolder    *int   `json:"agentLimitFolder"`
	AgentLimitWorkspace *int   `json:"agentLimitWorkspace"`
}

func requiresFinishedWorkReview(state State, project *Project) bool {
	fallback := state.ReviewDefault == nil || *state.ReviewDefault
	if project != nil {
		return project.ReviewPolicy.value(fallback)
	}
	return fallback
}

func (e *Engine) syncReviewPolicy(ctx context.Context, update reviewPolicyUpdate) error {
	if update.ReviewDefault == nil {
		return errors.New("the VS Code User review policy is required")
	}
	if limit := update.ProjectAgentLimitDefault; limit != nil {
		if *limit < 0 {
			return errors.New("the project agent limit must be zero or a positive whole number")
		}
		for _, folder := range update.ReviewFolders {
			if (folder.AgentLimitFolder != nil && *folder.AgentLimitFolder < 0) ||
				(folder.AgentLimitWorkspace != nil && *folder.AgentLimitWorkspace < 0) {
				return errors.New("the project agent limit must be zero or a positive whole number")
			}
		}
	}
	reviewChanged := false
	err := e.store.Change(ctx, func(state *State) error {
		reviewChanged = requiresFinishedWorkReview(*state, nil) != *update.ReviewDefault
		state.ReviewDefault = update.ReviewDefault
		if update.ProjectAgentLimitDefault != nil {
			state.ProjectAgentLimitDefault = *update.ProjectAgentLimitDefault
		}
		for _, folder := range update.ReviewFolders {
			for _, project := range state.Projects {
				// Only the registered folder can set overrides. A task worktree may
				// contain a different copy of .vscode/settings.json.
				if project.Path != folder.Path {
					continue
				}
				wasRequired := requiresFinishedWorkReview(*state, project)
				project.ReviewPolicy.sync(update.ReviewWorkspace, folder.Folder, folder.Workspace)
				reviewChanged = reviewChanged || wasRequired != requiresFinishedWorkReview(*state, project)
				if update.ProjectAgentLimitDefault != nil {
					project.AgentLimit.sync(update.ReviewWorkspace, folder.AgentLimitFolder, folder.AgentLimitWorkspace)
				}
				break
			}
		}
		return nil
	})
	if err == nil && (reviewChanged || update.ProjectAgentLimitDefault != nil) {
		if reviewChanged {
			e.reviewPolicyChanged.Store(true)
		}
		e.Signal()
	}
	return err
}

func (e *Engine) saveReviewDraft(ctx context.Context, key, runID, draft string) error {
	return e.store.Change(ctx, func(state *State) error {
		if task := state.Tasks[key]; task != nil && task.RunID == runID && task.Status != Done {
			if run := state.Runs[runID]; run != nil {
				run.ReviewDraft = &draft
			}
		}
		return nil
	})
}
