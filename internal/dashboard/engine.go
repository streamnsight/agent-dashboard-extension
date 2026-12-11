// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The extension build sets Version from package.json.
var Version = "development"

const (
	phasePreparing = "preparing"
	phaseStarting  = "starting"
	phaseActive    = "active"
	phaseWaiting   = "waiting"
	phaseReview    = "review"
	phaseSetup     = "setup"
	phasePaused    = "paused"
	phaseDone      = "done"
	phaseUncertain = "uncertain"
)

type Engine struct {
	store               *Store
	providers           map[string]Provider
	notify              chan struct{}
	running             sync.WaitGroup
	planningMu          sync.Mutex
	approvalMu          sync.Mutex
	executable          string
	reviewWorkRequested atomic.Bool
}

func NewEngine(store *Store, paths ProviderConfig) *Engine {
	e := &Engine{store: store, notify: make(chan struct{}, 1)}
	paths.Signal = e.Signal
	codex := newCodex(paths)
	codex.store = store
	e.providers = map[string]Provider{CodexAgent: codex, ClaudeAgent: newClaude(paths.Claude)}
	return e
}

func (e *Engine) Signal() {
	select {
	case e.notify <- struct{}{}:
	default:
	}
}

func (e *Engine) Loop(ctx context.Context) {
	defer e.running.Wait()
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()
	e.restoreApprovalRepairs(ctx)
	e.restoreCoordination(ctx)
	e.restoreWorkerStarts(ctx)
	e.reconcile(ctx)
	e.dispatch(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.notify:
			if e.reviewWorkRequested.Swap(false) {
				e.reviewFinishedWork(ctx)
			}
			e.dispatch(ctx)
		case <-ticker.C:
			e.reconcile(ctx)
			e.dispatch(ctx)
		}
	}
}

type providerSnapshot struct {
	agent    string
	health   ProviderHealth
	tracked  []Session
	sessions []Session
	err      error
	started  int64
}

func (e *Engine) reconcile(ctx context.Context) {
	e.readHooks(ctx)
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	observation := make(chan providerSnapshot, len(e.providers))
	for agent, provider := range e.providers {
		var tracked, agentViewJobs []Session
		for _, session := range state.Sessions {
			if session.Agent != agent {
				continue
			}
			if session.Status == SessionActive || session.Status == SessionWaiting || session.Status == SessionUnknown || session.Owned {
				tracked = append(tracked, *session)
			}
			// Agent View can retire a completed job's token after the provider stops tracking its activity.
			if session.Launcher == "claude-background" {
				agentViewJobs = append(agentViewJobs, *session)
			}
		}
		go func() {
			poll, cancel := context.WithTimeout(ctx, 19*time.Second)
			defer cancel()
			started := nowMillis()
			sessions, err := provider.Inventory(poll, tracked)
			observed := nowMillis()
			for i := range sessions {
				if sessions[i].activeTime.at == 0 {
					sessions[i].activeTime.at = observed
				}
			}
			health := provider.Check(poll, "")
			observation <- providerSnapshot{agent: agent, tracked: agentViewJobs, sessions: sessions, health: health, err: err, started: started}
		}()
	}
	for range e.providers {
		select {
		case <-ctx.Done():
			return
		case snapshot := <-observation:
			if err := e.applySnapshot(ctx, snapshot); err != nil {
				slog.Warn("reconcile agent", "agent", snapshot.agent, "error", err)
			}
		}
	}
	e.confirmApprovalRepairs(ctx)
	e.confirmCoordination(ctx)
	e.confirmFinishedReviews(ctx)
	e.reviewFinishedWork(ctx)
}

func (e *Engine) reviewFinishedWork(ctx context.Context) {
	e.recheckGitRepairs(ctx)
	e.resolveProjectReviews(ctx)
}

func (e *Engine) dispatch(ctx context.Context) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	e.pauseActiveWorkers(ctx, state)
	if state.tokenBudgetHold(CodexAgent) != "" {
		e.stopAtTokenLimit(ctx, state)
		return
	}
	if remainingCapacity(state) == 0 {
		return
	}
	var claims []Run
	var coordinators []coordinationDispatch
	var reviews []finishedReviewTurn
	err = e.store.Change(ctx, func(state *State) error {
		var err error
		reviews, err = e.reserveFinishedReviews(state)
		if err != nil {
			return err
		}
		available := remainingCapacity(*state)
		workers := countProjectWorkers(*state)
		var ready []*Task
		for _, task := range state.Tasks {
			run := state.Runs[task.RunID]
			slots := workers[task.ProjectID]
			if queuedApprovalRepair(*state, task, slots) || (taskReady(*state, task) && !needsAssignment(*state, task)) ||
				(run != nil && run.Phase == phasePaused && pausedWorkerHold(*state, task, run, slots) == "") {
				ready = append(ready, task)
			}
		}
		slices.SortFunc(ready, func(a, b *Task) int {
			if a.Created != b.Created {
				if a.Created < b.Created {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Key, b.Key)
		})
		for _, task := range ready {
			if available == 0 {
				break
			}
			run := state.Runs[task.RunID]
			slots := workers[task.ProjectID]
			if projectStartHold(*state, slots, task, run) != "" {
				continue
			}
			if projectAgentLimit(*state, task.ProjectID) > 0 {
				if assignedWorker(*state, task, run) {
					slots.assigned--
				}
				slots.inUse++
				workers[task.ProjectID] = slots
			}
			switch {
			case run != nil && run.Phase == phasePaused:
				run.Phase, run.Updated = phaseStarting, nowMillis()
			case task.ReviewKind == "repair":
				run.Phase = phaseRepairStarting
			default:
				run, err = e.prepareClaim(state, task)
				if err != nil {
					return err
				}
				run.Phase, run.Updated, run.StartRequested = phasePreparing, nowMillis(), false
				task.RunID, task.Reason = run.ID, "Preparing the task worktree"
			}
			claims = append(claims, *run)
			available--
		}
		coordinators, err = e.reserveCoordination(state)
		return err
	})
	if err != nil {
		slog.Warn("claim queued tasks", "error", err)
		return
	}
	for _, review := range reviews {
		e.running.Add(1)
		go func() {
			defer e.running.Done()
			e.startFinishedReview(ctx, review)
		}()
	}
	for _, run := range claims {
		e.running.Add(1)
		go func() {
			defer e.running.Done()
			if run.Phase == phaseRepairStarting {
				nativeID, problem := e.resumeApprovalRepair(ctx, run)
				e.settleApprovalRepair(run, nativeID, problem)
			} else if run.Phase == phaseStarting && run.ProjectPauseTurn != "" {
				e.resumePausedWorker(ctx, run)
			} else {
				e.launch(ctx, run)
			}
			e.Signal()
		}()
	}
	for _, coordination := range coordinators {
		e.running.Add(1)
		go func() {
			defer e.running.Done()
			e.startCoordination(ctx, coordination)
		}()
	}
}

func reusableClaim(state State, task *Task, run *Run) bool {
	return run != nil && run.Phase == phaseSetup && run.Agent == chosenAgent(state.Projects[task.ProjectID], task) &&
		run.Spec.equal(task.Spec) && slices.Equal(run.Prerequisites, prerequisiteResults(state, task))
}

func (e *Engine) prepareClaim(state *State, task *Task) (*Run, error) {
	if run := state.Runs[task.RunID]; reusableClaim(*state, task, run) {
		return run, nil
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	run := &Run{ID: id, TaskKey: task.Key, Spec: task.Spec, Revision: task.Revision,
		Agent: chosenAgent(state.Projects[task.ProjectID], task), Prerequisites: prerequisiteResults(*state, task),
		Worktree: filepath.Join(e.store.dataDir, "worktrees", id[:18]),
		Branch:   "dashboard/" + branchPart(task.Spec.ID) + "-" + id[:12], Token: id, Created: nowMillis(), Updated: nowMillis(), Phase: phaseSetup,
		WorkTimeSince: task.WorkTimeSince}
	state.Runs[id] = run
	return run, nil
}

var branchCharacters = regexp.MustCompile(`[^a-z0-9_-]+`)

func branchPart(id string) string {
	return bounded(branchCharacters.ReplaceAllString(strings.ToLower(id), "-"), 60)
}

func taskReady(state State, task *Task) bool {
	if task.Status != TODO || task.Source != "plan" || !task.Published || task.Spec.Hold != "" || task.RetryAt > nowMillis() {
		return false
	}
	project := state.Projects[task.ProjectID]
	if project == nil || project.Paused || len(prerequisites(state, task)) != 0 {
		return false
	}
	agent := chosenAgent(project, task)
	if !state.Providers[agent].Ready || state.tokenBudgetHold(agent) != "" {
		return false
	}
	run := state.Runs[task.RunID]
	return run == nil || run.Phase == phaseSetup
}

func remainingCapacity(state State) int {
	_, _, occupied := activeCounts(state)
	return max(0, state.Settings.MaxConcurrent-occupied)
}

func (e *Engine) launch(ctx context.Context, run Run) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	task := state.Tasks[run.TaskKey]
	if task == nil || state.Projects[task.ProjectID] == nil {
		return
	}
	if !slices.Equal(run.Prerequisites, prerequisiteResults(state, task)) {
		e.launchIssue(run, &HoldError{Kind: "deferred", Reason: "A prerequisite result changed"})
		return
	}
	project := *state.Projects[task.ProjectID]
	if project.Paused {
		e.launchIssue(run, &HoldError{Kind: "deferred", Reason: projectPausedReason})
		return
	}
	if reason := projectStartHold(state, countProjectWorkers(state)[task.ProjectID], task, state.Runs[run.ID]); reason != "" {
		e.launchIssue(run, &HoldError{Kind: "deferred", Reason: reason})
		return
	}
	head, err := integrationHead(ctx, project)
	if err != nil {
		e.launchIssue(run, &HoldError{Kind: "setup", Reason: err.Error()})
		return
	}
	if run.Base == "" {
		run.Base = head
	}
	for _, result := range run.Prerequisites {
		if result.Integration != "" {
			if _, err := gitText(ctx, project.Path, "merge-base", "--is-ancestor", result.Integration, run.Base); err != nil {
				e.launchIssue(run, &HoldError{Kind: "setup", Reason: "The integration branch must contain the accepted change from " + result.TaskID})
				return
			}
		}
	}
	if err := e.store.Change(ctx, func(current *State) error {
		current.Runs[run.ID].Base = run.Base
		return nil
	}); err != nil {
		return
	}
	if err := prepareWorktree(ctx, project, run); err != nil {
		e.launchIssue(run, &HoldError{Kind: "setup", Reason: err.Error()})
		return
	}
	if err := e.store.Change(ctx, func(current *State) error {
		if current.Projects[task.ProjectID].Paused {
			return &HoldError{Kind: "deferred", Reason: projectPausedReason}
		}
		current.Runs[run.ID].Phase, current.Runs[run.ID].Updated = phaseStarting, nowMillis()
		return nil
	}); err != nil {
		e.launchIssue(run, err)
		return
	}
	launch := Launch{RunID: run.ID, Token: run.Token, Title: run.Spec.ID + " " + run.Spec.Title,
		Directory: run.Worktree, Prompt: workerPrompt(run, project) + prerequisitePrompt(run.Prerequisites), project: &project}
	provider := e.providers[run.Agent]
	if provider == nil {
		e.launchIssue(run, &HoldError{Kind: "subscription", Reason: "The task's agent is unavailable"})
		return
	}
	codex, nativeCodex := provider.(*Codex)
	if nativeCodex {
		launch.Prompt = workerTurnMarker(&run) + "\n\n" + launch.Prompt
		launch.beforeTurn = func() error {
			return e.store.Change(ctx, func(state *State) error {
				if err := authorizeWorker(*state, run); err != nil {
					return err
				}
				stored := state.Runs[run.ID]
				stored.StartRequested, stored.Updated = true, nowMillis()
				return nil
			})
		}
	}
	startAuthorized := false
	bind := func(session Session) error {
		err := e.store.Change(ctx, func(state *State) error {
			stored, task := state.Runs[run.ID], state.Tasks[run.TaskKey]
			if stored == nil || task == nil || task.RunID != run.ID {
				return &HoldError{Kind: "deferred", Reason: "The task's launch claim has changed"}
			}
			if !nativeCodex && !startAuthorized {
				if err := authorizeWorker(*state, run); err != nil {
					return err
				}
				stored.StartRequested = true
			}
			if (startAuthorized || nativeCodex) && session.Agent == CodexAgent && session.ID != "" && session.ID == stored.SessionID &&
				stored.Phase != phaseStarting {
				// A turn notification already updated the bound session.
				return nil
			}
			stored.Updated = nowMillis()
			if session.ID == "" {
				return nil
			}
			if stored.SessionID != "" && stored.SessionID != session.ID {
				previousKey := sessionKey(session.Agent, stored.SessionID)
				previous := state.Sessions[previousKey]
				// An inventory poll can identify the full native session before Claude returns its short job ID.
				if session.Agent == ClaudeAgent && session.Token != "" && previous != nil && previous.Token == session.Token {
					return nil
				}
				delete(state.Sessions, previousKey)
			}
			if session.Agent == CodexAgent && session.Owned && run.SessionID == "" && stored.Usage == nil {
				stored.Usage = &RunUsage{Partial: stored.TokensUsed > 0}
			}
			stored.SessionID = session.ID
			key := sessionKey(session.Agent, session.ID)
			if previous := state.Sessions[key]; previous != nil && session.ActivityEvents == nil {
				session.ActivityEvents = previous.ActivityEvents
			}
			session.activeTime.runID = stored.ID
			state.Sessions[key] = &session
			if session.Status == SessionActive {
				stored.Phase, task.Status, task.Reason, task.ReviewKind = phaseActive, InProgress, "", ""
			}
			return nil
		})
		if err == nil {
			startAuthorized = true
		}
		return err
	}
	if run.Agent == CodexAgent && run.SessionID != "" {
		session := Session{Agent: run.Agent, ID: run.SessionID, CWD: run.Worktree, Title: launch.Title, Launcher: "codex-app-server", Owned: true, Managed: true, Status: SessionUnknown, Updated: nowMillis()}
		if nativeCodex {
			session.TurnID, err = codex.replyTurn(ctx, session, Reply{Text: launch.Prompt, project: &project, beforeTurn: launch.beforeTurn})
		} else if err = bind(session); err == nil {
			err = provider.Reply(ctx, session, Reply{Text: launch.Prompt, project: &project})
		}
		if err == nil {
			session.Status, session.Updated = SessionActive, nowMillis()
			if nativeCodex {
				session.activeTime.at = session.Updated
			}
			err = bind(session)
		}
	} else {
		err = provider.Start(ctx, launch, bind)
	}
	if err != nil && ctx.Err() == nil {
		e.launchIssue(run, err)
	}
}

func authorizeWorker(state State, run Run) error {
	stored, task := state.Runs[run.ID], state.Tasks[run.TaskKey]
	_, _, occupied := activeCounts(state)
	if stored == nil || task == nil || task.RunID != run.ID || state.Projects[task.ProjectID] == nil ||
		state.Projects[task.ProjectID].Paused || !state.Providers[run.Agent].Ready ||
		occupied > state.Settings.MaxConcurrent || stored.Phase != phaseStarting || stored.StartRequested ||
		task.Status != TODO || !task.Published || !run.Spec.equal(task.Spec) || len(prerequisites(state, task)) != 0 ||
		!slices.Equal(run.Prerequisites, prerequisiteResults(state, task)) || state.tokenBudgetHold(run.Agent) != "" {
		return &HoldError{Kind: "deferred", Reason: "The task is no longer eligible for automatic dispatch"}
	}
	if reason := projectStartHold(state, countProjectWorkers(state)[task.ProjectID], task, stored); reason != "" {
		return &HoldError{Kind: "deferred", Reason: reason}
	}
	return nil
}

func (e *Engine) launchIssue(run Run, problem error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := e.store.Change(ctx, func(state *State) error {
		task, stored := state.Tasks[run.TaskKey], state.Runs[run.ID]
		if task == nil || stored == nil || task.RunID != run.ID {
			return nil
		}
		if stored.Phase != phasePreparing && stored.Phase != phaseStarting {
			return nil
		}
		stored.Updated = nowMillis()
		var hold *HoldError
		if errors.As(problem, &hold) {
			stored.Phase, stored.StartRequested = phaseSetup, false
			task.Status, task.Reason, task.ReviewKind = TODO, hold.Reason, ""
			if stored.ProjectPauseTurn != "" {
				stored.Phase, task.Status = phasePaused, InProgress
			}
			if hold.Kind == "deferred" {
				task.Reason, task.RetryAt = "", 0
				return nil
			}
			task.RetryAt = nowMillis() + 15000
			if hold.Kind == "trust" {
				task.Status, task.ReviewKind = Review, "trust"
			}
			if hold.Kind == "quota" || hold.Kind == "subscription" {
				state.Providers[stored.Agent] = ProviderHealth{Reason: hold.Reason, HoldUntil: nowMillis() + 45000}
			}
			if stored.Agent == ClaudeAgent && stored.SessionID != "" {
				delete(state.Sessions, sessionKey(stored.Agent, stored.SessionID))
				stored.SessionID = ""
			}
			return nil
		}
		stored.Phase = phaseUncertain
		reason := bounded(problem.Error(), 850)
		if stored.ProjectPauseTurn != "" {
			reason = "Could not confirm resume. Open the recorded session. " + reason
		}
		task.Status, task.Reason, task.ReviewKind = Review, reason, "interrupted"
		return nil
	}); err != nil {
		slog.Warn("persist launch status", "task", run.TaskKey, "error", err)
	}
}

func (e *Engine) Settings(ctx context.Context, value Settings) error {
	if value.MaxConcurrent < 1 {
		return errors.New("Max Concurrent Agents must be a positive whole number")
	}
	if value.TokenLimit != nil && *value.TokenLimit < 0 {
		return errors.New("the token limit must be zero or a positive whole number")
	}
	err := e.store.Change(ctx, func(state *State) error {
		if value.TokenLimit == nil {
			value.TokenLimit = state.Settings.TokenLimit
		} else if value.AllowCodexWorkspaceCredits == nil {
			allowWorkspaceBilling := *value.TokenLimit > 0
			value.AllowCodexWorkspaceCredits = &allowWorkspaceBilling
		}
		if value.AllowCodexWorkspaceCredits == nil {
			value.AllowCodexWorkspaceCredits = state.Settings.AllowCodexWorkspaceCredits
		}
		if value.codexWorkspaceCreditsAllowed() != state.Settings.codexWorkspaceCreditsAllowed() {
			health := state.Providers[CodexAgent]
			if health.HoldUntil < nowMillis() {
				health.Ready, health.Reason = false, "Checking Codex usage settings"
				state.Providers[CodexAgent] = health
			}
		}
		state.Settings = value
		return nil
	})
	e.Signal()
	return err
}

func (e *Engine) Retry(ctx context.Context, key string) error {
	err := e.store.Change(ctx, func(state *State) error {
		task := state.Tasks[key]
		if task == nil || !task.Published || task.Source != "plan" {
			return errors.New("only a published task can be retried")
		}
		run := state.Runs[task.RunID]
		if repair := run.currentRepair(); repair != nil && repair.State == repairQueued {
			task.RetryAt = 0
			return nil
		}
		if run != nil && run.Phase != phaseSetup && !(run.Phase == phaseUncertain && !run.StartRequested && run.SessionID == "") {
			return errors.New("open the existing session to continue this task")
		}
		if run != nil {
			run.Phase = phaseSetup
		}
		task.Status, task.Reason, task.ReviewKind, task.RetryAt = TODO, "", "", 0
		return nil
	})
	e.Signal()
	return err
}

type Board struct {
	State
	ProjectID        string                 `json:"projectId,omitempty"`
	Blocked          map[string]string      `json:"blocked"`
	AutomaticReview  map[string]bool        `json:"automaticReview"`
	ReviewInPlanning map[string]bool        `json:"reviewInPlanning"`
	ReviewerSessions map[string]string      `json:"reviewerSessions"`
	ReviewStage      map[string]string      `json:"reviewStage"`
	ProjectPausing   map[string]string      `json:"projectPausing"`
	Plans            map[string]planSummary `json:"plans"`
	Running          int                    `json:"running"`
	Waiting          int                    `json:"waiting"`
	Available        int                    `json:"available"`
	Ready            int                    `json:"ready"`
	DataDir          string                 `json:"dataDir"`
	WorkspacePath    string                 `json:"workspacePath"`
}

func (e *Engine) Board(ctx context.Context, projectID string) (Board, error) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return Board{}, err
	}
	board := Board{State: state, ProjectID: projectID, Blocked: map[string]string{}, AutomaticReview: map[string]bool{}, DataDir: e.store.dataDir,
		ReviewInPlanning: map[string]bool{}, ReviewerSessions: map[string]string{}, ReviewStage: map[string]string{}, ProjectPausing: map[string]string{}, Plans: map[string]planSummary{},
		WorkspacePath: filepath.Join(e.store.dataDir, workspaceName)}
	var includes func(key, reservedProject string) bool
	if projectID != "" {
		includes = projectActivityFilter(ctx, state, projectID)
	}
	var occupied int
	board.Running, board.Waiting, occupied = countActivity(state, includes)
	board.Available = max(0, state.Settings.MaxConcurrent-occupied)
	if projectID == "" {
		board.Projects = make(map[string]*Project, len(state.Projects))
	}
	board.Tasks = make(map[string]*Task)
	workers := countProjectWorkers(state)
	for id, project := range state.Projects {
		if projectID == "" {
			if project.Completed {
				continue
			}
			board.Projects[id] = project
		}
		if projectID == "" || projectID == id {
			if draft, err := readDraft(state, project); err == nil {
				preview := previewPlan(state, project, draft)
				board.Plans[id] = planSummary{Revision: draft.Revision, PublishedRevision: project.Revision,
					ChangeCount: len(preview.Changes), IssueCount: len(draft.Issues), NeedsReview: preview.NeedsReview,
					Empty: project.Revision == "" && !preview.NeedsReview && len(draft.Tasks) == 0}
			} else if errors.Is(err, os.ErrNotExist) && awaitingFirstPlan(state, project) {
				board.Plans[id] = planSummary{Empty: true}
			}
		}
		if project.Paused && !project.HoldNewStarts && project.coordinationTurn() != nil {
			board.ProjectPausing[id] = "Waiting for the pinned Planning Chat to finish its managed turn"
		}
		if project.Paused && !project.HoldNewStarts && project.ReviewTurn != nil {
			board.ProjectPausing[id] = "Waiting for the reviewer to finish its turn"
		}
	}
	for key, task := range state.Tasks {
		if (projectID != "" && task.ProjectID != projectID) || (!task.Published && task.Source != "imported" && task.Status != InProgress && task.Status != Review) {
			continue
		}
		project := state.Projects[task.ProjectID]
		if projectID == "" && project != nil && project.Completed {
			continue
		}
		board.Tasks[key] = task
		run := state.Runs[task.RunID]
		slots := workers[task.ProjectID]
		manualReview := e.manualReviewWithoutReviewer(state, task, run, project)
		if managedFinishedReview(task, run) && project != nil {
			review := run.currentProjectReview()
			checked := review.canApply() && review.matches(state, task, run) && review.belongsTo(project) &&
				currentTaskDefinition(state, task, run) &&
				(review.Status == projectReviewManual || (review.Status == projectReviewGit && requiresFinishedWorkReview(state, project)))
			board.AutomaticReview[key] = (manualReview == "" && !checked) || pendingLegacyReview(state, project, task, run)
			board.ReviewStage[key], board.ReviewerSessions[key] = finishedReviewStage(state, task, run, project, manualReview)
			if project.reviewForTask(key) != nil || project.Paused {
				board.AutomaticReview[key] = true
			}
		}
		if manualReview != "" {
			board.Blocked[key] = firstNonempty(run.CompletionIssue, manualReview+". The dedicated reviewer is unavailable. Review the original result to approve.")
		} else if reason, openPlanning := projectReviewHold(state, task, run, project); reason != "" {
			board.Blocked[key], board.ReviewInPlanning[key] = reason, openPlanning
		}
		if repair := run.currentRepair(); repair != nil && repair.State != repairFinished &&
			task.Status != Done && task.ReviewKind != "input" {
			board.Blocked[key] = repair.outcome(state, task, run, slots).Reason
			if repair.Failure.Operation == projectReviewOperation {
				board.ReviewStage[key] = "changes"
			}
			if repair.State == repairManual {
				board.ReviewStage[key] = "decision"
			}
			if queuedApprovalRepair(state, task, slots) {
				board.Ready++
			}
		}
		if task.ReviewKind == "input" {
			board.ReviewStage[key] = "decision"
		}
		if readyForApproval(task) && run != nil && run.Imported {
			session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
			board.Blocked[key] = "Check the latest result from the original session"
			if session == nil || session.Status == SessionUnknown {
				board.Blocked[key] = "The original session status is unknown. Open the session to check its result."
			}
		}
		if managedFinishedReview(task, run) && board.Blocked[key] == "" && project != nil && !project.Paused {
			session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
			switch {
			case run.CompletionIssue != "":
				board.Blocked[key] = run.CompletionIssue
			case session == nil || session.Status == SessionUnknown:
				board.Blocked[key] = "The original session status is unknown. Open the session to check its result."
			case !currentPrerequisites(state, task, run):
				board.Blocked[key] = firstNonempty(task.Spec.Hold, "The accepted prerequisites changed. Open the original session to check the result against the current plan.")
			case state.tokenBudgetHold(CodexAgent) != "":
				board.Blocked[key] = state.tokenBudgetHold(CodexAgent)
			case !e.finishedReviewProviderAvailable(state):
				board.Blocked[key] = firstNonempty(state.Providers[CodexAgent].Reason, "Waiting for Codex reviewer availability")
			case !state.Providers[run.Agent].Ready:
				board.Blocked[key] = firstNonempty(state.Providers[run.Agent].Reason, "Waiting for the original agent to be available")
			case projectLimitHold(projectAgentLimit(state, project.ID), slots.inUse) != "":
				board.Blocked[key] = projectLimitHold(projectAgentLimit(state, project.ID), slots.inUse)
			case board.Available == 0:
				board.Blocked[key] = "Waiting for a reviewer slot"
			case project.ReviewTurn != nil:
				board.Blocked[key] = "Waiting for the project's reviewer to finish the current check"
			default:
				board.Blocked[key] = "Ready for the reviewer"
			}
		}
		if project != nil && project.Paused && !project.HoldNewStarts && task.Status != Done && (run == nil || !run.Imported) {
			if activity := projectPauseActivity(state, run); activity != "" {
				// The lane carries the overall state. Keep the turn-specific reason on its own card.
				if shown := board.ProjectPausing[project.ID]; shown == "" || activity < shown {
					board.ProjectPausing[project.ID] = activity
				}
				board.Blocked[key] = strings.Join(nonempty(projectPausedReason, activity, board.Blocked[key]), " · ")
			} else if task.ReviewKind != "input" && board.Blocked[key] == "" {
				board.Blocked[key] = projectPausedReason
			} else if managedFinishedReview(task, run) && board.ReviewStage[key] == "decision" &&
				project.reviewForTask(key) == nil && !board.ReviewInPlanning[key] {
				board.Blocked[key] += " · " + projectPausedReason
			}
		} else if run != nil && run.Phase == phasePaused && task.ReviewKind != "input" && board.Blocked[key] == "" {
			reason := pausedWorkerHold(state, task, run, slots)
			if reason == "" && board.Available == 0 {
				reason = "Ready · waiting for a slot"
			}
			board.Blocked[key] = firstNonempty(reason, "Ready · waiting to resume the original session")
		} else if run != nil && run.Phase == phaseActive && run.ProjectPauseTurn != "" {
			board.Blocked[key] = projectPauseActivity(state, run)
		}
		if task.Status == TODO {
			limitHold := projectStartHold(state, slots, task, run)
			if taskReady(state, task) && limitHold == "" {
				board.Ready++
			}
			agent := ""
			if project != nil {
				agent = chosenAgent(project, task)
			}
			blockedBy := prerequisites(state, task)
			budgetHold := state.tokenBudgetHold(agent)
			switch {
			case task.Spec.Hold != "":
				board.Blocked[key] = task.Spec.Hold
			case len(blockedBy) > 0:
				board.Blocked[key] = "Waiting for " + strings.Join(blockedBy, ", ")
			case project != nil && project.Paused:
				board.Blocked[key] = projectPausedReason
			case agent != "" && budgetHold != "":
				board.Blocked[key] = budgetHold
			case project != nil && limitHold != "":
				board.Blocked[key] = limitHold
			case task.Reason != "":
				board.Blocked[key] = task.Reason
			case agent != "" && !state.Providers[agent].Ready:
				board.Blocked[key] = firstNonempty(state.Providers[agent].Reason, "Checking agent sign-in")
			case needsAssignment(state, task):
				board.Blocked[key] = assignmentHold(state, task, board.Available)
			case board.Available == 0:
				board.Blocked[key] = "Ready · waiting for a slot"
			default:
				board.Blocked[key] = "Ready"
			}
		}
	}
	for _, run := range board.Runs {
		task := board.Tasks[run.TaskKey]
		if task == nil {
			continue
		}
		if task.Status == Done || task.Status == TODO || task.WorkTimeSince != run.WorkTimeSince {
			for _, log := range run.ActiveTime {
				log.applyApprovalEvidenceToBoard()
			}
		}
		for _, history := range run.ActiveTimeHistory {
			for _, log := range history {
				log.applyApprovalEvidenceToBoard()
			}
		}
	}
	return board, nil
}

type acceptance struct {
	Approve          bool   `json:"approve"`
	RunID            string `json:"runId"`
	RunUpdated       *int64 `json:"runUpdated"`
	ResultID         string `json:"resultId"`
	VerificationOnly bool   `json:"verificationOnly"`
	Commit           string `json:"commit"`
	Deliverable      string `json:"deliverable"`
	Handoff          string `json:"handoff"`
	projectReviewID  string
	projectReviewer  string
}

func readyForApproval(task *Task) bool {
	return task != nil && task.Status == Review && (task.ReviewKind == "final" || task.ReviewKind == "interrupted")
}

func (e *Engine) accept(ctx context.Context, key string, review acceptance) error {
	e.approvalMu.Lock()
	defer e.approvalMu.Unlock()
	state, err := e.store.Read(ctx)
	if err != nil {
		return err
	}
	task := state.Tasks[key]
	if review.Approve && review.RunID != "" && task != nil && task.Status == Done && task.RunID == review.RunID {
		return nil
	}
	var run *Run
	if task != nil {
		run = state.Runs[task.RunID]
		if run != nil {
			if session := state.Sessions[sessionKey(run.Agent, run.SessionID)]; session != nil && session.Input.pending() {
				return errors.New("answer or cancel the pending question before approving")
			}
		}
		if repair := run.currentRepair(); review.Approve && repair != nil && (review.RunID == "" || review.RunID == run.ID) {
			if repair.State != repairFinished && (review.RunUpdated == nil ||
				*review.RunUpdated == repair.ReviewUpdated || *review.RunUpdated == run.Updated) {
				return repair.outcome(state, task, run, countProjectWorkers(state)[task.ProjectID])
			}
			if review.RunUpdated == nil {
				return errors.New("review the corrected run before approving")
			}
		}
	}
	if !readyForApproval(task) {
		return errors.New("the task must be ready for final review")
	}
	if (review.RunID != "" && review.RunID != task.RunID) ||
		(review.RunUpdated != nil && (run == nil || *review.RunUpdated != run.Updated)) {
		return errors.New("the run changed while you were reviewing it; review the current run")
	}
	if run == nil && review.Handoff != "" {
		return errors.New("there is no recorded run for this handoff")
	}
	project := state.Projects[task.ProjectID]
	automatic := review.projectReviewID != ""
	if project != nil && project.Paused && (automatic || (review.Approve && managedFinishedReview(task, run) && run.currentProjectReview().canApply())) {
		return errProjectPaused
	}
	proof, err := e.approvalProjectReview(ctx, state, task, run, project, review)
	if err != nil {
		return err
	}
	manualWithoutReviewer := review.Approve && !automatic && proof == nil &&
		e.manualReviewWithoutReviewer(state, task, run, project) != ""
	var observedWorker *Session
	if proof != nil || manualWithoutReviewer {
		observedWorker = state.Sessions[sessionKey(run.Agent, run.SessionID)]
	}
	var workerResponse, manualTargetBranch string
	if manualWithoutReviewer {
		workerResponse, err = e.workerCompletion(ctx, run, *observedWorker)
		if err != nil {
			return err
		}
		manualTargetBranch = integrationBranch(ctx, *project)
	}
	deliverable := strings.TrimSpace(review.Deliverable)
	var accepted string
	var applyIntegration func() error
	var verifiedIntegration *verifiedReviewIntegration
	if proof != nil && strings.TrimSpace(review.Handoff) == "" {
		review.Handoff = firstNonempty(proof.Report.Handoff, proof.Report.Summary)
	}
	if review.Approve {
		if run != nil {
			session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
			if session != nil && (session.Status == SessionActive || session.Status == SessionWaiting) {
				return errors.New("finish the active turn and answer any pending requests before approving")
			}
		}
		switch {
		case run != nil && run.Imported:
			accepted, deliverable, err = e.approveImported(ctx, state, task, run, review)
		case hasTaskWorktree(run):
			if project == nil {
				return errors.New("the project's integration branch is unavailable")
			}
			accepted, err = reviewedCommit(ctx, *project, run)
			if proof != nil && (err != nil || accepted != proof.Commit) {
				return changedProjectResult("The worker checkout changed before integration. Review the current result.")
			}
			if err == nil {
				switch {
				case proof != nil && accepted != "":
					accepted = proof.Report.Commit
					verifiedIntegration, err = prepareVerifiedReviewIntegration(ctx, *project, proof, run.Base)
					if err != nil {
						err = &integrationFailure{err}
					}
				case accepted != "":
					var requiredParent string
					if manualWithoutReviewer {
						requiredParent = run.Base
					}
					applyIntegration, err = prepareReviewIntegration(ctx, *project, accepted, requiredParent, true)
					if err != nil {
						err = &integrationFailure{err}
					}
				case proof != nil && proof.Dedicated:
					deliverable = strings.TrimSpace(proof.Report.Deliverable)
				case run.currentRepair() != nil && run.currentRepair().Failure.Kind != "verification":
					return errors.New("the repaired task needs a commit before it can be approved")
				case manualWithoutReviewer:
					report, err := readCompletion(workerResponse)
					if err == nil {
						err = report.validate(run, accepted)
					}
					if err != nil {
						return fmt.Errorf("verify the deliverable in the original session before approving: %w", err)
					}
					deliverable = strings.TrimSpace(report.Deliverable)
				default:
					deliverable = firstNonempty(strings.TrimSpace(review.Handoff), "Approved session result")
				}
			}
		default:
			deliverable = firstNonempty(strings.TrimSpace(review.Handoff), "Approved session result")
			_, err = verifyIntegration(ctx, project, run, "", deliverable)
		}
	} else {
		accepted, err = verifyIntegration(ctx, project, run, strings.TrimSpace(review.Commit), deliverable)
	}
	if err != nil {
		var failure *approvalFailure
		if errors.As(err, &failure) {
			return e.acceptanceRepair(ctx, *project, task, run, review, failure)
		}
		return err
	}
	if proof != nil {
		if err := checkProjectReviewCommit(ctx, *project, run, proof); err != nil {
			_ = e.updateProjectReview(ctx, run.ID, proof.ID, projectReviewStale, err.Error())
			return err
		}
		if err := e.checkProjectReviewWorker(ctx, state, run, proof); err != nil {
			return err
		}
		if automatic {
			if err := e.checkProjectReviewPlanning(ctx, state, proof); err != nil {
				return err
			}
		}
	}
	if manualWithoutReviewer {
		currentResponse, err := e.workerCompletion(ctx, run, *observedWorker)
		if err != nil {
			return err
		}
		if currentResponse != workerResponse {
			return errors.New("the worker result changed during approval")
		}
	}
	if automatic {
		// Native RPC can deliver events that write to the store. Read the live
		// reviewer before the transaction, which checks the stored pin and policy.
		if err := e.checkProjectReviewer(ctx, project); err != nil {
			return err
		}
	}
	// Save the authorization and handoff before Git can update the target. A
	// restarted runner can then settle the card against that exact commit.
	integrating := verifiedIntegration != nil
	var journal *integrationJournal
	save := func(state *State, authorize bool) error {
		current := state.Tasks[key]
		if current == nil || current.Status != Review || current.RunID != task.RunID ||
			current.ReviewKind != task.ReviewKind || current.ProjectID != task.ProjectID {
			return errors.New("the task changed while you were reviewing it")
		}
		currentProject := state.Projects[current.ProjectID]
		if currentProject != nil && currentProject.Paused && (automatic || (review.Approve && managedFinishedReview(current, run))) {
			return errProjectPaused
		}
		if accepted != "" || automatic {
			if currentProject == nil || currentProject.IntegrationBranch != project.IntegrationBranch {
				return errors.New("the integration branch changed while you were reviewing the task")
			}
		}
		if run != nil {
			stored := state.Runs[run.ID]
			if stored == nil || stored.Phase != run.Phase || stored.Updated != run.Updated {
				return errors.New("the session changed while you were reviewing it")
			}
			latest := state.Sessions[sessionKey(stored.Agent, stored.SessionID)]
			if latest != nil && latest.Input.pending() {
				return errors.New("answer or cancel the pending question before approving")
			}
			if review.Approve && latest != nil && (latest.Status == SessionActive || latest.Status == SessionWaiting) {
				return errors.New("finish the active turn and answer any pending requests before approving")
			}
			if proof != nil || manualWithoutReviewer {
				if latest == nil || !finishedSession(*latest) {
					return errors.New("finish the worker turn and answer its pending requests before accepting")
				}
				if observedWorker == nil || latest.Updated != observedWorker.Updated || latest.TurnID != observedWorker.TurnID {
					return errCompletionChanged
				}
			}
			if manualWithoutReviewer {
				if stored.SessionID != run.SessionID || e.manualReviewWithoutReviewer(*state, current, stored, currentProject) == "" ||
					integrationBranch(ctx, *currentProject) != manualTargetBranch {
					return errors.New("the review policy, task, session, or integration branch changed during approval")
				}
				if commit, err := reviewedCommit(ctx, *currentProject, stored); err != nil || commit != accepted {
					return changedProjectResult("The worker checkout changed during approval. Review the current result.")
				}
			}
			if proof != nil {
				currentProof := stored.currentProjectReview()
				if currentProof == nil || currentProof.ID != proof.ID || currentProof.Status != proof.Status ||
					!currentProof.matches(*state, current, stored) || !currentTaskDefinition(*state, current, stored) || !proof.belongsTo(currentProject) {
					return changedProjectResult("The project-agent review changed during approval")
				}
				if pendingLegacyReview(*state, currentProject, current, stored) {
					return errors.New("answer the pending request in the pinned Planning Chat before approving")
				}
				if automatic && (requiresFinishedWorkReview(*state, currentProject) ||
					currentProject.CodexApprovalReviewer != review.projectReviewer || currentProject.PlanningSession != project.PlanningSession ||
					currentProject.PlanningAgent != project.PlanningAgent) {
					return errCompletionChanged
				}
				if err := checkProjectReviewCommit(ctx, *currentProject, stored, proof); err != nil {
					return err
				}
			}
			if (proof != nil || manualWithoutReviewer) && accepted == "" {
				if _, err := integratedCommit(ctx, *currentProject, run.Base); err != nil {
					return &integrationFailure{fmt.Errorf("the verified starting commit is no longer on the integration branch: %w", err)}
				}
			}
			if codex, ok := e.providers[CodexAgent].(*Codex); ok && (proof != nil || manualWithoutReviewer) {
				if (run.Agent == CodexAgent && codex.completionPending(run.SessionID)) ||
					(automatic && codex.completionPending(proof.SessionID)) {
					return errCompletionChanged
				}
			}
			if automatic && stored.ReviewDraft != nil && strings.TrimSpace(*stored.ReviewDraft) != "" {
				review.Handoff = *stored.ReviewDraft
			}
			if integrating {
				intent := stored.ReviewIntegration
				if authorize && intent.matches(proof) && (intent.Target != verifiedIntegration.target || intent.Checkout != verifiedIntegration.checkout) {
					target := firstNonempty(intent.Target, proof.TargetCommit, stored.Base)
					applied, err := e.reconcileReviewIntegration(ctx, *currentProject, intent, target)
					if err != nil {
						return &integrationFailure{err}
					}
					if !applied {
						intent.Target, intent.Checkout = verifiedIntegration.target, verifiedIntegration.checkout
					}
				}
				if !intent.matches(proof) || (authorize && !automatic && !intent.UserApproved) {
					if !authorize {
						return errCompletionChanged
					}
					intent = &reviewIntegration{ReviewID: proof.ID, Branch: proof.TargetBranch, Commit: accepted,
						Handoff: review.Handoff, UserApproved: !automatic,
						Target: verifiedIntegration.target, Checkout: verifiedIntegration.checkout}
					stored.ReviewIntegration = intent
				}
				review.Handoff = intent.Handoff
				if authorize {
					return nil
				}
				journal = e.integrationJournal(intent)
				target := firstNonempty(intent.Target, proof.TargetCommit, stored.Base)
				applied, err := e.reconcileReviewIntegration(ctx, *currentProject, intent, target)
				if err != nil {
					return &integrationFailure{err}
				}
				if !applied {
					if err := verifiedIntegration.apply(journal); err != nil {
						return &integrationFailure{err}
					}
				}
			}
			if applyIntegration != nil {
				if err := applyIntegration(); err != nil {
					return &integrationFailure{err}
				}
			}
		}
		var checked *projectReview
		if proof != nil {
			checked = state.Runs[run.ID].currentProjectReview()
		}
		recordAcceptedResult(current, state.Runs[task.RunID], checked, accepted, deliverable, review.Handoff)
		return nil
	}
	if integrating {
		if err := e.store.Change(ctx, func(state *State) error { return save(state, true) }); err != nil {
			return err
		}
	}
	err = e.store.Change(ctx, func(state *State) error { return save(state, false) })
	if err == nil && journal != nil {
		if err := journal.discard(); err != nil {
			slog.Warn("remove completed Git integration journal", "task", task.Key, "error", err)
		}
	}
	var failure *approvalFailure
	if errors.As(err, &failure) {
		return e.acceptanceRepair(ctx, *project, task, run, review, failure)
	}
	if err == nil && proof != nil && proof.Dedicated {
		removeReviewCheckout(project.Path, e.reviewDirectory(proof.ID))
	}
	e.Signal()
	return err
}

func (e *Engine) acceptanceRepair(ctx context.Context, project Project, task *Task, run *Run, review acceptance, failure *approvalFailure) error {
	var draft *string
	if review.projectReviewID == "" {
		draft = &review.Handoff
	}
	if proof := run.currentProjectReview(); proof != nil && managedFinishedReview(task, run) && (review.projectReviewID == proof.ID ||
		((proof.Status == projectReviewManual || proof.Status == projectReviewGit) && proof.RunUpdated == run.Updated)) {
		failure.ProjectReviewID = proof.ID
	}
	return e.queueApprovalRepair(ctx, project, task, run, draft, failure, review.projectReviewID != "")
}

func runForTask(state State, key string) (*Task, *Run, error) {
	task := state.Tasks[key]
	if task == nil || state.Runs[task.RunID] == nil {
		return nil, nil, errors.New("this task has no recorded run")
	}
	return task, state.Runs[task.RunID], nil
}

func sessionForRun(state State, run *Run) (Session, error) {
	if run.SessionID == "" {
		return Session{}, fmt.Errorf("the %s session has not started", run.Agent)
	}
	if session := state.Sessions[sessionKey(run.Agent, run.SessionID)]; session != nil {
		return *session, nil
	}
	return Session{ID: run.SessionID, Agent: run.Agent, CWD: run.Worktree, Status: SessionUnknown, Managed: !run.Imported}, nil
}
