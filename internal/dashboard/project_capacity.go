// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import "fmt"

type projectWorkerSlots struct {
	inUse    int // Active workers and starts already reserved for dispatch.
	assigned int // Planning Chat claims that are ready and waiting to start.
}

func projectAgentLimit(state State, id string) int {
	if project := state.Projects[id]; project != nil {
		return project.AgentLimit.value(state.ProjectAgentLimitDefault)
	}
	return 0
}

func workerStartReserved(run *Run) bool {
	return run != nil && (run.Phase == phasePreparing || run.Phase == phaseStarting || run.Phase == phaseRepairStarting)
}

func assignedWorker(state State, task *Task, run *Run) bool {
	return run != nil && run.Phase == phaseSetup && run.Assignment != "" &&
		taskReady(state, task) && reusableClaim(state, task, run)
}

func countProjectWorkers(state State) map[string]projectWorkerSlots {
	counts := make(map[string]projectWorkerSlots)
	for _, task := range state.Tasks {
		run := state.Runs[task.RunID]
		if run == nil || run.Imported || run.Phase == phaseDone || projectAgentLimit(state, task.ProjectID) == 0 {
			continue
		}
		session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
		repair := run.currentRepair()
		slots := counts[task.ProjectID]
		switch {
		case session != nil && (session.Status == SessionActive || session.Status == SessionWaiting),
			workerStartReserved(run),
			run.Phase == phaseActive && run.ProjectPauseTurn != "",
			repair != nil && repair.State == repairSending:
			slots.inUse++
		case assignedWorker(state, task, run):
			slots.assigned++
		}
		counts[task.ProjectID] = slots
	}
	for id, project := range state.Projects {
		if projectAgentLimit(state, id) == 0 {
			continue
		}
		slots := counts[id]
		if project.ReviewTurn != nil {
			slots.inUse++
		}
		for _, waiting := range project.WaitingReviews {
			if session := state.Sessions[sessionKey(CodexAgent, waiting.Turn.SessionID)]; session != nil && session.taskStatus() == SessionActive {
				slots.inUse++
			}
		}
		counts[id] = slots
	}
	return counts
}

func projectLimitHold(limit, used int) string {
	if limit > 0 && used >= limit {
		return fmt.Sprintf("Project agent limit reached (%d of %d slots in use)", used, limit)
	}
	return ""
}

func projectStartHold(state State, slots projectWorkerSlots, task *Task, run *Run) string {
	limit := projectAgentLimit(state, task.ProjectID)
	if limit == 0 || (run != nil && run.Imported) {
		return ""
	}
	if workerStartReserved(run) {
		return projectLimitHold(limit, slots.inUse-1)
	}
	if assignedWorker(state, task, run) {
		// An existing claim can start when there is room for it, even if a
		// lowered limit means some other assigned workers will have to wait.
		return projectLimitHold(limit, slots.inUse)
	}
	return projectLimitHold(limit, slots.inUse+slots.assigned)
}
