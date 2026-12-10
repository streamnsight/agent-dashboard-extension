// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type PlanChange struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Title  string `json:"title"`
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
}

type PlanPreview struct {
	Draft
	PublishedRevision string       `json:"publishedRevision"`
	Changes           []PlanChange `json:"changes"`
	NeedsReview       bool         `json:"needsReview"`
}

type planSummary struct {
	Revision          string `json:"revision"`
	PublishedRevision string `json:"publishedRevision"`
	ChangeCount       int    `json:"changeCount"`
	IssueCount        int    `json:"issueCount"`
	NeedsReview       bool   `json:"needsReview"`
	Empty             bool   `json:"empty,omitempty"`
}

func (s *Store) Register(ctx context.Context, dir, agent string) (Project, error) {
	if !validAgent(agent) {
		return Project{}, errors.New("choose Codex or Claude Code for this project")
	}
	root, err := canonicalDirectory(dir)
	if err != nil {
		return Project{}, err
	}
	state, err := s.Read(ctx)
	if err != nil {
		return Project{}, err
	}
	id := revisionOf([]byte(root))[:20]
	if project := state.Projects[id]; project != nil && project.Completed {
		return Project{}, errProjectCompleted
	}
	if err := createFile(filepath.Join(root, "PLAN.md"), []byte(DraftTemplate)); err != nil {
		return Project{}, fmt.Errorf("create plan: %w", err)
	}
	proposed := Project{ID: id, Name: filepath.Base(root), Path: root, DefaultAgent: agent, Paused: true, IntegrationBranch: defaultIntegration(ctx, root)}
	if state.Projects[id] == nil {
		state.Projects[id] = &proposed
	}
	// Saved cards may outlive the session inventory. Resolve their recorded
	// checkouts on registration so they can move even without a new event.
	adopt := map[string]string{}
	matches := map[string]bool{}
	for key, task := range state.Tasks {
		run := state.Runs[task.RunID]
		if task.Source != "imported" || task.ProjectID != "" || run == nil || !run.Imported {
			continue
		}
		if _, checked := matches[run.Worktree]; !checked {
			project := resolveProject(ctx, state, run.Worktree)
			matches[run.Worktree] = project != nil && project.ID == id
		}
		if matches[run.Worktree] {
			adopt[key] = run.ID
		}
	}
	registered := proposed
	err = s.Change(ctx, func(state *State) error {
		if project := state.Projects[id]; project != nil {
			if project.Completed {
				return errProjectCompleted
			}
			registered = *project
		} else {
			state.Projects[id] = &registered
		}
		for key, runID := range adopt {
			if task := state.Tasks[key]; task != nil && task.ProjectID == "" && task.RunID == runID {
				task.ProjectID = id
			}
		}
		return nil
	})
	return registered, err
}

func (s *Store) ConfigureProject(ctx context.Context, id, agent, branch string) error {
	if !validAgent(agent) {
		return errors.New("choose Codex or Claude Code for this project")
	}
	state, err := s.Read(ctx)
	if err != nil {
		return err
	}
	project := state.Projects[id]
	if project == nil {
		return errors.New("project is unavailable")
	}
	if branch != "" {
		if _, err := gitText(ctx, project.Path, "check-ref-format", "refs/heads/"+branch); err != nil {
			return errors.New("enter a valid local Git branch name")
		}
	}
	return s.Change(ctx, func(state *State) error {
		state.Projects[id].DefaultAgent = agent
		state.Projects[id].IntegrationBranch = branch
		return nil
	})
}

func (s *Store) ConfigureCodexReviewer(ctx context.Context, id, reviewer string) error {
	if reviewer != "" && reviewer != "auto_review" && reviewer != "user" {
		return errors.New("choose Match Planning Chat, Auto-review, or Manual approval")
	}
	return s.Change(ctx, func(state *State) error {
		project := state.Projects[id]
		if project == nil {
			return errors.New("project is unavailable")
		}
		project.CodexApprovalReviewer = reviewer
		return nil
	})
}

func (s *Store) Preview(ctx context.Context, projectID string) (PlanPreview, error) {
	state, err := s.Read(ctx)
	if err != nil {
		return PlanPreview{}, err
	}
	project := state.Projects[projectID]
	if project == nil {
		return PlanPreview{}, errors.New("project is unavailable")
	}
	draft, err := readDraft(state, project)
	if err != nil {
		return PlanPreview{}, err
	}
	return previewPlan(state, project, draft), nil
}

func readDraft(state State, project *Project) (Draft, error) {
	markdown, err := os.ReadFile(filepath.Join(project.Path, "PLAN.md"))
	emptyFile := errors.Is(err, os.ErrNotExist) || err == nil && len(bytes.TrimSpace(markdown)) == 0
	if emptyFile && project.Revision == "" && !slices.ContainsFunc(visibleTasks(state, project.ID), func(task *Task) bool {
		return task.Source == "plan" && task.Published
	}) {
		// A project awaiting its first draft has no plan to repair or publish.
		return Draft{Revision: revisionOf(markdown), Tasks: []TaskSpec{}, Issues: []PlanIssue{}}, nil
	}
	if err != nil {
		return Draft{}, err
	}
	return ParsePlan(markdown), nil
}

func previewPlan(state State, project *Project, draft Draft) PlanPreview {
	projectID := project.ID
	preview := PlanPreview{Draft: draft, PublishedRevision: project.Revision, Changes: []PlanChange{}}
	byID := make(map[string]TaskSpec, len(preview.Tasks))
	for _, spec := range preview.Tasks {
		byID[spec.ID] = spec
	}
	for _, spec := range preview.Tasks {
		old := state.Tasks[projectTaskKey(projectID, spec.ID)]
		change := PlanChange{ID: spec.ID, Title: spec.Title, Reason: spec.Hold}
		if old == nil || !old.Published {
			change.Kind = "Add"
		} else if !old.Spec.equal(spec) {
			change.Kind = "Change"
		} else {
			continue
		}
		if change.Reason == "" {
			var waiting []string
			for _, dependency := range spec.Dependencies {
				previous := state.Tasks[projectTaskKey(projectID, dependency)]
				if previous == nil || previous.Status != Done || !previous.Spec.equal(byID[dependency]) {
					waiting = append(waiting, dependency)
				}
			}
			if len(waiting) != 0 {
				change.Reason = "Waiting for " + strings.Join(waiting, ", ")
			} else if old != nil && (old.Status == InProgress || old.Status == Review) {
				change.Reason = "The current attempt is in progress or in Review."
			}
		}
		change.Ready = len(preview.Issues) == 0 && change.Reason == ""
		preview.Changes = append(preview.Changes, change)
	}
	for _, task := range visibleTasks(state, projectID) {
		if _, ok := byID[task.Spec.ID]; task.Source == "plan" && task.Published && !ok {
			preview.Changes = append(preview.Changes, PlanChange{Kind: "Remove", ID: task.Spec.ID, Title: task.Spec.Title})
		}
	}
	preview.NeedsReview = len(preview.Changes) != 0 || (draft.Revision != project.Revision &&
		(len(draft.Tasks) != 0 || len(draft.Issues) != 0 || project.Revision != ""))
	return preview
}

func (s *Store) Publish(ctx context.Context, projectID, expected string, start bool) (string, error) {
	var published string
	err := s.change(ctx, func(state *State, tx *sql.Tx) error {
		project := state.Projects[projectID]
		if project == nil {
			return errors.New("project is unavailable")
		}
		if start && project.Completed {
			return errProjectCompleted
		}
		markdown, err := os.ReadFile(filepath.Join(project.Path, "PLAN.md"))
		if err != nil {
			return err
		}
		draft := ParsePlan(markdown)
		if draft.Revision != expected {
			return errors.New("the saved plan changed since preview. Review the current draft before publishing")
		}
		if len(draft.Issues) != 0 {
			return fmt.Errorf("line %d: %s", draft.Issues[0].Line, draft.Issues[0].Reason)
		}
		published = draft.Revision
		// A retry must not change the project's run state. An intake card can
		// still leave changes to review even when PLAN.md matches the last publication.
		if project.Revision == published && !previewPlan(*state, project, draft).NeedsReview {
			return nil
		}
		project.Revision = published
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO published_revisions
			(project_id, revision, markdown, published_at) VALUES (?, ?, ?, ?)`, projectID, published, markdown, nowMillis()); err != nil {
			return err
		}
		seen := make(map[string]bool, len(draft.Tasks))
		for _, spec := range draft.Tasks {
			key := projectTaskKey(projectID, spec.ID)
			seen[key] = true
			task := state.Tasks[key]
			if task == nil {
				task = &Task{Key: key, ProjectID: projectID, Source: "plan", Status: TODO, Created: nowMillis()}
				state.Tasks[key] = task
			} else if task.Status == Done && !task.Spec.equal(spec) {
				resetTask(task)
			}
			task.Published = true
			task.Spec, task.Revision = spec, published
		}
		for _, task := range state.Tasks {
			if task.ProjectID == projectID && task.Source == "plan" && !seen[task.Key] {
				task.Published = false
			}
		}
		if start {
			project.setPaused(false)
		} else {
			if !project.Paused {
				project.HoldNewStarts = true
			}
			project.holdStarts()
		}
		return nil
	})
	return published, err
}

func (s *Store) QueueTask(ctx context.Context, projectID, taskID, expected string) (Task, error) {
	var queued Task
	err := s.Change(ctx, func(state *State) error {
		project := state.Projects[projectID]
		if project == nil {
			return errors.New("project is unavailable")
		}
		markdown, err := os.ReadFile(filepath.Join(project.Path, "PLAN.md"))
		if err != nil {
			return err
		}
		draft := ParsePlan(markdown)
		if draft.Revision != expected {
			return errors.New("the saved plan changed before intake; run queue-task again")
		}
		queued, err = queueSavedTask(state, projectID, taskID, draft, false)
		return err
	})
	return queued, err
}

func queueSavedTask(state *State, projectID, taskID string, draft Draft, updateUnclaimed bool) (Task, error) {
	spec, err := draft.taskForQueue(taskID)
	if err != nil {
		return Task{}, err
	}
	key := projectTaskKey(projectID, taskID)
	task := state.Tasks[key]
	if task == nil {
		task = &Task{Key: key, ProjectID: projectID, Source: "plan", Status: TODO, Created: nowMillis()}
	}
	if task.Published && (!updateUnclaimed || task.Status != TODO || task.RunID != "" || task.Spec.equal(spec)) {
		return *task, nil
	}
	if task.Status == Done && !task.Spec.equal(spec) {
		resetTask(task)
	}
	task.Spec, task.Revision = spec, draft.Revision
	if queueWouldCreateCycle(state, task) {
		return Task{}, fmt.Errorf("queuing %s would create a dependency cycle with existing cards; publish the updated plan to change their prerequisites", taskID)
	}
	task.Published = true
	state.Tasks[key] = task
	return *task, nil
}

func queueWouldCreateCycle(state *State, task *Task) bool {
	// The draft can be acyclic while the selected task closes a cycle through existing card definitions.
	seen := map[string]bool{}
	var reachesTask func(string) bool
	reachesTask = func(id string) bool {
		if id == task.Spec.ID {
			return true
		}
		if seen[id] {
			return false
		}
		seen[id] = true
		dependency := state.Tasks[projectTaskKey(task.ProjectID, id)]
		return dependency != nil && dependency.Published && slices.ContainsFunc(dependency.Spec.Dependencies, reachesTask)
	}
	return slices.ContainsFunc(task.Spec.Dependencies, reachesTask)
}

func resetTask(task *Task) {
	task.Status = TODO
	task.RunID, task.Reason, task.ReviewKind = "", "", ""
	task.Integration, task.Deliverable = "", ""
	task.RetryAt = 0
}

func resolveProject(ctx context.Context, state State, directory string) *Project {
	return projectMatcher(ctx, state)(directory)
}

func projectMatcher(ctx context.Context, state State) func(string) *Project {
	type checkout struct{ common, prefix string }
	locations := map[string]checkout{}
	locate := func(directory string) (string, string) {
		if location, ok := locations[directory]; ok {
			return location.common, location.prefix
		}
		common, prefix := gitLocation(ctx, directory)
		locations[directory] = checkout{common, prefix}
		return common, prefix
	}
	return func(directory string) *Project {
		return projectForDirectory(state, directory, locate)
	}
}

func projectForDirectory(state State, directory string, locate func(string) (string, string)) *Project {
	dir, err := canonicalDirectory(directory)
	if err != nil {
		return nil
	}
	var closest *Project
	for _, project := range state.Projects {
		if project.Path == dir {
			return project
		}
		if inside(project.Path, dir) && (closest == nil || len(project.Path) > len(closest.Path)) {
			closest = project
		}
	}
	if len(state.Projects) == 0 {
		return nil
	}
	var recorded *Project
	for _, run := range state.Runs {
		if run.Imported && closest != nil {
			continue
		}
		if run.Worktree == dir || (!run.Imported && inside(run.Worktree, dir)) {
			if task := state.Tasks[run.TaskKey]; task != nil {
				if project := state.Projects[task.ProjectID]; project != nil {
					if recorded != nil && recorded.ID != project.ID {
						return nil
					}
					recorded = project
				}
			}
		}
	}
	if recorded != nil {
		return recorded
	}
	common, prefix := locate(dir)
	if common == "" {
		return closest
	}
	if closest != nil {
		parentCommon, parentPrefix := locate(closest.Path)
		relative, samePrefix := strings.CutPrefix(prefix, parentPrefix)
		if common == parentCommon && samePrefix && filepath.Join(closest.Path, relative) == dir {
			return closest
		}
	}
	// A linked checkout can be located inside an unrelated project's folder.
	var gitProject *Project
	var bestPrefix string
	ambiguous := false
	for _, project := range state.Projects {
		projectCommon, projectPrefix := locate(project.Path)
		if common != projectCommon || !strings.HasPrefix(prefix, projectPrefix) {
			continue
		}
		if gitProject == nil || len(projectPrefix) > len(bestPrefix) {
			gitProject, bestPrefix, ambiguous = project, projectPrefix, false
		} else if len(projectPrefix) == len(bestPrefix) {
			ambiguous = true
		}
	}
	if ambiguous {
		return nil
	}
	if gitProject != nil {
		return gitProject
	}
	return closest
}

func prerequisites(state State, task *Task) []string {
	var blocked []string
	for _, id := range task.Spec.Dependencies {
		if dependency := state.Tasks[projectTaskKey(task.ProjectID, id)]; dependency == nil || dependency.Status != Done {
			blocked = append(blocked, id)
		}
	}
	slices.Sort(blocked)
	return blocked
}

func chosenAgent(project *Project, task *Task) string {
	if task.Spec.Agent != "" {
		return task.Spec.Agent
	}
	return project.DefaultAgent
}

func canonicalDirectory(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("choose a project folder")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	clean, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(clean)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("choose a directory")
	}
	return clean, nil
}

func inside(root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
