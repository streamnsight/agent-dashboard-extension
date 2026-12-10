// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	phaseRepairStarting = "repair-starting"
	repairQueued        = "queued"
	repairSending       = "sending"
	repairSent          = "sent"
	repairManual        = "manual"
	repairFinished      = "finished"
	maxReviewRepairs    = 2
)

type approvalRepair struct {
	ID             string          `json:"id"`
	State          string          `json:"state"`
	Failure        approvalFailure `json:"failure"`
	SourceSnapshot string          `json:"sourceSnapshot,omitempty"`
	Reason         string          `json:"reason,omitempty"`
	ReviewDraft    string          `json:"reviewDraft,omitempty"`
	ReviewUpdated  int64           `json:"reviewUpdated"`
	SessionUpdated int64           `json:"sessionUpdated"`
	WorkerTurn     string          `json:"workerTurn,omitempty"`
	NativeTurn     string          `json:"nativeTurn,omitempty"`
	SendingAt      int64           `json:"sendingAt,omitempty"`
}

func (r *approvalRepair) lane() string {
	if r.Failure.Operation == projectReviewOperation && (r.State == repairQueued || r.State == repairSending) {
		return InProgress
	}
	return Review
}

func (r *Run) currentRepair() *approvalRepair {
	if r == nil || len(r.ApprovalRepairs) == 0 {
		return nil
	}
	return &r.ApprovalRepairs[len(r.ApprovalRepairs)-1]
}

// Approval did not integrate anything. Both manual and project-agent
// reviewers can use this outcome to follow the existing card.
type approvalRepairRequested struct {
	RepairID string `json:"repairId"`
	Reason   string `json:"reason"`
}

func (r *approvalRepairRequested) Error() string { return r.Reason }

var reviewCheckObjectID = regexp.MustCompile(`\b[[:xdigit:]]{4,64}\b`)

const reviewGrepSwitch = `(?:-[aEFGHIPchilLnopqsvwWxz]+|--(?:quiet|fixed-strings|extended-regexp|ignore-case|line-number|count|name-only|word-regexp|invert-match|text))`
const reviewGrepPattern = `(?:'[^']*'|"[^"\\]*"|[^ '"\\;&|<>-][^ '"\\;&|<>]*)`
const reviewGrepExplicitPattern = `-[ef] ` + reviewGrepPattern
const reviewGrepExpression = reviewGrepExplicitPattern + `(?: ` + reviewGrepSwitch + `| --(?:and|or|not)| ` + reviewGrepExplicitPattern + `)*`

var reviewGrepTree = regexp.MustCompile(`^(git grep(?: ` + reviewGrepSwitch + `)* (?:` + reviewGrepPattern + `|` + reviewGrepExpression + `)) (\S+)( --(?: .*)?)?$`)

func normalizeReviewGrep(command, candidate string) string {
	match := reviewGrepTree.FindStringSubmatch(command)
	if match == nil || candidate == "" || strings.ContainsAny(match[3], "|;&<>") {
		return command
	}
	revision := strings.Trim(match[2], `"'`)
	for _, suffix := range []string{"^{commit}", "^{tree}", "^0"} {
		if base, ok := strings.CutSuffix(revision, suffix); ok {
			revision = base
			break
		}
	}
	// In the clean review checkout, git grep defaults to the tested tree.
	if revision == "HEAD" || revision == "@" ||
		(len(revision) >= 4 && len(revision) <= len(candidate) && strings.EqualFold(candidate[:len(revision)], revision)) {
		return match[1] + match[3]
	}
	return command
}

func (review *projectReview) failedChecks(run *Run, directory string) []string {
	var checks []string
	commits := nonempty(review.Report.Commit, review.Commit, review.TargetCommit)
	inputs := append(nonempty(directory, run.Worktree), commits...)
	for _, check := range review.Report.Checks {
		command := strings.Join(strings.Fields(check.Command), " ")
		if check.Status == "passed" || command == "" {
			continue
		}
		command = normalizeReviewGrep(command, review.Report.Commit)
		for _, input := range inputs {
			command = strings.ReplaceAll(command, input, "<review input>")
		}
		command = reviewCheckObjectID.ReplaceAllStringFunc(command, func(objectID string) string {
			for _, commit := range commits {
				if len(objectID) <= len(commit) && strings.EqualFold(commit[:len(objectID)], objectID) {
					return "<review input>"
				}
			}
			return objectID
		})
		checks = append(checks, "command "+command)
	}
	if len(checks) == 0 {
		for i, criterion := range review.Report.Criteria {
			if criterion.Status != "passed" {
				checks = append(checks, fmt.Sprintf("criterion %d", i+1))
			}
		}
	}
	if len(checks) == 0 {
		checks = append(checks, "review findings")
	}
	slices.Sort(checks)
	return slices.Compact(checks)
}

func (e *Engine) checkReviewRepairLimit(run *Run, review *projectReview, failure *approvalFailure) error {
	// Read earlier reports so repairs persisted with a combined signature still count.
	repairs := map[string]string{}
	for _, previous := range run.ApprovalRepairs {
		if prior := previous.Failure; prior.CheckSignature != "" && prior.TargetBranch == failure.TargetBranch && prior.TargetCommit == failure.TargetCommit {
			repairs[prior.ProjectReviewID] = prior.SourceCommit
		}
	}
	attempts := map[string]int{}
	for _, check := range review.failedChecks(run, e.reviewDirectory(review.ID)) {
		attempts[check] = 0
	}
	for _, prior := range run.ProjectReviews {
		source, repaired := repairs[prior.ID]
		if !repaired || prior.Definition != review.Definition || prior.Report == nil {
			continue
		}
		for _, check := range prior.failedChecks(run, e.reviewDirectory(prior.ID)) {
			count, repeated := attempts[check]
			if !repeated {
				continue
			}
			// Keep the recovery instruction visible when the board shortens the reason.
			if source == failure.SourceCommit {
				return fmt.Errorf("The same check failed again on this commit. Open the original session to fix it and submit an updated result.\n%s", failure.Message)
			}
			if count+1 >= maxReviewRepairs {
				return fmt.Errorf("The same check failed after %d repair attempts. Open the original session to fix it and submit an updated result.\n%s", count+1, failure.Message)
			}
			attempts[check] = count + 1
		}
	}
	return nil
}

func checkReviewRepairTarget(ctx context.Context, project Project, run *Run, failure *approvalFailure) error {
	review := run.currentProjectReview()
	if review == nil || review.ID != failure.ProjectReviewID {
		return changedProjectResult("The project-agent review changed before repair")
	}
	head, err := review.checkedTarget(ctx, project, run.Base)
	if err != nil {
		return err
	}
	if head == "" {
		head, err = integrationHead(ctx, project)
	}
	if err != nil || head != failure.TargetCommit || integrationBranch(ctx, project) != failure.TargetBranch {
		return changedProjectResult("The integration target changed before repair. A fresh candidate must be checked.")
	}
	return nil
}

func (e *Engine) queueApprovalRepair(ctx context.Context, project Project, task *Task, run *Run, draft *string, failure *approvalFailure, automatic bool) error {
	if run.SessionID == "" {
		return failure
	}
	if failure.TargetBranch == "" {
		failure.TargetBranch = integrationBranch(ctx, project)
	}
	if failure.TargetCommit == "" {
		target := project
		target.IntegrationBranch = failure.TargetBranch
		head, err := integrationHead(ctx, target)
		if err != nil {
			return err
		}
		failure.TargetCommit = head
	}
	identity := failure.snapshot
	if failure.Kind == "verification" {
		identity = failure.Kind + "\x00" + taskDefinition(task.Spec) + "\x00" + failure.Message
	}
	fingerprint := []string{run.ID, run.Branch, failure.SourceCommit, identity, failure.TargetBranch, failure.TargetCommit}
	if failure.CheckSignature != "" {
		fingerprint = append(fingerprint, failure.CheckSignature)
	} else if failure.Operation == projectReviewOperation {
		fingerprint = append(fingerprint, failure.ProjectReviewID)
	}
	id := revisionOf([]byte(strings.Join(fingerprint, "\x00")))
	var outcome *approvalRepairRequested
	err := e.store.Change(ctx, func(state *State) error {
		current, stored := state.Tasks[task.Key], state.Runs[run.ID]
		registered := state.Projects[task.ProjectID]
		if repair := stored.currentRepair(); failure.CheckSignature != "" && repair != nil && repair.ID == id &&
			repair.State != repairFinished && current != nil && current.RunID == run.ID && current.ReviewKind == "repair" {
			outcome = repair.outcome(*state, current, stored, countProjectWorkers(*state)[current.ProjectID])
			return nil
		}
		if !readyForApproval(current) || current.ReviewKind != task.ReviewKind || current.RunID != run.ID ||
			current.ProjectID != task.ProjectID ||
			stored == nil || stored.Phase != run.Phase || stored.Updated != run.Updated || stored.SessionID != run.SessionID ||
			registered == nil || registered.IntegrationBranch != project.IntegrationBranch {
			return errors.New("the task, session or integration target changed during approval")
		}
		if automatic && registered.Paused && failure.Operation != projectReviewOperation {
			return errProjectPaused
		}
		if automatic && failure.ProjectReviewID == "" && (!waitingForFinishedReview(*state, current, stored, registered) ||
			!currentPrerequisites(*state, current, stored) || !current.Spec.equal(task.Spec)) {
			return errCompletionChanged
		}
		if failure.CheckSignature == "" {
			for _, previous := range stored.ApprovalRepairs {
				if previous.ID == id {
					return fmt.Errorf("%s. A repair already exists for this result and target. Continue in the original session", failure.Message)
				}
			}
		}
		session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
		if session == nil || session.Status == SessionActive || session.Status == SessionWaiting || session.Input.pending() {
			return failure
		}
		proof := stored.currentProjectReview()
		if failure.ProjectReviewID != "" {
			if !proof.canApply() || proof.ID != failure.ProjectReviewID || !proof.matches(*state, current, stored) ||
				!proof.belongsTo(registered) {
				return changedProjectResult("The project-agent review changed before repair")
			}
			if pendingLegacyReview(*state, registered, current, stored) {
				return errors.New("answer the pending request in the pinned Planning Chat before requesting repair")
			}
			if err := checkReviewRepairTarget(ctx, *registered, stored, failure); err != nil {
				return err
			}
			if failure.CheckSignature != "" {
				if err := e.checkReviewRepairLimit(stored, proof, failure); err != nil {
					return err
				}
			}
		}
		if draft != nil {
			stored.ReviewDraft = draft
		}
		repair := approvalRepair{ID: id, State: repairQueued, Failure: *failure, SourceSnapshot: failure.snapshot,
			ReviewUpdated: run.Updated, SessionUpdated: session.Updated}
		if stored.ReviewDraft != nil {
			repair.ReviewDraft = *stored.ReviewDraft
		} else if proof != nil && proof.ID == failure.ProjectReviewID && proof.Report != nil {
			repair.ReviewDraft = proof.Report.Handoff
		}
		if failure.Kind == "verification" && !stored.Spec.equal(current.Spec) {
			stored.Spec, stored.Revision = current.Spec, current.Revision
		}
		if !session.Owned || run.Agent != CodexAgent {
			repair.State, repair.Reason = repairManual, "Send the repair in the original "+agentLabel(run.Agent)+" session"
		}
		stored.ApprovalRepairs = append(stored.ApprovalRepairs, repair)
		stored.CompletionIssue = ""
		if proof != nil && proof.ID == failure.ProjectReviewID {
			proof.Status, proof.Reason = projectReviewRepair, failure.Message
		}
		stored.Phase, stored.Updated = phaseReview, max(nowMillis(), stored.Updated+1)
		current.Status, current.ReviewKind, current.Reason, current.RetryAt = repair.lane(), "repair", failure.Message, 0
		outcome = repair.outcome(*state, current, stored, countProjectWorkers(*state)[current.ProjectID])
		return nil
	})
	if err != nil {
		return err
	}
	e.Signal()
	return outcome
}

func repairHold(state State, task *Task, run *Run, slots projectWorkerSlots) string {
	session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
	budgetHold := state.tokenBudgetHold(run.Agent)
	health := state.Providers[run.Agent]
	_, _, occupied := activeCounts(state)
	limitHold := projectStartHold(state, slots, task, run)
	switch {
	case state.Projects[task.ProjectID] != nil && state.Projects[task.ProjectID].Paused:
		return projectPausedReason
	case budgetHold != "":
		return budgetHold
	case !health.Ready:
		return firstNonempty(health.Reason, "Checking "+agentLabel(run.Agent)+" availability")
	case session != nil && session.Input.pending():
		return session.Input.Question
	case session == nil || session.Status == SessionActive || session.Status == SessionWaiting || session.Input.pending():
		return "Waiting for the original session to be available"
	case limitHold != "":
		return limitHold
	case occupied >= state.Settings.MaxConcurrent && run.Phase != phaseRepairStarting && run.currentRepair().State != repairSending,
		occupied > state.Settings.MaxConcurrent:
		return "Waiting for an agent slot"
	case task.RetryAt > nowMillis():
		return firstNonempty(run.currentRepair().Reason, "Waiting to retry the original session")
	}
	return ""
}

func (r *approvalRepair) outcome(state State, task *Task, run *Run, slots projectWorkerSlots) *approvalRepairRequested {
	var status string
	switch r.State {
	case repairQueued:
		status = "Repair queued"
		if run.Phase == phaseRepairStarting {
			status = "Preparing repair in the original session"
		}
		if wait := repairHold(state, task, run, slots); wait != "" {
			status += " · " + wait
		}
	case repairSending:
		status = firstNonempty(r.Reason, "Waiting for the original session to confirm delivery")
	case repairSent:
		status = "Repairing in the original session"
		if run.Phase == phasePaused {
			status = pausedWorkerHold(state, task, run, slots)
			if status == "" && remainingCapacity(state) == 0 {
				status = "Waiting for an agent slot"
			}
			status = firstNonempty(status, "Waiting to resume repair in the original session")
		}
	case repairManual:
		status = r.Reason
		if r.Failure.Operation == projectReviewOperation {
			status = "Changes requested · " + status
		}
	}
	return &approvalRepairRequested{RepairID: r.ID, Reason: strings.Join(nonempty(status, r.Failure.Message), " · ")}
}

func (r *approvalRepair) marker() string { return "Agent Dashboard repair " + r.ID }

func (r *approvalRepair) prompt(run *Run) string {
	conflicts := ""
	for _, path := range r.Failure.Conflicts {
		conflicts += fmt.Sprintf("\n- %q", path)
	}
	if conflicts != "" {
		conflicts = "\n\nConflicting paths" + conflicts
	}
	failure := r.Failure
	diagnostic := strings.Join(nonempty(failure.Message, failure.Output), "\n")
	if failure.Kind == "verification" {
		return fmt.Sprintf(`%s

Verification of %s could not complete.
%s

Continue in the existing task worktree %q on branch %q. Use this task definition for verification.

%s

%s

Acceptance criteria:
- %s

Fix failed checks or refresh stale evidence, then rerun the relevant checks and provide a fresh Handoff and verification report. Ask for human input if a decision is still needed.`,
			r.marker(), run.Spec.ID, diagnostic, run.Worktree, run.Branch, run.Spec.Title, run.Spec.Description,
			strings.Join(run.Spec.Acceptance, "\n- ")) + verificationInstructions(*run)
	}
	introduction := "Approval of " + run.Spec.ID + " stopped at this Git operation."
	if failure.Operation == projectReviewOperation {
		introduction = "Project-agent review returned " + run.Spec.ID + " for fixes."
	}
	return fmt.Sprintf(`%s

%s
%s
%s

Task worktree %q
Task branch %q at %s
Integration target %q at %s when approval failed%s

Repair the result only in the task worktree, on its recorded branch. Check the worktree and target branch before editing and account for changes since the failed approval. Preserve unrelated changes and ask for human input if ownership or the intended resolution is unclear. Leave the shared checkout, drafts, staging area, and integration branch intact. Commit the corrected task result, run the relevant tests again, and report the commit and test results in your handoff for fresh review.`,
		r.marker(), introduction, failure.Operation, diagnostic,
		run.Worktree, run.Branch, firstNonempty(failure.SourceCommit, run.Base), failure.TargetBranch, failure.TargetCommit, conflicts) + verificationInstructions(*run)
}

func queuedApprovalRepair(state State, task *Task, slots projectWorkerSlots) bool {
	run := state.Runs[task.RunID]
	repair := run.currentRepair()
	return repair != nil && repair.State == repairQueued && run.Phase == phaseReview &&
		task.ReviewKind == "repair" && repairHold(state, task, run, slots) == ""
}

var errRepairResultChanged = errors.New("The task worktree or integration target changed. Review the current result.")

func (e *Engine) resumeApprovalRepair(ctx context.Context, claim Run) (string, error) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return "", err
	}
	task := state.Tasks[claim.TaskKey]
	run := state.Runs[claim.ID]
	repair := run.currentRepair()
	if task == nil || task.RunID != claim.ID || repair == nil || run.Phase != phaseRepairStarting {
		return "", errRepairResultChanged
	}
	if reason := repairHold(state, task, run, countProjectWorkers(state)[task.ProjectID]); reason != "" {
		return "", &HoldError{Kind: "deferred", Reason: reason}
	}
	project := state.Projects[task.ProjectID]
	session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
	if project == nil || !sameDirectory(run.Worktree, session.CWD) ||
		integrationBranch(ctx, *project) != repair.Failure.TargetBranch {
		return "", errRepairResultChanged
	}
	target, err := integrationHead(ctx, *project)
	if err != nil || (repair.Failure.ProjectReviewID != "" && (target != repair.Failure.TargetCommit || !currentTaskDefinition(state, task, run))) ||
		(repair.Failure.Kind != "verification" && repair.Failure.Operation != projectReviewOperation && repair.SourceSnapshot == "" &&
			containsCommit(ctx, project.Path, target, repair.Failure.SourceCommit)) {
		return "", errRepairResultChanged
	}
	commit, problem := reviewedCommit(ctx, *project, run)
	if repair.Failure.Kind == "verification" {
		if !currentTaskDefinition(state, task, run) || problem != nil || firstNonempty(commit, run.Base) != repair.Failure.SourceCommit {
			return "", errRepairResultChanged
		}
	} else if repair.SourceSnapshot != "" {
		var incomplete *approvalFailure
		if !errors.As(problem, &incomplete) || incomplete.SourceCommit != repair.Failure.SourceCommit ||
			incomplete.snapshot != repair.SourceSnapshot {
			return "", errRepairResultChanged
		}
	} else if problem != nil || commit != repair.Failure.SourceCommit {
		return "", errRepairResultChanged
	}
	provider := e.providers[run.Agent]
	if provider == nil {
		return "", &HoldError{Kind: "subscription", Reason: "The original agent is unavailable"}
	}
	details, err := provider.Details(ctx, *session)
	if err != nil {
		return "", err
	}
	if details.Session.ID != session.ID || !sameDirectory(run.Worktree, details.Session.CWD) {
		return "", errRepairResultChanged
	}
	if details.Session.Status == SessionActive || details.Session.Status == SessionWaiting || len(details.Requests) != 0 {
		return "", &HoldError{Kind: "session", Reason: "Finish the current turn in the original session"}
	}
	codex, native := provider.(*Codex)
	if proof := run.currentProjectReview(); repair.Failure.ProjectReviewID != "" && native &&
		proof != nil && proof.WorkerTurn != "" && details.Session.TurnID != proof.WorkerTurn {
		return "", errRepairResultChanged
	}
	reply := Reply{Text: repair.prompt(run), project: project, beforeTurn: func() error {
		return e.store.Change(ctx, func(state *State) error {
			current, stored := state.Tasks[task.Key], state.Runs[run.ID]
			pending := stored.currentRepair()
			registered := state.Projects[task.ProjectID]
			if current == nil || current.RunID != run.ID || pending == nil || pending.ID != repair.ID ||
				pending.State != repairQueued || stored.Phase != phaseRepairStarting || stored.SessionID != session.ID ||
				registered == nil || registered.IntegrationBranch != project.IntegrationBranch {
				return errRepairResultChanged
			}
			if reason := repairHold(*state, current, stored, countProjectWorkers(*state)[current.ProjectID]); reason != "" {
				return &HoldError{Kind: "deferred", Reason: reason}
			}
			if registered.CodexApprovalReviewer != project.CodexApprovalReviewer ||
				registered.PlanningSession != project.PlanningSession || registered.PlanningAgent != project.PlanningAgent {
				return &HoldError{Kind: "deferred", Reason: "Using the updated project approval settings"}
			}
			if repair.Failure.ProjectReviewID != "" {
				if !currentTaskDefinition(*state, current, stored) || checkReviewRepairTarget(ctx, *registered, stored, &pending.Failure) != nil {
					return errRepairResultChanged
				}
			}
			// From here onward a lost response must be reconciled with the native
			// transcript before anyone attempts to send this repair again.
			pending.State, pending.Reason = repairSending, ""
			pending.WorkerTurn, pending.SendingAt = details.Session.TurnID, nowMillis()
			return nil
		})
	}}
	if native {
		return codex.replyTurn(ctx, *session, reply)
	}
	return "", provider.Reply(ctx, *session, reply)
}

func (e *Engine) settleApprovalRepair(claim Run, nativeID string, problem error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	err := e.store.Change(ctx, func(state *State) error {
		task, run := state.Tasks[claim.TaskKey], state.Runs[claim.ID]
		repair := run.currentRepair()
		if task == nil || task.RunID != claim.ID || repair == nil || repair.ID != claim.currentRepair().ID ||
			run.Phase != phaseRepairStarting {
			return nil
		}
		run.Phase = phaseReview
		session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
		var hold *HoldError
		var rejected *rpcError
		switch {
		case problem == nil && repair.State == repairSending && (nativeID != "" || repair.WorkerTurn == ""):
			repair.State, repair.Reason, repair.NativeTurn = repairSent, "", nativeID
			if session != nil && (nativeID == "" || session.TurnID != nativeID) && !session.Input.pending() {
				waiting := session.awaitsTurnInput(nativeID, 0)
				receiptAt := nowMillis()
				session.TurnID, session.Updated = nativeID, max(receiptAt, session.Updated)
				switch {
				case waiting && nativeID != "":
					waitAt := session.activityEvents().LastWaitAt
					if waitAt == 0 {
						waitAt = receiptAt
					}
					session.activeTime = activeTimeObservation{at: waitAt, runID: run.ID, waitTurn: nativeID}
				case !waiting:
					session.Status, session.Reason = SessionActive, ""
					if nativeID != "" {
						session.activeTime = activeTimeObservation{at: receiptAt, runID: run.ID}
					}
				}
			}
		case errors.Is(problem, errRepairResultChanged):
			repair.State, repair.Reason = repairFinished, problem.Error()
			run.Updated = max(nowMillis(), run.Updated+1)
			task.Status, task.ReviewKind, task.Reason = Review, "final", repair.Reason
			return nil
		case errors.As(problem, &hold):
			repair.State, repair.Reason = repairQueued, hold.Reason
			if hold.Kind != "deferred" {
				task.RetryAt = nowMillis() + 4000
			}
			if hold.Kind == "subscription" || hold.Kind == "quota" {
				state.Providers[run.Agent] = ProviderHealth{Reason: hold.Reason, HoldUntil: nowMillis() + 45000}
			}
		case errors.As(problem, &rejected):
			repair.State, repair.Reason = repairManual, "Open the original session. "+rejected.Error()
		case repair.State == repairSending:
			repair.Reason = "Checking delivery in the original session"
		default:
			repair.Reason = "Checking the original session"
			if problem != nil {
				repair.Reason = bounded(problem.Error(), 650)
			}
			task.RetryAt = nowMillis() + 4000
		}
		if session != nil {
			updateRunFromSession(state, task, run, *session)
		}
		return nil
	})
	if err != nil {
		slog.Warn("save approval repair dispatch", "task", claim.TaskKey, "error", err)
	}
}

func (e *Engine) restoreApprovalRepairs(ctx context.Context) {
	if err := e.store.Change(ctx, func(state *State) error {
		for _, task := range state.Tasks {
			run := state.Runs[task.RunID]
			if run == nil {
				continue
			}
			if run.Phase == phaseRepairStarting {
				run.Phase = phaseReview
			}
			if repair := run.currentRepair(); repair != nil && task.ReviewKind == "repair" {
				task.Status = repair.lane()
			}
		}
		return nil
	}); err != nil {
		slog.Warn("restore approval repairs", "error", err)
	}
}

func (e *Engine) recheckGitRepairs(ctx context.Context) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	for _, task := range state.Tasks {
		run, project := state.Runs[task.RunID], state.Projects[task.ProjectID]
		repair := run.currentRepair()
		if task.ReviewKind != "repair" || repair == nil || run.Phase != phaseReview ||
			(repair.State != repairQueued && repair.State != repairManual) || repair.Failure.Kind != "" ||
			project == nil || project.Paused {
			continue
		}
		session := state.Sessions[sessionKey(run.Agent, run.SessionID)]
		if session == nil || !finishedSession(*session) {
			continue
		}
		branch := integrationBranch(ctx, *project)
		target, err := integrationHead(ctx, *project)
		if err != nil {
			continue
		}
		commit, err := reviewedCommit(ctx, *project, run)
		reviewCurrent := repair.Failure.ProjectReviewID == "" ||
			(currentTaskDefinition(state, task, run) && checkReviewRepairTarget(ctx, *project, run, &repair.Failure) == nil)
		if err != nil || (repair.SourceSnapshot == "" && commit == repair.Failure.SourceCommit &&
			branch == repair.Failure.TargetBranch && target == repair.Failure.TargetCommit && reviewCurrent) {
			continue
		}
		// The old diagnosis describes a different checkout or target. Re-evaluate
		// the finished result before sending a repair for the old Git state.
		_ = e.store.Change(ctx, func(state *State) error {
			current, stored := state.Tasks[task.Key], state.Runs[run.ID]
			pending := stored.currentRepair()
			latest := state.Sessions[sessionKey(run.Agent, run.SessionID)]
			if current == nil || current.RunID != run.ID || current.ReviewKind != "repair" || pending == nil ||
				pending.ID != repair.ID || pending.State != repair.State || stored.Phase != phaseReview ||
				stored.Updated != run.Updated || latest == nil || !finishedSession(*latest) {
				return nil
			}
			pending.State, pending.Reason = repairFinished, "The task checkout or integration target changed."
			updateRunFromSession(state, current, stored, *latest)
			return nil
		})
	}
}

func (e *Engine) confirmApprovalRepairs(ctx context.Context) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return
	}
	for _, task := range state.Tasks {
		run := state.Runs[task.RunID]
		repair := run.currentRepair()
		if repair == nil || repair.State != repairSending || run.Phase == phaseRepairStarting || !state.Providers[run.Agent].Ready {
			continue
		}
		provider, session := e.providers[run.Agent], state.Sessions[sessionKey(run.Agent, run.SessionID)]
		if provider == nil || session == nil {
			continue
		}
		probe, cancel := context.WithTimeout(ctx, 4*time.Second)
		observed, native, next := observeApprovalRepair(probe, provider, *session, repair)
		cancel()
		if next == "" {
			continue
		}
		if err := e.store.Change(ctx, func(state *State) error {
			current, stored := state.Tasks[task.Key], state.Runs[run.ID]
			pending := stored.currentRepair()
			key := sessionKey(run.Agent, run.SessionID)
			latest := state.Sessions[key]
			if current == nil || current.RunID != run.ID || pending == nil || pending.ID != repair.ID ||
				pending.State != repairSending || stored.SessionID != session.ID || latest == nil ||
				latest.Updated > observed.Updated {
				return nil
			}
			pending.State, pending.NativeTurn, pending.Reason = next, native, ""
			if next == repairManual {
				pending.Reason = "Delivery is unconfirmed. Check the original session before sending the repair prompt."
			}
			stored.Updated = max(nowMillis(), stored.Updated+1)
			observed.activeTime.runID = stored.ID
			state.Sessions[key] = &observed
			updateRunFromSession(state, current, stored, observed)
			return nil
		}); err != nil {
			slog.Warn("confirm approval repair delivery", "task", task.Key, "error", err)
		}
	}
}

func observeApprovalRepair(ctx context.Context, provider Provider, session Session, repair *approvalRepair) (Session, string, string) {
	if codex, ok := provider.(*Codex); ok {
		client, err := codex.connected(ctx)
		if err != nil {
			return session, "", ""
		}
		thread, err := codex.readCoordinationThread(ctx, client, session)
		if err != nil {
			if errors.Is(err, errManagedCodexThreadMissing) && !session.Input.pending() && session.Status != SessionWaiting &&
				nowMillis()-repair.SendingAt >= 15000 {
				return session, "", repairManual
			}
			return session, "", ""
		}
		observed := codex.planningObservation(thread, session)
		for _, turn := range thread.Turns {
			if turnHasPrompt(turn, repair.marker()) {
				return *observed, turn.ID, repairSent
			}
		}
		if !finishedSession(*observed) || nowMillis()-repair.SendingAt < 15000 {
			return *observed, "", ""
		}
		if (thread.Status.Type == "idle" || thread.Status.Type == "notLoaded") &&
			len(thread.Turns) > 0 && repair.WorkerTurn != "" && thread.Turns[len(thread.Turns)-1].ID == repair.WorkerTurn {
			// The saved transcript still ends at the result being repaired.
			// replyTurn resumes this same thread before sending the queued feedback.
			return *observed, "", repairQueued
		}
		return *observed, "", repairManual
	}
	details, err := provider.Details(ctx, session)
	if err != nil || details.Session.ID != session.ID {
		return session, "", ""
	}
	for _, entry := range details.Activity {
		if entry.Kind == "user" && strings.HasPrefix(entry.Text, repair.marker()+"\n") {
			return details.Session, "", repairSent
		}
	}
	if finishedSession(details.Session) {
		return details.Session, "", repairManual
	}
	return details.Session, "", ""
}

func (e *Engine) prepareApprovalRepair(ctx context.Context, key, repairID string) (resultPreparation, error) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return resultPreparation{}, err
	}
	task, run, err := runForTask(state, key)
	if err != nil {
		return resultPreparation{}, err
	}
	repair := run.currentRepair()
	if repair == nil || repair.ID != repairID || repair.State != repairManual || task.ReviewKind != "repair" {
		return resultPreparation{}, errors.New("open the current repair on the card")
	}
	if reason := repairHold(state, task, run, countProjectWorkers(state)[task.ProjectID]); reason != "" {
		return resultPreparation{}, errors.New(reason)
	}
	session, err := sessionForRun(state, run)
	if err != nil {
		return resultPreparation{}, err
	}
	return resultPreparation{Session: &session, Prompt: repair.prompt(run), Reason: repair.Reason}, nil
}
