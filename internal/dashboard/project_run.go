// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"
)

const projectPausedReason = "Project paused"

var (
	errProjectPaused    = errors.New(projectPausedReason)
	errProjectCompleted = errors.New("use Adopt Existing Project to restore this completed project")
)

func (e *Engine) SetProjectPaused(ctx context.Context, id string, paused bool) error {
	err := e.store.Change(ctx, func(state *State) error {
		project := state.Projects[id]
		if project == nil {
			return errors.New("project is unavailable")
		}
		if !paused && project.Completed {
			return errProjectCompleted
		}
		project.setPaused(paused)
		return nil
	})
	if err == nil {
		if !paused {
			e.reviewWorkRequested.Store(true)
		}
		e.Signal()
	}
	return err
}

func (e *Engine) SetProjectCompleted(ctx context.Context, id string, completed bool) (Project, error) {
	var updated Project
	err := e.store.Change(ctx, func(state *State) error {
		project := state.Projects[id]
		if project == nil {
			return errors.New("project is unavailable")
		}
		if project.Completed != completed {
			project.setPaused(true)
			project.Completed = completed
		}
		updated = *project
		return nil
	})
	if err == nil {
		e.Signal()
	}
	return updated, err
}

func (p *Project) setPaused(paused bool) {
	p.HoldNewStarts = false
	if paused {
		p.holdStarts()
		return
	}
	p.Paused = false
}

func (p *Project) holdStarts() {
	p.Paused = true
	turn := p.coordinationTurn()
	if turn == nil {
		return
	}
	if turn.Phase == coordinationReserved {
		p.Coordination.Turn = nil
		return
	}
	forgetUnclaimedAssignments(p.Coordination, turn)
}

func workerTurnMarker(run *Run) string { return "Agent Dashboard worker " + run.ID }

func (e *Engine) restoreWorkerStarts(ctx context.Context) {
	if err := e.store.Change(ctx, func(state *State) error {
		for _, task := range state.Tasks {
			run := state.Runs[task.RunID]
			if run == nil || run.StartRequested || (run.Phase != phasePreparing && run.Phase != phaseStarting) {
				continue
			}
			run.Phase, task.Reason = phaseSetup, ""
			if run.ProjectPauseTurn != "" {
				run.Phase = phasePaused
			}
		}
		return nil
	}); err != nil {
		slog.Warn("restore unsent worker starts", "error", err)
	}
}

func projectPauseCandidate(state State, task *Task, run *Run) bool {
	project := state.Projects[task.ProjectID]
	if project == nil || !project.Paused || project.HoldNewStarts || run == nil || run.Imported || run.Agent != CodexAgent || run.Phase != phaseActive {
		return false
	}
	session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
	return session != nil && session.Owned && session.Status == SessionActive && !session.Input.pending()
}

func (e *Engine) pauseActiveWorkers(ctx context.Context, state State) {
	codex, ok := e.providers[CodexAgent].(*Codex)
	if !ok {
		return
	}
	var probes sync.WaitGroup
	for _, task := range state.Tasks {
		run := state.Runs[task.RunID]
		if !projectPauseCandidate(state, task, run) {
			continue
		}
		probes.Add(1)
		go func() {
			defer probes.Done()
			probe, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
			if err := codex.pauseWorker(probe, *run, *session); err != nil && ctx.Err() == nil {
				slog.Debug("pause Codex worker", "task", run.TaskKey, "error", err)
			}
		}()
	}
	probes.Wait()
}

func (c *Codex) pauseWorker(ctx context.Context, run Run, session Session) error {
	client, err := c.connected(ctx)
	if err != nil {
		return err
	}
	thread, err := readCodexThread(ctx, client, session.ID, true)
	if err != nil || len(thread.Turns) == 0 || !sameDirectory(run.Worktree, thread.CWD) {
		return err
	}
	turn := thread.Turns[len(thread.Turns)-1]
	observed := c.threadSession(thread, session)
	if turn.ID == "" || turn.Status != "inProgress" || thread.Status.Type != "active" ||
		slices.Contains(thread.Status.Flags, "waitingOnApproval") || slices.Contains(thread.Status.Flags, "waitingOnUserInput") ||
		observed.Status != SessionActive || observed.Input.pending() {
		return nil
	}
	// A worker's session can also contain turns started by the user.
	repair := run.currentRepair()
	if !turnHasPrompt(turn, workerTurnMarker(&run)) && (repair == nil || !turnHasPrompt(turn, repair.marker())) {
		return nil
	}
	authorized := false
	if err := c.store.Change(ctx, func(state *State) error {
		task, current := state.Tasks[run.TaskKey], state.Runs[run.ID]
		if task == nil || task.RunID != run.ID || !projectPauseCandidate(*state, task, current) || current.SessionID != session.ID {
			return nil
		}
		latest := state.Sessions[sessionKey(run.Agent, session.ID)]
		if latest.TurnID == "" || latest.TurnID == turn.ID {
			current.ProjectPauseTurn = turn.ID
			authorized = true
		}
		return nil
	}); err != nil || !authorized {
		return err
	}
	c.eventsMu.Lock()
	entry := c.threadEvents(session.ID)
	pending, _, _ := entry.requestStatus(true)
	if entry.projectStopTurn == turn.ID || pending != "" || (entry.turnID != "" && entry.turnID != turn.ID) {
		c.eventsMu.Unlock()
		return nil
	}
	entry.projectStopTurn = turn.ID
	c.eventsMu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return client.call(ctx, "turn/interrupt", map[string]string{"threadId": session.ID, "turnId": turn.ID}, nil)
}

func pausedWorkerHold(state State, task *Task, run *Run, slots projectWorkerSlots) string {
	project := state.Projects[task.ProjectID]
	switch {
	case project == nil || project.Paused:
		return projectPausedReason
	case state.tokenBudgetHold(run.Agent) != "":
		return state.tokenBudgetHold(run.Agent)
	case !state.Providers[run.Agent].Ready:
		return firstNonempty(state.Providers[run.Agent].Reason, "Checking "+agentLabel(run.Agent)+" availability")
	case !task.Published:
		return "The task is no longer published"
	case task.Spec.Hold != "":
		return task.Spec.Hold
	case len(prerequisites(state, task)) != 0:
		return "Waiting for the task prerequisites"
	case task.RetryAt > nowMillis():
		return task.Reason
	}
	session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
	if session == nil || session.taskStatus() != SessionFailed || !session.TurnInterrupted || session.TurnID != run.ProjectPauseTurn {
		return "Waiting for the original session"
	}
	return projectStartHold(state, slots, task, run)
}

func (e *Engine) resumePausedWorker(ctx context.Context, claim Run) {
	problem := e.sendPausedWorker(ctx, claim)
	if problem == nil || ctx.Err() != nil {
		return
	}
	e.launchIssue(claim, problem)
}

func (e *Engine) sendPausedWorker(ctx context.Context, claim Run) error {
	state, err := e.store.Read(ctx)
	if err != nil {
		return err
	}
	task := state.Tasks[claim.TaskKey]
	run := state.Runs[claim.ID]
	if task == nil || task.RunID != claim.ID || run == nil || run.Phase != phaseStarting {
		return &HoldError{Kind: "deferred", Reason: "The task's resume claim changed"}
	}
	if reason := pausedWorkerHold(state, task, run, countProjectWorkers(state)[task.ProjectID]); reason != "" {
		return &HoldError{Kind: "deferred", Reason: reason}
	}
	project := state.Projects[task.ProjectID]
	session := state.Sessions[sessionKey(claim.Agent, claim.SessionID)]
	branch, err := gitText(ctx, claim.Worktree, "symbolic-ref", "--short", "HEAD")
	if err != nil || branch != claim.Branch || !sameDirectory(session.CWD, claim.Worktree) {
		return &HoldError{Kind: "setup", Reason: "Restore the recorded worktree and branch to resume this task"}
	}
	c := e.providers[CodexAgent].(*Codex)
	reply := Reply{project: project, Text: workerTurnMarker(&claim) + "\n\nContinue the interrupted task in this same worktree and branch. Read the earlier task instructions and inspect the changes already made before continuing."}
	reply.beforeTurn = func() error {
		client, err := c.connected(ctx)
		if err != nil {
			return err
		}
		thread, err := readCodexThread(ctx, client, session.ID, true)
		if err != nil {
			return err
		}
		observed := c.threadSession(thread, *session)
		if !sameDirectory(thread.CWD, claim.Worktree) || observed.TurnID != claim.ProjectPauseTurn ||
			!observed.TurnInterrupted || observed.taskStatus() != SessionFailed {
			return &HoldError{Kind: "session", Reason: "Waiting for the original session to be available"}
		}
		return e.store.Change(ctx, func(state *State) error {
			task, run := state.Tasks[claim.TaskKey], state.Runs[claim.ID]
			_, _, occupied := activeCounts(*state)
			if task == nil || task.RunID != claim.ID || run == nil || run.Phase != phaseStarting || run.StartRequested ||
				run.ProjectPauseTurn != claim.ProjectPauseTurn || run.SessionID != session.ID || occupied > state.Settings.MaxConcurrent {
				return &HoldError{Kind: "deferred", Reason: "Waiting for the original session and a runner slot"}
			}
			if reason := pausedWorkerHold(*state, task, run, countProjectWorkers(*state)[task.ProjectID]); reason != "" {
				return &HoldError{Kind: "deferred", Reason: reason}
			}
			run.StartRequested, run.Updated = true, nowMillis()
			return nil
		})
	}
	return c.Reply(ctx, *session, reply)
}

func projectPauseActivity(state State, run *Run) string {
	if run == nil || run.Imported {
		return ""
	}
	session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
	switch {
	case run.Phase == phasePreparing || run.Phase == phaseStarting || run.Phase == phaseRepairStarting:
		return "Waiting for the worker start to settle"
	case run.Phase == phaseActive && run.ProjectPauseTurn != "" && (session == nil || session.Status != SessionWaiting):
		return "Waiting for Codex to confirm the turn stopped"
	case session != nil && session.Status == SessionActive:
		return agentLabel(run.Agent) + " is finishing its current turn"
	}
	return ""
}
