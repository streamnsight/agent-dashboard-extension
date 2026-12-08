package dashboard

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestChoosePlanningChatBeforeEnrollingFolder(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	folder := filepath.Join(root, "existing")
	must(t, os.Mkdir(folder, 0o700))
	engine, codex, _ := simulatedEngine(store)
	codex.add(Session{ID: "matching", Agent: CodexAgent, CWD: folder, Status: SessionIdle})
	codex.add(Session{ID: "other-folder", Agent: CodexAgent, CWD: root, Status: SessionIdle})
	codex.add(Session{ID: "worker", Agent: CodexAgent, CWD: folder, Managed: true})

	choices, err := engine.SessionsForPlanning(ctx, "", folder)
	must(t, err)
	if len(choices) != 1 || choices[0].ID != "matching" {
		t.Fatalf("expected one matching planning chat, got %+v", choices)
	}
	plan := filepath.Join(folder, "PLAN.md")
	if _, err := os.Stat(plan); !os.IsNotExist(err) || len(readState(t, store).Projects) != 0 {
		t.Fatal("looking for a chat enrolled the project")
	}
	project, err := store.Register(ctx, folder, choices[0].Agent)
	must(t, err)
	session, err := engine.Planning(ctx, project.ID, choices[0].Agent, choices[0].ID, "", false)
	must(t, err)
	again, err := store.Register(ctx, folder, ClaudeAgent)
	must(t, err)
	if again.ID != project.ID || again.PlanningSession != session.ID || again.DefaultAgent != CodexAgent {
		t.Fatalf("expected enrollment to keep the pinned chat and project settings: %+v", again)
	}
	preview, err := store.Preview(ctx, project.ID)
	must(t, err)
	if len(preview.Issues) != 0 || len(preview.Tasks) != 0 {
		t.Fatalf("expected a valid empty plan ready for import: %+v", preview)
	}
}

func TestAdoptionHoldsRemainVisibleAndBlockDispatch(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	plan := filepath.Join(project.Path, "PLAN.md")
	const reason = "Confirm the deployment window with operations."
	const prefix = "# App\n\nKeep deployments manual until reviewed.\n\n## Tasks\n"
	dependent := taskMarkdown("APP-02", "APP-01", "codex")
	ready := taskMarkdown("APP-03", "none", "codex")
	write(t, plan, prefix+"\n### APP-01 Schedule deployment\n\n- Hold: "+reason+"\n"+dependent+ready)
	engine, codex, _ := simulatedEngine(store)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 5, DispatchEnabled: true}))
	preview, err := store.Preview(ctx, project.ID)
	must(t, err)
	if len(preview.Issues) != 0 || len(preview.Changes) != 3 || preview.Changes[0].Ready || preview.Changes[0].Reason != reason ||
		preview.Changes[1].Ready || preview.Changes[1].Reason != "Waiting for APP-01" || !preview.Changes[2].Ready {
		t.Fatalf("expected a held item, its dependent, and eligible work: %+v", preview)
	}
	runCycle(t, engine)
	if codex.starts != 0 {
		t.Fatal("preview dispatched a task")
	}
	publishTestPlan(t, store, project)
	publishTestPlan(t, store, project)
	runCycle(t, engine)
	board, err := engine.Board(ctx, project.ID)
	must(t, err)
	heldKey := projectTaskKey(project.ID, "APP-01")
	dependentKey := projectTaskKey(project.ID, "APP-02")
	if len(board.Tasks) != 3 || codex.starts != 1 || board.Tasks[heldKey].RunID != "" || board.Blocked[heldKey] != reason ||
		board.Tasks[dependentKey].RunID != "" || board.Blocked[dependentKey] != "Waiting for APP-01" {
		t.Fatalf("publication duplicated work or dispatched a blocked task: %+v", board.Blocked)
	}
	preview, err = store.Preview(ctx, project.ID)
	must(t, err)
	if len(preview.Changes) != 0 || preview.Tasks[0].Hold != reason {
		t.Fatalf("the held item should remain visible when the plan is reopened: %+v", preview)
	}
	write(t, plan, prefix+taskMarkdown("APP-01", "none", "codex")+dependent+ready)
	publishTestPlan(t, store, project)
	runCycle(t, engine)
	board, err = engine.Board(ctx, project.ID)
	must(t, err)
	if len(board.Tasks) != 3 || codex.starts != 2 || board.Tasks[heldKey].Status != InProgress {
		t.Fatalf("resolving the hold should start the same card: %+v", board.Tasks[heldKey])
	}
}
