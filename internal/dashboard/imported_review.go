// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

type importedReview struct {
	ID         string `json:"id,omitempty"`
	Commit     string `json:"commit,omitempty"`
	Subject    string `json:"subject,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Integrated bool   `json:"integrated,omitempty"`
	CanVerify  bool   `json:"canVerify,omitempty"`
	CanPrepare bool   `json:"canPrepare,omitempty"`
	Blocker    string `json:"blocker,omitempty"`
	parent     string
}

func inspectImportedResult(ctx context.Context, project *Project, run *Run, recorded Session, details SessionDetails, requireResult bool) (result importedReview) {
	if details.Session.ID != run.SessionID || details.Session.Agent != run.Agent {
		result.Blocker = "The original session could not be verified."
		return
	}
	for _, input := range []*codexInput{details.Session.Input, recorded.Input} {
		if input.pending() {
			result.Blocker = input.Question
			return
		}
	}
	if recorded.Status == SessionActive || recorded.Status == SessionWaiting ||
		details.Session.Status == SessionActive || details.Session.Status == SessionWaiting || len(details.Requests) != 0 {
		result.Blocker = "Finish the active turn and answer any pending requests in the original session."
		return
	}
	result.CanPrepare = true
	if details.Session.Status == SessionFailed {
		result.Blocker = "The original session stopped before it finished the result."
		return
	}
	response, editedFiles := latestImportedResponse(details.Activity)
	if reason := needsInputReason(response); reason != "" {
		result.CanPrepare, result.Blocker = false, reason
		return
	}
	if response == "" {
		result.Blocker = "The latest response from the original session is unavailable."
		return
	}
	if !finishedSession(details.Session) {
		result.Blocker = "The runner could not confirm that the original session finished this result."
		return
	}
	claim, verification, err := importedResultClaim(response)
	if err != nil {
		result.Blocker = err.Error()
		return
	}
	if details.logOnly && (claim != "" || requireResult) {
		result.Blocker = "The runner could not verify the result against the original conversation."
		return
	}
	if claim == "" {
		if editedFiles && !verification {
			result.Blocker = "The latest turn reports file edits but gives no task commit."
			return
		}
		if requireResult && !verification {
			result.Blocker = "The latest response identifies no verified result. Ask the original session for a commit or verification evidence."
			return
		}
		result.CanVerify = true
	} else if err := identifyImportedCommit(ctx, project, run, claim, &result); err != nil {
		result.Blocker = err.Error()
		return
	}
	// Bind approval to the inspected response, immutable commit and destination.
	result.ID = revisionOf([]byte(strings.Join([]string{run.ID, response, result.Commit, result.Branch}, "\x00")))
	return
}

func latestImportedResponse(activity []Activity) (response string, editedFiles bool) {
	for i := len(activity) - 1; i >= 0; i-- {
		entry := activity[i]
		switch entry.Kind {
		case "user":
			return
		case "assistant":
			if !entry.commentary {
				response = firstNonempty(response, strings.TrimSpace(entry.Text))
			}
		case "files":
			editedFiles = true
		}
	}
	return
}

func importedResultClaim(response string) (commit string, verification bool, err error) {
	inCode := false
	for _, line := range strings.Split(response, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			continue
		}
		line = strings.TrimPrefix(line, "- ")
		label, value, ok := strings.Cut(strings.ReplaceAll(line, "**", ""), ":")
		if !ok {
			continue
		}
		value = strings.ToLower(strings.TrimSpace(value))
		if strings.EqualFold(strings.TrimSpace(label), "result") {
			switch {
			case value == "pending":
				return "", false, errors.New("The original session reported that the result still needs work.")
			case value == "verification only" || value == "verification-only":
				verification = true
				continue
			case strings.HasPrefix(value, "commit "):
				value = strings.TrimSpace(strings.TrimPrefix(value, "commit "))
			default:
				continue
			}
		} else if !strings.EqualFold(strings.TrimSpace(label), "commit") {
			continue
		}
		value = strings.Trim(value, "`")
		if !commitID.MatchString(value) {
			return "", false, errors.New("The original session did not identify a single Git commit for this result.")
		}
		if commit != "" && commit != value {
			return "", false, errors.New("The original session identified multiple Git commits for this result.")
		}
		commit = value
	}
	if verification && commit != "" {
		return "", false, errors.New("The original session reported both a Git commit and a verification-only result.")
	}
	return
}

func identifyImportedCommit(ctx context.Context, project *Project, run *Run, claim string, result *importedReview) error {
	if project == nil {
		return errors.New("Register the matching project before approving this commit.")
	}
	common, _ := gitLocation(ctx, run.Worktree)
	projectCommon, _ := gitLocation(ctx, project.Path)
	if common == "" || common != projectCommon {
		return errors.New("The recorded session checkout could not be matched to the project's Git repository.")
	}
	output, err := gitText(ctx, run.Worktree, "show", "--no-patch", "--no-notes", "--no-show-signature",
		"--format=%H%x00%P%x00%s", claim+"^{commit}", "--")
	info := strings.SplitN(output, "\x00", 3)
	if err != nil || len(info) != 3 || !strings.HasPrefix(info[0], claim) {
		return fmt.Errorf("Commit %s could not be verified in the original session's repository.", claim)
	}
	commit := info[0]
	target := *project
	target.IntegrationBranch = integrationBranch(ctx, target)
	head, err := integrationHead(ctx, target)
	if err != nil {
		return err
	}
	integrated := containsCommit(ctx, project.Path, head, commit)
	parents := strings.Fields(info[1])
	if !integrated {
		// Integrating a tip would also integrate all of its unpublished ancestors.
		if len(parents) != 1 || !containsCommit(ctx, project.Path, head, parents[0]) {
			return fmt.Errorf("Integrating commit %s would also introduce history outside the reviewed commit. Ask for a task commit based on %s.", commit, target.IntegrationBranch)
		}
		result.parent = parents[0]
	}
	result.Commit, result.Branch, result.Integrated = commit, target.IntegrationBranch, integrated
	result.Subject = bounded(info[2], 200)
	return nil
}

func (e *Engine) approveImported(ctx context.Context, state State, task *Task, run *Run, review acceptance) (commit, deliverable string, err error) {
	details, err := e.detailsForRun(ctx, state, task, run)
	if err != nil {
		return "", "", err
	}
	result := details.ImportedReview
	if result.Blocker != "" {
		return "", "", errors.New(result.Blocker)
	}
	if review.ResultID == "" || review.ResultID != result.ID {
		return "", "", errors.New("the session result changed while you were reviewing it. Review the current result and try again")
	}
	if result.CanVerify {
		evidence := strings.TrimSpace(review.Handoff)
		if !review.VerificationOnly || evidence == "" {
			return "", "", errors.New("confirm that the reviewed result is verification only and record the evidence")
		}
		return "", evidence, nil
	}
	if review.VerificationOnly {
		return "", "", errors.New("the original session identified a Git commit for this result")
	}
	project := *state.Projects[task.ProjectID]
	project.IntegrationBranch = result.Branch
	if !result.Integrated {
		if err := integrateReview(ctx, project, result.Commit, result.parent); err != nil {
			return "", "", err
		}
	}
	commit, err = integratedCommit(ctx, project, result.Commit)
	return commit, "", err
}

func (e *Engine) reviewedPatch(ctx context.Context, key, resultID string) (string, error) {
	state, err := e.store.Read(ctx)
	if err != nil {
		return "", err
	}
	task, run, err := runForTask(state, key)
	if err != nil {
		return "", err
	}
	details, err := e.detailsForRun(ctx, state, task, run)
	if err != nil {
		return "", err
	}
	result := details.ImportedReview
	if result == nil || result.Commit == "" || resultID != result.ID {
		return "", errors.New("the reviewed commit changed. Open the current review to see its changes")
	}
	return gitText(ctx, run.Worktree, "show", "--no-ext-diff", "--no-textconv", "--no-color", "--no-notes", "--no-show-signature",
		"--format=medium", "--diff-merges=first-parent", "--stat", "--patch", result.Commit, "--")
}

type resultPreparation struct {
	Session *Session `json:"session,omitempty"`
	Prompt  string   `json:"prompt,omitempty"`
	Reason  string   `json:"reason,omitempty"`
}

func (e *Engine) prepareImportedResult(ctx context.Context, key, runID string) (resultPreparation, error) {
	e.approvalMu.Lock()
	defer e.approvalMu.Unlock()
	state, err := e.store.Read(ctx)
	if err != nil {
		return resultPreparation{}, err
	}
	task, run, err := runForTask(state, key)
	if err != nil {
		return resultPreparation{}, err
	}
	if !run.Imported || !readyForApproval(task) || runID != run.ID {
		return resultPreparation{}, errors.New("review the current imported session before requesting preparation")
	}
	details, err := e.detailsForRun(ctx, state, task, run)
	if err != nil {
		return resultPreparation{}, err
	}
	if !details.ImportedReview.CanPrepare {
		return resultPreparation{}, errors.New(details.ImportedReview.Blocker)
	}
	base := "the project's integration branch"
	if project := state.Projects[task.ProjectID]; project != nil {
		if branch := integrationBranch(ctx, *project); branch != "" {
			base = "the project's integration branch " + branch
		}
	}
	prompt := fmt.Sprintf(`Prepare the result for %s (%s) in this session. Review the task history and report what was verified.

For verification only, report "Result: verification only" with the evidence.
For Git changes, use a separate worktree and branch based on %s. Include only changes you can attribute to this task in a single commit. Keep the shared checkout, its drafts, staging area, and branch intact. Report "Commit: <hash>" with the checks you ran.
If the work is unfinished or ownership is unclear, report "Result: pending" and explain what needs attention.`, run.Spec.ID, run.Spec.Title, base)
	if err := e.replyForRun(ctx, state, task, run, Reply{Text: prompt}); err != nil {
		return resultPreparation{Session: &details.Session, Prompt: prompt, Reason: err.Error()}, nil
	}
	return resultPreparation{}, nil
}
