// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestApproveLinkedVerificationPreservesSharedCheckout(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex"))
	publishTestPlan(t, store, project)
	engine, provider, originalKey := importedReviewFixture(t, store, project.Path)
	key := projectTaskKey(project.ID, "APP-01")
	original := readState(t, store)
	runID := original.Tasks[originalKey].RunID
	must(t, engine.LinkImported(ctx, originalKey, key))
	provider.response("I verified both boards kept the same card and session after a runner restart.")
	originalSession := sessionKey(CodexAgent, "original")
	session := readState(t, store).Sessions[originalSession]

	write(t, filepath.Join(project.Path, "tracked.txt"), "staged draft\n")
	gitMust(t, project.Path, "add", "tracked.txt")
	write(t, filepath.Join(project.Path, "tracked.txt"), "unstaged draft\n")
	write(t, filepath.Join(project.Path, "notes.txt"), "untracked draft\n")
	snapshot := checkoutSnapshot(t, project.Path)
	details, err := engine.Details(ctx, key, false)
	must(t, err)
	result := details.ImportedReview
	if result == nil || !result.CanVerify || result.Commit != "" || result.Blocker != "" {
		t.Fatalf("verification should use session evidence: %+v", result)
	}
	if details.HandoffDraft != "I verified both boards kept the same card and session after a runner restart." {
		t.Fatalf("the original response did not prefill the verification evidence: %q", details.HandoffDraft)
	}
	evidence := "Confirmed discovery, deduplication, and original session reuse after restarting."
	review := acceptance{Approve: true, RunID: runID, ResultID: result.ID, Handoff: evidence}
	if err := engine.accept(ctx, key, review); err == nil || !strings.Contains(err.Error(), "confirm") {
		t.Fatalf("approval without a result selection should stay in Review: %v", err)
	}
	review.VerificationOnly, review.Handoff = true, "  "
	if err := engine.accept(ctx, key, review); err == nil || !strings.Contains(err.Error(), "evidence") {
		t.Fatalf("verification requires evidence: %v", err)
	}
	review.Handoff = evidence
	must(t, engine.accept(ctx, key, review))
	must(t, engine.accept(ctx, key, review))

	state := readState(t, store)
	run := state.Runs[runID]
	if task := state.Tasks[key]; task.Status != Done || task.RunID != runID || task.Integration != "" ||
		task.Deliverable != evidence || run.Handoff != evidence || run.SessionID != session.ID || run.AcceptedAt == 0 {
		t.Fatalf("approval lost verification evidence or the original run: %+v, %+v", task, run)
	}
	if len(state.Runs) != 1 || len(state.Sessions) != 1 || *state.Sessions[originalSession] != *session || provider.starts != 0 || provider.replied != "" {
		t.Fatal("approval changed the original session")
	}
	if after := checkoutSnapshot(t, project.Path); !reflect.DeepEqual(after, snapshot) {
		t.Fatalf("approval changed the shared checkout: %+v", after)
	}
	for name, want := range map[string]string{"tracked.txt": "unstaged draft\n", "notes.txt": "untracked draft\n"} {
		got, err := os.ReadFile(filepath.Join(project.Path, name))
		must(t, err)
		if string(got) != want {
			t.Fatalf("approval changed %s", name)
		}
	}
}

func TestApproveImportedExactCommit(t *testing.T) {
	for _, integrated := range []bool{false, true} {
		name := "integrate"
		if integrated {
			name = "already integrated"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store, root := testStore(t)
			project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
			worktree := filepath.Join(root, "original")
			gitMust(t, project.Path, "worktree", "add", "-b", "outside", worktree)
			engine, provider, key := importedReviewFixture(t, store, worktree)
			if readState(t, store).Tasks[key].ProjectID != project.ID {
				t.Fatal("the original worktree did not map to the project")
			}
			write(t, filepath.Join(worktree, "result.txt"), "reviewed result\n")
			gitMust(t, worktree, "add", "result.txt")
			gitMust(t, worktree, "commit", "-m", "Reviewed result")
			commit := gitMust(t, worktree, "rev-parse", "HEAD")
			write(t, filepath.Join(worktree, "other.txt"), "an unrelated later commit\n")
			gitMust(t, worktree, "add", "other.txt")
			gitMust(t, worktree, "commit", "-m", "Unrelated")
			write(t, filepath.Join(worktree, "tracked.txt"), "original checkout staged draft\n")
			gitMust(t, worktree, "add", "tracked.txt")
			original := checkoutSnapshot(t, worktree)

			// The integration branch has advanced independently of the task commit.
			write(t, filepath.Join(project.Path, "parallel.txt"), "parallel review\n")
			gitMust(t, project.Path, "add", "parallel.txt")
			gitMust(t, project.Path, "commit", "-m", "Parallel change")
			if integrated {
				gitMust(t, project.Path, "merge", "--no-edit", commit)
			}
			write(t, filepath.Join(project.Path, "tracked.txt"), "integration checkout staged draft\n")
			gitMust(t, project.Path, "add", "tracked.txt")
			write(t, filepath.Join(project.Path, "notes.txt"), "untracked draft\n")
			draftStatus := gitMust(t, project.Path, "status", "--porcelain=v1")
			draftIndex := gitMust(t, project.Path, "diff", "--cached")
			head := gitMust(t, project.Path, "rev-parse", "HEAD")

			provider.response("Verified the result.\n- **Commit:** `" + commit[:12] + "`")
			details, err := engine.Details(ctx, key, false)
			must(t, err)
			result := details.ImportedReview
			if result.Commit != commit || result.Subject != "Reviewed result" || result.Branch != project.IntegrationBranch ||
				result.Integrated != integrated || result.CanVerify || result.Blocker != "" {
				t.Fatalf("the card did not identify the reviewed commit: %+v", result)
			}
			patch, err := engine.reviewedPatch(ctx, key, result.ID)
			must(t, err)
			if !strings.Contains(patch, "+reviewed result") || strings.Contains(patch, "other.txt") || strings.Contains(patch, "staged draft") {
				t.Fatalf("the patch includes changes outside the reviewed commit: %s", patch)
			}
			task := readState(t, store).Tasks[key]
			review := acceptance{Approve: true, RunID: task.RunID, ResultID: result.ID, Handoff: "Reviewed the fixture commit."}
			provider.response("An updated result.\nCommit: " + commit)
			if err := engine.accept(ctx, key, review); err == nil || !strings.Contains(err.Error(), "session result changed") {
				t.Fatalf("accepted a revised result that was never shown to the reviewer: %v", err)
			}
			if got := gitMust(t, project.Path, "rev-parse", "HEAD"); got != head {
				t.Fatal("stale approval moved the integration branch")
			}
			details, err = engine.Details(ctx, key, false)
			must(t, err)
			review.ResultID = details.ImportedReview.ID
			must(t, engine.accept(ctx, key, review))
			state := readState(t, store)
			if task := state.Tasks[key]; task.Status != Done || task.Integration != commit ||
				state.Runs[task.RunID].Handoff != review.Handoff {
				t.Fatalf("the exact commit and handoff were not accepted: %+v", task)
			}
			if after := gitMust(t, project.Path, "rev-parse", "HEAD"); integrated && after != head {
				t.Fatal("approval changed the history of an already integrated result")
			}
			gitMust(t, project.Path, "merge-base", "--is-ancestor", commit, "HEAD")
			if _, err := os.Stat(filepath.Join(project.Path, "other.txt")); !os.IsNotExist(err) {
				t.Fatal("approval integrated a later unrelated commit")
			}
			after := checkoutSnapshot(t, worktree)
			// The shared repository's integration ref may have moved.
			delete(after, "refs")
			delete(original, "refs")
			if !reflect.DeepEqual(after, original) || gitMust(t, project.Path, "status", "--porcelain=v1") != draftStatus ||
				gitMust(t, project.Path, "diff", "--cached") != draftIndex {
				t.Fatal("approval changed local drafts or the original task checkout")
			}
		})
	}
}

func TestImportedApprovalBlocksAmbiguousResultsAndRoutesPreparation(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	engine, provider, key := importedReviewFixture(t, store, project.Path)
	runID := readState(t, store).Tasks[key].RunID
	gitMust(t, project.Path, "switch", "-c", "shared-drafts")
	write(t, filepath.Join(project.Path, "unrelated.txt"), "unreviewed ancestor\n")
	gitMust(t, project.Path, "add", "unrelated.txt")
	gitMust(t, project.Path, "commit", "-m", "Another task")
	ancestor := gitMust(t, project.Path, "rev-parse", "HEAD")
	write(t, filepath.Join(project.Path, "result.txt"), "task change\n")
	gitMust(t, project.Path, "add", "result.txt")
	gitMust(t, project.Path, "commit", "-m", "Task result")
	commit := gitMust(t, project.Path, "rev-parse", "HEAD")
	write(t, filepath.Join(project.Path, "tracked.txt"), "staged draft\n")
	gitMust(t, project.Path, "add", "tracked.txt")
	snapshot := checkoutSnapshot(t, project.Path)

	for _, fixture := range []struct{ response, blocker string }{
		{"The result needs another check.\nResult: pending", "still needs work"},
		{"Commit: deadbeef", "could not be verified"},
		{"Commit: " + ancestor + "\nCommit: " + commit, "multiple Git commits"},
		{"Commit: " + commit, "history outside the reviewed commit"},
	} {
		provider.response(fixture.response)
		details, err := engine.Details(ctx, key, false)
		must(t, err)
		result := details.ImportedReview
		if !strings.Contains(result.Blocker, fixture.blocker) || result.CanVerify || !result.CanPrepare || result.ID != "" {
			t.Fatalf("expected an actionable blocker %q: %+v", fixture.blocker, result)
		}
		review := acceptance{Approve: true, RunID: runID, VerificationOnly: true, Handoff: "Reviewed."}
		if err := engine.accept(ctx, key, review); err == nil || !strings.Contains(err.Error(), fixture.blocker) {
			t.Fatalf("ambiguous result should stay in Review: %v", err)
		}
	}
	provider.activity = []Activity{
		{Kind: "assistant", Text: "Commit: " + commit},
		{Kind: "user", Text: "Try another approach."},
		{Kind: "files", Text: "tracked.txt"},
		{Kind: "assistant", Text: "I made the edits."},
	}
	details, err := engine.Details(ctx, key, false)
	must(t, err)
	if result := details.ImportedReview; result.Commit != "" || result.CanVerify || !strings.Contains(result.Blocker, "reports file edits") {
		t.Fatalf("the current turn's edits should block approval of an older commit: %+v", result)
	}
	if state := readState(t, store); state.Tasks[key].Status != Review || state.Runs[runID].AcceptedAt != 0 {
		t.Fatal("ambiguous result was accepted")
	}
	provider.replyErr = errors.New("reply in the original Codex session")
	preparation, err := engine.prepareImportedResult(ctx, key, runID)
	must(t, err)
	if preparation.Session == nil || preparation.Session.ID != "original" || preparation.Session.CWD != project.Path ||
		preparation.Reason != provider.replyErr.Error() || !strings.Contains(preparation.Prompt, "Keep the shared checkout") ||
		readState(t, store).Tasks[key].Status != Review {
		t.Fatalf("preparation did not route to the relevant session: %+v", preparation)
	}
	provider.replyErr = nil
	preparation, err = engine.prepareImportedResult(ctx, key, runID)
	must(t, err)
	if preparation.Prompt != "" || provider.replied != "original" || provider.starts != 0 ||
		!strings.Contains(provider.replyText, "a single commit") {
		t.Fatalf("the runner did not send preparation through the existing session: %+v", preparation)
	}
	state := readState(t, store)
	if state.Tasks[key].RunID != runID || state.Tasks[key].Status != InProgress || state.Runs[runID].AcceptedAt != 0 {
		t.Fatal("preparation replaced or accepted the run")
	}
	if after := checkoutSnapshot(t, project.Path); !reflect.DeepEqual(after, snapshot) {
		t.Fatalf("preparation changed the shared checkout: %+v", after)
	}
}

func TestImportedApprovalRequiresOriginalRepository(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	other := filepath.Join(root, "another-checkout")
	gitMust(t, root, "clone", "--no-local", project.Path, other)
	engine, provider, key := importedReviewFixture(t, store, other)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex"))
	publishTestPlan(t, store, project)
	linked := projectTaskKey(project.ID, "APP-01")
	must(t, engine.LinkImported(ctx, key, linked))
	provider.response("Commit: " + gitMust(t, other, "rev-parse", "HEAD"))
	details, err := engine.Details(ctx, linked, false)
	must(t, err)
	if result := details.ImportedReview; result.ID != "" || result.CanVerify || !strings.Contains(result.Blocker, "matched to the project's Git repository") {
		t.Fatalf("a commit shared by a separate repository did not establish ownership: %+v", result)
	}
}

func TestOptionalReviewDiscoveredSessionNeedsCurrentResult(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	engine, provider, key := importedReviewFixture(t, store, project.Path)
	requireReview := true
	optional := false
	must(t, engine.syncReviewPolicy(ctx, reviewPolicyUpdate{ReviewDefault: &requireReview,
		ReviewFolders: []projectPreferenceUpdate{{Path: project.Path, Folder: &optional}}}))
	provider.response("The working session has ended.")
	engine.reviewFinishedWork(ctx)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	details, err := engine.Details(ctx, key, false)
	must(t, err)
	if result := details.ImportedReview; board.Tasks[key].Status != Review || board.Blocked[key] == "" ||
		result.ID != "" || result.CanVerify || !result.CanPrepare || !strings.Contains(result.Blocker, "no verified result") {
		t.Fatalf("an unverified discovered session should show a reason and preparation action: %+v, %q", result, board.Blocked[key])
	}
	provider.response("[[dashboard:needs-input]]\nWhich branch should I use?")
	details, err = engine.Details(ctx, key, false)
	must(t, err)
	if result := details.ImportedReview; result.CanPrepare || result.ID != "" || !strings.Contains(result.Blocker, "Which branch should I use?") {
		t.Fatalf("a human request should remain in its original session: %+v", result)
	}
	provider.response("Result: verification only\nThe status matched the fixture.")
	details, err = engine.Details(ctx, key, false)
	must(t, err)
	if result := details.ImportedReview; result.ID == "" || !result.CanVerify || result.Blocker != "" {
		t.Fatalf("a current declared result should be available for manual verification: %+v", result)
	}
}

func TestImportedApprovalPreservesIgnoredDraftOnIntegration(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	worktree := filepath.Join(root, "original")
	gitMust(t, project.Path, "worktree", "add", "-b", "outside", worktree)
	engine, provider, key := importedReviewFixture(t, store, worktree)
	write(t, filepath.Join(project.Path, ".git", "info", "exclude"), "draft.txt\n")
	draft := filepath.Join(project.Path, "draft.txt")
	write(t, draft, "ignored draft\n")
	write(t, filepath.Join(worktree, "draft.txt"), "reviewed content\n")
	gitMust(t, worktree, "add", "-f", "draft.txt")
	gitMust(t, worktree, "commit", "-m", "Track draft.txt")
	provider.response("Commit: " + gitMust(t, worktree, "rev-parse", "HEAD"))
	details, err := engine.Details(ctx, key, false)
	must(t, err)
	before := checkoutSnapshot(t, project.Path)
	err = engine.accept(ctx, key, acceptance{Approve: true, ResultID: details.ImportedReview.ID})
	if err == nil || !strings.Contains(err.Error(), "draft.txt") {
		t.Fatalf("expected an overlapping ignored draft to block integration: %v", err)
	}
	content, err := os.ReadFile(draft)
	must(t, err)
	if string(content) != "ignored draft\n" || readState(t, store).Tasks[key].Status != Review ||
		!reflect.DeepEqual(checkoutSnapshot(t, project.Path), before) {
		t.Fatal("failed integration changed the draft, the checkout, or the card")
	}
}

type importedReviewProvider struct {
	*simulator
	activity  []Activity
	replyErr  error
	replyText string
}

func (p *importedReviewProvider) response(text string) {
	p.activity = []Activity{{Kind: "user", Text: "Verify the task result."}, {Kind: "assistant", Text: text}}
}

func (p *importedReviewProvider) Details(_ context.Context, session Session) (SessionDetails, error) {
	return SessionDetails{Session: session, Activity: p.activity}, nil
}

func (p *importedReviewProvider) Reply(ctx context.Context, session Session, reply Reply) error {
	if p.replyErr != nil {
		return p.replyErr
	}
	p.replyText = reply.Text
	return p.simulator.Reply(ctx, session, reply)
}

func importedReviewFixture(t *testing.T, store *Store, directory string) (*Engine, *importedReviewProvider, string) {
	t.Helper()
	engine, codex, _ := simulatedEngine(store)
	provider := &importedReviewProvider{simulator: codex}
	engine.providers[CodexAgent] = provider
	session := Session{ID: "original", Title: "Outside work", CWD: directory, Agent: CodexAgent, Status: SessionActive}
	must(t, engine.applySnapshot(context.Background(), providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
	session.Status = SessionDone
	must(t, engine.applySnapshot(context.Background(), providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
	return engine, provider, "external:" + sessionKey(CodexAgent, session.ID)
}

func checkoutSnapshot(t *testing.T, directory string) map[string]string {
	t.Helper()
	return map[string]string{
		"head":   gitMust(t, directory, "rev-parse", "HEAD"),
		"branch": gitMust(t, directory, "branch", "--show-current"),
		"refs":   gitMust(t, directory, "show-ref"),
		"index":  gitMust(t, directory, "ls-files", "--stage"),
		"status": gitMust(t, directory, "status", "--porcelain=v1"),
		"diff":   gitMust(t, directory, "diff"),
	}
}
