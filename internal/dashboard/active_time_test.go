// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestActiveTimeUsesSavedHookBoundaries(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	engine := NewEngine(store, ProviderConfig{})
	inbox := filepath.Join(store.dataDir, "hooks", "inbox")
	must(t, os.MkdirAll(inbox, 0o700))
	start := nowMillis() - 10_000
	hook := func(name string, at int64) {
		t.Helper()
		payload, err := json.Marshal(HookEvent{Event: name, SessionID: "hook-thread", CWD: root, Timestamp: at, Prompt: "Observed work"})
		must(t, err)
		must(t, os.WriteFile(filepath.Join(inbox, "event.json"), payload, 0o600))
		engine.readHooks(ctx)
	}
	hook("UserPromptSubmit", start)
	state := readState(t, store)
	run := state.Runs[state.Tasks["external:codex:hook-thread"].RunID]
	known := *state.Sessions["codex:hook-thread"]
	thread := codexThread{ID: known.ID, CWD: known.CWD}
	thread.Status.Type = "notLoaded"
	observed := engine.providers[CodexAgent].(*Codex).threadSession(thread, known)
	must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{observed}}))
	hook("PermissionRequest", start+3_000)
	hook("UserPromptSubmit", start)
	hook("PostToolUse", start+6_000)
	hook("Stop", start+8_000)
	hook("Stop", start+8_000)
	log := readState(t, store).Runs[run.ID].ActiveTime[workerTime]
	want := []activeInterval{{start, start + 3_000}, {start + 6_000, start + 8_000}}
	if log == nil || log.Open != nil || log.Incomplete || !reflect.DeepEqual(log.Intervals, want) {
		t.Fatalf("saved hook activity = %+v, want %v", log, want)
	}
}

func TestActiveTimeWaitResumeRestartAndProjectScope(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	data := filepath.Join(root, "state")
	store, err := OpenStore(data)
	must(t, err)
	t.Cleanup(func() { _ = store.Close() })
	first := registerTestProject(t, store, filepath.Join(root, "first"), CodexAgent)
	second := registerTestProject(t, store, filepath.Join(root, "second"), ClaudeAgent)
	key, other := projectTaskKey(first.ID, "APP-01"), projectTaskKey(second.ID, "APP-01")
	must(t, store.Change(ctx, func(state *State) error {
		for _, task := range []Task{
			{Key: key, ProjectID: first.ID, RunID: "worker", Status: TODO, Published: true},
			{Key: other, ProjectID: second.ID, RunID: "other", Status: TODO, Published: true},
		} {
			task.Spec.ID = "APP-01"
			state.Tasks[task.Key] = &task
		}
		state.Runs["worker"] = &Run{ID: "worker", TaskKey: key, Agent: CodexAgent, SessionID: "thread", Phase: phaseStarting, StartRequested: true}
		state.Runs["other"] = &Run{ID: "other", TaskKey: other, Agent: ClaudeAgent, SessionID: "other-thread", Phase: phaseStarting}
		return nil
	}))
	base := nowMillis() - 100_000
	observe := func(agent, id, turn, status string, receipt, start, end int64) {
		t.Helper()
		engine := NewEngine(store, ProviderConfig{})
		session := Session{Agent: agent, ID: id, TurnID: turn, Status: status, Updated: base + receipt,
			activeTime: activeTimeObservation{at: base + receipt}}
		if start > 0 {
			session.activeTime.start = base + start
		}
		if end > 0 {
			session.activeTime.end = base + end
		}
		must(t, engine.applySnapshot(ctx, providerSnapshot{agent: agent, sessions: []Session{session}}))
	}
	readLog := func(id string) *activeTimeLog { return readState(t, store).Runs[id].ActiveTime[workerTime] }
	span := func(start, end int64) activeInterval { return activeInterval{Start: base + start, End: base + end} }
	check := func(log *activeTimeLog, want []activeInterval, open *activeInterval, incomplete bool) {
		t.Helper()
		if log == nil || !reflect.DeepEqual(log.Intervals, want) || !reflect.DeepEqual(log.Open, open) || log.Incomplete != incomplete {
			t.Fatalf("active log = %+v, want intervals %v, open %v, incomplete %v", log, want, open, incomplete)
		}
	}
	observe(CodexAgent, "thread", "", SessionUnknown, 500, 0, 0)
	if readLog("worker") != nil {
		t.Fatal("queue or start reservation was measured")
	}
	observe(CodexAgent, "thread", "first", SessionActive, 2_000, 1_000, 0)
	observe(CodexAgent, "thread", "first", SessionWaiting, 7_000, 0, 0)
	observe(CodexAgent, "thread", "first", SessionWaiting, 9_000, 0, 0)
	check(readLog("worker"), []activeInterval{span(1_000, 7_000)}, nil, false)
	observe(ClaudeAgent, "other-thread", "", SessionActive, 10_000, 0, 0)
	observe(ClaudeAgent, "other-thread", "", SessionIdle, 14_000, 0, 0)
	observe(CodexAgent, "thread", "first", SessionActive, 12_000, 0, 0)
	observe(CodexAgent, "thread", "first", SessionActive, 15_000, 0, 0)
	open := span(12_000, 15_000)
	check(readLog("worker"), []activeInterval{span(1_000, 7_000)}, &open, false)

	must(t, store.Close())
	store, err = OpenStore(data)
	must(t, err)
	beforeRestart := []activeInterval{span(1_000, 7_000), span(12_000, 15_000)}
	observe(CodexAgent, "thread", "first", SessionActive, 15_000, 0, 0)
	check(readLog("worker"), beforeRestart, nil, true)
	observe(CodexAgent, "thread", "first", SessionActive, 50_000, 0, 0)
	observe(CodexAgent, "thread", "first", SessionDone, 60_000, 0, 53_750)
	observe(CodexAgent, "thread", "first", SessionDone, 65_000, 0, 53_750)
	check(readLog("worker"), append(beforeRestart, span(50_000, 53_750)), nil, true)
	check(readLog("other"), []activeInterval{span(10_000, 14_000)}, nil, false)

	engine := NewEngine(store, ProviderConfig{})
	for _, scope := range []struct{ project, task, run string }{{"", key, "worker"}, {first.ID, key, "worker"}, {second.ID, other, "other"}} {
		board, err := engine.Board(ctx, scope.project)
		must(t, err)
		if task := board.Tasks[scope.task]; task == nil || task.RunID != scope.run || board.Runs[task.RunID].TaskKey != task.Key {
			t.Fatalf("board %q failed to attribute the attempt: %+v", scope.project, board.Tasks)
		}
		if scope.project != "" && len(board.Tasks) != 1 {
			t.Fatalf("board %q included another project's task", scope.project)
		}
	}
}

func TestActiveTimeSeparatesWorkerRepairAndReviewer(t *testing.T) {
	ctx := context.Background()
	store, _ := testStore(t)
	base := nowMillis() - 10_000
	change := func(fn func(*State, *Run)) {
		t.Helper()
		must(t, store.Change(ctx, func(state *State) error {
			fn(state, state.Runs["attempt"])
			return nil
		}))
	}
	change(func(state *State, _ *Run) {
		state.Projects["p"] = &Project{ID: "p", Paused: true}
		state.Tasks["p:APP-01"] = &Task{Key: "p:APP-01", ProjectID: "p", RunID: "attempt", Status: InProgress}
		state.Runs["attempt"] = &Run{ID: "attempt", TaskKey: "p:APP-01", Agent: CodexAgent, SessionID: "worker", Phase: phaseActive}
	})
	observe := func(state *State, id, turn, status string, at int64) {
		t.Helper()
		must(t, recordObservation(state, Session{ID: id, Agent: CodexAgent, TurnID: turn, Status: status,
			Updated: base + at, TurnInterrupted: status == SessionFailed,
			activeTime: activeTimeObservation{at: base + at}}, ""))
	}
	change(func(state *State, run *Run) {
		run.ProjectPauseTurn = "work"
		observe(state, "worker", "work", SessionActive, 1_000)
	})
	change(func(state *State, _ *Run) { observe(state, "worker", "work", SessionFailed, 2_000) })
	change(func(state *State, run *Run) {
		if run.Phase != phasePaused {
			t.Fatal("fixture did not confirm the pause")
		}
		state.Projects["p"].Paused = false
		run.Phase = phaseStarting
		observe(state, "worker", "continuation", SessionActive, 5_000)
	})
	change(func(state *State, _ *Run) { observe(state, "worker", "continuation", SessionDone, 5_500) })
	change(func(state *State, run *Run) {
		run.ApprovalRepairs = []approvalRepair{{ID: "repair", State: repairQueued, WorkerTurn: "continuation"}}
		state.Projects["p"].ReviewTurn = &finishedReviewTurn{TaskKey: run.TaskKey, Result: projectReview{RunID: run.ID},
			Turn: coordinationTurn{ID: "review", SessionID: "reviewer", Phase: coordinationReserved}}
		observe(state, "reviewer", "review", SessionActive, 6_000)
	})
	run := readState(t, store).Runs["attempt"]
	if run.ActiveTime[repairTime] != nil || run.ActiveTime[reviewerTime] != nil {
		t.Fatal("queued repair or reserved review was measured")
	}
	change(func(state *State, run *Run) {
		run.Phase, run.currentRepair().State = phaseRepairStarting, repairSending
		state.Projects["p"].ReviewTurn.Turn.Phase = coordinationSubmitted
		observe(state, "reviewer", "review", SessionActive, 6_500)
		observe(state, "worker", "repair", SessionActive, 7_000)
	})
	change(func(state *State, run *Run) {
		run.Phase, run.currentRepair().State = phaseActive, repairSent
		observe(state, "reviewer", "review", SessionWaiting, 7_500)
		state.Projects["p"].parkReview(coordinationSubmitted)
	})
	change(func(state *State, _ *Run) {
		observe(state, "reviewer", "review", SessionActive, 8_000)
		observe(state, "worker", "repair", SessionDone, 8_500)
	})
	change(func(state *State, run *Run) {
		observe(state, "reviewer", "review", SessionDone, 9_000)
		delete(state.Projects["p"].WaitingReviews, run.TaskKey)
	})
	run = readState(t, store).Runs["attempt"]
	for role, want := range map[string][]activeInterval{
		workerTime:   {{base + 1_000, base + 2_000}, {base + 5_000, base + 5_500}},
		repairTime:   {{base + 7_000, base + 8_500}},
		reviewerTime: {{base + 6_500, base + 7_500}, {base + 8_000, base + 9_000}},
	} {
		log := run.ActiveTime[role]
		if log == nil || log.Open != nil || log.Incomplete || !reflect.DeepEqual(log.Intervals, want) {
			t.Fatalf("%s = %+v, want %v", role, log, want)
		}
	}
}

func TestActiveTimeIgnoresReplayedNativeEvents(t *testing.T) {
	ctx := context.Background()
	store, _ := testStore(t)
	must(t, store.Change(ctx, func(state *State) error {
		state.Runs["attempt"] = &Run{ID: "attempt", TaskKey: "task", Agent: CodexAgent, SessionID: "thread", Phase: phaseStarting}
		state.Tasks["task"] = &Task{Key: "task", RunID: "attempt", Status: TODO}
		state.Sessions["codex:thread"] = &Session{ID: "thread", Agent: CodexAgent, Status: SessionUnknown, Owned: true, Managed: true}
		return nil
	}))
	createProvider := func() *Codex {
		c := newCodex(ProviderConfig{})
		c.store = store
		return c
	}
	codex := createProvider()
	client := &rpcSocket{done: make(chan struct{})}
	event := func(method, id, raw string) {
		codex.event(client, rpcMessage{Method: method, ID: json.RawMessage(id), Params: json.RawMessage(raw)})
	}
	read := func() (*activeTimeLog, *Session) {
		t.Helper()
		state := readState(t, store)
		return state.Runs["attempt"].ActiveTime[workerTime], state.Sessions["codex:thread"]
	}
	start := `{"threadId":"thread","turn":{"id":"work","status":"inProgress"}}`
	question := `{"threadId":"thread","turnId":"work","itemId":"decision","questions":[{"id":"input","question":"Proceed?"}]}`
	done := `{"threadId":"thread","turn":{"id":"work","status":"completed"}}`
	event("turn/started", "", start)
	event("item/tool/requestUserInput", `"question"`, question)
	first, waiting := read()
	if first == nil || first.Open != nil || len(first.Intervals) != 1 || waiting.taskStatus() != SessionWaiting {
		t.Fatalf("first native request did not pause the timer: %+v, %s", first, waiting.Status)
	}
	event("turn/started", "", start)
	event("item/tool/requestUserInput", `"question"`, question)
	if log, session := read(); !reflect.DeepEqual(log, first) || session.taskStatus() != SessionWaiting {
		t.Fatalf("replayed start or request changed the wait: %+v, %s", log, session.Status)
	}
	// Give the receipt after this wait a different millisecond from its start.
	time.Sleep(2 * time.Millisecond)
	event("serverRequest/resolved", "", `{"threadId":"thread","requestId":"question"}`)
	resumed, session := read()
	if resumed.Open == nil || session.taskStatus() != SessionActive {
		t.Fatalf("resolving the native request did not resume timing: %+v, %s", resumed, session.Status)
	}
	codex = createProvider() // The in-memory request registry has been recreated.
	event("item/tool/requestUserInput", `"replay"`, question)
	if log, current := read(); !reflect.DeepEqual(log, resumed) || current.taskStatus() != SessionActive {
		t.Fatalf("the resolved question reopened: %+v, %s", log, current.Status)
	}
	event("turn/completed", "", done)
	finished, session := read()
	if finished.Open != nil || len(finished.Intervals) != 2 || session.taskStatus() != SessionDone {
		t.Fatalf("completion did not finalize both intervals: %+v, %s", finished, session.Status)
	}
	codex = createProvider()
	event("turn/started", "", start)
	event("turn/completed", "", done)
	event("thread/status/changed", "", `{"threadId":"thread","status":{"type":"active","activeFlags":[]}}`)
	if log, _ := read(); !reflect.DeepEqual(log, finished) {
		t.Fatalf("replayed completion changed timing: %+v, want %+v", log, finished)
	}
}
