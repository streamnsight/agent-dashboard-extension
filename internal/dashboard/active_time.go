// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

const (
	workerTime   = "worker"
	repairTime   = "repair"
	reviewerTime = "reviewer"
)

type activeInterval struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

type activeTimeLog struct {
	Intervals    []activeInterval `json:"intervals,omitempty"`
	Open         *activeInterval  `json:"open,omitempty"`
	Incomplete   bool             `json:"incomplete,omitempty"`
	Session      string           `json:"session,omitempty"`
	Turn         string           `json:"turn,omitempty"`
	Observed     int64            `json:"observed,omitempty"`
	StartAfter   int64            `json:"startAfter,omitempty"`
	AwaitingHook bool             `json:"awaitingHook,omitempty"`
}

// An observation belongs to a single store update. Updated on a Session can
// also reflect metadata, so it is only a timing boundary for saved hooks.
type activeTimeObservation struct {
	at, start, end int64
	missingBefore  int64
	status         string
	runID          string
	hookEvent      string
}

func (log *activeTimeLog) close(end int64) {
	interval := *log.Open
	interval.End = max(interval.Start, end)
	log.Intervals = append(log.Intervals, interval)
	log.Open = nil
	log.StartAfter, log.AwaitingHook = 0, false
}

func (log *activeTimeLog) loseConfirmation() {
	log.close(log.Open.End)
	log.Incomplete = true
}

func (log *activeTimeLog) useSavedStart(obs activeTimeObservation) {
	// An earlier observation may have ended a span of this same turn for a
	// wait or an interruption. Its boundary still applies when the start arrives late.
	if obs.start > log.StartAfter && obs.start <= obs.at {
		log.Open.Start = obs.start
	}
}

func (run *Run) timeLog(role string) *activeTimeLog {
	if run.ActiveTime == nil {
		run.ActiveTime = make(map[string]*activeTimeLog)
	}
	if run.ActiveTime[role] == nil {
		run.ActiveTime[role] = &activeTimeLog{}
	}
	return run.ActiveTime[role]
}

func (run *Run) observeActiveTime(role string, session *Session, eligible bool) {
	log := run.ActiveTime[role]
	if session == nil {
		if log != nil && log.Open != nil {
			log.loseConfirmation()
		}
		return
	}
	obs := session.activeTime
	key, status := sessionKey(session.Agent, session.ID), firstNonempty(obs.status, session.taskStatus())
	if status == SessionActive && session.turnFinished(session.TurnID) {
		// A thread-status notification can precede the next turn's identity.
		status = SessionUnknown
	}
	active := eligible && status == SessionActive
	if log == nil {
		if !active || obs.at == 0 {
			return
		}
		log = run.timeLog(role)
	}
	if obs.at != 0 && obs.at < log.Observed {
		return
	}
	if log.Open != nil {
		staleTurn := log.Turn != "" && session.TurnID != "" && log.Turn != session.TurnID
		newHookTurn := obs.at > log.Observed && obs.hookEvent == "UserPromptSubmit"
		hookContinuityLost := log.AwaitingHook && obs.at > log.Observed && obs.hookEvent == ""
		switch {
		case log.Session != key || obs.missingBefore >= log.Observed || status == SessionUnknown || staleTurn || newHookTurn || hookContinuityLost:
			log.loseConfirmation()
		case status != SessionActive && obs.at != 0:
			log.useSavedStart(obs)
			end := obs.at
			if obs.end > 0 && obs.end <= end {
				end = obs.end
			}
			log.close(end)
			log.Observed = obs.at
		case !eligible:
			log.loseConfirmation()
		}
	}
	if !active || obs.at == 0 || obs.missingBefore != 0 {
		return
	}
	if log.Open == nil {
		if obs.at == log.Observed {
			return
		}
		log.Open = &activeInterval{Start: obs.at}
		log.StartAfter = log.Observed
	}
	if obs.at > log.Observed {
		log.AwaitingHook = false
	}
	log.useSavedStart(obs)
	log.Open.End = obs.at
	log.Session, log.Turn = key, session.TurnID
	log.Observed = obs.at
}

func repairIsWorking(run *Run, session *Session) bool {
	repair := run.currentRepair()
	if repair == nil || session == nil || (repair.WorkerTurn != "" && repair.WorkerTurn == session.TurnID) {
		return false
	}
	switch repair.State {
	case repairSent, repairManual:
		return run.Phase == phaseActive
	case repairSending:
		return run.Phase == phaseActive || (run.Phase == phaseRepairStarting && session.TurnID != "")
	}
	return false
}

// Attribute observations in the same transaction that updates the card and
// session. A reviewer can keep working while the original worker resumes.
func (state *State) recordActiveTime() {
	reviewers := make(map[string]string)
	for _, project := range state.Projects {
		add := func(ticket *finishedReviewTurn) {
			if ticket == nil || ticket.Turn.SessionID == "" ||
				(ticket.Turn.Phase != coordinationSending && ticket.Turn.Phase != coordinationSubmitted) {
				return
			}
			task, run := state.Tasks[ticket.TaskKey], state.Runs[ticket.Result.RunID]
			if task != nil && run != nil && task.ProjectID == project.ID && run.TaskKey == task.Key {
				reviewers[run.ID] = sessionKey(CodexAgent, ticket.Turn.SessionID)
			}
		}
		add(project.ReviewTurn)
		for _, ticket := range project.WaitingReviews {
			add(ticket)
		}
	}
	currentSessions := make(map[string]bool)
	for _, task := range state.Tasks {
		if run := state.Runs[task.RunID]; run != nil && run.SessionID != "" {
			currentSessions[sessionKey(run.Agent, run.SessionID)] = true
		}
	}
	for _, run := range state.Runs {
		task := state.Tasks[run.TaskKey]
		key := sessionKey(run.Agent, run.SessionID)
		session := state.Sessions[key]
		if session != nil && session.activeTime.runID != "" && session.activeTime.runID != run.ID {
			// Discovery can attach the same chat to several cards over time.
			// Its observation belongs to the attempt selected for this turn.
			session = nil
		}
		owned := task != nil && (task.RunID == run.ID || (!run.Imported && !currentSessions[key] && len(run.ActiveTime) > 0))
		repairing := owned && repairIsWorking(run, session)
		run.observeActiveTime(workerTime, session, owned && run.Phase == phaseActive && !repairing)
		run.observeActiveTime(repairTime, session, repairing)
		reviewKey := reviewers[run.ID]
		lookup := reviewKey
		if log := run.ActiveTime[reviewerTime]; lookup == "" && log != nil {
			lookup = log.Session
		}
		run.observeActiveTime(reviewerTime, state.Sessions[lookup], reviewKey != "")
	}
}

func (state *State) restoreActiveTime() {
	for _, run := range state.Runs {
		for _, log := range run.ActiveTime {
			if log.Open != nil {
				session := state.Sessions[log.Session]
				if session != nil && session.FromHook && session.Updated == log.Observed && session.taskStatus() == SessionActive {
					// Hooks can save the rest of this turn while the runner is offline.
					log.AwaitingHook = true
				} else {
					log.loseConfirmation()
				}
			}
		}
		if run.ActiveTime[workerTime] == nil && run.SessionID != "" {
			switch run.Phase {
			case phaseActive, phaseWaiting, phasePaused, phaseReview, phaseRepairStarting, phaseDone, phaseUncertain:
				run.timeLog(workerTime).Incomplete = true
			}
		}
		if run.ActiveTime[repairTime] == nil {
			for _, repair := range run.ApprovalRepairs {
				if repair.NativeTurn != "" {
					run.timeLog(repairTime).Incomplete = true
					break
				}
			}
		}
		if run.ActiveTime[reviewerTime] == nil {
			for _, review := range run.ProjectReviews {
				if review.NativeTurn != "" {
					run.timeLog(reviewerTime).Incomplete = true
					break
				}
			}
		}
	}
}
