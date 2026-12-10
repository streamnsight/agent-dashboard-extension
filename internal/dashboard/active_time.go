// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"slices"
	"strings"
)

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
	Intervals    []activeInterval                 `json:"intervals,omitempty"`
	Open         *activeInterval                  `json:"open,omitempty"`
	Incomplete   bool                             `json:"incomplete,omitempty"`
	Session      string                           `json:"session,omitempty"`
	Turn         string                           `json:"turn,omitempty"`
	Observed     int64                            `json:"observed,omitempty"`
	StartAfter   int64                            `json:"startAfter,omitempty"`
	AwaitingHook bool                             `json:"awaitingHook,omitempty"`
	Native       map[string]*nativeTimeBoundaries `json:"native,omitempty"`
	HookActiveAt int64                            `json:"hookActiveAt,omitempty"`
	HookEnds     []hookTimeBoundary               `json:"hookStops,omitempty"`
}

type hookTimeBoundary struct {
	Session  string `json:"session"`
	Index    int    `json:"index"`
	ActiveAt int64  `json:"activeAt"`
}

// The indexes are one-based. The first interval can still be open at the
// next index while a stop recorded at receipt is already in Intervals.
type nativeTimeBoundaries struct {
	Session       string `json:"session"`
	StartInterval int    `json:"startInterval,omitempty"`
	StartAfter    int64  `json:"startAfter,omitempty"`
	EndInterval   int    `json:"endInterval,omitempty"`
	EarlierEnds   []int  `json:"earlierEnds,omitempty"`
	EndAt         int64  `json:"endAt,omitempty"`
}

// An observation belongs to a single store update. Updated on a Session can
// also reflect metadata, so it is only a timing boundary for saved hooks.
type activeTimeObservation struct {
	at, start, end int64
	missingBefore  int64
	status         string
	runID          string
	hookEvent      string
	nativeTurn     string
	waitTurn       string
	timestampsOnly bool
	savedTurns     *map[string]activeInterval // Keep Session comparable.
}

func (obs activeTimeObservation) hasSavedNativeTime() bool {
	return obs.savedTurns != nil || (obs.nativeTurn != "" && (obs.start > 0 || obs.end > 0))
}

func (obs activeTimeObservation) savedNativeEnd(turn string) int64 {
	if turn == "" {
		return 0
	}
	var end int64
	if obs.nativeTurn == turn {
		end = obs.end
	}
	if obs.savedTurns != nil {
		if saved := (*obs.savedTurns)[turn].End; saved > 0 {
			end = saved
		}
	}
	if end <= obs.at {
		return end
	}
	return 0
}

func (obs activeTimeObservation) isSavedHookEnd() bool {
	return obs.at > 0 && (obs.hookEvent == "Stop" || obs.hookEvent == "SessionEnd" || obs.hookEvent == "PermissionRequest")
}

func (session *Session) rememberObservedWait(at int64, turnID string) {
	if session.Agent != CodexAgent || !session.Managed || !session.Owned || session.taskStatus() != SessionWaiting {
		return
	}
	events := session.activityEvents()
	if at == 0 || at < events.LastWaitAt {
		return
	}
	turnID = firstNonempty(turnID, session.TurnID)
	if turnID == "" || session.turnFinished(turnID) {
		turnID = events.LastWaitTurn
		if session.turnFinished(turnID) {
			turnID = ""
		}
	}
	events.LastWaitAt, events.LastWaitTurn = at, turnID
	session.ActivityEvents = &events
}

func (log *activeTimeLog) close(end int64) {
	interval := *log.Open
	interval.End = max(interval.Start, end)
	if log.Turn != "" && strings.HasPrefix(log.Session, CodexAgent+":") {
		// Keep the turn that owned this span, including when a restart or
		// replacement turn forced it to close without a native completion.
		bounds := log.nativeBoundaries(log.Session, log.Turn)
		if bounds.EndInterval > 0 {
			bounds.EarlierEnds = append(bounds.EarlierEnds, bounds.EndInterval)
		}
		bounds.EndInterval = len(log.Intervals) + 1
	}
	if log.HookActiveAt > 0 && log.HookActiveAt < interval.End {
		// A poll can observe the end before the runner drains the saved hook.
		log.HookEnds = append(log.HookEnds, hookTimeBoundary{Session: log.Session, Index: len(log.Intervals), ActiveAt: log.HookActiveAt})
	}
	log.Intervals = append(log.Intervals, interval)
	log.Open = nil
	log.StartAfter, log.AwaitingHook = 0, false
	log.HookActiveAt = 0
}

func (log *activeTimeLog) refineHookEnd(key string, at int64) {
	for i, pending := range log.HookEnds {
		if pending.Session != key || at < pending.ActiveAt {
			continue
		}
		interval := &log.Intervals[pending.Index]
		if at > interval.Start && at <= interval.End {
			interval.End = at
			log.HookEnds = slices.Delete(log.HookEnds, i, i+1)
			return
		}
	}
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

func (log *activeTimeLog) nativeBoundaries(key, turn string) *nativeTimeBoundaries {
	if log.Native == nil {
		log.Native = make(map[string]*nativeTimeBoundaries)
	}
	if bounds := log.Native[turn]; bounds != nil && bounds.Session == key {
		return bounds
	}
	bounds := &nativeTimeBoundaries{Session: key}
	log.Native[turn] = bounds
	return bounds
}

func (log *activeTimeLog) bindTurn(key string, session *Session, native bool) {
	if native && (log.Session != key || log.Turn != session.TurnID) {
		bounds := log.nativeBoundaries(key, session.TurnID)
		if bounds.StartInterval == 0 && bounds.EndInterval == 0 {
			bounds.StartInterval, bounds.StartAfter = len(log.Intervals)+1, log.StartAfter
		}
	}
	if log.Session != key || session.TurnID != "" {
		log.Session, log.Turn = key, session.TurnID
	}
}

func (log *activeTimeLog) refineNativeTime(key string, obs activeTimeObservation) {
	log.refineNativeTurn(key, obs.nativeTurn, obs.at, activeInterval{Start: obs.start, End: obs.end})
	if obs.savedTurns == nil {
		return
	}
	// Look up the turns with pending corrections, even for long transcripts.
	for turn := range log.Native {
		if saved, ok := (*obs.savedTurns)[turn]; ok {
			log.refineNativeTurn(key, turn, obs.at, saved)
		}
	}
}

func (log *activeTimeLog) refineNativeTurn(key, turn string, at int64, saved activeInterval) {
	bounds := log.Native[turn]
	if bounds == nil || bounds.Session != key {
		return
	}
	if bounds.StartInterval > 0 && saved.Start > bounds.StartAfter && saved.Start <= at {
		var interval *activeInterval
		if bounds.StartInterval <= len(log.Intervals) {
			interval = &log.Intervals[bounds.StartInterval-1]
		} else if log.Session == key && log.Turn == turn {
			interval = log.Open
		}
		if interval != nil && saved.Start <= interval.End {
			interval.Start = saved.Start
			if bounds.EndAt > 0 {
				interval.End = max(interval.Start, bounds.EndAt)
			}
			bounds.StartInterval, bounds.StartAfter, bounds.EndAt = 0, 0, 0
		}
	}
	if bounds.EndInterval > 0 && saved.End > 0 && saved.End <= at {
		// A saved completion can shorten any span of this turn without
		// filling a wait or extending activity across lost confirmation.
		for _, index := range append(bounds.EarlierEnds, bounds.EndInterval) {
			interval := &log.Intervals[index-1]
			interval.End = max(interval.Start, min(interval.End, saved.End))
			if bounds.StartInterval == index && saved.End < interval.Start {
				// Reuse this stop if a later saved start replaces the estimate.
				bounds.EndAt = saved.End
			}
		}
		bounds.EndInterval, bounds.EarlierEnds = 0, nil
	}
	if bounds.StartInterval == 0 && bounds.EndInterval == 0 {
		delete(log.Native, turn)
	}
}

func (run *Run) timeLog(role string) *activeTimeLog {
	if run.ActiveTime == nil {
		run.ActiveTime = make(map[string]*activeTimeLog)
	}
	if run.ActiveTime[role] == nil {
		run.ActiveTime[role] = &activeTimeLog{Incomplete: run.ActiveTimeMissing[role]}
		delete(run.ActiveTimeMissing, role)
	}
	return run.ActiveTime[role]
}

func (run *Run) noteUnmeasuredWait(role, key string, session *Session) {
	waitTurn := firstNonempty(session.activeTime.waitTurn, session.TurnID)
	if session.activeTime.waitTurn == "" && session.Status == SessionWaiting && session.turnFinished(waitTurn) {
		// A live wait can precede the identity of the next turn.
		waitTurn = ""
	}
	if log := run.ActiveTime[role]; log != nil {
		measured := log.Session == key && (log.Turn == waitTurn ||
			(log.Open != nil && (log.Turn == "" || waitTurn == "") && !session.turnFinished(log.Turn)))
		log.Incomplete = log.Incomplete || !measured
		return
	}
	// The first wait can end in a different turn or session before this
	// role gains a measured interval. Keep that gap with the attempt.
	if run.ActiveTimeMissing == nil {
		run.ActiveTimeMissing = make(map[string]bool)
	}
	run.ActiveTimeMissing[role] = true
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
	native := session.Agent == CodexAgent && session.Managed && session.Owned && session.TurnID != ""
	if status == SessionActive && session.turnFinished(session.TurnID) {
		// A thread-status notification can precede the next turn's identity.
		status = SessionUnknown
	}
	if obs.timestampsOnly || (log != nil && obs.at != 0 && obs.at < log.Observed) {
		return
	}
	if eligible && status == SessionWaiting && obs.at != 0 {
		run.noteUnmeasuredWait(role, key, session)
	}
	active := eligible && status == SessionActive
	if log == nil {
		if !active || obs.at == 0 {
			return
		}
		log = run.timeLog(role)
	}
	if log.Open != nil {
		staleTurn := log.Turn != "" && session.TurnID != "" && log.Turn != session.TurnID
		newHookTurn := obs.at > log.Observed && obs.hookEvent == "UserPromptSubmit"
		hookContinuityLost := log.AwaitingHook && obs.at > log.Observed && obs.hookEvent == ""
		waitAfterTurn := status == SessionWaiting && session.Status == SessionWaiting && obs.waitTurn == "" && session.turnFinished(log.Turn)
		switch {
		case log.Session != key || obs.missingBefore >= log.Observed || status == SessionUnknown || newHookTurn || hookContinuityLost:
			log.loseConfirmation()
		case staleTurn || waitAfterTurn:
			if end := obs.savedNativeEnd(log.Turn); native && end > 0 {
				// The saved completion establishes how far this still-open turn ran.
				log.close(end)
			} else {
				log.loseConfirmation()
			}
		case status != SessionActive && obs.at != 0:
			log.bindTurn(key, session, native)
			end := obs.at
			if obs.nativeTurn == "" {
				log.useSavedStart(obs)
				if obs.end > 0 && obs.end <= end {
					end = obs.end
				}
			}
			if obs.hookEvent != "" {
				log.HookActiveAt = 0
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
		sameSession := log.Session == key
		sameTurn := sameSession && log.Turn == session.TurnID
		newNativeTurn := native && sameSession && log.Turn != "" && !sameTurn
		if obs.at == log.Observed && !newNativeTurn {
			return
		}
		log.Open = &activeInterval{Start: obs.at}
		log.StartAfter = log.Observed
		if newNativeTurn {
			// A prior turn's receipt can come after this turn's saved start.
			log.StartAfter = 0
		}
		events := session.activityEvents()
		if events.LastWaitAt > 0 && (events.LastWaitTurn == "" || session.TurnID == "" || events.LastWaitTurn == session.TurnID) {
			log.StartAfter = max(log.StartAfter, events.LastWaitAt)
			if events.LastWaitTurn != "" && session.TurnID == events.LastWaitTurn {
				log.StartAfter = max(log.StartAfter, obs.at)
			}
		}
	}
	if obs.at > log.Observed {
		log.AwaitingHook = false
	}
	if obs.nativeTurn == "" {
		log.useSavedStart(obs)
	}
	log.Open.End = obs.at
	log.bindTurn(key, session, native)
	log.Observed = obs.at
	if obs.hookEvent != "" {
		log.HookActiveAt = obs.at
	}
}

func repairTimeEligible(run *Run, session *Session, activeOrWaiting bool) bool {
	repair := run.currentRepair()
	if repair == nil || session == nil {
		return false
	}
	turn := firstNonempty(session.activeTime.waitTurn, session.TurnID)
	if repair.WorkerTurn != "" && repair.WorkerTurn == turn {
		return false
	}
	switch repair.State {
	case repairSent, repairManual:
		return activeOrWaiting
	case repairSending:
		return activeOrWaiting || (run.Phase == phaseRepairStarting && turn != "")
	}
	return false
}

func (state *State) hasLaterTimingObservation(key string, at int64) bool {
	for _, run := range state.Runs {
		for _, log := range run.ActiveTime {
			if log.Session == key && log.Observed > at {
				return true
			}
		}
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
		activeOrWaiting := run.Phase == phaseActive || (run.Phase == phaseWaiting && session != nil && session.taskStatus() == SessionWaiting)
		repairing := owned && repairTimeEligible(run, session, activeOrWaiting)
		run.observeActiveTime(workerTime, session, owned && activeOrWaiting && !repairing)
		run.observeActiveTime(repairTime, session, repairing)
		reviewKey := reviewers[run.ID]
		lookup := reviewKey
		if log := run.ActiveTime[reviewerTime]; lookup == "" && log != nil {
			lookup = log.Session
		}
		run.observeActiveTime(reviewerTime, state.Sessions[lookup], reviewKey != "")
	}
	// Apply saved timestamps after recording the status transition. The
	// measured interval can belong to a session that the card has since left.
	for key, session := range state.Sessions {
		obs := session.activeTime
		session.rememberObservedTurn(session.TurnID)
		if !obs.timestampsOnly {
			session.rememberObservedWait(obs.at, obs.waitTurn)
		}
		if hookEnd := obs.isSavedHookEnd(); hookEnd || obs.hasSavedNativeTime() {
			for _, run := range state.Runs {
				for _, log := range run.ActiveTime {
					if hookEnd {
						log.refineHookEnd(key, obs.at)
					} else {
						log.refineNativeTime(key, obs)
					}
				}
			}
		}
	}
}

func (state *State) restoreActiveTime() {
	for _, session := range state.Sessions {
		if session.activityEvents().LastWaitAt == 0 && session.taskStatus() == SessionWaiting {
			// Older state can retain a wait without its receipt time. The
			// restart boundary keeps that wait outside any backfill.
			session.rememberObservedWait(nowMillis(), "")
		}
	}
	for _, run := range state.Runs {
		for _, log := range run.ActiveTime {
			if log.Open != nil {
				session := state.Sessions[log.Session]
				if session != nil && session.FromHook && session.Updated == log.Observed && session.taskStatus() == SessionActive {
					// Hooks can save the rest of this turn while the runner is offline.
					log.AwaitingHook = true
					log.HookActiveAt = session.Updated
				} else {
					log.loseConfirmation()
				}
			}
			for turn, bounds := range log.Native {
				if session := state.Sessions[bounds.Session]; session != nil {
					session.rememberObservedTurn(turn)
				}
			}
		}
		if run.Phase == phaseDone {
			// The board shows unavailable history for completed attempts
			// without creating timing records during restore.
			continue
		}
		if run.ActiveTime[workerTime] == nil && run.SessionID != "" {
			switch run.Phase {
			case phaseActive, phaseWaiting, phasePaused, phaseReview, phaseRepairStarting, phaseUncertain:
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
