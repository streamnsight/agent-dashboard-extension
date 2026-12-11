// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

func (e *Engine) Planning(ctx context.Context, projectID, agent, id, instructions string, replace bool) (Session, error) {
	e.planningMu.Lock()
	defer e.planningMu.Unlock()
	state, err := e.store.Read(ctx)
	if err != nil {
		return Session{}, err
	}
	project := state.Projects[projectID]
	if project == nil {
		return Session{}, errors.New("project is unavailable")
	}
	if !replace && id == "" && project.PlanningSession != "" {
		if session := state.Sessions[sessionKey(project.PlanningAgent, project.PlanningSession)]; session != nil {
			return e.planningLaunch(ctx, *session), nil
		}
		return Session{Agent: project.PlanningAgent, ID: project.PlanningSession, CWD: project.Path, Title: project.Name + " planning"}, nil
	}
	if id == "" && agent == "" && project.PendingCodexPlanning != nil {
		agent = CodexAgent
	}
	agent = firstNonempty(agent, project.DefaultAgent)
	if !validAgent(agent) {
		return Session{}, errors.New("choose Codex or Claude Code for planning")
	}
	pin := func(session Session) (Session, error) {
		err := e.store.Change(ctx, func(state *State) error {
			project := state.Projects[projectID]
			if project == nil {
				return errors.New("project is unavailable")
			}
			key := sessionKey(session.Agent, session.ID)
			current := state.Sessions[key]
			if current != nil && current.Managed {
				return errors.New("the selected chat belongs to a runner-managed task")
			}
			if reason := planningConflicts(*state, projectID, id == "")[key]; reason != "" {
				return errors.New(reason)
			}
			if project.PlanningSession != session.ID || project.PlanningAgent != session.Agent {
				if project.coordinationTurn() != nil {
					return errors.New("finish the current assignment turn before replacing the pinned Planning Chat")
				}
				project.Coordination = nil
			}
			if id != "" {
				if current == nil {
					return errors.New("the selected local session is unavailable")
				}
				if !filepath.IsAbs(current.CWD) || !matchesProject(ctx, *state, current.CWD, projectID) {
					return errors.New("choose a chat in this project or one of its Git worktrees")
				}
				session = *current
			}
			for _, task := range state.Tasks {
				if run := state.Runs[task.RunID]; run != nil && run.Agent == session.Agent && run.SessionID == session.ID {
					delete(state.Tasks, task.Key)
				}
			}
			project.PlanningAgent, project.PlanningSession = session.Agent, session.ID
			project.PendingCodexPlanning = nil
			state.Sessions[key] = &session
			return nil
		})
		if err == nil {
			e.Signal()
		}
		return session, err
	}
	if id != "" {
		session, err := pin(Session{ID: id, Agent: agent})
		if err != nil {
			return session, err
		}
		return e.planningLaunch(ctx, session), nil
	}
	if agent == ClaudeAgent {
		id, err := newID()
		if err != nil {
			return Session{}, err
		}
		session := Session{ID: id, Agent: agent, Title: project.Name + " planning", CWD: project.Path,
			Status: SessionUnknown, Launcher: "claude-new", ClaudePlanningGuide: true}
		return pin(session)
	}
	launch := Launch{Title: project.Name + " planning", Directory: project.Path, project: project}
	if codex, ok := e.providers[agent].(*Codex); ok && (instructions != "" || project.PendingCodexPlanning != nil) {
		return e.prepareCodexPlanning(ctx, project, codex, launch, instructions, pin)
	}
	var session Session
	err = e.providers[agent].Start(ctx, launch, func(started Session) error {
		var err error
		session, err = pin(started)
		return err
	})
	return session, err
}

func (e *Engine) planningLaunch(ctx context.Context, session Session) Session {
	if session.Launcher != "claude-new" {
		return session
	}
	session.ClaudePlanningGuide = true
	// The terminal may have started the session since the last inventory poll.
	observed, _ := e.providers[ClaudeAgent].Inventory(ctx, nil)
	for _, candidate := range observed {
		if candidate.ID == session.ID {
			current, _ := mergeObservation(candidate, &session)
			return current
		}
	}
	// A closed session may have saved a transcript before it appeared in Agent View.
	if claudeTranscriptPath(session) != "" {
		session.Launcher, session.Status = "claude-interactive", SessionIdle
	}
	return session
}

func (e *Engine) prepareCodexPlanning(ctx context.Context, project *Project, codex *Codex, launch Launch, instructions string, pin func(Session) (Session, error)) (Session, error) {
	save := func(setup *codexPlanningSetup) error {
		return e.store.Change(ctx, func(state *State) error {
			current := state.Projects[project.ID]
			if current == nil {
				return errors.New("project is unavailable")
			}
			current.PendingCodexPlanning = setup
			return nil
		})
	}
	setup := project.PendingCodexPlanning
	if setup == nil {
		// Reserve the native ID before loading the guide. Keep the previous pin during setup.
		setup = &codexPlanningSetup{Instructions: instructions, GuideUnsent: true}
		if err := codex.Start(ctx, launch, func(session Session) error {
			setup.Session = session
			return save(setup)
		}); err != nil {
			return Session{}, err
		}
	}
	if setup.Instructions != "" {
		markAttempt := func() error {
			attempt := *setup
			attempt.GuideUnsent = false
			return save(&attempt)
		}
		if err := codex.loadPlanningInstructions(ctx, *setup, markAttempt); err != nil {
			return Session{}, err
		}
		// Remember the confirmed guide even if replacing the pin needs a later retry.
		if err := save(&codexPlanningSetup{Session: setup.Session}); err != nil {
			return Session{}, err
		}
	}
	return pin(setup.Session)
}

// codexPlanningSession checks the exact pin without resuming it or changing it.
// A nil session means Codex confirmed that the requested history is unavailable.
func (e *Engine) codexPlanningSession(ctx context.Context, projectID, id string) (*Session, error) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return nil, err
	}
	project := state.Projects[projectID]
	if project == nil || id == "" || project.PlanningAgent != CodexAgent || project.PlanningSession != id {
		return nil, errors.New("the Planning Chat pin changed; reopen Planning Chat from the board")
	}
	c, ok := e.providers[CodexAgent].(*Codex)
	if !ok {
		return nil, errors.New("the Codex App Server is unavailable")
	}
	session := Session{ID: id, Agent: CodexAgent, CWD: project.Path, Title: project.Name + " planning"}
	if known := state.Sessions[sessionKey(CodexAgent, id)]; known != nil {
		session = *known
	}
	return c.readPlanningSession(ctx, session)
}

func matchesProject(ctx context.Context, state State, directory, id string) bool {
	owner := resolveProject(ctx, state, directory)
	return owner != nil && owner.ID == id
}

func sameDirectory(path, other string) bool {
	canonical, err := canonicalDirectory(other)
	return err == nil && path == canonical
}

func (e *Engine) watchCodex(ctx context.Context, key, reviewerID string) (Session, error) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return Session{}, err
	}
	task, run, err := runForTask(state, key)
	if err != nil {
		return Session{}, err
	}
	var session Session
	if reviewerID == "" {
		session, err = sessionForRun(state, run)
		if err != nil {
			return Session{}, err
		}
	} else {
		project := state.Projects[task.ProjectID]
		saved := state.Sessions[sessionKey(CodexAgent, reviewerID)]
		if project != nil && saved != nil && managedFinishedReview(task, run) {
			if _, current := finishedReviewStage(state, task, run, project, ""); current == reviewerID {
				session = *saved
			}
		}
		if session.ID == "" {
			return Session{}, errors.New("Reopen the current review session from the board. The requested reviewer session is no longer available for this task.")
		}
	}
	codex, ok := e.providers[CodexAgent].(*Codex)
	if !ok || session.Agent != CodexAgent || !session.Owned {
		return Session{}, errors.New("this task has no managed Codex session to watch")
	}
	client, err := codex.connected(ctx)
	if err != nil {
		return Session{}, err
	}
	if err := codex.restoreSubscription(ctx, client, session.ID); err != nil {
		return Session{}, err
	}
	return session, nil
}

func (e *Engine) Details(ctx context.Context, key string, refreshCost bool) (SessionDetails, error) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return SessionDetails{}, err
	}
	if refreshCost && state.Tasks[key] != nil {
		if codex, ok := e.providers[CodexAgent].(*Codex); ok {
			codex.refreshTaskCosts(ctx, state, key)
		}
	}
	task, run, err := runForTask(state, key)
	if err != nil {
		return SessionDetails{}, err
	}
	return e.detailsForRun(ctx, state, task, run)
}

func (e *Engine) detailsForRun(ctx context.Context, state State, task *Task, run *Run) (SessionDetails, error) {
	session, err := sessionForRun(state, run)
	if err != nil {
		return SessionDetails{}, err
	}
	details := SessionDetails{Session: session}
	if provider := e.providers[run.Agent]; provider != nil {
		details, err = provider.Details(ctx, session)
	}
	if reviewer := pendingReviewer(state, task); reviewer != nil {
		if codex := e.providers[CodexAgent]; codex != nil {
			if decision, err := codex.Details(ctx, *reviewer); err == nil {
				details.ReviewerSession, details.ReviewerRequests = reviewer.ID, decision.Requests
			}
		}
	}
	if run.Imported && readyForApproval(task) {
		if err != nil {
			details = SessionDetails{Session: session}
		}
		project := state.Projects[task.ProjectID]
		result := inspectImportedResult(ctx, project, run, session, details, !requiresFinishedWorkReview(state, project))
		details.ImportedReview = &result
		details.HandoffDraft = handoffDraft(details.Activity)
		if result.CanVerify && details.HandoffDraft == "" {
			details.HandoffDraft, _ = latestImportedResponse(details.Activity)
		}
		return details, nil
	}
	if task.Status == Review && task.ReviewKind == "final" {
		details.HandoffDraft = handoffDraft(details.Activity)
		if review := run.currentProjectReview(); review.canApply() && review.matches(state, task, run) && currentTaskDefinition(state, task, run) &&
			(review.Status == projectReviewManual || review.Status == projectReviewGit) {
			details.HandoffDraft = firstNonempty(review.Report.Handoff, review.Report.Summary)
		}
	}
	return details, err
}

func pendingReviewer(state State, task *Task) *Session {
	if project := state.Projects[task.ProjectID]; project != nil {
		if ticket := project.reviewForTask(task.Key); ticket != nil && ticket.Turn.Phase == coordinationSubmitted {
			session := state.Sessions[sessionKey(CodexAgent, ticket.Turn.SessionID)]
			if session != nil && session.taskStatus() == SessionWaiting {
				return session
			}
		}
	}
	return nil
}

func (e *Engine) replyToReviewer(ctx context.Context, key, id string, reply Reply) error {
	state, err := e.store.Read(ctx)
	if err != nil {
		return err
	}
	if task := state.Tasks[key]; task != nil && reply.RequestID != "" {
		if session := pendingReviewer(state, task); session != nil && session.ID == id {
			if codex := e.providers[CodexAgent]; codex != nil {
				reply.project = state.Projects[task.ProjectID]
				return codex.Reply(ctx, *session, reply)
			}
		}
	}
	return errors.New("Open the current review request on this card.")
}

func handoffDraft(activity []Activity) string {
	for i := len(activity) - 1; i >= 0; i-- {
		entry := activity[i]
		if entry.Kind == "user" {
			break
		}
		if entry.Kind != "assistant" {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(entry.Text, "\r\n", "\n"), "\n")
		end := len(lines)
		for j := end - 1; j >= 0; j-- {
			line := strings.TrimSpace(lines[j])
			if strings.EqualFold(line, "## Handoff") {
				return strings.TrimSpace(strings.Join(lines[j+1:end], "\n"))
			}
			if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "# ") || strings.HasPrefix(line, verificationPrefix) {
				end = j
			}
		}
	}
	return ""
}

func (e *Engine) Reply(ctx context.Context, key string, reply Reply) error {
	state, err := e.store.Read(ctx)
	if err != nil {
		return err
	}
	task, run, err := runForTask(state, key)
	if err != nil {
		return err
	}
	return e.replyForRun(ctx, state, task, run, reply)
}

func (e *Engine) replyForRun(ctx context.Context, state State, task *Task, run *Run, reply Reply) error {
	if run.Phase == phaseDone {
		return errors.New("this task was accepted")
	}
	if reply.RequestID == "" && task.ReviewKind == "repair" {
		return errors.New("continue the Git repair in the original session")
	}
	if reason := state.tokenBudgetHold(run.Agent); reply.RequestID == "" && !run.Imported && reason != "" {
		return errors.New(reason)
	}
	session, err := sessionForRun(state, run)
	if err != nil {
		return err
	}
	if !run.Imported {
		reply.project = state.Projects[task.ProjectID]
	}
	provider := e.providers[run.Agent]
	if provider == nil {
		return errors.New("the runner cannot reply in the original session")
	}
	nativeTurn := ""
	if codex, native := provider.(*Codex); native && reply.RequestID == "" {
		nativeTurn, err = codex.replyTurn(ctx, session, reply)
	} else {
		err = provider.Reply(ctx, session, reply)
	}
	if err != nil {
		return err
	}
	if reply.RequestID != "" {
		e.Signal()
		return nil
	}
	err = e.store.Change(ctx, func(state *State) error {
		task, currentRun := state.Tasks[task.Key], state.Runs[run.ID]
		if task != nil && task.RunID == run.ID && task.Status != Done &&
			currentRun != nil && currentRun.Phase == run.Phase && currentRun.Updated == run.Updated {
			currentRun.Phase, currentRun.Updated = phaseActive, nowMillis()
			if currentRun.Imported && task.Source == "plan" {
				currentRun.ExplicitAssociation = true
			}
			task.Status, task.ReviewKind, task.Reason = InProgress, "", ""
			if current := state.Sessions[sessionKey(session.Agent, session.ID)]; current != nil {
				current.Status = SessionActive
				if nativeTurn != "" && !current.turnFinished(nativeTurn) {
					current.TurnID, current.TurnInterrupted = nativeTurn, false
					current.activeTime = activeTimeObservation{at: nowMillis(), runID: currentRun.ID}
				}
			}
		}
		return nil
	})
	e.Signal()
	return err
}

func (e *Engine) LinkImported(ctx context.Context, sourceKey, targetKey string) error {
	return e.store.Change(ctx, func(state *State) error {
		source, target := state.Tasks[sourceKey], state.Tasks[targetKey]
		if source == nil || source.Source != "imported" || source.Status == Done || target == nil || !target.Published || target.Status != TODO || target.RunID != "" {
			return errors.New("choose a queued, unclaimed plan task and an imported session")
		}
		if source.ProjectID != "" && source.ProjectID != target.ProjectID {
			return errors.New("choose a task in the same project as the session")
		}
		if len(prerequisites(*state, target)) > 0 {
			return errors.New("the target task has unfinished prerequisites")
		}
		run := state.Runs[source.RunID]
		if run == nil {
			return errors.New("the imported session is unavailable")
		}
		run.TaskKey, run.Spec, run.Revision = target.Key, target.Spec, target.Revision
		run.ExplicitAssociation = true
		run.WorkTimeSince = target.WorkTimeSince
		target.RunID, target.Status, target.ReviewKind, target.Reason = run.ID, source.Status, source.ReviewKind, source.Reason
		delete(state.Tasks, sourceKey)
		return nil
	})
}

func (e *Engine) RecordCompleted(ctx context.Context, key, revision, commit, evidence string) error {
	evidence = strings.TrimSpace(evidence)
	if evidence == "" {
		return errors.New("describe how the earlier work was verified")
	}
	state, err := e.store.Read(ctx)
	if err != nil {
		return err
	}
	task := state.Tasks[key]
	if task == nil || !task.Published || task.Revision != revision || task.Status != TODO || task.RunID != "" {
		return errors.New("choose an unchanged, unclaimed task from the published plan")
	}
	project := state.Projects[task.ProjectID]
	if project == nil {
		return errors.New("project is unavailable")
	}
	accepted, err := integratedCommit(ctx, *project, commit)
	if err != nil {
		return err
	}
	err = e.store.Change(ctx, func(state *State) error {
		current, currentProject := state.Tasks[key], state.Projects[project.ID]
		if current == nil || !current.Published || current.Revision != revision || current.Status != TODO || current.RunID != "" ||
			currentProject == nil || currentProject.IntegrationBranch != project.IntegrationBranch {
			return errors.New("the task or integration branch changed while recording previous work")
		}
		current.Status, current.Integration, current.Deliverable = Done, accepted, evidence
		current.Reason = ""
		return nil
	})
	if err == nil {
		e.Signal()
	}
	return err
}

func (e *Engine) RenameImported(ctx context.Context, key, title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return errors.New("enter a card title")
	}
	return e.store.Change(ctx, func(state *State) error {
		if task := state.Tasks[key]; task != nil && task.Source == "imported" {
			task.Spec.Title = bounded(title, 160)
			return nil
		}
		return errors.New("edit the title of a published task in PLAN.md")
	})
}

func (e *Engine) Worktree(ctx context.Context, key string) (Run, error) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return Run{}, err
	}
	task, run, err := runForTask(state, key)
	if err != nil {
		return Run{}, err
	}
	result := *run
	if run.Imported && run.Base == "" {
		if project := state.Projects[task.ProjectID]; project != nil {
			if integration, err := integrationHead(ctx, *project); err == nil {
				result.Base, _ = gitText(ctx, run.Worktree, "merge-base", "HEAD", integration)
			}
		}
	}
	return result, nil
}

func (e *Engine) SessionsForPlanning(ctx context.Context, projectID, directory string) ([]Session, error) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return nil, err
	}
	if project := state.Projects[projectID]; project != nil {
		directory = project.Path
	} else if projectID != "" {
		return nil, errors.New("project is unavailable")
	}
	root, err := canonicalDirectory(directory)
	if err != nil {
		return nil, err
	}
	if projectID == "" {
		projectID = revisionOf([]byte(root))[:20]
		// Adoption uses the eventual project's identity without enrolling the folder.
		if state.Projects[projectID] == nil {
			state.Projects[projectID] = &Project{ID: projectID, Path: root}
		}
	}
	before := state.Sessions
	sessions := maps.Clone(before)
	// Include saved chats and valid daemon sessions returned alongside an App Server error.
	for _, provider := range e.providers {
		observed, _ := provider.Inventory(ctx, nil)
		for _, session := range observed {
			if session.ID != "" {
				key := sessionKey(session.Agent, session.ID)
				current, _ := mergeObservation(session, sessions[key])
				sessions[key] = &current
			}
		}
	}
	conflicts := planningConflicts(state, projectID, false)
	match := projectMatcher(ctx, state)
	owners := map[string]*Project{}
	var results []Session
	for key, session := range sessions {
		if session.ID == "" || !validAgent(session.Agent) || session.Managed || conflicts[key] != "" || !filepath.IsAbs(session.CWD) {
			continue
		}
		if _, checked := owners[session.CWD]; !checked {
			owners[session.CWD] = match(session.CWD)
		}
		if owner := owners[session.CWD]; owner != nil && owner.ID == projectID {
			results = append(results, *session)
		}
	}
	slices.SortFunc(results, func(a, b Session) int {
		if recent := cmp.Compare(b.Updated, a.Updated); recent != 0 {
			return recent
		}
		return strings.Compare(sessionKey(a.Agent, a.ID), sessionKey(b.Agent, b.ID))
	})
	if err := e.store.Change(ctx, func(state *State) error {
		for _, session := range results {
			key := sessionKey(session.Agent, session.ID)
			previous, current := before[key], state.Sessions[key]
			if (previous == nil && current == nil) || (previous != nil && current != nil && *previous == *current) {
				state.Sessions[key] = &session
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return results, nil
}

func planningConflicts(state State, projectID string, allowPending bool) map[string]string {
	conflicts := map[string]string{}
	for _, project := range state.Projects {
		if project.ID != projectID && project.PlanningSession != "" {
			conflicts[sessionKey(project.PlanningAgent, project.PlanningSession)] = "this session is already pinned to another project"
		}
		if setup := project.PendingCodexPlanning; setup != nil && (project.ID != projectID || !allowPending) {
			conflicts[sessionKey(CodexAgent, setup.Session.ID)] = "this Planning Chat is still loading its guide"
		}
	}
	for _, task := range state.Tasks {
		if run := state.Runs[task.RunID]; task.Source == "plan" && run != nil && run.SessionID != "" {
			conflicts[sessionKey(run.Agent, run.SessionID)] = "this session is attached to a plan task"
		}
	}
	return conflicts
}

func (e *Engine) Changes(ctx context.Context, key string) ([]ChangedFile, error) {
	run, err := e.Worktree(ctx, key)
	if err != nil {
		return nil, err
	}
	if run.Worktree == "" {
		return nil, fmt.Errorf("no Git checkout recorded for %s", run.Spec.ID)
	}
	return changedFiles(ctx, run)
}
