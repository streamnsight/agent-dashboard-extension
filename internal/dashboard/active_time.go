// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"encoding/json"
	"maps"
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
	Intervals        []activeInterval                 `json:"intervals,omitempty"`
	Open             *activeInterval                  `json:"open,omitempty"`
	Incomplete       bool                             `json:"incomplete,omitempty"`
	Session          string                           `json:"session,omitempty"`
	Turn             string                           `json:"turn,omitempty"`
	Observed         int64                            `json:"observed,omitempty"`
	StartAfter       int64                            `json:"startAfter,omitempty"`
	AwaitingHook     bool                             `json:"awaitingHook,omitempty"`
	Native           map[string]*nativeTimeBoundaries `json:"native,omitempty"`
	FirstNativeTurn  string                           `json:"firstNativeTurn,omitempty"`
	NativeTurns      map[string]bool                  `json:"nativeTurns,omitempty"`
	HookActiveAt     int64                            `json:"hookActiveAt,omitempty"`
	HookStartPending bool                             `json:"hookStartPending,omitempty"`
	HookEnds         []hookTimeBoundary               `json:"hookStops,omitempty"`

	// Timing gaps that filling a saved follow-up's boundaries cannot resolve.
	UnmeasuredActivity bool `json:"unmeasuredActivity,omitempty"`
	// Keep the turn identity for spans recovered without live observations.
	RecoveredTurns     map[string]nativeIntervalRef   `json:"recoveredTurns,omitempty"`
	NativeEndEstimates map[string][]nativeEndEstimate `json:"nativeEndEstimates,omitempty"`
	// Approval waits that were observed or excluded as gaps in timing.
	ObservedApprovals map[string]bool `json:"observedApprovals,omitempty"`
	// The latest transcript-backed confirmation for the open span, or its first active receipt.
	ApprovalEvidenceAt int64 `json:"approvalEvidenceAt,omitempty"`
}

type nativeIntervalRef struct {
	Session         string `json:"session"`
	Index           int    `json:"index"` // One-based index in Intervals.
	ApprovalChecked bool   `json:"approvalChecked,omitempty"`
}

type nativeEndEstimate struct {
	nativeIntervalRef
	LastActiveAt int64 `json:"lastActiveAt"`
}

type hookTimeBoundary struct {
	Session       string `json:"session"`
	Index         int    `json:"index"`
	ActiveAt      int64  `json:"activeAt"`
	StartAfter    *int64 `json:"startAfter,omitempty"`
	ResumeThrough int64  `json:"resumeThrough,omitempty"`
	AwaitingHook  bool   `json:"awaitingHook,omitempty"`
}

// The indexes are one-based. The first interval can still be open at the
// next index while a stop recorded at receipt is already in Intervals.
type nativeTimeBoundaries struct {
	Session          string   `json:"session"`
	StartInterval    int      `json:"startInterval,omitempty"`
	StartAfter       int64    `json:"startAfter,omitempty"`
	EndInterval      int      `json:"endInterval,omitempty"`
	EarlierEnds      []int    `json:"earlierEnds,omitempty"`
	EndAt            int64    `json:"endAt,omitempty"`
	WaitAt           int64    `json:"waitAt,omitempty"` // First wait since activity was last confirmed for this turn.
	WaitItem         string   `json:"waitItem,omitempty"`
	OtherWaitItems   []string `json:"otherWaitItems,omitempty"`
	AnswerWaitAt     int64    `json:"answerWaitAt,omitempty"`
	ObservedFollowUp string   `json:"observedFollowUp,omitempty"`

	// A finished turn awaiting saved boundaries.
	FollowUp *activeInterval `json:"followUp,omitempty"`
}

func (bounds *nativeTimeBoundaries) rememberWaitItem(item string) {
	if item == "" || item == bounds.WaitItem || slices.Contains(bounds.OtherWaitItems, item) {
		return
	}
	if bounds.WaitItem == "" {
		bounds.WaitItem = item
		return
	}
	bounds.OtherWaitItems = append(bounds.OtherWaitItems, item)
}

func (bounds *nativeTimeBoundaries) clearWait() {
	bounds.WaitAt, bounds.WaitItem, bounds.OtherWaitItems = 0, "", nil
}

type nativeTurnTiming struct {
	activeInterval
	completion string
	nextTurn   string
	hasWork    bool
	items      []json.RawMessage
}

// An observation belongs to a single store update. Updated on a Session can
// also reflect metadata, so it is only a timing boundary for saved hooks.
type activeTimeObservation struct {
	at, start, end   int64
	missingBefore    int64
	status           string
	runID            string
	taskKey          string
	hookEvent        string
	nativeTurn       string
	nativeCompletion string
	confirmedTurn    string // Turn ID returned by a successful turn/start call.
	waitTurn         string
	waitItem         string
	waitApproval     bool
	timestampsOnly   bool
	fromSavedThread  bool
	savedTurns       *map[string]nativeTurnTiming // Keep Session comparable.
}

func (obs activeTimeObservation) hasSavedNativeTime() bool {
	return obs.savedTurns != nil || (obs.nativeTurn != "" && (obs.start > 0 || obs.end > 0 || obs.nativeCompletion != ""))
}

func (run *Run) priorWorkTimeTurn(key, turn string, obs activeTimeObservation) bool {
	if run.WorkTimeSince == 0 || turn == "" {
		return false
	}
	// Codex timestamps have second precision. A retry can start in the
	// same second as the reset, so use the known turn identity in that case.
	cutoff := run.WorkTimeSince / 1000
	start, end := obs.savedNativeStart(turn), obs.savedNativeEnd(turn)
	if (start > 0 && start/1000 < cutoff) || (end > 0 && end/1000 < cutoff) {
		return true
	}
	for _, history := range run.ActiveTimeHistory {
		if log := history[workerTime]; log != nil && log.Session == key && (log.Turn == turn || log.NativeTurns[turn]) {
			return true
		}
	}
	return false
}

func (state *State) codexWorkTimeRun(threadID string) (*Task, *Run) {
	for _, task := range state.Tasks {
		if run := state.Runs[task.RunID]; run != nil && run.Agent == CodexAgent && run.SessionID == threadID && !run.Imported &&
			run.WorkTimeSince > 0 {
			return task, run
		}
	}
	return nil, nil
}

func (run *Run) needsRetryTurnTime(task *Task, previous *Session, turn string, obs activeTimeObservation) bool {
	if run.WorkTimeSince <= run.Created && len(run.ActiveTimeHistory) == 0 {
		return false
	}
	if task.Status != TODO && previous != nil {
		if turn == "" || turn == previous.TurnID {
			return false
		}
		// Saved turn order can link an untimed turn to work in this cycle.
		if obs.savedTurns != nil {
			turns := *obs.savedTurns
			if turns[previous.TurnID].completion != "" && savedTurnPrecedes(turns, previous.TurnID, turn) {
				key := sessionKey(previous.Agent, previous.ID)
				for _, role := range [...]string{workerTime, repairTime} {
					if log := run.ActiveTime[role]; log != nil && log.Session == key && log.Turn == previous.TurnID {
						return false
					}
				}
			}
		}
	}
	if turn != "" && turn == obs.confirmedTurn && obs.at >= run.WorkTimeSince {
		return false
	}
	cutoff := run.WorkTimeSince / 1000
	start, end := obs.savedNativeStart(turn), obs.savedNativeEnd(turn)
	return (start == 0 || start/1000 < cutoff) && (end == 0 || end/1000 < cutoff)
}

func (obs activeTimeObservation) savedNativeStart(turn string) int64 {
	if turn == "" {
		return 0
	}
	var start int64
	if obs.nativeTurn == turn {
		start = obs.start
	}
	if obs.savedTurns != nil {
		if saved := (*obs.savedTurns)[turn].Start; saved > 0 {
			start = saved
		}
	}
	if start <= obs.at {
		return start
	}
	return 0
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

func (obs activeTimeObservation) isSavedHookStart() bool {
	return obs.at > 0 && (obs.hookEvent == "UserPromptSubmit" || obs.hookEvent == "PreToolUse" || obs.hookEvent == "PostToolUse")
}

func (obs activeTimeObservation) hasSavedHookTime() bool {
	return obs.isSavedHookEnd() || obs.isSavedHookStart()
}

func (session *Session) rememberObservedWait(at int64, turnID string) {
	managedCodex := session.Agent == CodexAgent && session.Managed && session.Owned
	if (!managedCodex && !session.acceptsCodexHooks()) || session.taskStatus() != SessionWaiting {
		return
	}
	events := session.activityEvents()
	turnID = firstNonempty(turnID, session.TurnID)
	if turnID == "" || session.turnFinished(turnID) {
		turnID = events.LastWaitTurn
		if session.turnFinished(turnID) {
			turnID = ""
		}
	}
	session.rememberWaitBoundary(at, turnID)
}

func (session *Session) rememberWaitBoundary(at int64, turnID string) {
	events := session.activityEvents()
	if at == 0 || at < events.LastWaitAt {
		return
	}
	if turnID != "" && !events.WaitTurns[turnID] {
		events.WaitTurns = maps.Clone(events.WaitTurns)
		if events.WaitTurns == nil {
			events.WaitTurns = make(map[string]bool)
		}
		events.WaitTurns[turnID] = true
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
	if (log.HookActiveAt > 0 && log.HookActiveAt < interval.End) || log.HookStartPending {
		// Retain poll estimates that saved hooks can replace after closing.
		boundary := hookTimeBoundary{
			Session: log.Session, Index: len(log.Intervals), ActiveAt: log.HookActiveAt, AwaitingHook: log.AwaitingHook,
		}
		if log.HookStartPending {
			startAfter := log.StartAfter
			boundary.StartAfter = &startAfter
		}
		log.HookEnds = append(log.HookEnds, boundary)
	}
	log.Intervals = append(log.Intervals, interval)
	log.Open = nil
	log.ApprovalEvidenceAt = 0
	log.StartAfter, log.AwaitingHook = 0, false
	log.HookActiveAt, log.HookStartPending = 0, false
}

func (log *activeTimeLog) closeNativeEstimate(end int64) {
	if log.Turn != "" {
		if log.NativeEndEstimates == nil {
			log.NativeEndEstimates = make(map[string][]nativeEndEstimate)
		}
		log.NativeEndEstimates[log.Turn] = append(log.NativeEndEstimates[log.Turn], nativeEndEstimate{
			nativeIntervalRef: nativeIntervalRef{Session: log.Session, Index: len(log.Intervals) + 1},
			LastActiveAt:      log.approvalBoundary(),
		})
	}
	log.close(end)
}

func (log *activeTimeLog) refineHookEnd(key string, at int64) {
	for i := range log.HookEnds {
		pending := &log.HookEnds[i]
		if pending.Session != key || pending.ActiveAt == 0 || pending.ResumeThrough != 0 || at < pending.ActiveAt {
			continue
		}
		interval := &log.Intervals[pending.Index]
		if at > interval.Start && at <= interval.End {
			pending.ResumeThrough, interval.End = interval.End, at
			if pending.ResumeThrough == at {
				log.HookEnds = slices.Delete(log.HookEnds, i, i+1)
			}
			return
		}
	}
	if log.Session != key || log.Open == nil || log.HookActiveAt == 0 || at < log.HookActiveAt || at <= log.Open.Start || at > log.Open.End {
		return
	}
	pending := hookTimeBoundary{
		Session: key, Index: len(log.Intervals), ActiveAt: log.HookActiveAt,
		ResumeThrough: log.Open.End, AwaitingHook: log.AwaitingHook,
	}
	log.HookActiveAt = 0
	log.close(at)
	if at < pending.ResumeThrough {
		log.HookEnds = append(log.HookEnds, pending)
	}
}

func (log *activeTimeLog) refineHookStart(key string, at int64, canOpen bool) {
	for i, pending := range log.HookEnds {
		if pending.Session != key {
			continue
		}
		interval := log.Intervals[pending.Index]
		if pending.StartAfter != nil && at > *pending.StartAfter && at <= interval.Start {
			interval.Start = at
			if pending.AwaitingHook && log.Turn == "" && log.canResumeHook(key, pending.Index+1, interval.End, canOpen) {
				// A restart closed the latest resumed span at the last active poll.
				log.Intervals = log.Intervals[:pending.Index]
				log.HookEnds = slices.Delete(log.HookEnds, i, i+1)
				log.Open, log.HookActiveAt, log.AwaitingHook = &interval, at, true
			} else {
				log.Intervals[pending.Index] = interval
				log.HookEnds[i].StartAfter, log.HookEnds[i].ActiveAt = nil, at
			}
			return
		}
		if at > pending.ResumeThrough || at <= interval.End {
			continue
		}
		log.HookEnds = slices.Delete(log.HookEnds, i, i+1)
		index := pending.Index + 1
		interval = activeInterval{Start: at, End: pending.ResumeThrough}
		if log.canResumeHook(key, index, interval.End, canOpen) {
			log.Open, log.HookActiveAt, log.AwaitingHook = &interval, at, pending.AwaitingHook
		} else if interval.Start < interval.End {
			log.insertInterval(index, interval)
			log.HookEnds = append(log.HookEnds, hookTimeBoundary{
				Session: key, Index: index, ActiveAt: at, AwaitingHook: pending.AwaitingHook,
			})
		}
		return
	}
	// Inventory can also open the next span before the saved resume arrives.
	if canOpen && log.Session == key && log.Open != nil && log.HookStartPending &&
		at > log.StartAfter && at <= log.Open.Start {
		log.Open.Start, log.HookActiveAt, log.HookStartPending = at, at, false
	}
}

func (log *activeTimeLog) canResumeHook(key string, index int, through int64, canOpen bool) bool {
	return canOpen && log.Session == key && log.Open == nil && index == len(log.Intervals) && log.Observed == through
}

type markedPromptTiming struct {
	interval     activeInterval
	observed     int64
	open         bool
	awaitingHook bool
}

// Move the latest poll-confirmed span when a saved prompt identifies its card.
func (log *activeTimeLog) takeMarkedPrompt(at int64, active bool) (markedPromptTiming, bool) {
	timing := markedPromptTiming{observed: log.Observed}
	if log.Open != nil {
		timing.interval = activeInterval{Start: at, End: log.Open.End}
		timing.open, timing.awaitingHook = active, log.AwaitingHook
		switch {
		case log.HookStartPending && at > log.StartAfter && at <= log.Open.Start:
			log.Open = nil
			log.StartAfter, log.AwaitingHook, log.HookActiveAt, log.HookStartPending = 0, false, 0, false
		case log.HookActiveAt > 0 && at > log.HookActiveAt && at <= log.Open.End:
			// The prior hook still confirms earlier work for the original card.
			log.Open.End = log.HookActiveAt
			log.loseConfirmation()
		default:
			return markedPromptTiming{}, false
		}
	} else {
		last := len(log.Intervals) - 1
		index := slices.IndexFunc(log.HookEnds, func(pending hookTimeBoundary) bool {
			return pending.Session == log.Session && pending.Index == last && pending.StartAfter != nil &&
				at > *pending.StartAfter && at <= log.Intervals[last].Start
		})
		if index < 0 {
			return markedPromptTiming{}, false
		}
		pending := log.HookEnds[index]
		timing.interval = activeInterval{Start: at, End: log.Intervals[last].End}
		timing.open, timing.awaitingHook = active && pending.AwaitingHook, pending.AwaitingHook
		log.Intervals = log.Intervals[:last]
		log.HookEnds = slices.Delete(log.HookEnds, index, index+1)
	}
	log.Observed = 0
	if last := len(log.Intervals) - 1; last >= 0 {
		log.Observed = log.Intervals[last].End
	}
	return timing, true
}

func (log *activeTimeLog) addMarkedPrompt(key string, timing markedPromptTiming) {
	if log.Open != nil {
		log.loseConfirmation()
	}
	log.Session, log.Turn, log.Observed = key, "", timing.observed
	if timing.open {
		log.Open, log.HookActiveAt, log.AwaitingHook = &timing.interval, timing.interval.Start, timing.awaitingHook
		return
	}
	log.HookEnds = append(log.HookEnds, hookTimeBoundary{Session: key, Index: len(log.Intervals), ActiveAt: timing.interval.Start})
	log.Intervals = append(log.Intervals, timing.interval)
}

func (log *activeTimeLog) insertInterval(index int, interval activeInterval) {
	log.Intervals = slices.Insert(log.Intervals, index, interval)
	for i := range log.HookEnds {
		if log.HookEnds[i].Index >= index {
			log.HookEnds[i].Index++
		}
	}
	// Native references are one-based, including a pending start on Open.
	for _, bounds := range log.Native {
		if bounds.StartInterval > index {
			bounds.StartInterval++
		}
		if bounds.EndInterval > index {
			bounds.EndInterval++
		}
		for i, end := range bounds.EarlierEnds {
			if end > index {
				bounds.EarlierEnds[i]++
			}
		}
	}
	for turn, recovered := range log.RecoveredTurns {
		if recovered.Index > index {
			recovered.Index++
			log.RecoveredTurns[turn] = recovered
		}
	}
	for _, estimates := range log.NativeEndEstimates {
		for i := range estimates {
			if estimates[i].Index > index {
				estimates[i].Index++
			}
		}
	}
}

func (log *activeTimeLog) recordRecoveredInterval(key, turn string, interval activeInterval) {
	if log.Open == nil {
		log.Intervals = append(log.Intervals, interval)
	} else {
		log.insertInterval(len(log.Intervals), interval)
	}
	if log.RecoveredTurns == nil {
		log.RecoveredTurns = make(map[string]nativeIntervalRef)
	}
	log.RecoveredTurns[turn] = nativeIntervalRef{Session: key, Index: len(log.Intervals)}
}

func (log *activeTimeLog) loseConfirmation() {
	log.AwaitingHook = true
	if log.ApprovalEvidenceAt > 0 && log.ApprovalEvidenceAt < log.Open.End {
		log.closeNativeEstimate(log.Open.End)
	} else {
		log.close(log.Open.End)
	}
	log.markIncomplete()
}

func (log *activeTimeLog) approvalBoundary() int64 {
	if log.ApprovalEvidenceAt > 0 {
		return max(log.Open.Start, min(log.Open.End, log.ApprovalEvidenceAt))
	}
	return log.Open.End
}

func (log *activeTimeLog) markIncomplete() {
	log.Incomplete, log.UnmeasuredActivity = true, true
}

func (log *activeTimeLog) rememberApproval(item string) {
	if log.ObservedApprovals == nil {
		log.ObservedApprovals = make(map[string]bool)
	}
	log.ObservedApprovals[item] = true
}

func (log *activeTimeLog) recordSavedApprovalGap(key, turn string, saved nativeTurnTiming) bool {
	if saved.completion != "" {
		return false
	}
	var gap bool
	for _, raw := range saved.items {
		item := readCodexTimingItem(raw)
		if item.ID != "" && item.declinedApproval() && !log.ObservedApprovals[item.ID] {
			log.rememberApproval(item.ID)
			gap = true
		}
	}
	if gap {
		log.trimUnconfirmedEnds(key, turn)
		log.markIncomplete()
	}
	return gap
}

func (log *activeTimeLog) hasUntimedFollowUps() bool {
	for _, bounds := range log.Native {
		if bounds.FollowUp != nil {
			return true
		}
	}
	return false
}

func (log *activeTimeLog) hasTimingEvidence() bool {
	return log != nil && (log.Session != "" || log.Open != nil || len(log.Intervals) != 0 || len(log.Native) != 0 || len(log.HookEnds) != 0)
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
	if native {
		log.rememberNativeTurn(key, session.TurnID)
	}
	if log.Session != key || session.TurnID != "" {
		log.Session, log.Turn = key, session.TurnID
	}
}

func (log *activeTimeLog) rememberNativeTurn(key, turn string) {
	if log.Session != key {
		log.FirstNativeTurn, log.NativeTurns = turn, nil
	}
	if log.NativeTurns == nil {
		log.NativeTurns = make(map[string]bool)
		if log.Session == key && log.Turn != "" {
			log.NativeTurns[log.Turn] = true
		}
	}
	log.FirstNativeTurn = firstNonempty(log.FirstNativeTurn, log.Turn, turn)
	log.NativeTurns[turn] = true
}

func (log *activeTimeLog) refineNativeTime(key string, obs activeTimeObservation) {
	log.refineNativeTurn(key, obs.nativeTurn, obs.at, nativeTurnTiming{
		activeInterval: activeInterval{Start: obs.start, End: obs.end}, completion: obs.nativeCompletion,
	})
	if obs.savedTurns == nil {
		return
	}
	turns := *obs.savedTurns
	for turn, recovered := range log.RecoveredTurns {
		if recovered.Session != key {
			continue
		}
		saved := turns[turn]
		if saved.hasDeclinedApproval(nil) {
			interval := &log.Intervals[recovered.Index-1]
			interval.End = interval.Start
			delete(log.RecoveredTurns, turn)
			log.markIncomplete()
		} else if obs.fromSavedThread && saved.completion != "" && saved.End <= obs.at {
			recovered.ApprovalChecked = true
			log.RecoveredTurns[turn] = recovered
		}
	}
	for turn, estimates := range log.NativeEndEstimates {
		saved := turns[turn]
		if saved.hasDeclinedApproval(log.ObservedApprovals) {
			log.trimUnconfirmedEnds(key, turn)
		} else if obs.fromSavedThread && saved.completion != "" && saved.End <= obs.at {
			for i := range estimates {
				if estimates[i].Session == key {
					estimates[i].ApprovalChecked = true
				}
			}
		}
	}
	// Look up the turns with pending corrections, even for long transcripts.
	for turn, bounds := range log.Native {
		if saved, ok := turns[turn]; ok {
			if bounds.Session == key && bounds.AnswerWaitAt > 0 && saved.nextTurn != "" {
				followUp := turns[saved.nextTurn]
				observed := bounds.ObservedFollowUp == saved.nextTurn
				// A terminal status can arrive before the saved items that confirm work.
				if (observed || followUp.hasWork) && followUp.completion != "" && obs.at > bounds.AnswerWaitAt && followUp.End <= obs.at {
					// The answer is a separate turn. Its bounds alone cannot account for waits within it.
					if !observed && (followUp.End == 0 || followUp.End > bounds.AnswerWaitAt) {
						log.markIncomplete()
						if log.Session == key {
							log.rememberNativeTurn(key, saved.nextTurn)
						}
					}
					bounds.AnswerWaitAt, bounds.ObservedFollowUp = 0, ""
				}
			}
			log.refineNativeTurn(key, turn, obs.at, saved)
		}
	}
}

func (log *activeTimeLog) trimUnconfirmedEnds(key, turn string) {
	// A saved decline leaves continuous activity after the approval evidence boundary uncertain.
	estimates := slices.DeleteFunc(log.NativeEndEstimates[turn], func(estimate nativeEndEstimate) bool {
		if estimate.Session != key {
			return false
		}
		interval := &log.Intervals[estimate.Index-1]
		interval.End = max(interval.Start, min(interval.End, estimate.LastActiveAt))
		log.markIncomplete()
		return true
	})
	if len(estimates) == 0 {
		delete(log.NativeEndEstimates, turn)
	} else {
		log.NativeEndEstimates[turn] = estimates
	}
}

func (log *activeTimeLog) refineNativeTurn(key, turn string, at int64, saved nativeTurnTiming) {
	bounds := log.Native[turn]
	if bounds == nil || bounds.Session != key {
		return
	}
	if bounds.FollowUp != nil {
		log.refineUntimedFollowUp(turn, bounds, at, saved)
		return
	}
	if bounds.WaitAt > 0 && at > bounds.WaitAt && saved.End <= at {
		// Several approvals can occur before the next confirmed active status.
		executed, resolved := saved.approvalResults(bounds.WaitItem, bounds.OtherWaitItems)
		afterWait := saved.End == 0 || saved.End > bounds.WaitAt
		if afterWait && (saved.completion == "completed" || executed) {
			log.markIncomplete()
		}
		// The terminal status can arrive before the saved approval outcome.
		if saved.completion != "" && (resolved || saved.completion == "completed" || !afterWait) {
			bounds.clearWait()
		}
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
	if bounds.StartInterval == 0 && bounds.EndInterval == 0 && bounds.WaitAt == 0 && bounds.AnswerWaitAt == 0 {
		delete(log.Native, turn)
	}
}

func (log *activeTimeLog) refineUntimedFollowUp(turn string, bounds *nativeTimeBoundaries, at int64, saved nativeTurnTiming) {
	if saved.hasDeclinedApproval(nil) {
		delete(log.Native, turn)
		log.markIncomplete()
		return
	}
	span := bounds.FollowUp
	if saved.Start > 0 && saved.Start <= at {
		span.Start = saved.Start
	}
	if saved.End > 0 && saved.End <= at {
		span.End = saved.End
	}
	cutoff := bounds.StartAfter / 1_000
	old := (span.Start > 0 && span.Start/1_000 < cutoff) || (span.End > 0 && span.End/1_000 < cutoff)
	if !old {
		start := max(span.Start, bounds.StartAfter)
		if span.Start == 0 || span.End == 0 || span.End < start {
			return
		}
		if span.End > start {
			log.recordRecoveredInterval(bounds.Session, turn, activeInterval{Start: start, End: span.End})
		}
	}
	delete(log.Native, turn)
	log.Incomplete = log.UnmeasuredActivity || log.hasUntimedFollowUps()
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

func (run *Run) ownsNativeTiming(task *Task, session *Session) bool {
	return task != nil && task.RunID == run.ID && task.WorkTimeSince == run.WorkTimeSince &&
		run.Agent == CodexAgent && !run.Imported && session != nil && session.Managed && session.Owned &&
		session.Agent == run.Agent && session.ID == run.SessionID
}

func (run *Run) canRecoverSavedFollowUps(task *Task, session *Session) bool {
	if !run.ownsNativeTiming(task, session) || task.Status != Review {
		return false
	}
	// A terminal failure can be recorded before its saved work is available.
	return run.Phase == phaseReview || (run.Phase == phaseUncertain && session.turnFinished(session.TurnID))
}

func (run *Run) savedWorkerStart(key string, session *Session) string {
	obs := session.activeTime
	if !run.StartRequested || run.ActiveTime[workerTime].hasTimingEvidence() || obs.savedTurns == nil ||
		run.Agent != CodexAgent || run.Imported || !session.Managed || !session.Owned ||
		session.Agent != run.Agent || session.ID != run.SessionID {
		return ""
	}
	// A reused thread can contain the same launch marker from an earlier cycle.
	cutoff := max(run.Created, run.WorkTimeSince) / 1_000
	var first string
	var firstAt int64
	for turn, saved := range *obs.savedTurns {
		if saved.completion == "" || !saved.hasWork || run.priorWorkTimeTurn(key, turn, obs) {
			continue
		}
		start, end := obs.savedNativeStart(turn), obs.savedNativeEnd(turn)
		if (start > 0 && start/1_000 < cutoff) || (end > 0 && end/1_000 < cutoff) {
			continue
		}
		at := start
		if at == 0 {
			at = end
		}
		if at > 0 && (first == "" || at < firstAt || (at == firstAt && turn < first)) &&
			turnHasPrompt(codexTurn{Items: saved.items}, workerTurnMarker(run)) {
			first, firstAt = turn, at
		}
	}
	return first
}

func savedTurnPrecedes(turns map[string]nativeTurnTiming, earlier, later string) bool {
	if earlier == later {
		return false
	}
	for range len(turns) {
		earlier = turns[earlier].nextTurn
		if earlier == "" {
			return false
		}
		if earlier == later {
			return true
		}
	}
	return false
}

func (run *Run) recordCompletedFollowUps(key string, previous, session *Session) {
	obs := session.activeTime
	var completed []string
	var liveTurn string
	if run.Phase == phaseActive || run.Phase == phaseWaiting {
		liveTurn = firstNonempty(obs.waitTurn, session.TurnID)
	} else if launch := run.savedWorkerStart(key, session); launch != "" && run.recordCompletedFollowUp(key, previous, session, "", launch, true) {
		completed = append(completed, launch)
	}
	if run.Phase == phaseStarting && len(completed) == 0 {
		return
	}
	if obs.savedTurns != nil {
		turns := *obs.savedTurns
		// Walk forward from recorded work, including follow-ups that are
		// no longer the session's latest turn when the transcript is read.
		for _, role := range [...]string{workerTime, repairTime} {
			log := run.ActiveTime[role]
			if log == nil || log.Session != key {
				continue
			}
			turn := firstNonempty(log.FirstNativeTurn, log.Turn)
			if _, found := turns[turn]; !found {
				turn = log.Turn
			}
			if turns[turn].completion == "" && !previous.turnFinished(turn) {
				continue
			}
			if liveTurn != "" && !savedTurnPrecedes(turns, turn, liveTurn) {
				continue
			}
			for range len(turns) {
				next := turns[turn].nextTurn
				if next == "" || next == liveTurn {
					break
				}
				if run.recordCompletedFollowUp(key, previous, session, turn, next, false) {
					completed = append(completed, next)
				}
				turn = next
			}
		}
	}
	if turn := session.TurnID; liveTurn == "" && previous.turnFinished(previous.TurnID) && !previous.supersededTurn(turn) &&
		run.recordCompletedFollowUp(key, previous, session, previous.TurnID, turn, false) {
		completed = append(completed, turn)
	}
	if len(completed) > 0 {
		// Inventory can recover an intermediate turn before a delayed notification arrives.
		events := session.activityEvents()
		events.FinishedTurns = maps.Clone(events.FinishedTurns)
		if events.FinishedTurns == nil {
			events.FinishedTurns = make(map[string]bool)
		}
		for _, turn := range completed {
			events.FinishedTurns[turn] = true
		}
		session.ActivityEvents = &events
	}
}

func (run *Run) recordCompletedFollowUp(key string, previous, session *Session, preceding, turn string, workerStart bool) bool {
	if turn == "" {
		return false
	}
	obs := session.activeTime
	finishedWork := obs.nativeTurn == turn && obs.nativeCompletion == "completed"
	var saved nativeTurnTiming
	if obs.savedTurns != nil {
		saved = (*obs.savedTurns)[turn]
		finishedWork = finishedWork || (saved.completion != "" && saved.hasWork)
	}
	if !finishedWork || run.priorWorkTimeTurn(key, turn, obs) {
		return false
	}
	var unobservedAnswer bool
	for _, log := range run.ActiveTime {
		if log.Session == key && (log.Turn == turn || log.NativeTurns[turn]) {
			return false
		}
		if bounds := log.Native[turn]; bounds != nil && bounds.Session == key && (bounds.StartInterval > 0 || bounds.EndInterval > 0) {
			return false
		}
		if bounds := log.Native[preceding]; bounds != nil && bounds.Session == key && bounds.AnswerWaitAt > 0 && bounds.ObservedFollowUp != turn {
			unobservedAnswer = true
		}
	}
	role := workerTime
	repair := run.currentRepair()
	if !workerStart && ((repair != nil && repair.NativeTurn == turn) || (turn == session.TurnID && repairTimeEligible(run, session, true))) {
		role = repairTime
	}
	log := run.ActiveTime[role]
	since := run.WorkTimeSince
	if workerStart {
		unobservedAnswer = unobservedAnswer || run.ActiveTimeMissing[workerTime]
		log = run.timeLog(workerTime)
		// A restart can leave an unattributed placeholder before the saved launch is read.
		*log = activeTimeLog{Session: key}
		delete(run.ActiveTimeMissing, workerTime)
		since = max(since, run.Created)
	}
	if log == nil || log.Session != key || (log.Open != nil && run.Phase != phaseActive) {
		return false
	}
	// A turn that finished between polls can have both saved boundaries
	// even though its untimed start could not identify the retry cycle.
	log.rememberNativeTurn(key, turn)
	if workerStart || turn == session.TurnID {
		log.Turn, log.Observed = turn, max(log.Observed, obs.at)
	}
	events := previous.activityEvents()
	saved.Start, saved.End = obs.savedNativeStart(turn), obs.savedNativeEnd(turn)
	waited := unobservedAnswer || events.WaitTurns[turn] || events.LastWaitTurn == turn ||
		(events.LastWaitTurn == "" && events.LastWaitAt > 0 && events.LastWaitAt >= max(saved.Start, since))
	log.recordUnobservedTurn(key, turn, saved, since, waited)
	return true
}

func (log *activeTimeLog) recordUnobservedTurn(key, turn string, saved nativeTurnTiming, since int64, waited bool) {
	start := max(saved.Start, since)
	if waited || saved.hasDeclinedApproval(nil) {
		log.markIncomplete()
	} else if saved.Start == 0 || saved.End == 0 || saved.End < start {
		// Preserve any known boundary so later reads can supply its counterpart.
		if !log.hasUntimedFollowUps() {
			log.UnmeasuredActivity = log.Incomplete
		}
		bounds := log.nativeBoundaries(key, turn)
		bounds.StartAfter = since
		bounds.FollowUp = &saved.activeInterval
		log.Incomplete = true
	} else if saved.End > start {
		log.recordRecoveredInterval(key, turn, activeInterval{Start: start, End: saved.End})
	}
}

func (state *State) recordCompletedReviewerTime(project *Project, ticket *finishedReviewTurn, session *Session, turns []codexTurn) {
	obs := session.activeTime
	if len(turns) == 0 || obs.savedTurns == nil || session.ID != ticket.Turn.SessionID {
		return
	}
	task, run := state.Tasks[ticket.TaskKey], state.Runs[ticket.Result.RunID]
	if task == nil || run == nil || task.RunID != run.ID || run.TaskKey != task.Key || task.ProjectID != project.ID ||
		task.Status == TODO || state.workTimeClosed(run) ||
		ticket.Turn.Started == 0 || ticket.Turn.Started < run.WorkTimeSince {
		return
	}
	key := sessionKey(CodexAgent, session.ID)
	log := run.ActiveTime[reviewerTime]
	// Saved Codex timestamps have second precision. The ticket establishes ownership within that second.
	since := max(run.WorkTimeSince, ticket.Turn.Started/1000*1000)
	events := session.activityEvents()
	for index, turn := range turns {
		nativeID := turn.ID
		saved := (*obs.savedTurns)[nativeID]
		if saved.completion == "" || !saved.hasWork ||
			(log != nil && log.Session == key && (log.Turn == nativeID || log.NativeTurns[nativeID])) {
			continue
		}
		log = run.timeLog(reviewerTime)
		if log.Open != nil && (log.Session != key || log.Turn != session.TurnID || session.taskStatus() != SessionActive) {
			state.observeActiveTime(run, reviewerTime, session, false)
			if log.Open != nil {
				return
			}
		}
		log.rememberNativeTurn(key, nativeID)
		if log.Session != key || (log.Open == nil && index == len(turns)-1) {
			log.Session, log.Turn, log.Observed = key, nativeID, max(log.Observed, obs.at)
		}
		saved.Start, saved.End = obs.savedNativeStart(nativeID), obs.savedNativeEnd(nativeID)
		if (saved.Start > 0 && saved.Start/1000 < since/1000) || (saved.End > 0 && saved.End/1000 < since/1000) {
			log.markIncomplete()
			continue
		}
		// A wait between two turns is outside both saved intervals.
		waited := events.WaitTurns[nativeID] || events.LastWaitTurn == nativeID ||
			(events.LastWaitTurn == "" && events.LastWaitAt > 0 && events.LastWaitAt >= max(saved.Start, since) &&
				(saved.End == 0 || events.LastWaitAt < saved.End))
		log.recordUnobservedTurn(key, nativeID, saved, since, waited)
		if index > 0 {
			if bounds := log.Native[turns[index-1].ID]; bounds != nil && bounds.Session == key && bounds.AnswerWaitAt > 0 {
				// The continuation's own boundaries now carry any uncertainty about its timing.
				bounds.ObservedFollowUp = nativeID
			}
		}
	}
}

func (run *Run) noteUnmeasuredWait(role, key string, session *Session) {
	waitTurn := firstNonempty(session.activeTime.waitTurn, session.TurnID)
	input := session.Input
	blockingQuestion := input.pending() && input.Blocking && input.TurnID == waitTurn
	if !blockingQuestion && session.activeTime.waitTurn == "" && session.Status == SessionWaiting && session.turnFinished(waitTurn) {
		// A live wait can precede the identity of the next turn.
		waitTurn = ""
	}
	if log := run.ActiveTime[role]; log.hasTimingEvidence() {
		measured := log.Session == key && (log.Turn == waitTurn ||
			(log.Open != nil && (log.Turn == "" || waitTurn == "") && !session.turnFinished(log.Turn)))
		if !measured {
			log.markIncomplete()
		}
		if measured && waitTurn != "" && log.Turn == waitTurn && session.Agent == CodexAgent && session.Managed && session.Owned {
			if blockingQuestion {
				bounds := log.nativeBoundaries(key, waitTurn)
				if bounds.AnswerWaitAt == 0 {
					bounds.AnswerWaitAt = session.activeTime.at
				}
			} else if !session.turnFinished(waitTurn) {
				bounds := log.nativeBoundaries(key, waitTurn)
				if bounds.WaitAt == 0 {
					bounds.WaitAt = session.activeTime.at
				}
				obs := session.activeTime
				item := obs.waitItem
				if item == "" && obs.waitApproval && obs.savedTurns != nil {
					item = (*obs.savedTurns)[waitTurn].pendingApprovalItem()
				}
				bounds.rememberWaitItem(item)
				if item != "" {
					log.rememberApproval(item)
				}
			}
		}
		return
	}
	// The first wait can end in a different turn or session before this
	// role gains a measured interval. Keep that gap with the attempt.
	if run.ActiveTimeMissing == nil {
		run.ActiveTimeMissing = make(map[string]bool)
	}
	run.ActiveTimeMissing[role] = true
}

func (state *State) observeActiveTime(run *Run, role string, session *Session, eligible bool) {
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
	if obs.timestampsOnly || (obs.at != 0 && (obs.at < run.WorkTimeSince || (log != nil && obs.at < log.Observed))) {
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
	waitingOnTurn := eligible && status == SessionWaiting && !session.turnFinished(session.TurnID) &&
		firstNonempty(obs.waitTurn, session.TurnID) == session.TurnID
	approvalGap := native && (active || waitingOnTurn) && obs.at != 0 && obs.missingBefore == 0 && obs.savedTurns != nil &&
		log.recordSavedApprovalGap(key, session.TurnID, (*obs.savedTurns)[session.TurnID])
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
				log.closeNativeEstimate(end)
			} else {
				log.loseConfirmation()
			}
		case approvalGap:
			// The saved decline establishes a wait somewhere between confirmations.
			log.close(log.approvalBoundary())
			if waitingOnTurn {
				log.Observed = obs.at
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
				log.HookActiveAt, log.HookStartPending = 0, false
			}
			if native && (status != SessionWaiting || log.approvalBoundary() < log.Open.End) {
				log.closeNativeEstimate(end)
			} else {
				log.close(end)
			}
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
		if obs.at == log.Observed && !newNativeTurn && !approvalGap {
			return
		}
		log.Open = &activeInterval{Start: obs.at}
		if native {
			log.ApprovalEvidenceAt = obs.at
		}
		log.StartAfter = log.Observed
		if newNativeTurn {
			// A prior turn's receipt can come after this turn's saved start.
			log.StartAfter = 0
		}
		if approvalGap {
			log.StartAfter = obs.at
		}
		log.StartAfter = max(log.StartAfter, run.WorkTimeSince-1)
		events := session.activityEvents()
		if events.LastWaitAt > 0 && (events.LastWaitTurn == "" || session.TurnID == "" || events.LastWaitTurn == session.TurnID) {
			log.StartAfter = max(log.StartAfter, events.LastWaitAt)
			if events.LastWaitTurn != "" && session.TurnID == events.LastWaitTurn {
				if native && !sameTurn {
					log.markIncomplete()
				}
				log.StartAfter = max(log.StartAfter, obs.at)
			}
		}
		if obs.hookEvent == "" && session.acceptsCodexHooks() && session.TurnID == "" && (log.StartAfter > 0 || !log.Incomplete) {
			// Inventory can precede the saved start. Respect timing
			// already attributed to other attempts that used the same session.
			log.StartAfter = max(log.StartAfter, state.latestTimingObservation(key))
			log.HookStartPending = log.StartAfter < obs.at
		}
	}
	if obs.at > log.Observed {
		log.AwaitingHook = false
	}
	if obs.nativeTurn == "" {
		log.useSavedStart(obs)
	}
	if native && log.Session == key && log.Turn != session.TurnID {
		if bounds := log.Native[log.Turn]; bounds != nil && bounds.AnswerWaitAt > 0 && bounds.ObservedFollowUp == "" && obs.at >= bounds.AnswerWaitAt {
			bounds.ObservedFollowUp = session.TurnID
		}
	}
	log.Open.End = obs.at
	log.bindTurn(key, session, native)
	log.Observed = obs.at
	if native {
		// A status-only poll confirms current activity without covering a wait since the last transcript.
		if obs.fromSavedThread && obs.savedTurns != nil {
			if saved, ok := (*obs.savedTurns)[session.TurnID]; ok && saved.completion == "" {
				log.ApprovalEvidenceAt = obs.at
			}
		}
		if bounds := log.Native[session.TurnID]; bounds != nil && obs.at >= bounds.WaitAt {
			bounds.clearWait()
		}
	}
	if obs.hookEvent != "" {
		log.HookActiveAt, log.HookStartPending = obs.at, false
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

func (state *State) latestTimingObservation(key string) int64 {
	var latest int64
	for _, run := range state.Runs {
		for _, log := range run.ActiveTime {
			if log.Session == key {
				latest = max(latest, log.Observed)
			}
		}
	}
	return latest
}

func (run *Run) closeWorkTime() {
	for _, log := range run.ActiveTime {
		if log.Open != nil {
			log.loseConfirmation()
		}
	}
}

func (run *Run) markUnmeasuredReviewTime() {
	if run.ActiveTime[repairTime] == nil && slices.ContainsFunc(run.ApprovalRepairs, func(repair approvalRepair) bool {
		return repair.NativeTurn != "" && repair.ReviewUpdated >= run.WorkTimeSince
	}) {
		run.timeLog(repairTime).markIncomplete()
	}
	if run.ActiveTime[reviewerTime] == nil && slices.ContainsFunc(run.ProjectReviews, func(review projectReview) bool {
		return review.NativeTurn != "" && review.RunUpdated >= run.WorkTimeSince
	}) {
		run.timeLog(reviewerTime).markIncomplete()
	}
}

func (state *State) resetWorkTime(task *Task) {
	task.WorkTimeSince = max(nowMillis(), task.WorkTimeSince+1)
	run := state.Runs[task.RunID]
	if run == nil || run.TaskKey != task.Key {
		return
	}
	// A quota retry can reuse its worktree, run, and Codex thread. Move the
	// closed logs and their pending timestamp corrections into history.
	run.closeWorkTime()
	run.markUnmeasuredReviewTime()
	if run.WorkTimeSince == 0 && run.TokensUsed > 0 && run.ActiveTime[workerTime] == nil {
		run.timeLog(workerTime).markIncomplete()
	}
	for role, missing := range run.ActiveTimeMissing {
		if missing {
			run.timeLog(role).markIncomplete()
		}
	}
	if len(run.ActiveTime) > 0 {
		run.ActiveTimeHistory = append(run.ActiveTimeHistory, run.ActiveTime)
	}
	run.WorkTimeSince = task.WorkTimeSince
	run.ActiveTime, run.ActiveTimeMissing = nil, nil
}

func (state *State) workTimeClosed(run *Run) bool {
	task := state.Tasks[run.TaskKey]
	return run.Phase == phaseDone || (task != nil && (task.Status == Done || task.WorkTimeSince != run.WorkTimeSince))
}

func (state *State) workTimeFrozen(run *Run) bool {
	task := state.Tasks[run.TaskKey]
	return task != nil && task.Status == Done && task.WorkTimeSince == run.WorkTimeSince
}

// Work on the board's detached copy so archived attempts can still reconcile saved evidence.
func (log *activeTimeLog) applyApprovalEvidenceToBoard() {
	for turn, estimates := range log.NativeEndEstimates {
		bounds := log.Native[turn]
		for _, estimate := range estimates {
			if estimate.ApprovalChecked || estimate.Index <= 0 || estimate.Index > len(log.Intervals) {
				continue
			}
			span := &log.Intervals[estimate.Index-1]
			if span.End <= estimate.LastActiveAt {
				continue
			}
			log.Incomplete = true
			// Receipt-based stops retain their recorded estimate. A saved stop alone
			// cannot confirm activity after the last approval evidence boundary.
			stopPending := bounds != nil && bounds.Session == estimate.Session &&
				(bounds.EndInterval == estimate.Index || slices.Contains(bounds.EarlierEnds, estimate.Index))
			if !stopPending {
				span.End = max(span.Start, estimate.LastActiveAt)
			}
		}
	}
	for _, recovered := range log.RecoveredTurns {
		if recovered.ApprovalChecked || recovered.Index <= 0 || recovered.Index > len(log.Intervals) {
			continue
		}
		log.Incomplete = true
		span := &log.Intervals[recovered.Index-1]
		span.End = span.Start
	}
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
			if task != nil && task.Status != TODO && run != nil && task.ProjectID == project.ID && run.TaskKey == task.Key &&
				ticket.Turn.Started >= run.WorkTimeSince {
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
		if state.workTimeClosed(run) {
			run.closeWorkTime()
			continue
		}
		task := state.Tasks[run.TaskKey]
		key := sessionKey(run.Agent, run.SessionID)
		session := state.Sessions[key]
		if session != nil && session.activeTime.runID != "" && session.activeTime.runID != run.ID {
			// Discovery can attach the same chat to several cards over time.
			// Its observation belongs to the attempt selected for this turn.
			session = nil
		}
		owned := task != nil && task.Status != TODO &&
			(task.RunID == run.ID || (!run.Imported && !currentSessions[key] && len(run.ActiveTime) > 0))
		activeOrWaiting := run.Phase == phaseActive || (run.Phase == phaseWaiting && session != nil && session.taskStatus() == SessionWaiting)
		repairing := owned && repairTimeEligible(run, session, activeOrWaiting)
		worker, repair := run.ActiveTime[workerTime], run.ActiveTime[repairTime]
		wasWorking := (worker != nil && worker.Open != nil) || (repair != nil && repair.Open != nil)
		state.observeActiveTime(run, workerTime, session, owned && activeOrWaiting && !repairing)
		state.observeActiveTime(run, repairTime, session, repairing)
		if session != nil && session.activeTime.savedTurns != nil {
			// A transcript can supply completed work between two observed turns.
			status := session.taskStatus()
			currentTurn := firstNonempty(session.activeTime.waitTurn, session.TurnID)
			liveTurn := (run.Phase == phaseActive && status == SessionActive) || (run.Phase == phaseWaiting && status == SessionWaiting)
			if (liveTurn && currentTurn != "" && session.activeTime.at >= run.WorkTimeSince && run.ownsNativeTiming(task, session)) ||
				(wasWorking && run.canRecoverSavedFollowUps(task, session)) {
				run.recordCompletedFollowUps(key, session, session)
			}
		}
		reviewKey := reviewers[run.ID]
		lookup := reviewKey
		if log := run.ActiveTime[reviewerTime]; lookup == "" && log != nil {
			lookup = log.Session
		}
		state.observeActiveTime(run, reviewerTime, state.Sessions[lookup], reviewKey != "")
	}
	// Apply saved timestamps after recording the status transition. The
	// measured interval can belong to a session that the card has since left.
	for key, session := range state.Sessions {
		obs := session.activeTime
		session.rememberObservedTurn(session.TurnID)
		if !obs.timestampsOnly {
			session.rememberObservedWait(obs.at, obs.waitTurn)
		}
		hookEnd, hookStart := obs.isSavedHookEnd(), obs.timestampsOnly && obs.isSavedHookStart()
		var latest int64
		if hookStart {
			latest = state.latestTimingObservation(key)
		}
		savedNativeTime := obs.hasSavedNativeTime()
		if hookEnd || hookStart || savedNativeTime {
			for _, run := range state.Runs {
				if savedNativeTime {
					for _, history := range run.ActiveTimeHistory {
						for _, log := range history {
							log.refineNativeTime(key, obs)
						}
					}
				}
				task := state.Tasks[run.TaskKey]
				// Keep the total frozen while the card is Done. A saved
				// boundary can still refine timing outside that total.
				if obs.at < run.WorkTimeSince || state.workTimeFrozen(run) {
					continue
				}
				if savedNativeTime && obs.timestampsOnly && run.canRecoverSavedFollowUps(task, session) {
					run.recordCompletedFollowUps(key, session, session)
				}
				for role, log := range run.ActiveTime {
					switch {
					case hookEnd:
						log.refineHookEnd(key, obs.at)
					case hookStart:
						if obs.taskKey != "" && obs.taskKey != run.TaskKey {
							continue
						}
						currentWorker := role == workerTime && run.SessionID == session.ID && task != nil &&
							task.RunID == run.ID && !state.workTimeClosed(run)
						canOpen := currentWorker && log.Observed == latest && session.acceptsCodexHooks() &&
							session.taskStatus() == SessionActive && run.Phase == phaseActive
						log.refineHookStart(key, obs.at, canOpen)
					default:
						log.refineNativeTime(key, obs)
					}
				}
			}
		}
	}
}

func (log *activeTimeLog) restoreNativeWait(session *Session) {
	if log.Open != nil || session == nil || session.Agent != CodexAgent || !session.Managed || !session.Owned ||
		log.Observed == 0 || log.Turn == "" {
		return
	}
	if input := session.Input; input != nil && input.Blocking && input.TurnID == log.Turn &&
		(input.pending() || (!log.Incomplete && session.TurnID != "" && session.TurnID != log.Turn)) {
		// The recorded question may predate tracking the answer's observation.
		bounds := log.nativeBoundaries(log.Session, log.Turn)
		if bounds.AnswerWaitAt == 0 {
			bounds.AnswerWaitAt = log.Observed
		}
	}
	if session.taskStatus() != SessionWaiting {
		return
	}
	events := session.activityEvents()
	if log.Turn != events.LastWaitTurn || log.Observed > events.LastWaitAt {
		return
	}
	// Earlier stores recorded the wait on the session and closed the timed span.
	if bounds := log.Native[log.Turn]; bounds != nil && bounds.Session == log.Session && bounds.WaitAt == 0 && bounds.EndInterval > 0 {
		bounds.WaitAt = log.Observed
	}
}

func (state *State) restoreActiveTime() {
	for _, run := range state.Runs {
		// Older stores can already have a requeued card with earlier attempts.
		task := state.Tasks[run.TaskKey]
		if task != nil && task.Status == TODO && task.WorkTimeSince == 0 &&
			(len(run.ActiveTime) > 0 || len(run.ActiveTimeMissing) > 0 || run.TokensUsed > 0 || (task.RunID != run.ID && run.SessionID != "")) {
			state.resetWorkTime(task)
		}
	}
	for _, session := range state.Sessions {
		if session.activityEvents().LastWaitAt == 0 && session.taskStatus() == SessionWaiting {
			// Older state can retain a wait without its receipt time. The
			// restart boundary keeps that wait outside any backfill.
			session.rememberObservedWait(nowMillis(), "")
		}
	}
	for _, run := range state.Runs {
		if state.workTimeClosed(run) {
			// The board identifies unavailable history for completed attempts.
			continue
		}
		for _, log := range run.ActiveTime {
			session := state.Sessions[log.Session]
			log.restoreNativeWait(session)
			for i := range log.HookEnds {
				if log.HookEnds[i].ResumeThrough != 0 {
					log.HookEnds[i].AwaitingHook = true
				}
			}
			if log.Open != nil {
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
		if run.ActiveTime[workerTime] == nil && !run.ActiveTimeMissing[workerTime] && run.SessionID != "" {
			switch run.Phase {
			case phaseActive, phaseWaiting, phasePaused, phaseReview, phaseRepairStarting, phaseUncertain:
				run.timeLog(workerTime).markIncomplete()
			}
		}
		run.markUnmeasuredReviewTime()
	}
}
