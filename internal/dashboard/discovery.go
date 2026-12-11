// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"agentdashboard/internal/runnerplatform"
)

const discoveryWindow = 10 * time.Minute

func (e *Engine) applySnapshot(ctx context.Context, snapshot providerSnapshot) error {
	state, err := e.store.Read(ctx)
	if err != nil {
		return err
	}
	if snapshot.agent == ClaudeAgent {
		snapshot.sessions = resolveClaudeJobIDs(snapshot.sessions, state.Sessions)
	}
	projectIDs := map[string]string{}
	match := projectMatcher(ctx, state)
	for _, session := range snapshot.sessions {
		if session.CWD == "" || (!isCurrent(session) && state.Sessions[sessionKey(session.Agent, session.ID)] == nil) {
			continue
		}
		if _, known := projectIDs[session.CWD]; !known {
			projectIDs[session.CWD] = ""
			if project := match(session.CWD); project != nil {
				projectIDs[session.CWD] = project.ID
			}
		}
	}
	return e.store.Change(ctx, func(state *State) error {
		if snapshot.health.Reason != "" || snapshot.health.Ready || snapshot.health.Version != "" {
			if state.Providers[snapshot.agent].HoldUntil < nowMillis() {
				state.Providers[snapshot.agent] = snapshot.health
			}
		}
		seen := map[string]bool{}
		for _, observed := range snapshot.sessions {
			key := sessionKey(observed.Agent, observed.ID)
			seen[key] = true
			previous := state.Sessions[key]
			session, current := mergeObservation(observed, previous)
			timing := observed.activeTime
			savedHookTime := timing.hasSavedHookTime()
			// Session.Updated can lag a live poll that already measured more work.
			var measuredThrough int64
			if previous != nil && savedHookTime {
				measuredThrough = state.latestTimingObservation(key)
				if timing.hookEvent == "UserPromptSubmit" && timing.at <= measuredThrough && observed.TaskID != "" {
					associated, err := associateDelayedPrompt(state, *previous, projectIDs[observed.CWD], observed.TaskID, timing.at)
					if err != nil {
						return err
					}
					if associated {
						continue
					}
				}
			}
			if !current || (savedHookTime && measuredThrough > timing.at) {
				if timing.hasSavedNativeTime() || savedHookTime {
					if timing.isSavedHookStart() && observed.TaskID != "" {
						timing.taskKey = projectTaskKey(projectIDs[observed.CWD], observed.TaskID)
					}
					timing.timestampsOnly = true
					previous.activeTime = timing
				}
				continue
			}
			if session.FromHook && session.activeTime.hookEvent == "" {
				session.activeTime = activeTimeObservation{at: session.Updated}
			} else if session.activeTime.at == 0 {
				session.activeTime.at = nowMillis()
			}
			if err := recordObservation(state, session, projectIDs[session.CWD]); err != nil {
				return err
			}
		}
		if snapshot.started != 0 {
			for key, session := range state.Sessions {
				if session.Agent == snapshot.agent && !seen[key] && !(session.FromHook && fresh(session.Updated)) {
					session.activeTime.missingBefore = snapshot.started
				}
			}
		}
		if snapshot.err == nil {
			if snapshot.agent == ClaudeAgent {
				for _, job := range snapshot.tracked {
					if job.Launcher != "claude-background" {
						continue
					}
					key := sessionKey(ClaudeAgent, job.ID)
					session := state.Sessions[key]
					// Only the job known when the poll started can be marked absent.
					if session != nil && session.Launcher == job.Launcher && session.Token == job.Token && session.Updated == job.Updated {
						session.AgentViewMissing = !seen[key]
					}
				}
			}
			for _, task := range state.Tasks {
				run := state.Runs[task.RunID]
				if run == nil || run.Agent != snapshot.agent || run.Phase == phaseDone || seen[sessionKey(run.Agent, run.SessionID)] {
					continue
				}
				session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
				if session != nil && session.Input.pending() {
					continue
				}
				restored := restoreAcceptedImport(state, task, run)
				if session != nil && session.FromHook && fresh(session.Updated) {
					continue
				}
				if restored {
					if session != nil && (session.Status == SessionActive || session.Status == SessionWaiting) {
						session.Status = SessionUnknown
					}
					continue
				}
				if nowMillis()-run.Updated < 45000 {
					continue
				}
				switch run.Phase {
				case phasePreparing, phaseStarting:
					if !run.StartRequested {
						run.Phase, task.Status, task.Reason = phaseSetup, TODO, ""
						continue
					}
					fallthrough
				case phaseActive, phaseWaiting:
					if run.ProjectPauseTurn != "" && run.Phase == phaseActive {
						continue
					}
					run.Phase, run.Updated = phaseUncertain, nowMillis()
					task.Status, task.ReviewKind, task.Reason = Review, "interrupted", "Session status is unknown. Open the recorded session to inspect it."
					if session := state.Sessions[sessionKey(run.Agent, run.SessionID)]; session != nil {
						session.Status = SessionUnknown
					}
				}
			}
			for key, session := range state.Sessions {
				if session.Agent != snapshot.agent || seen[key] {
					continue
				}
				session.QuotaLimited = false
				if snapshot.agent == ClaudeAgent {
					// Agent View includes every live process. A saved session can outlast its PID.
					session.PID = 0
				}
				if session.FromHook && !fresh(session.Updated) && (session.Status == SessionActive || session.Status == SessionWaiting) {
					session.Status = SessionUnknown
				}
			}
			// Planning chats have no task run to reconcile when they leave Agent View.
			if snapshot.agent == ClaudeAgent {
				for _, project := range state.Projects {
					if project.PlanningAgent != ClaudeAgent {
						continue
					}
					key := sessionKey(ClaudeAgent, project.PlanningSession)
					if session := state.Sessions[key]; session != nil && !seen[key] && (session.Status == SessionActive || session.Status == SessionWaiting) {
						session.Status = SessionUnknown
					}
				}
			}
		}
		if health := state.Providers[ClaudeAgent]; snapshot.agent == ClaudeAgent && health.Ready {
			for _, session := range state.Sessions {
				if session.Agent == ClaudeAgent && session.Managed && session.QuotaLimited {
					health.Ready, health.Reason = false, claudeUsageLimitReason
					state.Providers[ClaudeAgent] = health
					break
				}
			}
		}
		return nil
	})
}

func resolveClaudeJobIDs(observations []Session, known map[string]*Session) []Session {
	type jobKey struct{ token, directory string }
	ids := map[jobKey]string{}
	for _, job := range known {
		if job.Agent != ClaudeAgent || job.Launcher != "claude-background" || job.Token == "" ||
			!filepath.IsAbs(job.CWD) || !claudeSessionUUID.MatchString(job.ID) {
			continue
		}
		key := jobKey{job.Token, filepath.Clean(job.CWD)}
		if previous, exists := ids[key]; exists && previous != job.ID {
			ids[key] = "" // The token does not identify a unique UUID in this directory.
		} else {
			ids[key] = job.ID
		}
	}

	resolved := slices.Clone(observations)
	for i, job := range resolved {
		if job.Agent != ClaudeAgent || job.Launcher != "claude-background" || job.Token == "" || job.ID != job.Token ||
			!filepath.IsAbs(job.CWD) || claudeSessionUUID.MatchString(job.ID) {
			continue
		}
		if id := ids[jobKey{job.Token, filepath.Clean(job.CWD)}]; id != "" {
			resolved[i].ID = id
		}
	}
	return resolved
}

func mergeObservation(session Session, previous *Session) (Session, bool) {
	if previous == nil {
		return session, true
	}
	session.Title = firstNonempty(session.Title, previous.Title)
	session.CWD = firstNonempty(session.CWD, previous.CWD)
	session.Token = firstNonempty(session.Token, previous.Token)
	session.Launcher = firstNonempty(session.Launcher, previous.Launcher)
	session.Managed, session.Owned = session.Managed || previous.Managed, session.Owned || previous.Owned
	session.ClaudePlanningGuide = session.ClaudePlanningGuide || previous.ClaudePlanningGuide || previous.Launcher == "claude-new"
	if previous.FromHook && !session.FromHook && session.Status == SessionUnknown && fresh(previous.Updated) {
		session.FromHook, session.Status, session.Reason, session.Updated = true, previous.Status, previous.Reason, previous.Updated
	}
	if session.Updated < previous.Updated &&
		(previous.Owned || (session.FromHook && (previous.FromHook || session.activeTime.isSavedHookEnd()))) {
		return *previous, false
	}
	if previous.Owned && previous.Managed && previous.supersededTurn(session.TurnID) {
		return *previous, false
	}
	if previous.ActivityEvents != nil {
		// Preserve events recorded after the inventory took its copy of the session.
		finished := session.turnFinished(session.TurnID)
		session.ActivityEvents = previous.ActivityEvents
		if finished && !session.turnFinished(session.TurnID) {
			session.rememberActivityEvent(session.TurnID, "")
		}
	}
	return session, true
}

func fresh(updated int64) bool {
	return updated > 0 && nowMillis()-updated < discoveryWindow.Milliseconds()
}

func isCurrent(session Session) bool {
	return session.Status == SessionActive || session.Status == SessionWaiting ||
		(session.Status == SessionUnknown && fresh(session.Updated))
}

func associateDelayedPrompt(state *State, current Session, projectID, taskID string, at int64) (bool, error) {
	if !current.acceptsCodexHooks() || projectID == "" {
		return false, nil
	}
	for _, project := range state.Projects {
		if (project.PlanningAgent == current.Agent && project.PlanningSession == current.ID) || project.ownsReviewer(current.ID) {
			return false, nil
		}
	}
	key := sessionKey(current.Agent, current.ID)
	task := state.Tasks[projectTaskKey(projectID, taskID)]
	outside := state.Tasks["external:"+key]
	if task == nil || task.Source != "plan" || outside == nil || at < task.WorkTimeSince {
		return false, nil
	}
	linked, discovered := state.Runs[task.RunID], state.Runs[outside.RunID]
	if linked == nil || !linked.Imported || linked.SessionID != current.ID || linked.Agent != current.Agent ||
		!linked.Spec.equal(task.Spec) || at <= linked.AcceptedAt || discovered == nil || !discovered.Imported ||
		discovered.SessionID != current.ID || discovered.Agent != current.Agent || discovered.Phase == phaseDone {
		return false, nil
	}
	log := discovered.ActiveTime[workerTime]
	if log == nil || log.Session != key || log.Turn != "" || log.Observed != state.latestTimingObservation(key) {
		return false, nil
	}
	timing, ok := log.takeMarkedPrompt(at, current.taskStatus() == SessionActive)
	if !ok {
		return false, nil
	}
	// The prompt identifies the follow-up. Keep the latest status for that chat.
	if linked.Phase == phaseDone {
		var err error
		linked, err = newImportedFollowUp(state, task, linked)
		if err != nil {
			return false, err
		}
	}
	linked.timeLog(workerTime).addMarkedPrompt(key, timing)
	current.activeTime = activeTimeObservation{timestampsOnly: true}
	if err := observeRun(state, task, linked, current, projectID, true); err != nil {
		return false, err
	}
	if discovered.Phase == phaseActive || discovered.Phase == phaseWaiting {
		updateRunFromSession(state, outside, discovered, Session{Status: SessionDone})
	}
	return true, nil
}

func recordObservation(state *State, session Session, projectID string) error {
	key := sessionKey(session.Agent, session.ID)
	if session.ID == "" {
		return nil
	}
	taskID := session.TaskID
	session.TaskID = ""
	for _, project := range state.Projects {
		if setup := project.PendingCodexPlanning; setup != nil && session.Agent == CodexAgent && session.ID == setup.Session.ID {
			return nil
		}
		if session.Agent == CodexAgent && project.ownsReviewer(session.ID) {
			session.Managed, session.Owned = true, true
			state.Sessions[key] = &session
			return nil
		}
		if project.PlanningAgent == session.Agent && project.PlanningSession == session.ID {
			state.Sessions[key] = &session
			return nil
		}
	}
	live := session.Status == SessionActive || session.Status == SessionWaiting
	var associated, linked, standalone *Task
	var linkedRun *Run
	completedPlan := false
	chatIntake := false
	for _, task := range state.Tasks {
		chatIntake = chatIntake || (session.Agent == CodexAgent && task.Spec.OriginSession == session.ID)
		run := state.Runs[task.RunID]
		if run == nil || run.Agent != session.Agent {
			continue
		}
		matchedByID := run.SessionID == session.ID || (run.SessionID != "" && run.Agent == ClaudeAgent && run.SessionID == session.Token)
		sameCheckout := !run.Imported && run.Worktree != "" && session.CWD != "" &&
			inside(run.Worktree, session.CWD) && inside(session.CWD, run.Worktree)
		matchedByCheckout := session.Agent != ClaudeAgent && sameCheckout && run.SessionID == "" && run.Phase == phaseStarting
		unboundClaudeJob := run.SessionID == "" || run.SessionID == run.Token
		matchedClaudeLaunch := session.Agent == ClaudeAgent && unboundClaudeJob && sameCheckout && run.StartRequested &&
			session.Launcher == "claude-background" && strings.HasPrefix(session.Title, claudeRunNamePrefix(run.ID))
		if !matchedByID && !matchedByCheckout && !matchedClaudeLaunch {
			continue
		}
		if !run.Imported {
			return observeRun(state, task, run, session, projectID, false)
		}
		if task.Source != "plan" {
			standalone = task
			continue
		}
		if taskID != "" && taskID == task.Spec.ID && (projectID == "" || projectID == task.ProjectID) &&
			run.Spec.equal(task.Spec) && (run.Phase != phaseDone || live) {
			associated = task
			continue
		}
		if restoreAcceptedImport(state, task, run) || run.Phase == phaseDone {
			completedPlan = true
			continue
		}
		if linkedRun == nil || run.Created > linkedRun.Created || (run.Created == linkedRun.Created && task.Key < linked.Key) {
			linked, linkedRun = task, run
		}
	}
	if associated != nil {
		return observeRun(state, associated, state.Runs[associated.RunID], session, projectID, true)
	}
	if linked != nil {
		return observeRun(state, linked, linkedRun, session, projectID, false)
	}
	if standalone != nil {
		return observeRun(state, standalone, state.Runs[standalone.RunID], session, projectID, false)
	}
	if chatIntake || (completedPlan && !live) {
		state.Sessions[key] = &session
		return nil
	}
	if (state.Sessions[key] != nil && state.Sessions[key].Owned) || session.Managed || !isCurrent(session) || strings.TrimSpace(session.Title) == "" {
		if state.Sessions[key] != nil {
			state.Sessions[key] = &session
		}
		return nil
	}
	var task *Task
	if projectID != "" && taskID != "" {
		candidate := state.Tasks[projectTaskKey(projectID, taskID)]
		if candidate != nil && candidate.Status == TODO && candidate.RunID == "" && candidate.Published &&
			session.activeTime.at >= candidate.WorkTimeSince && len(prerequisites(*state, candidate)) == 0 {
			task = candidate
			for _, run := range state.Runs {
				if run.TaskKey == task.Key && run.Agent == session.Agent && run.SessionID == session.ID {
					// A prior attempt's session cannot claim the new definition automatically.
					task = nil
					break
				}
			}
		}
	}
	explicit := task != nil
	if task == nil {
		id := "LOCAL-" + strings.ToUpper(revisionOf([]byte(key))[:8])
		task = &Task{Key: "external:" + key, ProjectID: projectID, Source: "imported", Created: nowMillis(),
			Spec: TaskSpec{ID: id, Title: bounded(session.Title, 160), Description: "Discovered in " + agentLabel(session.Agent)}}
		state.Tasks[task.Key] = task
	}
	id, err := newID()
	if err != nil {
		return err
	}
	run := &Run{ID: id, TaskKey: task.Key, SessionID: session.ID, Worktree: session.CWD, Agent: session.Agent,
		Spec: task.Spec, Revision: task.Revision, Imported: true, ExplicitAssociation: explicit, Created: nowMillis(), Updated: nowMillis(),
		WorkTimeSince: task.WorkTimeSince}
	session.activeTime.runID = id
	state.Runs[id], state.Sessions[key], task.RunID = run, &session, id
	updateRunFromSession(state, task, run, session)
	return nil
}

func newImportedFollowUp(state *State, task *Task, previous *Run) (*Run, error) {
	id, err := newID()
	if err != nil {
		return nil, err
	}
	run := &Run{ID: id, TaskKey: task.Key, Spec: task.Spec, Revision: task.Revision, Agent: previous.Agent,
		SessionID: previous.SessionID, Worktree: previous.Worktree, Imported: true, Created: nowMillis(), WorkTimeSince: task.WorkTimeSince}
	resetTask(task)
	state.Runs[id], task.RunID = run, id
	return run, nil
}

func observeRun(state *State, task *Task, run *Run, session Session, projectID string, explicit bool) error {
	key := sessionKey(session.Agent, session.ID)
	previous := state.Sessions[key]
	if run.Agent == CodexAgent && !run.Imported && run.WorkTimeSince > 0 {
		timing := session.activeTime
		turn := firstNonempty(timing.nativeTurn, timing.waitTurn, session.TurnID)
		status := session.taskStatus()
		// Inventory can report an active thread before it identifies the new turn.
		finished := task.Status == TODO && status == SessionActive && session.turnFinished(turn)
		prior := run.priorWorkTimeTurn(key, turn, timing)
		// A new retry turn needs a start receipt, a saved boundary, or saved
		// turn order that ties it to work already recorded in this cycle.
		unconfirmed := status != SessionUnknown && status != SessionIdle && run.needsRetryTurnTime(task, previous, turn, timing)
		if finished || prior || unconfirmed {
			if previous != nil {
				if finished || prior {
					previous.rememberObservedTurn(turn)
				}
				if unconfirmed && !prior && status == SessionWaiting {
					// Keep the wait boundary while the turn's cycle is uncertain.
					previous.rememberWaitBoundary(timing.at, turn)
				}
				if timing.hasSavedNativeTime() {
					timing.timestampsOnly = true
					previous.activeTime = timing
				}
			}
			return nil
		}
	}
	if run.canRecoverSavedFollowUps(task, previous) || (previous != nil && task.Status == TODO && task.WorkTimeSince == run.WorkTimeSince &&
		run.Phase == phaseStarting && run.StartRequested) {
		run.recordCompletedFollowUps(key, previous, &session)
	}
	if run.Imported && task.Source == "imported" && task.ProjectID == "" {
		task.ProjectID = projectID
	}
	if run.Imported && run.Phase == phaseDone && (session.Status == SessionActive || (explicit && session.Status == SessionWaiting)) {
		var err error
		run, err = newImportedFollowUp(state, task, run)
		if err != nil {
			return err
		}
	}
	if explicit {
		run.ExplicitAssociation = true
	}
	session.Managed = !run.Imported
	session.Owned = !run.Imported && session.Agent == CodexAgent
	if run.SessionID != session.ID {
		previousKey := sessionKey(run.Agent, run.SessionID)
		if run.Agent == ClaudeAgent && run.SessionID != "" && run.SessionID == session.Token {
			// Agent View now supplies the full ID for the job already timed.
			for _, log := range run.ActiveTime {
				if log.Session == previousKey {
					log.Session = key
				}
			}
		}
		delete(state.Sessions, previousKey)
		run.SessionID = session.ID
	}
	if run.ProjectPauseTurn != "" && (run.Phase == phasePaused || run.Phase == phaseStarting) &&
		(session.TurnID == run.ProjectPauseTurn || session.TurnID == "") && session.Status == SessionActive {
		// A poll that began before the interruption can race its completion.
		if previous := state.Sessions[key]; previous != nil && previous.TurnInterrupted && previous.TurnID == run.ProjectPauseTurn {
			return nil
		}
	}
	session.activeTime.runID = run.ID
	state.Sessions[key] = &session
	updateRunFromSession(state, task, run, session)
	return nil
}

func restoreAcceptedImport(state *State, task *Task, run *Run) bool {
	if task.Source != "plan" || (task.Status != InProgress && task.Status != Review) || !run.Imported ||
		run.ExplicitAssociation || run.AcceptedAt != 0 || run.Phase == phaseDone || run.SessionID == "" || !run.Spec.equal(task.Spec) {
		return false
	}
	var accepted *Run
	for _, previous := range state.Runs {
		if previous.TaskKey != task.Key || !previous.Imported || previous.Agent != run.Agent || previous.SessionID != run.SessionID ||
			previous.Phase != phaseDone || previous.AcceptedAt == 0 || previous.AcceptedAt > run.Created || !previous.Spec.equal(task.Spec) {
			continue
		}
		if accepted == nil || previous.AcceptedAt > accepted.AcceptedAt || (previous.AcceptedAt == accepted.AcceptedAt && previous.ID < accepted.ID) {
			accepted = previous
		}
	}
	if accepted == nil {
		return false
	}
	// Restore the card and keep the later run in its history.
	resetTask(task)
	task.Status, task.RunID = Done, accepted.ID
	task.Integration, task.Deliverable = accepted.Integration, accepted.Deliverable
	return true
}

func updateRunFromSession(state *State, task *Task, run *Run, session Session) {
	if run.Phase == phaseDone || run.Phase == phaseRepairStarting {
		return
	}
	repair := run.currentRepair()
	observed := session.taskStatus()
	if run.ProjectPauseTurn != "" {
		if session.TurnID != "" && session.TurnID != run.ProjectPauseTurn {
			run.ProjectPauseTurn = ""
		} else {
			switch run.Phase {
			case phasePaused:
				return
			case phaseStarting:
				// Only a different native turn can confirm delivery of a resume.
				if run.StartRequested && nowMillis()-run.Updated >= 45000 {
					run.Phase, run.Updated = phaseUncertain, nowMillis()
					task.Status, task.ReviewKind, task.Reason = Review, "interrupted", "Could not confirm resume. Open the recorded session."
				}
				return
			case phaseUncertain:
				return
			}
			if observed == SessionFailed && session.TurnInterrupted && session.TurnID == run.ProjectPauseTurn {
				run.Phase, run.Updated, run.StartRequested = phasePaused, max(nowMillis(), run.Updated+1), false
				task.Status, task.ReviewKind, task.Reason, task.RetryAt = InProgress, "", "", 0
				return
			}
			if observed == SessionUnknown {
				return
			}
			if session.TurnID == run.ProjectPauseTurn && (observed == SessionDone || observed == SessionFailed) {
				run.ProjectPauseTurn = ""
			}
		}
	}
	if repair != nil && (observed == SessionDone || observed == SessionIdle || observed == SessionFailed) {
		if repair.State == repairSent && repair.NativeTurn != "" && (session.TurnID == "" || session.TurnID == repair.WorkerTurn) {
			return // A poll of the result being repaired cannot complete the repair turn.
		}
		if repair.State == repairSent || (repair.State == repairManual &&
			(run.Phase == phaseActive || run.Phase == phaseWaiting || session.Updated > repair.SessionUpdated)) {
			repair.State = repairFinished
			run.Updated = max(nowMillis(), run.Updated+1)
		}
	}
	if repair != nil && (repair.State == repairQueued || repair.State == repairSending || repair.State == repairManual) &&
		observed != SessionActive && observed != SessionWaiting {
		run.Phase, task.Status, task.ReviewKind, task.Reason = phaseReview, repair.lane(), "repair", repair.Failure.Message
		return
	}
	phase, status, kind, reason := run.Phase, task.Status, task.ReviewKind, task.Reason
	switch observed {
	case SessionActive:
		phase, status, kind, reason = phaseActive, InProgress, "", ""
	case SessionWaiting:
		phase, status, kind, reason = phaseWaiting, Review, "input", firstNonempty(session.Reason, "Waiting for human input")
		if session.Input.pending() && session.Status != SessionWaiting {
			reason = "Waiting for human input · " + bounded(session.Input.Question, 650)
		}
	case SessionDone, SessionIdle:
		if run.Phase == phasePreparing || run.Phase == phaseSetup {
			return
		}
		if run.Phase == phaseStarting && !(session.Status == SessionDone &&
			(run.Agent == ClaudeAgent || (run.StartRequested && session.TurnID != ""))) {
			if nowMillis()-run.Updated < 45000 {
				return
			}
			phase, status, kind, reason = phaseUncertain, Review, "interrupted", "The launch could not be confirmed. Open the recorded session."
		} else {
			phase, status, kind, reason = phaseReview, Review, "final", "Ready for validation"
		}
	case SessionFailed:
		if run.Phase == phasePreparing || (run.Phase == phaseStarting && nowMillis()-run.Updated < 5000) {
			return
		}
		if quotaMessage(session.Reason) {
			reason = agentLabel(run.Agent) + " reported a subscription usage limit"
			if run.Phase != phaseSetup && run.Phase != phaseUncertain {
				state.Providers[run.Agent] = ProviderHealth{Reason: reason, HoldUntil: nowMillis() + 45000}
			}
			if session.Agent == CodexAgent && !run.Imported && repair == nil {
				phase, status, kind = phaseSetup, TODO, ""
				break
			}
		}
		phase, status, kind, reason = phaseUncertain, Review, "interrupted", firstNonempty(session.Reason, "Session stopped before validation")
	case SessionUnknown:
		if run.Phase == "" || ((run.Phase == phaseActive || run.Phase == phaseStarting || run.Phase == phaseWaiting) && nowMillis()-run.Updated >= 45000) {
			phase, status, kind, reason = phaseUncertain, Review, "interrupted", "Status unknown. Open the available session history to review it."
		}
	}
	if run.Phase != phase || task.Status != status || task.ReviewKind != kind || task.Reason != reason {
		if phase == phaseActive || phase == phaseWaiting {
			run.CompletionIssue = ""
		}
		run.Updated, run.Phase = max(nowMillis(), run.Updated+1), phase
		task.Status, task.ReviewKind, task.Reason = status, kind, reason
	}
}

func agentLabel(agent string) string {
	if agent == ClaudeAgent {
		return "Claude Code"
	}
	return "Codex"
}

type HookEvent struct {
	Event     string `json:"hook_event_name"`
	SessionID string `json:"session_id"`
	CWD       string `json:"cwd"`
	Prompt    string `json:"prompt"`
	TaskID    string `json:"task_id"`
	Timestamp int64  `json:"dashboard_timestamp"`
}

func SaveHook(dataDir string, input []byte) error {
	var event HookEvent
	if err := json.Unmarshal(input, &event); err != nil {
		return err
	}
	if event.SessionID == "" || !validHook(event.Event) {
		return nil
	}
	event.Prompt = bounded(event.Prompt, 300)
	event.Timestamp = nowMillis()
	inbox := filepath.Join(dataDir, "hooks", "inbox")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		return err
	}
	id, err := newID()
	if err != nil {
		return err
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return replaceFile(filepath.Join(inbox, fmt.Sprintf("%013d-%s.json", event.Timestamp, id)), payload)
}

func validHook(event string) bool {
	switch event {
	case "SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PermissionRequest", "Stop", "SessionEnd":
		return true
	default:
		return false
	}
}

func (session *Session) acceptsCodexHooks() bool {
	return session.Agent == CodexAgent && !session.Owned
}

func (e *Engine) readHooks(ctx context.Context) {
	root := filepath.Join(e.store.dataDir, "hooks", "inbox")
	files, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		path := filepath.Join(root, file.Name())
		bytes, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var hook HookEvent
		if err := json.Unmarshal(bytes, &hook); err != nil || hook.SessionID == "" {
			_ = os.Remove(path)
			continue
		}
		state, err := e.store.Read(ctx)
		if err != nil {
			return
		}
		session := Session{Agent: CodexAgent}
		if observed := state.Sessions[sessionKey(CodexAgent, hook.SessionID)]; observed != nil {
			session = *observed
		}
		timing := activeTimeObservation{at: hook.Timestamp, hookEvent: hook.Event}
		if !session.acceptsCodexHooks() || (session.FromHook && session.Updated > hook.Timestamp && !timing.hasSavedHookTime()) {
			_ = os.Remove(path)
			continue
		}
		session.ID, session.CWD = hook.SessionID, firstNonempty(hook.CWD, session.CWD)
		session.Updated, session.Title, session.FromHook = hook.Timestamp, firstNonempty(session.Title, hook.Prompt), true
		session.activeTime = timing
		session.Launcher = firstNonempty(session.Launcher, "codex-cli")
		session.TaskID = strings.TrimSpace(hook.TaskID)
		if prompt, marked := strings.CutPrefix(hook.Prompt, "Dashboard task "); session.TaskID == "" && hook.Event == "UserPromptSubmit" && marked {
			if fields := strings.Fields(prompt); len(fields) > 0 {
				session.TaskID = fields[0]
			}
		}
		switch hook.Event {
		case "Stop", "SessionEnd":
			session.Status = SessionDone
		case "PermissionRequest":
			session.Status, session.Reason = SessionWaiting, "Waiting for permission in the original Codex session"
		case "UserPromptSubmit", "PreToolUse", "PostToolUse":
			session.Status, session.Reason = SessionActive, ""
		default:
			session.Status = SessionUnknown
		}
		if err := e.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}, err: errors.New("hook observation")}); err != nil {
			return
		}
		_ = os.Remove(path)
	}
}

func DiscoveryConfig(binary, data string) map[string]any {
	command := runnerplatform.HookCommand(binary, data)
	hooks := map[string][]any{}
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PermissionRequest", "Stop", "SessionEnd"} {
		hooks[event] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 3}}}}
	}
	return map[string]any{"hooks": hooks}
}
