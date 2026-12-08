package dashboard

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreparedDispatchRechecksBoardBeforeStartingProvider(t *testing.T) {
	for _, scenario := range []struct {
		name               string
		afterAuthorization bool
		modify             func(context.Context, *Engine, Project) error
	}{
		{"pause", false, func(ctx context.Context, e *Engine, _ Project) error {
			return e.Settings(ctx, Settings{MaxConcurrent: 1, DispatchEnabled: false})
		}},
		{"project paused", false, func(ctx context.Context, e *Engine, project Project) error {
			return e.SetProjectPaused(ctx, project.ID, true)
		}},
		{"pause after authorization", true, func(ctx context.Context, e *Engine, _ Project) error {
			return e.Settings(ctx, Settings{MaxConcurrent: 1, DispatchEnabled: false})
		}},
		{"outside session fills last slot", false, func(ctx context.Context, e *Engine, project Project) error {
			return e.applySnapshot(ctx, providerSnapshot{agent: ClaudeAgent, sessions: []Session{{
				ID: "outside", Agent: ClaudeAgent, Title: "Manually started work", CWD: project.Path, Status: SessionActive,
			}}})
		}},
		{"provider usage hold arrives", false, func(ctx context.Context, e *Engine, _ Project) error {
			return e.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, health: ProviderHealth{Reason: "Codex subscription usage limit reached"}})
		}},
		{"task republished", false, func(ctx context.Context, e *Engine, project Project) error {
			preview, err := e.store.Preview(ctx, project.ID)
			if err != nil {
				return err
			}
			_, err = e.store.Publish(ctx, project.ID, preview.Revision, true)
			return err
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, root := testStore(t)
			project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
			path := filepath.Join(project.Path, "PLAN.md")
			plan := "## Tasks\n" + taskMarkdown("APP-01", "none", "codex")
			write(t, path, plan)
			publishTestPlan(t, store, project)
			if scenario.name == "task republished" {
				write(t, path, strings.ReplaceAll(plan, "Implement", "Revise"))
			}
			engine, codex, _ := simulatedEngine(store)
			engine.providers[CodexAgent] = &firstBindChange{Provider: codex, after: scenario.afterAuthorization, change: func(ctx context.Context) error {
				return scenario.modify(ctx, engine, project)
			}}
			must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1, DispatchEnabled: true}))
			runCycle(t, engine)
			state := readState(t, store)
			task := state.Tasks[projectTaskKey(project.ID, "APP-01")]
			run := state.Runs[task.RunID]
			if scenario.afterAuthorization {
				if codex.starts != 1 || task.Status != InProgress || run == nil || run.Phase != phaseActive {
					t.Fatalf("pause interrupted an authorized start: starts=%d task=%+v run=%+v", codex.starts, task, run)
				}
				return
			}
			if codex.starts != 0 || task.Status != TODO || task.RetryAt != 0 || run == nil || run.StartRequested || run.Phase != phaseSetup {
				t.Fatalf("prepared task was not returned to the queue without a provider start: starts=%d task=%+v run=%+v", codex.starts, task, run)
			}
			engine.providers[CodexAgent] = codex
			must(t, engine.SetProjectPaused(ctx, project.ID, false))
			must(t, engine.Settings(ctx, Settings{MaxConcurrent: 2, DispatchEnabled: true}))
			must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, health: ProviderHealth{Ready: true}}))
			// Dispatch without updating inventory so the manually started session still occupies its slot.
			engine.dispatch(ctx)
			engine.running.Wait()
			state = readState(t, store)
			task = state.Tasks[task.Key]
			if codex.starts != 1 || task.Status != InProgress || !task.Spec.equal(state.Runs[task.RunID].Spec) {
				t.Fatalf("eligible task did not start with the current definition: starts=%d task=%+v", codex.starts, task)
			}
		})
	}
}

func TestPausedPreparedCodexRetryDoesNotSendAnotherTurn(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex"))
	publishTestPlan(t, store, project)
	engine, codex, _ := simulatedEngine(store)
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1, DispatchEnabled: true}))
	runCycle(t, engine)
	taskKey := projectTaskKey(project.ID, "APP-01")
	var prepared Run
	must(t, store.Change(ctx, func(state *State) error {
		task := state.Tasks[taskKey]
		run := state.Runs[task.RunID]
		run.Phase = phasePreparing
		task.Status = TODO
		state.Sessions[sessionKey(run.Agent, run.SessionID)].Status = SessionIdle
		state.Settings.DispatchEnabled = false
		prepared = *run
		return nil
	}))
	must(t, prepareWorktree(ctx, project, prepared))
	engine.launch(ctx, prepared)
	if codex.replied != "" || readState(t, store).Tasks[taskKey].Status != TODO {
		t.Fatal("an existing session received another turn while dispatch was paused")
	}
}

type firstBindChange struct {
	Provider
	after  bool
	change func(context.Context) error
}

func (s *firstBindChange) Start(ctx context.Context, launch Launch, bind func(Session) error) error {
	changed := false
	return s.Provider.Start(ctx, launch, func(session Session) error {
		if changed {
			return bind(session)
		}
		changed = true
		if s.after {
			if err := bind(session); err != nil {
				return err
			}
			return s.change(ctx)
		}
		if err := s.change(ctx); err != nil {
			return err
		}
		return bind(session)
	})
}
