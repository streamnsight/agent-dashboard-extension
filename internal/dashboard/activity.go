// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import "context"

func activeCounts(state State) (running, waiting, occupied int) {
	return countActivity(state, nil)
}

// The scope applies to the displayed activity. Slot occupancy is runner-wide.
func countActivity(state State, includes func(key, reservedProject string) bool) (running, waiting, occupied int) {
	// A waiting session counts as activity even when it does not hold a slot.
	counted := map[string]bool{}
	for key, session := range state.Sessions {
		status := session.taskStatus()
		if status != SessionActive && status != SessionWaiting {
			continue
		}
		active := status == SessionActive
		counted[key] = active
		if active {
			occupied++
		}
		if includes == nil || includes(key, "") {
			if active {
				running++
			} else {
				waiting++
			}
		}
	}
	reserve := func(key, projectID string, showActive bool) {
		holdsSlot, seen := counted[key]
		if holdsSlot {
			return
		}
		counted[key] = true
		occupied++
		if showActive && !seen && (includes == nil || includes(key, projectID)) {
			running++
		}
	}
	for _, task := range state.Tasks {
		run := state.Runs[task.RunID]
		if run == nil {
			continue
		}
		key := sessionKey(run.Agent, run.SessionID)
		session := state.Sessions[key]
		confirmingPause := run.Phase == phaseActive && run.ProjectPauseTurn != "" &&
			(session == nil || session.taskStatus() == SessionUnknown)
		repair := run.currentRepair()
		repairStarting := run.Phase == phaseRepairStarting || (repair != nil && repair.State == repairSending && run.Phase != phaseDone)
		if workerStartReserved(run) || confirmingPause || repairStarting {
			if run.SessionID == "" {
				key = "run:" + run.ID
			}
			reserve(key, task.ProjectID, !repairStarting)
		}
	}
	for _, project := range state.Projects {
		if turn := project.coordinationTurn(); turn != nil {
			// Retain the coordinator's slot while a native request can
			// resume its turn without a separate dispatch.
			reserve(sessionKey(CodexAgent, turn.SessionID), project.ID, true)
		}
		if turn := project.reviewCodexTurn(); turn != nil {
			key := "review:" + turn.ID
			if turn.SessionID != "" {
				key = sessionKey(CodexAgent, turn.SessionID)
			}
			reserve(key, project.ID, true)
		}
	}
	return running, waiting, occupied
}

func projectActivityFilter(ctx context.Context, state State, projectID string) func(string, string) bool {
	pinned := map[string]string{}
	for _, project := range state.Projects {
		if project.PlanningSession != "" {
			pinned[sessionKey(project.PlanningAgent, project.PlanningSession)] = project.ID
		}
		if turn := project.reviewCodexTurn(); turn != nil && turn.SessionID != "" {
			pinned[sessionKey(CodexAgent, turn.SessionID)] = project.ID
		}
		for _, waiting := range project.WaitingReviews {
			pinned[sessionKey(CodexAgent, waiting.Turn.SessionID)] = project.ID
		}
	}
	bySession := map[string]*Task{}
	for _, task := range state.Tasks {
		run := state.Runs[task.RunID]
		if run == nil || run.SessionID == "" || (run.Imported && task.Source == "plan" && run.Phase == phaseDone) {
			continue
		}
		key := sessionKey(run.Agent, run.SessionID)
		for _, review := range run.ProjectReviews {
			if review.Dedicated && review.SessionID != "" {
				pinned[sessionKey(CodexAgent, review.SessionID)] = task.ProjectID
			}
		}
		if matched := bySession[key]; matched != nil {
			previous := state.Runs[matched.RunID]
			// Discovery prefers a managed run, then a current linked plan task.
			switch {
			case previous.Imported != run.Imported:
				if run.Imported {
					continue
				}
			case matched.Source != task.Source:
				if task.Source != "plan" {
					continue
				}
			case previous.Created > run.Created || (previous.Created == run.Created && matched.Key < task.Key):
				continue
			}
		}
		bySession[key] = task
	}
	match := projectMatcher(ctx, state)
	byDirectory := map[string]*Project{}
	return func(key, reservedProject string) bool {
		if reservedProject != "" {
			return reservedProject == projectID
		}
		if owner := pinned[key]; owner != "" {
			return owner == projectID
		}
		if task := bySession[key]; task != nil {
			return task.ProjectID == projectID
		}
		session := state.Sessions[key]
		if session == nil || session.CWD == "" {
			return false
		}
		if _, checked := byDirectory[session.CWD]; !checked {
			byDirectory[session.CWD] = match(session.CWD)
		}
		return byDirectory[session.CWD] != nil && byDirectory[session.CWD].ID == projectID
	}
}
