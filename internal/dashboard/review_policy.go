package dashboard

import (
	"context"
	"errors"
)

type projectReviewPolicy struct {
	Folder        *bool  `json:"folder,omitempty"`
	Workspace     *bool  `json:"workspace,omitempty"`
	WorkspacePath string `json:"workspacePath,omitempty"`
}

type reviewPolicyUpdate struct {
	ReviewDefault   *bool  `json:"reviewDefault"`
	ReviewWorkspace string `json:"reviewWorkspace"`
	ReviewFolders   []struct {
		Path      string `json:"path"`
		Folder    *bool  `json:"folder"`
		Workspace *bool  `json:"workspace"`
	} `json:"reviewFolders"`
}

func requiresFinishedWorkReview(state State, project *Project) bool {
	if project != nil {
		if policy := project.ReviewPolicy.Folder; policy != nil {
			return *policy
		}
		if policy := project.ReviewPolicy.Workspace; policy != nil {
			return *policy
		}
	}
	return state.ReviewDefault == nil || *state.ReviewDefault
}

func (e *Engine) syncReviewPolicy(ctx context.Context, update reviewPolicyUpdate) error {
	if update.ReviewDefault == nil {
		return errors.New("the VS Code User review policy is required")
	}
	return e.store.Change(ctx, func(state *State) error {
		state.ReviewDefault = update.ReviewDefault
		for _, folder := range update.ReviewFolders {
			for _, project := range state.Projects {
				// Only the registered folder can set the policy. A task worktree may
				// contain a different copy of .vscode/settings.json.
				if project.Path != folder.Path {
					continue
				}
				policy := &project.ReviewPolicy
				policy.Folder = folder.Folder
				if update.ReviewWorkspace != "" && (folder.Workspace != nil || policy.WorkspacePath == update.ReviewWorkspace) {
					policy.Workspace, policy.WorkspacePath = folder.Workspace, update.ReviewWorkspace
					if policy.Workspace == nil {
						policy.WorkspacePath = ""
					}
				}
				break
			}
		}
		return nil
	})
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
