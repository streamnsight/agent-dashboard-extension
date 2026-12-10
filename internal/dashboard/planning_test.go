// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPlanningChoicesFollowProjectAndWorktreeOwnership(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	first := registerTestProject(t, store, filepath.Join(root, "site"), CodexAgent)
	second := registerTestProject(t, store, filepath.Join(root, "site-tools"), ClaudeAgent)
	checkout := filepath.Join(root, "checkout")
	checkoutInsideOtherProject := filepath.Join(second.Path, "site-checkout")
	gitMust(t, first.Path, "worktree", "add", "-b", "test/planning", checkout)
	gitMust(t, first.Path, "worktree", "add", "-b", "test/planning-inside-other", checkoutInsideOtherProject)
	for _, dir := range []string{filepath.Join(first.Path, "docs"), filepath.Join(first.Path, "package"), filepath.Join(checkout, "package", "docs")} {
		must(t, os.MkdirAll(dir, 0o700))
	}
	nested, err := store.Register(ctx, filepath.Join(first.Path, "package"), CodexAgent)
	must(t, err)
	engine, codex, claude := simulatedEngine(store)
	docs := Session{ID: "docs", Agent: CodexAgent, CWD: filepath.Join(first.Path, "docs"), Status: SessionUnknown}
	oldDocs := docs
	oldDocs.Status, oldDocs.FromHook, oldDocs.Updated = SessionActive, true, nowMillis()
	claude.add(Session{ID: "tools", Agent: ClaudeAgent, CWD: second.Path, Status: SessionIdle})
	for _, session := range []Session{
		docs,
		{ID: "site", Agent: CodexAgent, CWD: first.Path},
		{ID: "worktree", Agent: CodexAgent, CWD: checkout},
		{ID: "worktree-inside-other", Agent: CodexAgent, CWD: checkoutInsideOtherProject},
		{ID: "nested", Agent: CodexAgent, CWD: nested.Path},
		{ID: "nested-worktree", Agent: CodexAgent, CWD: filepath.Join(checkout, "package", "docs")},
		{ID: "managed", Agent: CodexAgent, CWD: checkout, Managed: true},
		{ID: "unassigned", Agent: CodexAgent, CWD: root},
		{ID: "task-session", Agent: CodexAgent, CWD: first.Path},
		{ID: "pinned-elsewhere", Agent: CodexAgent, CWD: first.Path},
		{ID: "moved", Agent: CodexAgent, CWD: second.Path},
	} {
		codex.add(session)
	}
	must(t, store.Change(ctx, func(state *State) error {
		state.Sessions[sessionKey(CodexAgent, docs.ID)] = &oldDocs
		state.Sessions[sessionKey(CodexAgent, "moved")] = &Session{ID: "moved", Agent: CodexAgent, CWD: first.Path}
		state.Tasks["site-task"] = &Task{Key: "site-task", Source: "plan", ProjectID: first.ID, RunID: "site-run"}
		state.Runs["site-run"] = &Run{ID: "site-run", TaskKey: "site-task", Agent: CodexAgent, SessionID: "task-session"}
		state.Projects[second.ID].PlanningAgent, state.Projects[second.ID].PlanningSession = CodexAgent, "pinned-elsewhere"
		return nil
	}))

	for _, check := range []struct {
		project Project
		ids     []string
	}{
		{first, []string{"docs", "site", "worktree", "worktree-inside-other"}},
		{second, []string{"moved", "tools"}},
		{nested, []string{"nested", "nested-worktree"}},
	} {
		matches, err := engine.SessionsForPlanning(ctx, check.project.ID, "")
		must(t, err)
		var ids []string
		for _, session := range matches {
			ids = append(ids, session.ID)
			if session.ID == docs.ID && !session.FromHook {
				t.Fatal("the saved inventory displaced the live session observation")
			}
		}
		slices.Sort(ids)
		if !slices.Equal(ids, check.ids) {
			t.Fatalf("%s candidates = %v, want %v", check.project.Name, ids, check.ids)
		}
	}

	for _, id := range []string{"moved", "nested", "nested-worktree"} {
		if _, err := engine.Planning(ctx, first.ID, CodexAgent, id, "", false); err == nil {
			t.Fatalf("another project's session %q was pinned", id)
		}
	}
	selected, err := engine.Planning(ctx, first.ID, CodexAgent, docs.ID, "", false)
	must(t, err)
	reopened, err := engine.Planning(ctx, first.ID, "", "", "", false)
	must(t, err)
	if reopened != selected || reopened.CWD != docs.CWD || codex.starts != 0 {
		t.Fatalf("reopening should preserve the original session and directory: %+v, %+v", selected, reopened)
	}
	worktree, err := engine.Planning(ctx, nested.ID, CodexAgent, "nested-worktree", "", false)
	must(t, err)
	if worktree.CWD != filepath.Join(checkout, "package", "docs") {
		t.Fatalf("expected to keep the chat's worktree directory, got %q", worktree.CWD)
	}
}

func TestPlanningChoicesLeaveAmbiguousWorktreeUnassigned(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	first := registerTestProject(t, store, filepath.Join(root, "site"), CodexAgent)
	registered := filepath.Join(root, "registered")
	unassigned := filepath.Join(root, "unassigned")
	gitMust(t, first.Path, "worktree", "add", "-b", "test/registered", registered)
	gitMust(t, first.Path, "worktree", "add", "-b", "test/unassigned", unassigned)
	second, err := store.Register(ctx, registered, CodexAgent)
	must(t, err)
	engine, codex, _ := simulatedEngine(store)
	codex.add(Session{ID: "registered", Agent: CodexAgent, CWD: registered})
	codex.add(Session{ID: "unassigned", Agent: CodexAgent, CWD: unassigned})
	for _, project := range []Project{first, second} {
		choices, err := engine.SessionsForPlanning(ctx, project.ID, "")
		must(t, err)
		if project.ID == first.ID && len(choices) != 0 || project.ID == second.ID && (len(choices) != 1 || choices[0].ID != "registered") {
			t.Fatalf("unexpected candidates for %s: %+v", project.Name, choices)
		}
	}
}

func TestClaudePlanningReusesPinBeforeAndAfterSavingHistory(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project, err := store.Register(ctx, root, ClaudeAgent)
	must(t, err)
	profile := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", profile)
	engine, _, _ := simulatedEngine(store)
	first, err := engine.Planning(ctx, project.ID, "", "", "Planning guide", false)
	must(t, err)
	retried, err := engine.Planning(ctx, project.ID, "", "", "Planning guide", false)
	must(t, err)
	if first.ID == "" || first.Launcher != "claude-new" || !first.PlanningGuidePending || first != retried {
		t.Fatalf("retrying an unopened Claude chat should reuse its allocated ID: %+v, %+v", first, retried)
	}

	history := filepath.Join(profile, "projects", claudeDirectorySeparator.ReplaceAllString(project.Path, "-"), first.ID+".jsonl")
	must(t, os.MkdirAll(filepath.Dir(history), 0o700))
	restarted, _, claude := simulatedEngine(store)
	write(t, history, "")
	retried, err = restarted.Planning(ctx, project.ID, "", "", "Planning guide", false)
	must(t, err)
	if retried != first {
		t.Fatalf("an empty transcript should keep the allocated startup ID: %+v", retried)
	}
	saved := Session{Agent: ClaudeAgent, ID: first.ID, CWD: first.CWD, Launcher: "claude-interactive", Status: SessionIdle}
	localOnly := `{"type":"user","message":{"content":"<command-name>/rename</command-name>"}}` + "\n" +
		`{"type":"system","subtype":"local_command","content":"Session renamed"}` + "\n" +
		`{"type":"assistant","sessionId":"` + first.ID + `","message":{"id":"synthetic","model":"<synthetic>"}}` + "\n"
	write(t, history, localOnly)
	resumed, err := restarted.Planning(ctx, project.ID, "", "", "Planning guide", false)
	must(t, err)
	if resumed.ID != first.ID || resumed.CWD != first.CWD || resumed.Launcher != saved.Launcher || !resumed.PlanningGuidePending {
		t.Fatalf("a local-only transcript should resume the pin with the guide: %+v", resumed)
	}
	must(t, restarted.applySnapshot(ctx, providerSnapshot{agent: ClaudeAgent, sessions: []Session{saved}}))
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { must(t, reopened.Close()) })
	restarted, _, claude = simulatedEngine(reopened)
	resumed, err = restarted.Planning(ctx, project.ID, "", "", "Planning guide", false)
	must(t, err)
	if resumed.ID != first.ID || resumed.Launcher != saved.Launcher || !resumed.PlanningGuidePending {
		t.Fatalf("the provider observation and restart should keep the guide pending: %+v", resumed)
	}

	const brief = `{"type":"user","message":{"content":"Build an export for the project"}}` + "\n"
	reply := `{"type":"assistant","sessionId":"` + first.ID + `","message":{"id":"msg_first","model":"claude-sonnet-4-6","content":"I can draft an export task."}}` + "\n"
	largeEntry := `{"type":"user","message":{"content":"` + strings.Repeat("a", claudeTranscriptTail+1) + `"}}` + "\n"
	for _, transcript := range []string{localOnly + brief + reply, localOnly + brief + reply + largeEntry} {
		write(t, history, transcript)
		resumed, err := restarted.Planning(ctx, project.ID, "", "", "Planning guide", false)
		must(t, err)
		if resumed.ID != first.ID || resumed.CWD != first.CWD || resumed.Launcher != "claude-interactive" || resumed.Status != SessionIdle || resumed.PlanningGuidePending || claude.starts != 0 {
			t.Fatalf("a conversation with a model response should resume without the flag after %d bytes: %+v", len(transcript), resumed)
		}
		contents, err := os.ReadFile(history)
		must(t, err)
		if string(contents) != transcript {
			t.Fatal("reopening the chat changed its transcript")
		}
	}
	selected, err := restarted.Planning(ctx, project.ID, ClaudeAgent, first.ID, "Planning guide", true)
	must(t, err)
	if selected.ID != first.ID || selected.PlanningGuidePending {
		t.Fatalf("reselecting the established pin should preserve its initialized history: %+v", selected)
	}

	adopted := saved
	adopted.ID, err = newID()
	must(t, err)
	write(t, filepath.Join(filepath.Dir(history), adopted.ID+".jsonl"), localOnly)
	must(t, reopened.Change(ctx, func(state *State) error {
		state.Sessions[sessionKey(ClaudeAgent, adopted.ID)] = &adopted
		return nil
	}))
	selected, err = restarted.Planning(ctx, project.ID, ClaudeAgent, adopted.ID, "Planning guide", true)
	must(t, err)
	if selected.ID != adopted.ID || selected.PlanningGuidePending {
		t.Fatalf("adopting an existing chat should keep its original instructions: %+v", selected)
	}
}
