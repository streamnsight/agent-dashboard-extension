// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func writeActiveTimeHook(t *testing.T, store *Store, hook HookEvent) {
	t.Helper()
	inbox := filepath.Join(store.dataDir, "hooks", "inbox")
	must(t, os.MkdirAll(inbox, 0o700))
	payload, err := json.Marshal(hook)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(inbox, "event.json"), payload, 0o600))
}

func TestActiveTimeUsesSavedHookBoundaries(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	engine := NewEngine(store, ProviderConfig{})
	start := nowMillis() - 10_000
	hook := func(name string, at int64) {
		t.Helper()
		writeActiveTimeHook(t, store, HookEvent{Event: name, SessionID: "hook-thread", CWD: root, Timestamp: at, Prompt: "Observed work"})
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

func TestActiveTimeSharedChatUsesSelectedAttempt(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	engine := NewEngine(store, ProviderConfig{})
	key := projectTaskKey(project.ID, "APP-01")
	const chat = "shared-chat"
	base := nowMillis() - 10_000
	must(t, store.Change(ctx, func(state *State) error {
		spec := TaskSpec{ID: "APP-01", Title: "Accepted work"}
		state.Tasks[key] = &Task{Key: key, ProjectID: project.ID, Source: "plan", RunID: "accepted", Published: true, Status: Done, Spec: spec}
		state.Runs["accepted"] = &Run{ID: "accepted", TaskKey: key, Agent: CodexAgent, SessionID: chat, Imported: true, Phase: phaseDone, AcceptedAt: base, Spec: spec}
		return nil
	}))
	hook := func(event, prompt string, offset int64) {
		t.Helper()
		writeActiveTimeHook(t, store, HookEvent{Event: event, Prompt: prompt, SessionID: chat, CWD: project.Path, Timestamp: base + offset})
		engine.readHooks(ctx)
	}
	hook("UserPromptSubmit", "Work unrelated to the plan", 1_000)
	hook("PreToolUse", "", 2_000)
	hook("UserPromptSubmit", "Dashboard task APP-01\nRecheck the accepted work", 5_000)
	hook("PostToolUse", "", 6_000)
	hook("Stop", "", 9_000)
	for _, scope := range []string{"", project.ID} {
		board, err := engine.Board(ctx, scope)
		must(t, err)
		for _, check := range []struct {
			task       string
			interval   activeInterval
			incomplete bool
		}{
			{key, activeInterval{base + 5_000, base + 9_000}, false},
			{"external:" + sessionKey(CodexAgent, chat), activeInterval{base + 1_000, base + 2_000}, true},
		} {
			run := board.Runs[board.Tasks[check.task].RunID]
			log := run.ActiveTime[workerTime]
			if run.SessionID != chat || log == nil || log.Open != nil || log.Incomplete != check.incomplete ||
				!reflect.DeepEqual(log.Intervals, []activeInterval{check.interval}) {
				t.Fatalf("board %q, task %q: activity = %+v, want %v", scope, check.task, log, check.interval)
			}
		}
	}
}

func TestActiveTimeDelayedMarkedPromptUsesPlanCard(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		restart      bool
		stillActive  bool
		waitObserved bool
		idleObserved bool
		sameTime     bool
	}{
		{name: "active poll before marked prompt"},
		{name: "restart after active poll", restart: true},
		{name: "previous task still has an open interval", stillActive: true},
		{name: "wait poll before marked prompt", waitObserved: true},
		{name: "idle poll before marked prompt", idleObserved: true},
		{name: "active poll at the prompt timestamp", sameTime: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, root := testStore(t)
			project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
			engine := NewEngine(store, ProviderConfig{})
			const chat = "delayed-task-marker"
			key := sessionKey(CodexAgent, chat)
			planKey, outsideKey := projectTaskKey(project.ID, "APP-01"), "external:"+key
			base := (time.Now().Unix() - 30) * 1_000
			at := func(seconds int64) int64 { return base + seconds*1_000 }
			spec := TaskSpec{ID: "APP-01", Title: "Accepted work"}
			accepted := Run{ID: "accepted", TaskKey: planKey, Agent: CodexAgent, SessionID: chat, Imported: true, Phase: phaseDone, AcceptedAt: base, Spec: spec}
			must(t, store.Change(ctx, func(state *State) error {
				state.Tasks[planKey] = &Task{Key: planKey, ProjectID: project.ID, Source: "plan", RunID: accepted.ID, Published: true, Status: Done, Spec: spec}
				state.Runs[accepted.ID] = &accepted
				return nil
			}))
			hook := func(event, prompt string, seconds int64) {
				t.Helper()
				writeActiveTimeHook(t, store, HookEvent{Event: event, Prompt: prompt, SessionID: chat, CWD: project.Path, Timestamp: at(seconds)})
				engine.readHooks(ctx)
			}
			poll := func(status string, seconds int64, flags ...string) {
				t.Helper()
				known := *readState(t, store).Sessions[key]
				thread := codexThread{ID: chat, CWD: project.Path, UpdatedAt: at(seconds) / 1_000}
				thread.Status.Type, thread.Status.Flags = status, flags
				session := engine.providers[CodexAgent].(*Codex).threadSession(thread, known)
				session.activeTime.at = at(seconds)
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}
			restart := func() {
				t.Helper()
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store, engine = reopened, NewEngine(reopened, ProviderConfig{})
			}
			hook("UserPromptSubmit", "Unrelated work", 1)
			if scenario.stillActive {
				hook("PreToolUse", "", 3)
			} else {
				hook("Stop", "", 3)
			}
			outsideRunID := readState(t, store).Tasks[outsideKey].RunID
			pollAt := int64(7)
			if scenario.sameTime {
				pollAt = 5
			}
			poll("active", pollAt)
			if scenario.waitObserved {
				poll("active", 8, "waitingOnApproval")
			}
			if scenario.idleObserved {
				poll("idle", 10)
			}
			if scenario.restart {
				restart()
			}
			const marker = "Dashboard task APP-01\nCheck the accepted result again"
			before := readState(t, store).Sessions[key]
			hook("UserPromptSubmit", marker, 5)
			state := readState(t, store)
			followUpID := state.Tasks[planKey].RunID
			if followUpID == accepted.ID || !state.Runs[followUpID].ExplicitAssociation || !reflect.DeepEqual(before, state.Sessions[key]) {
				t.Fatalf("delayed marker failed to associate the follow-up while preserving the live session: %+v, %+v", state.Tasks[planKey], state.Sessions[key])
			}
			if state.Tasks[outsideKey].Status != Review {
				t.Fatalf("the unrelated card retained the current work: %+v", state.Tasks[outsideKey])
			}
			want := []activeInterval{{at(5), at(9)}}
			if scenario.waitObserved {
				if state.Runs[followUpID].Phase != phaseWaiting {
					t.Fatal("the follow-up lost the current input wait")
				}
				hook("PostToolUse", "", 12)
				hook("Stop", "", 15)
				want = []activeInterval{{at(5), at(8)}, {at(12), at(15)}}
			} else {
				hook("Stop", "", 9)
			}
			restart()
			hook("UserPromptSubmit", marker, 5)
			state = readState(t, store)
			if state.Tasks[planKey].RunID != followUpID || state.Tasks[planKey].Status != Review || !reflect.DeepEqual(state.Runs[accepted.ID], &accepted) {
				t.Fatalf("replay changed the follow-up or the accepted run: %+v", state.Tasks[planKey])
			}
			if state.Tasks[outsideKey].RunID != outsideRunID {
				t.Fatal("reassignment changed the unrelated attempt")
			}
			for _, scope := range []string{"", project.ID} {
				board, err := engine.Board(ctx, scope)
				must(t, err)
				for _, check := range []struct {
					task string
					want []activeInterval
				}{{planKey, want}, {outsideKey, []activeInterval{{at(1), at(3)}}}} {
					log := board.Runs[board.Tasks[check.task].RunID].ActiveTime[workerTime]
					if log == nil || log.Open != nil || !reflect.DeepEqual(log.Intervals, check.want) {
						t.Fatalf("board %q, task %q: timing = %+v, want %v", scope, check.task, log, check.want)
					}
				}
			}
		})
	}
}

func TestActiveTimeRecoversSavedHookStopAfterRestart(t *testing.T) {
	store, root := testStore(t)
	engine := NewEngine(store, ProviderConfig{})
	const chat = "offline-hook"
	start := nowMillis() - 10_000
	hook := HookEvent{Event: "UserPromptSubmit", Prompt: "Work in the original session", SessionID: chat, CWD: root, Timestamp: start}
	writeActiveTimeHook(t, store, hook)
	engine.readHooks(context.Background())
	hook.Event, hook.Timestamp = "PreToolUse", start+1_000
	writeActiveTimeHook(t, store, hook)
	engine.readHooks(context.Background())
	runID := readState(t, store).Tasks["external:"+sessionKey(CodexAgent, chat)].RunID
	must(t, store.Close())
	hook.Event, hook.Timestamp = "Stop", start+5_000
	writeActiveTimeHook(t, store, hook)

	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	defer reopened.Close()
	log := readState(t, reopened).Runs[runID].ActiveTime[workerTime]
	if !log.AwaitingHook || log.Open == nil || log.Open.End != start+1_000 {
		t.Fatalf("restart should retain only confirmed timing until the saved hook is read: %+v", log)
	}
	engine = NewEngine(reopened, ProviderConfig{})
	engine.readHooks(context.Background())
	writeActiveTimeHook(t, reopened, hook)
	engine.readHooks(context.Background())
	log = readState(t, reopened).Runs[runID].ActiveTime[workerTime]
	want := []activeInterval{{start, start + 5_000}}
	if log.Open != nil || log.AwaitingHook || log.Incomplete || !reflect.DeepEqual(log.Intervals, want) {
		t.Fatalf("activity after the delayed and replayed Stop = %+v, want %v", log, want)
	}
}

func TestActiveTimeRefinesIdlePollWithSavedHookStop(t *testing.T) {
	for _, scenario := range []string{"same runner", "restart before Stop", "later attempt", "later attempt discovered by inventory"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			store, root := testStore(t)
			engine := NewEngine(store, ProviderConfig{})
			const chat = "late-stop"
			key := sessionKey(CodexAgent, chat)
			taskKey := "external:" + key
			base := (time.Now().Unix() - 30) * 1_000
			hook := HookEvent{Event: "UserPromptSubmit", SessionID: chat, CWD: root, Timestamp: base + 1_000, Prompt: "Measure CLI work"}
			writeActiveTimeHook(t, store, hook)
			engine.readHooks(ctx)
			started := readState(t, store)
			runID := started.Tasks[taskKey].RunID
			thread := codexThread{ID: chat, CWD: root, UpdatedAt: (base + 9_000) / 1_000}
			thread.Status.Type = "idle"
			session := engine.providers[CodexAgent].(*Codex).threadSession(thread, *started.Sessions[key])
			session.activeTime.at = base + 9_000
			must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, started: base + 4_000, sessions: []Session{session}}))
			log := readState(t, store).Runs[runID].ActiveTime[workerTime]
			if log == nil || log.Open != nil || !reflect.DeepEqual(log.Intervals, []activeInterval{{base + 1_000, base + 9_000}}) {
				t.Fatalf("idle poll should close a provisional interval: %+v", log)
			}
			laterAttempt := scenario == "later attempt" || scenario == "later attempt discovered by inventory"
			if laterAttempt {
				must(t, store.Change(ctx, func(state *State) error {
					state.Runs[runID].Phase, state.Tasks[taskKey].Status = phaseDone, Done
					return nil
				}))
				if scenario == "later attempt discovered by inventory" {
					thread.Status.Type, thread.UpdatedAt = "active", (base+13_000)/1_000
					known := *readState(t, store).Sessions[key]
					session := engine.providers[CodexAgent].(*Codex).threadSession(thread, known)
					session.activeTime.at = base + 13_000
					must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
				} else {
					hook.Timestamp = base + 12_000
				}
				// In the inventory case this replays the previous attempt's prompt.
				writeActiveTimeHook(t, store, hook)
				engine.readHooks(ctx)
				if scenario == "later attempt discovered by inventory" {
					state := readState(t, store)
					next := state.Runs[state.Tasks[taskKey].RunID].ActiveTime[workerTime]
					if next.Open == nil || next.Open.Start != base+13_000 {
						t.Fatalf("an earlier prompt changed the later attempt's provisional start: %+v", next)
					}
				}
			}

			hook.Event, hook.Timestamp = "Stop", base+5_000
			writeActiveTimeHook(t, store, hook)
			if scenario == "restart before Stop" {
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store, engine = reopened, NewEngine(reopened, ProviderConfig{})
			}
			before := readState(t, store)
			engine.readHooks(ctx)
			writeActiveTimeHook(t, store, hook)
			engine.readHooks(ctx)
			after := readState(t, store)
			log = after.Runs[runID].ActiveTime[workerTime]
			want := []activeInterval{{base + 1_000, base + 5_000}}
			if log.Open != nil || !reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("timing after saved Stop and replay = %+v, want %v", log, want)
			}
			if laterAttempt {
				next := before.Tasks[taskKey].RunID
				if next == runID || after.Tasks[taskKey].RunID != next || after.Sessions[key].taskStatus() != SessionActive ||
					!reflect.DeepEqual(before.Runs[next].ActiveTime, after.Runs[next].ActiveTime) {
					t.Fatalf("the previous Stop changed the later attempt: %+v", after.Runs[next])
				}
			}
		})
	}
}

func TestActiveTimeRefinesWaitPollWithSavedPermissionRequest(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		restart bool
		resumed bool
	}{
		{name: "still waiting"},
		{name: "restart before permission hook", restart: true},
		{name: "resumed with older inventory metadata", resumed: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, root := testStore(t)
			engine := NewEngine(store, ProviderConfig{})
			const chat = "late-permission"
			key := sessionKey(CodexAgent, chat)
			base := time.Now().Unix() - 30
			at := func(offset int64) int64 { return (base + offset) * 1_000 }
			hook := func(event string, offset int64) {
				t.Helper()
				writeActiveTimeHook(t, store, HookEvent{Event: event, SessionID: chat, CWD: root, Timestamp: at(offset), Prompt: "Measure CLI work"})
				engine.readHooks(ctx)
			}
			poll := func(offset, updated int64, flags ...string) {
				t.Helper()
				known := *readState(t, store).Sessions[key]
				thread := codexThread{ID: chat, CWD: root, UpdatedAt: base + updated}
				thread.Status.Type, thread.Status.Flags = "active", flags
				session := engine.providers[CodexAgent].(*Codex).threadSession(thread, known)
				session.activeTime.at = at(offset)
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}
			hook("UserPromptSubmit", 1)
			runID := readState(t, store).Tasks["external:"+key].RunID
			if scenario.resumed {
				poll(9, 1, "waitingOnApproval")
				poll(12, 1)
			} else {
				poll(9, 9, "waitingOnApproval")
			}
			if scenario.restart {
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store, engine = reopened, NewEngine(reopened, ProviderConfig{})
			}
			before := readState(t, store)
			beforeSession, beforeRun := before.Sessions[key], before.Runs[runID]
			hook("PermissionRequest", 5)
			hook("PermissionRequest", 5)
			after := readState(t, store)
			afterSession, afterRun := after.Sessions[key], after.Runs[runID]
			log := afterRun.ActiveTime[workerTime]
			want := []activeInterval{{at(1), at(5)}}
			if !reflect.DeepEqual(afterSession, beforeSession) || afterRun.Phase != beforeRun.Phase ||
				!reflect.DeepEqual(log.Open, beforeRun.ActiveTime[workerTime].Open) || !reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("delayed permission should only correct the earlier span: session=%+v, timing=%+v, want %v", afterSession, log, want)
			}
			if !scenario.resumed {
				hook("PostToolUse", 12)
			}
			hook("Stop", 15)
			log = readState(t, store).Runs[runID].ActiveTime[workerTime]
			want = append(want, activeInterval{at(12), at(15)})
			if log.Open != nil || log.Incomplete || !reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("timing after resume = %+v, want %v (7000 ms)", log, want)
			}
		})
	}
}

func TestActiveTimeReconcilesDelayedCLIBoundaries(t *testing.T) {
	for _, route := range []struct {
		launcher string
		thread   codexThread
	}{
		{launcher: "codex-cli", thread: codexThread{Source: json.RawMessage(`"cli"`)}},
		{launcher: codexDaemonLauncher, thread: codexThread{Source: json.RawMessage(`"cli"`)}},
		{launcher: "codex-vscode", thread: codexThread{Source: json.RawMessage(`"vscode"`)}},
		{launcher: "codex-desktop", thread: codexThread{Source: json.RawMessage(`"vscode"`), Originator: "Codex Desktop"}},
		{},
	} {
		t.Run(firstNonempty(route.launcher, "unlabeled"), func(t *testing.T) {
			testActiveTimeDelayedHooks(t, route.thread, route.launcher)
		})
	}
}

func testActiveTimeDelayedHooks(t *testing.T, inventoryThread codexThread, launcher string) {
	for _, scenario := range []struct {
		name         string
		beforeHooks  bool
		betweenHooks bool
		idleGap      bool
		pollSawWait  bool
		pollThenIdle bool
		repeatedGaps bool
		firstPoll    bool
		firstWait    bool
	}{
		{name: "missed approval wait"},
		{name: "missed idle gap before next prompt", idleGap: true},
		{name: "restart before both hooks", beforeHooks: true},
		{name: "restart between hooks", betweenHooks: true},
		{name: "later poll already closed the span", pollThenIdle: true},
		{name: "poll saw wait and resume", pollSawWait: true},
		{name: "poll saw wait and resume before restart", pollSawWait: true, beforeHooks: true},
		{name: "poll saw wait and resume then idle", pollSawWait: true, pollThenIdle: true},
		{name: "multiple approval waits between polls", repeatedGaps: true},
		{name: "inventory sees the first start", firstPoll: true},
		{name: "restart before the first saved start", firstPoll: true, beforeHooks: true},
		{name: "inventory first with a closed span", firstPoll: true, pollThenIdle: true},
		{name: "inventory first with an observed wait and restart", firstPoll: true, pollSawWait: true, beforeHooks: true},
		{name: "first observation is an unanswered wait", firstWait: true, beforeHooks: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, root := testStore(t)
			engine := NewEngine(store, ProviderConfig{})
			const chat = "buffered-cli-hooks"
			key := sessionKey(CodexAgent, chat)
			base := time.Now().Unix() - 30
			at := func(seconds int64) int64 { return (base + seconds) * 1_000 }
			hook := func(event string, seconds int64) {
				t.Helper()
				writeActiveTimeHook(t, store, HookEvent{Event: event, SessionID: chat, CWD: root, Timestamp: at(seconds), Prompt: "Measure CLI work"})
				engine.readHooks(ctx)
			}
			poll := func(seconds int64, status string, flags ...string) {
				t.Helper()
				var known Session
				if previous := readState(t, store).Sessions[key]; previous != nil {
					known = *previous
				}
				thread := inventoryThread
				thread.ID, thread.CWD, thread.Preview, thread.UpdatedAt = chat, root, "Measure CLI work", base+seconds
				thread.Status.Type, thread.Status.Flags = status, flags
				session := engine.providers[CodexAgent].(*Codex).threadSession(thread, known)
				if launcher == codexDaemonLauncher {
					// Daemon inventory sets the route after converting the thread.
					session.Launcher = codexDaemonLauncher
				}
				if want := firstNonempty(launcher, known.Launcher); session.Launcher != want || session.Owned {
					t.Fatalf("expected an external session with launcher %q, got %+v", want, session)
				}
				session.activeTime.at = at(seconds)
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}
			restart := func() {
				t.Helper()
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store, engine = reopened, NewEngine(reopened, ProviderConfig{})
			}
			switch {
			case scenario.firstPoll:
				poll(3, "active")
			case scenario.firstWait:
				poll(9, "active", "waitingOnApproval")
			default:
				hook("UserPromptSubmit", 1)
			}
			runID := readState(t, store).Tasks["external:"+key].RunID
			if scenario.pollSawWait {
				poll(9, "active", "waitingOnApproval")
			}
			poll(13, "active")
			if scenario.pollThenIdle {
				poll(15, "idle")
			}
			if scenario.beforeHooks {
				restart()
			}
			if scenario.firstPoll || scenario.firstWait {
				hook("UserPromptSubmit", 1)
			}
			boundary, resume := "PermissionRequest", "PostToolUse"
			if scenario.idleGap {
				boundary, resume = "Stop", "UserPromptSubmit"
			}
			resumeAt := int64(12)
			if scenario.repeatedGaps {
				resumeAt = 7
			}
			hook(boundary, 5)
			if scenario.betweenHooks {
				restart()
			}
			hook(resume, resumeAt)
			if scenario.repeatedGaps {
				hook(boundary, 9)
				hook(resume, 12)
			}
			hook("Stop", 15)
			restart()
			hook("UserPromptSubmit", 1)
			hook(boundary, 5)
			hook(resume, resumeAt)
			if scenario.repeatedGaps {
				hook(boundary, 9)
				hook(resume, 12)
			}
			hook("Stop", 15)
			log := readState(t, store).Runs[runID].ActiveTime[workerTime]
			want := []activeInterval{{at(1), at(5)}, {at(12), at(15)}}
			if scenario.repeatedGaps {
				want = slices.Insert(want, 1, activeInterval{at(7), at(9)})
			}
			if scenario.firstWait {
				want = want[1:]
				if !log.Incomplete {
					t.Fatalf("timing before the first observed wait should be unavailable: %+v", log)
				}
			}
			if log.Open != nil || !reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("timing after saved boundaries and replay = %+v, want %v", log, want)
			}
		})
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
	observe(CodexAgent, "thread", "first", SessionDone, 60_000, 1_000, 53_750)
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

func TestActiveTimeResetsOnPublishedRevision(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	key := projectTaskKey(project.ID, "APP-01")
	plan := filepath.Join(project.Path, "PLAN.md")
	write(t, plan, "## Tasks\n"+taskMarkdown("APP-01", "none", CodexAgent))
	publishTestPlan(t, store, project)
	base := nowMillis() - 20_000
	original := activeInterval{Start: base, End: base + 7_000}
	must(t, store.Change(ctx, func(state *State) error {
		task := state.Tasks[key]
		run := &Run{ID: "old", TaskKey: key, Agent: CodexAgent, SessionID: "old-thread", Spec: task.Spec, Phase: phaseReview,
			ActiveTime: map[string]*activeTimeLog{workerTime: {
				Intervals: []activeInterval{original}, Session: "codex:old-thread", Observed: original.End,
				Native: map[string]*nativeTimeBoundaries{"old-turn": {Session: "codex:old-thread", EndInterval: 1}},
			}}}
		state.Runs[run.ID], task.RunID, task.Status = run, run.ID, Review
		state.Sessions["codex:old-thread"] = &Session{ID: "old-thread", Agent: CodexAgent, Managed: true, Owned: true, Status: SessionDone}
		recordAcceptedResult(task, run, nil, "", "Verified work", "")
		return nil
	}))
	replay := func() {
		t.Helper()
		codex := NewEngine(store, ProviderConfig{}).providers[CodexAgent].(*Codex)
		must(t, codex.recordWorkerObservation(ctx, "old-thread", activeTimeObservation{
			at: nowMillis(), nativeTurn: "old-turn", end: base + 4_000, timestampsOnly: true,
		}, nil))
		state := readState(t, store)
		observed := []Session{*state.Sessions["codex:old-thread"]}
		if pending := codex.pendingActiveTimeReads(ctx, observed)["old-thread"]; pending != (state.Tasks[key].Status == TODO) {
			t.Fatalf("saved read scheduled = %t for card in %s", pending, state.Tasks[key].Status)
		}
	}
	replay()
	if state := readState(t, store); state.Tasks[key].Status != Done || state.Runs["old"].ActiveTime[workerTime].Intervals[0] != original {
		t.Fatal("a late saved stop changed the Done total")
	}
	write(t, plan, "## Tasks\n"+taskMarkdown("APP-01", "none", ClaudeAgent))
	publishTestPlan(t, store, project)
	queued := readState(t, store).Tasks[key]
	if queued.Status != TODO || queued.RunID != "" || queued.WorkTimeSince == 0 {
		t.Fatalf("publishing a new definition did not reset work time: %+v", queued)
	}
	writeActiveTimeHook(t, store, HookEvent{Event: "UserPromptSubmit", SessionID: "late-thread", CWD: project.Path,
		Timestamp: queued.WorkTimeSince - 1, Prompt: "Dashboard task APP-01\nOld work"})
	NewEngine(store, ProviderConfig{}).readHooks(ctx)
	if current := readState(t, store).Tasks[key]; current.Status != TODO || current.RunID != "" {
		t.Fatalf("a delayed task marker claimed the new definition: %+v", current)
	}
	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	store = reopened
	engine := NewEngine(store, ProviderConfig{})
	start := queued.WorkTimeSince + 1_000
	must(t, store.Change(ctx, func(state *State) error {
		task := state.Tasks[key]
		run, err := engine.prepareClaim(state, task)
		if err != nil {
			return err
		}
		task.RunID, run.Phase, run.SessionID = run.ID, phaseStarting, "new-thread"
		return recordObservation(state, Session{ID: run.SessionID, Agent: run.Agent, Status: SessionActive, Updated: start,
			activeTime: activeTimeObservation{at: start}}, project.ID)
	}))
	must(t, engine.applySnapshot(ctx, providerSnapshot{agent: ClaudeAgent, sessions: []Session{
		{ID: "new-thread", Agent: ClaudeAgent, Status: SessionDone, Updated: start + 3_000,
			activeTime: activeTimeObservation{at: start + 3_000}},
	}}))
	replay()
	for _, scope := range []string{"", project.ID} {
		board, err := engine.Board(ctx, scope)
		must(t, err)
		task := board.Tasks[key]
		current, previous := board.Runs[task.RunID], board.Runs["old"]
		if task.WorkTimeSince != queued.WorkTimeSince || current.WorkTimeSince != task.WorkTimeSince || previous.WorkTimeSince == task.WorkTimeSince {
			t.Fatalf("board %q lost the timing cycle across restart: %+v", scope, task)
		}
		if current.TaskKey != key || !reflect.DeepEqual(current.ActiveTime[workerTime].Intervals, []activeInterval{{start, start + 3_000}}) ||
			!reflect.DeepEqual(previous.ActiveTime[workerTime].Intervals, []activeInterval{{base, base + 4_000}}) {
			t.Fatalf("board %q did not keep the two cycles' intervals separate: %+v / %+v", scope, current.ActiveTime, previous.ActiveTime)
		}
	}
}

func TestActiveTimeQuotaRetryReusesRunWithFreshTiming(t *testing.T) {
	ctx := context.Background()
	store, createProvider, _ := activeTimeCodexFixture(t)
	codex := createProvider()
	observe := func(turn, status, reason string, at, start, end int64) {
		t.Helper()
		must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{at: at, start: start, end: end, nativeTurn: turn}, func(session *Session) {
			session.TurnID, session.Status, session.Reason = turn, status, reason
			if end != 0 {
				session.rememberActivityEvent(turn, "")
			}
		}))
	}
	base := nowMillis() - 20_000
	observe("first", SessionActive, "", base+2_000, base+1_000, 0)
	must(t, store.Change(ctx, func(state *State) error {
		state.Runs["attempt"].ProjectReviews = []projectReview{{NativeTurn: "earlier-review", RunUpdated: base}}
		return nil
	}))
	observe("first", SessionFailed, "Usage limit reached", base+8_000, base+1_000, base+6_000)
	state := readState(t, store)
	queued, run := state.Tasks["task"], state.Runs["attempt"]
	if queued.Status != TODO || queued.WorkTimeSince == 0 || queued.RunID != run.ID || run.WorkTimeSince != queued.WorkTimeSince ||
		run.Phase != phaseSetup || len(run.ActiveTime) != 0 || len(run.ActiveTimeHistory) != 1 {
		t.Fatalf("the quota hold did not reset timing on the reusable run: %+v, %+v", queued, run)
	}
	history := run.ActiveTimeHistory[0][workerTime]
	if !reflect.DeepEqual(history.Intervals, []activeInterval{{base + 1_000, base + 6_000}}) || history.Incomplete ||
		!run.ActiveTimeHistory[0][reviewerTime].Incomplete {
		t.Fatalf("the earlier attempt lost its saved timing: %+v", history)
	}
	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	codex.store = reopened
	start := queued.WorkTimeSince + 1_000
	observe("retry", SessionActive, "", start+1_000, start, 0)
	for range 2 {
		must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{
			at: start + 2_000, nativeTurn: "first", end: base + 5_000, timestampsOnly: true,
		}, nil))
	}
	observe("retry", SessionDone, "", start+6_000, start, start+4_000)
	state = readState(t, reopened)
	run = state.Runs[queued.RunID]
	if state.Tasks["task"].Status != Review || state.Tasks["task"].WorkTimeSince != queued.WorkTimeSince || run.SessionID != "thread" || run.ActiveTime[reviewerTime] != nil ||
		!reflect.DeepEqual(run.ActiveTime[workerTime].Intervals, []activeInterval{{start, start + 4_000}}) ||
		!reflect.DeepEqual(run.ActiveTimeHistory[0][workerTime], history) {
		t.Fatalf("replayed activity altered the new cycle or archived attempt: %+v", run)
	}
}

func quotaTimingFixture(t *testing.T) (*Store, *Codex, *rpcSocket, int64) {
	t.Helper()
	ctx := context.Background()
	store, createProvider, client := activeTimeCodexFixture(t)
	codex := createProvider()
	base := (time.Now().Unix() - 60) * 1_000
	must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{at: base + 2_000}, func(session *Session) {
		session.TurnID, session.Status = "quota-turn", SessionActive
	}))
	must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{
		at: base + 20_000, nativeTurn: "quota-turn", nativeCompletion: "failed",
	}, func(session *Session) {
		session.Status, session.Reason = SessionFailed, "Usage limit reached"
		session.rememberActivityEvent("quota-turn", "")
	}))
	return store, codex, client, base
}

func TestActiveTimeQuotaRetryRecognizesOrderedFollowUp(t *testing.T) {
	ctx := context.Background()
	store, codex, _, old := quotaTimingFixture(t)
	engine := NewEngine(store, ProviderConfig{})
	cycle := readState(t, store).Tasks["task"].WorkTimeSince
	start := (cycle/1_000 + 1) * 1_000
	oldTurn := codexTurn{ID: "quota-turn", Status: "failed", StartedAt: old/1_000 + 2, CompletedAt: old/1_000 + 5}
	poll := func(at int64, status string, turns ...codexTurn) {
		t.Helper()
		thread := codexThread{ID: "thread", UpdatedAt: at / 1_000, Turns: turns}
		thread.Status.Type = status
		observed := codex.threadSession(thread, *readState(t, store).Sessions["codex:thread"])
		observed.activeTime.at = at
		must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{observed}}))
	}
	poll(start, "active", oldTurn, codexTurn{ID: "unconfirmed", Status: "inProgress"})
	state := readState(t, store)
	if state.Tasks["task"].Status != TODO || len(state.Runs["attempt"].ActiveTime) != 0 {
		t.Fatal("an untimed turn following archived work opened the queued retry")
	}

	end := start + 4_000
	retry := codexTurn{ID: "retry", StartedAt: start / 1_000, Status: "inProgress"}
	poll(start+500, "active", oldTurn, retry)
	retry.Status, retry.CompletedAt = "completed", end/1_000
	poll(end+500, "idle", oldTurn, retry)
	if task := readState(t, store).Tasks["task"]; task.Status != Review {
		t.Fatalf("the completed retry should be in Review, got %s", task.Status)
	}

	first := start + 10_000
	followUp := codexTurn{ID: "follow-up", Status: "inProgress"}
	poll(first, "active", oldTurn, retry, followUp)
	poll(first+5_000, "active", oldTurn, retry, followUp)
	state = readState(t, store)
	task, log := state.Tasks["task"], state.Runs["attempt"].ActiveTime[workerTime]
	if task.Status != InProgress || task.WorkTimeSince != cycle || log.Turn != followUp.ID ||
		!reflect.DeepEqual(log.Open, &activeInterval{first, first + 5_000}) ||
		!reflect.DeepEqual(log.Intervals, []activeInterval{{start, end}}) {
		t.Fatalf("the confirmed follow-up should resume the same cycle: card %s, timing %+v", task.Status, log)
	}

	stop := first + 7_000
	followUp.Status = "completed"
	poll(stop, "idle", oldTurn, retry, followUp)
	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	state = readState(t, reopened)
	task, log = state.Tasks["task"], state.Runs["attempt"].ActiveTime[workerTime]
	if task.Status != Review || task.WorkTimeSince != cycle || log.Open != nil ||
		!reflect.DeepEqual(log.Intervals, []activeInterval{{start, end}, {first, stop}}) {
		t.Fatalf("completion and restart should preserve 11s in the same cycle: card %s, timing %+v", task.Status, log)
	}
}

func TestActiveTimeQuotaRetryRecordsFastFollowUp(t *testing.T) {
	for _, scenario := range []struct {
		name                                            string
		inventory, priorCycle, approvalWait, lateBounds bool
		firstCycle, multiple, latestSeen, twoWaits      bool
	}{
		{name: "completed notification"},
		{name: "prior cycle notification", priorCycle: true},
		{name: "approval wait before notification", approvalWait: true},
		{name: "saved completion after restart", inventory: true},
		{name: "saved completion from prior cycle", inventory: true, priorCycle: true},
		{name: "saved completion with persisted wait", inventory: true, approvalWait: true},
		{name: "saved boundaries arrive after completion", inventory: true, lateBounds: true},
		{name: "saved completion in first cycle", inventory: true, firstCycle: true},
		{name: "multiple saved completions", inventory: true, multiple: true},
		{name: "intermediate completion after latest notification", inventory: true, multiple: true, latestSeen: true},
		{name: "multiple completions with recorded waits", inventory: true, multiple: true, approvalWait: true, twoWaits: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			var store *Store
			var codex *Codex
			var client *rpcSocket
			var cycle, old int64
			base := (time.Now().Unix() - 30) * 1_000
			if scenario.firstCycle {
				var makeProvider func() *Codex
				store, makeProvider, client = activeTimeCodexFixture(t)
				codex = makeProvider()
			} else {
				store, codex, client, old = quotaTimingFixture(t)
				cycle = old + 30_000
				base = cycle
				must(t, store.Change(ctx, func(state *State) error {
					state.Tasks["task"].WorkTimeSince = cycle
					state.Runs["attempt"].WorkTimeSince = cycle
					return nil
				}))
			}
			start, end := base+1_000, base+5_000
			must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{
				at: start + 500, start: start, nativeTurn: "retry",
			}, func(session *Session) {
				session.TurnID, session.Status = "retry", SessionActive
			}))
			must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{
				at: end + 500, end: end, nativeTurn: "retry", nativeCompletion: "completed",
			}, func(session *Session) {
				session.Status = SessionDone
				session.rememberActivityEvent("retry", "")
			}))

			notify := func(method string, turn codexTurn) {
				t.Helper()
				params, err := json.Marshal(map[string]any{"threadId": "thread", "turn": turn})
				must(t, err)
				codex.event(client, rpcMessage{Method: method, Params: params})
			}
			follow := codexTurn{ID: "follow-up", Status: "inProgress"}
			state := readState(t, store)
			if !scenario.firstCycle {
				notify("turn/started", follow)
				state = readState(t, store)
				if state.Tasks["task"].Status != Review || state.Sessions["codex:thread"].TurnID != "retry" {
					t.Fatal("the untimed start should wait for evidence of its cycle")
				}
			}
			followStart := end + 3_000
			if scenario.priorCycle {
				followStart = old + 6_000
			}
			if scenario.approvalWait {
				codex.event(client, rpcMessage{Method: "item/commandExecution/requestApproval", ID: json.RawMessage(`1`),
					Params: json.RawMessage(`{"threadId":"thread","turnId":"follow-up","itemId":"command","command":"pwd"}`)})
			}
			follow.Status, follow.StartedAt, follow.CompletedAt = "completed", followStart/1_000, followStart/1_000+2
			later := codexTurn{ID: "later", Status: "completed", StartedAt: follow.CompletedAt + 2, CompletedAt: follow.CompletedAt + 5}
			if scenario.latestSeen {
				notify("turn/completed", later)
			}
			if scenario.twoWaits {
				codex.event(client, rpcMessage{Method: "item/commandExecution/requestApproval", ID: json.RawMessage(`2`),
					Params: json.RawMessage(`{"threadId":"thread","turnId":"later","itemId":"later-command","command":"pwd"}`)})
				if got := readState(t, store).Sessions["codex:thread"].activityEvents().LastWaitTurn; got != later.ID {
					t.Fatalf("the latest wait should identify %q, got %q", later.ID, got)
				}
			}
			if !scenario.inventory {
				notify("turn/completed", follow)
				notify("turn/completed", follow)
			}

			must(t, store.Close())
			reopened, err := OpenStore(store.dataDir)
			must(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			engine := NewEngine(reopened, ProviderConfig{})
			codex = engine.providers[CodexAgent].(*Codex)
			if scenario.inventory {
				retry := codexTurn{ID: "retry", Status: "completed", StartedAt: start / 1_000, CompletedAt: end / 1_000}
				poll := func(followUps ...codexTurn) {
					t.Helper()
					known := *readState(t, reopened).Sessions["codex:thread"]
					thread := codexThread{ID: known.ID, UpdatedAt: later.CompletedAt + 1, Turns: append([]codexTurn{retry}, followUps...)}
					thread.Status.Type = "idle"
					session := codex.threadSession(thread, known)
					must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
				}
				if scenario.lateBounds {
					poll(codexTurn{ID: follow.ID, Status: follow.Status})
					if got := readState(t, reopened).Sessions["codex:thread"].TurnID; got != follow.ID {
						t.Fatalf("inventory should identify the finished turn before its timestamps, got %q", got)
					}
				}
				followUps := []codexTurn{follow}
				if scenario.multiple {
					followUps = append(followUps, later)
				}
				poll(followUps...)
				poll(followUps...)
				if scenario.multiple && !scenario.approvalWait {
					delayed := follow
					delayed.Status = "inProgress"
					notify("turn/started", delayed)
					notify("turn/completed", follow)
				}
			} else {
				notify("turn/completed", follow)
			}
			state = readState(t, reopened)
			task, log := state.Tasks["task"], state.Runs["attempt"].ActiveTime[workerTime]
			want := []activeInterval{{start, end}}
			if !scenario.priorCycle && !scenario.approvalWait {
				want = append(want, activeInterval{followStart, followStart + 2_000})
			}
			if scenario.multiple && !scenario.twoWaits {
				want = append(want, activeInterval{later.StartedAt * 1_000, later.CompletedAt * 1_000})
			}
			intervals := slices.Clone(log.Intervals)
			slices.SortFunc(intervals, func(a, b activeInterval) int { return cmp.Compare(a.Start, b.Start) })
			if task.Status != Review || task.WorkTimeSince != cycle || log.Open != nil ||
				log.Incomplete != scenario.approvalWait || !reflect.DeepEqual(intervals, want) {
				t.Fatalf("after duplicate completion and restart: card %s, timing %+v, want intervals %v", task.Status, log, want)
			}
		})
	}
}

func TestActiveTimeQualifiesIncompleteSavedFollowUps(t *testing.T) {
	for _, scenario := range []struct {
		name, status                       string
		noStart, noEnd, unmeasured, noWork bool
	}{
		{name: "failed with saved work", status: "failed"},
		{name: "interrupted with saved work", status: "interrupted"},
		{name: "failed without saved work", status: "failed", noWork: true},
		{name: "missing start", noStart: true},
		{name: "missing end", noEnd: true},
		{name: "boundaries delivered separately across restart", noStart: true, noEnd: true},
		{name: "other unmeasured activity remains incomplete", noStart: true, noEnd: true, unmeasured: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, base, poll := activeTimeInventoryFixture(t)
			initial := codexTurn{ID: "initial", Status: "inProgress", StartedAt: base + 1}
			poll(2, "active", initial)
			initial.Status, initial.CompletedAt = "completed", base+5
			poll(6, "idle", initial)
			if scenario.unmeasured {
				must(t, store.Change(ctx, func(state *State) error {
					// Old stores may only have the aggregate incomplete flag.
					state.Runs["attempt"].ActiveTime[workerTime].Incomplete = true
					return nil
				}))
			}

			follow := codexTurn{ID: "follow-up", Status: firstNonempty(scenario.status, "completed"), StartedAt: base + 8, CompletedAt: base + 10}
			if !scenario.noWork {
				follow.Items = []json.RawMessage{json.RawMessage(`{"id":"progress","type":"agentMessage","phase":"commentary","text":"Inspected the test results."}`)}
			}
			if scenario.noStart {
				follow.StartedAt = 0
			}
			if scenario.noEnd {
				follow.CompletedAt = 0
			}
			later := codexTurn{ID: "later", Status: "completed", StartedAt: base + 12, CompletedAt: base + 15}
			engine := NewEngine(store, ProviderConfig{})
			codex := engine.providers[CodexAgent].(*Codex)
			thread := codexThread{ID: "thread", UpdatedAt: base + 16, Turns: []codexTurn{initial, follow, later}}
			thread.Status.Type = "idle"
			for range 2 {
				known := readState(t, store).Sessions["codex:thread"]
				session := codex.threadSession(thread, *known)
				session.activeTime.at = thread.UpdatedAt * 1_000
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}

			check := func(current *Store, want int64, incomplete bool) {
				t.Helper()
				state := readState(t, current)
				log := state.Runs["attempt"].ActiveTime[workerTime]
				var total int64
				for _, span := range log.Intervals {
					total += span.End - span.Start
				}
				if state.Tasks["task"].Status != Review || total != want || log.Incomplete != incomplete {
					t.Fatalf("got %dms, incomplete=%t; want %dms, incomplete=%t", total, log.Incomplete, want, incomplete)
				}
			}
			if !scenario.noStart && !scenario.noEnd {
				want := int64(9_000)
				if scenario.noWork {
					want = 7_000
				}
				check(store, want, false)
				return
			}

			check(store, 7_000, true)
			deliver := func(current *Store, start, end int64) {
				t.Helper()
				codex := NewEngine(current, ProviderConfig{}).providers[CodexAgent].(*Codex)
				must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{
					at: (base + 17) * 1_000, nativeTurn: follow.ID, start: start, end: end, timestampsOnly: true,
				}, nil))
			}
			var start, end int64
			if scenario.noStart {
				start = (base + 8) * 1_000
			}
			if scenario.noEnd {
				end = (base + 10) * 1_000
			}
			if scenario.noStart && scenario.noEnd {
				deliver(store, 0, end)
				check(store, 7_000, true)
				end = 0
			}
			must(t, store.Close())
			reopened, err := OpenStore(store.dataDir)
			must(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			check(reopened, 7_000, true)
			deliver(reopened, start, end)
			deliver(reopened, start, end)
			check(reopened, 9_000, scenario.unmeasured)
		})
	}
}

func TestActiveTimeRecoversSavedWorkAfterTerminalNotification(t *testing.T) {
	for _, scenario := range []struct {
		name, status               string
		replay, missingEnd, noWork bool
	}{
		{name: "failed then inventory", status: "failed"},
		{name: "interrupted then inventory", status: "interrupted"},
		{name: "failed then native replay", status: "failed", replay: true},
		{name: "interrupted with missing end", status: "interrupted", missingEnd: true},
		{name: "failed without saved work", status: "failed", noWork: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, base, poll := activeTimeInventoryFixture(t)
			initial := codexTurn{ID: "initial", Status: "inProgress", StartedAt: base + 1}
			poll(2, "active", initial)
			initial.Status, initial.CompletedAt = "completed", base+5
			poll(6, "idle", initial)

			client := &rpcSocket{done: make(chan struct{})}
			notify := func(codex *Codex, turn codexTurn) {
				t.Helper()
				params, err := json.Marshal(map[string]any{"threadId": "thread", "turn": turn})
				must(t, err)
				codex.event(client, rpcMessage{Method: "turn/completed", Params: params})
			}
			follow := codexTurn{ID: "follow-up", Status: scenario.status}
			notify(NewEngine(store, ProviderConfig{}).providers[CodexAgent].(*Codex), follow)
			state := readState(t, store)
			if state.Runs["attempt"].Phase != phaseUncertain || !state.Sessions["codex:thread"].turnFinished(follow.ID) {
				t.Fatal("the terminal notification should leave the current attempt in Review")
			}
			must(t, store.Close())
			reopened, err := OpenStore(store.dataDir)
			must(t, err)
			t.Cleanup(func() { _ = reopened.Close() })

			if !scenario.noWork {
				follow.Items = []json.RawMessage{json.RawMessage(`{"id":"progress","type":"agentMessage","phase":"commentary","text":"Inspected the timing boundaries."}`)}
			}
			follow.StartedAt = base + 8
			if !scenario.missingEnd && !scenario.noWork {
				follow.CompletedAt = base + 10
			}
			engine := NewEngine(reopened, ProviderConfig{})
			codex := engine.providers[CodexAgent].(*Codex)
			for range 2 {
				if scenario.replay {
					notify(codex, follow)
					continue
				}
				known := readState(t, reopened).Sessions["codex:thread"]
				thread := codexThread{ID: known.ID, UpdatedAt: base + 11, Turns: []codexTurn{initial, follow}}
				thread.Status.Type = "idle"
				session := codex.threadSession(thread, *known)
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}
			state = readState(t, reopened)
			run := state.Runs["attempt"]
			log := run.ActiveTime[workerTime]
			want := []activeInterval{{(base + 1) * 1_000, (base + 5) * 1_000}}
			if !scenario.missingEnd && !scenario.noWork {
				want = append(want, activeInterval{(base + 8) * 1_000, (base + 10) * 1_000})
			}
			if state.Tasks["task"].Status != Review || run.Phase != phaseUncertain || log.Incomplete != scenario.missingEnd ||
				!reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("saved evidence should update timing within the same review: phase=%s timing=%+v, want %v", run.Phase, log, want)
			}
		})
	}
}

func TestActiveTimeRecoversFirstQuotaRetryAfterRestart(t *testing.T) {
	for _, scenario := range []struct {
		name, declinedItem              string
		unmarked, unauthorized, earlier bool
		later, missingEnd               bool
		terminalFirst, lateDecline      bool
		knownWait                       bool
	}{
		{name: "authorized saved launch"},
		{name: "launch and follow-up completed offline", later: true},
		{name: "authorized launch missing end", missingEnd: true},
		{name: "terminal receipt before restart", terminalFirst: true},
		{name: "saved declined command", declinedItem: "commandExecution"},
		{name: "declined edit arrives after recovery", declinedItem: "fileChange", lateDecline: true, later: true},
		{name: "declined command arrives with missing boundary", declinedItem: "commandExecution", lateDecline: true, missingEnd: true},
		{name: "known wait without an initial timing log", knownWait: true},
		{name: "unmarked turn", unmarked: true},
		{name: "unauthorized launch", unauthorized: true},
		{name: "late marker from the prior cycle", earlier: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, live, client, old := quotaTimingFixture(t)
			queued := readState(t, store)
			since := queued.Tasks["task"].WorkTimeSince
			if scenario.terminalFirst {
				// Use past timestamps for the notification, which takes a live receipt time.
				since = old + 30_000
			}
			history := queued.Runs["attempt"].ActiveTimeHistory
			must(t, store.Change(ctx, func(state *State) error {
				run := state.Runs["attempt"]
				run.Phase, run.StartRequested = phaseStarting, !scenario.unauthorized
				state.Tasks["task"].WorkTimeSince, run.WorkTimeSince = since, since
				if scenario.knownWait {
					run.ActiveTimeMissing = map[string]bool{workerTime: true}
				}
				return nil
			}))
			start := (since/1_000 + 1) * 1_000
			if scenario.earlier {
				start = old + 2_000
			}
			end := start + 4_000
			retry := codexTurn{ID: "retry", Status: "completed", StartedAt: start / 1_000, CompletedAt: end / 1_000}
			if scenario.terminalFirst {
				params, err := json.Marshal(map[string]any{"threadId": "thread", "turn": retry})
				must(t, err)
				live.event(client, rpcMessage{Method: "turn/completed", Params: params})
				if state := readState(t, store); state.Tasks["task"].Status != Review || state.Runs["attempt"].ActiveTime[workerTime] != nil {
					t.Fatal("the terminal receipt should reach Review before the launch marker arrives")
				}
			}
			must(t, store.Close())
			reopened, err := OpenStore(store.dataDir)
			must(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			engine := NewEngine(reopened, ProviderConfig{})
			engine.restoreWorkerStarts(ctx)
			codex := engine.providers[CodexAgent].(*Codex)

			if scenario.terminalFirst {
				log := readState(t, reopened).Runs["attempt"].ActiveTime[workerTime]
				if log == nil || !log.Incomplete || log.hasTimingEvidence() {
					t.Fatalf("restart should leave a placeholder before saved work arrives: %+v", log)
				}
			}
			if !scenario.unmarked {
				marker := workerTurnMarker(queued.Runs["attempt"])
				prompt, err := json.Marshal(map[string]any{"type": "userMessage",
					"content": []map[string]string{{"type": "text", "text": marker + "\n\nRetry the task."}}})
				must(t, err)
				retry.Items = []json.RawMessage{prompt}
			}
			if scenario.missingEnd {
				retry.CompletedAt = 0
			}
			var decline json.RawMessage
			if scenario.declinedItem != "" {
				decline = json.RawMessage(fmt.Sprintf(`{"id":"approval","type":%q,"status":"declined"}`, scenario.declinedItem))
				if !scenario.lateDecline {
					retry.Items = append(retry.Items, decline)
				}
			}
			thread := codexThread{ID: "thread", UpdatedAt: end / 1_000, Turns: []codexTurn{retry}}
			thread.Status.Type = "idle"
			want := []activeInterval{{start, end}}
			if scenario.later {
				thread.Turns = append(thread.Turns, codexTurn{ID: "follow-up", Status: "completed", StartedAt: end/1_000 + 2, CompletedAt: end/1_000 + 5})
				want = append(want, activeInterval{end + 2_000, end + 5_000})
				thread.UpdatedAt += 5
			}
			poll := func(at int64) {
				t.Helper()
				known := readState(t, reopened).Sessions["codex:thread"]
				observed := codex.threadSession(thread, *known)
				observed.activeTime.at = at
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{observed}}))
			}
			at := thread.UpdatedAt * 1_000
			poll(at + 1_000)
			poll(at + 2_000)
			if scenario.lateDecline {
				log := readState(t, reopened).Runs["attempt"].ActiveTime[workerTime]
				if log == nil || log.Incomplete != scenario.missingEnd {
					t.Fatalf("unexpected timing before the approval outcome arrived: %+v", log)
				}
				must(t, reopened.Close())
				reopened, err = OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				engine = NewEngine(reopened, ProviderConfig{})
				codex = engine.providers[CodexAgent].(*Codex)
				thread.Turns[0].Items = append(thread.Turns[0].Items, decline)
				thread.Turns[0].CompletedAt = end / 1_000
				poll(at + 3_000)
				poll(at + 4_000)
			}
			state := readState(t, reopened)
			task, run := state.Tasks["task"], state.Runs["attempt"]
			if task.WorkTimeSince != since || !reflect.DeepEqual(run.ActiveTimeHistory, history) {
				t.Fatal("inventory changed the timing cycle or its archived history")
			}
			log := run.ActiveTime[workerTime]
			if scenario.earlier || scenario.unauthorized || scenario.unmarked {
				if log != nil || ((scenario.earlier || scenario.unauthorized) && task.Status != TODO) {
					t.Fatalf("the saved turn cannot seed timing: card %s, timing %+v", task.Status, log)
				}
				return
			}
			if scenario.declinedItem != "" || scenario.knownWait {
				var measured int64
				if log != nil {
					for _, span := range log.Intervals {
						measured += span.End - span.Start
					}
				}
				var expected int64
				if scenario.later {
					expected = 3_000
				}
				if task.Status != Review || log == nil || !log.Incomplete || measured != expected {
					t.Fatalf("an unmeasured wait should retain %dms with incomplete timing, got card %s and timing %+v", expected, task.Status, log)
				}
				return
			}
			if scenario.missingEnd {
				if log == nil || !log.Incomplete || len(log.Intervals) != 0 {
					t.Fatalf("a missing end should leave recoverable incomplete timing: %+v", log)
				}
				must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{
					at: end + 3_000, nativeTurn: retry.ID, end: end, timestampsOnly: true,
				}, nil))
				log = readState(t, reopened).Runs["attempt"].ActiveTime[workerTime]
			}
			if task.Status != Review || log == nil || log.Open != nil || log.Incomplete || !reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("saved retry should finish in Review with %v, got card %s and timing %+v", want, task.Status, log)
			}
		})
	}
}

func TestActiveTimeQuotaRetryRejectsPriorCycleActivity(t *testing.T) {
	for _, source := range []string{"start notification", "inventory", "completion during launch", "start with delayed timestamp"} {
		t.Run(source, func(t *testing.T) {
			ctx := context.Background()
			store, codex, client, base := quotaTimingFixture(t)
			engine := NewEngine(store, ProviderConfig{})
			poll := func(turns ...codexTurn) {
				t.Helper()
				session := *readState(t, store).Sessions["codex:thread"]
				thread := codexThread{ID: session.ID, Turns: turns}
				thread.Status.Type = "active"
				observed := codex.threadSession(thread, session)
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{observed}}))
			}
			start := func(turn string, seconds int64) {
				t.Helper()
				codex.event(client, rpcMessage{Method: "turn/started", Params: json.RawMessage(fmt.Sprintf(
					`{"threadId":"thread","turn":{"id":%q,"startedAt":%d}}`, turn, seconds,
				))})
			}
			wantPhase := phaseSetup
			switch source {
			case "start notification":
				start("earlier-turn", base/1_000)
			case "inventory":
				poll(codexTurn{ID: "earlier-turn", Status: "inProgress", StartedAt: base / 1_000})
			case "completion during launch":
				wantPhase = phaseStarting
				must(t, store.Change(ctx, func(state *State) error {
					run := state.Runs["attempt"]
					run.Phase, run.StartRequested = phaseStarting, true
					return nil
				}))
				codex.event(client, rpcMessage{Method: "turn/completed", Params: json.RawMessage(fmt.Sprintf(
					`{"threadId":"thread","turn":{"id":"earlier-turn","status":"completed","completedAt":%d}}`, base/1_000+6,
				))})
			case "start with delayed timestamp":
				start("earlier-turn", 0)
				poll()
				state := readState(t, store)
				if state.Tasks["task"].Status != TODO || len(state.Runs["attempt"].ActiveTime) != 0 {
					t.Fatal("an unconfirmed turn opened the retry before its saved timestamp arrived")
				}
				codex.event(client, rpcMessage{Method: "turn/completed", Params: json.RawMessage(fmt.Sprintf(
					`{"threadId":"thread","turn":{"id":"earlier-turn","status":"completed","startedAt":%d,"completedAt":%d}}`, base/1_000, base/1_000+6,
				))})
			}
			start("earlier-turn", 0) // Replay without timing data.
			poll()                   // Active inventory may carry the last known turn ID.
			state := readState(t, store)
			queued, run := state.Tasks["task"], state.Runs["attempt"]
			if queued.Status != TODO || run.Phase != wantPhase || len(run.ActiveTime) != 0 || state.Sessions["codex:thread"].TurnID != "quota-turn" {
				t.Fatalf("old activity changed the queued retry: card %s, phase %s, timing %+v", queued.Status, run.Phase, run.ActiveTime)
			}
			if source == "start with delayed timestamp" {
				start("retry-turn", 0)
				poll(codexTurn{ID: "retry-turn", Status: "inProgress", StartedAt: queued.WorkTimeSince / 1_000})
			} else {
				start("retry-turn", queued.WorkTimeSince/1_000)
			}
			start("unconfirmed-turn", 0)
			state = readState(t, store)
			log := state.Runs["attempt"].ActiveTime[workerTime]
			if state.Tasks["task"].Status != InProgress || log == nil || log.Turn != "retry-turn" || log.Open == nil ||
				log.Open.Start < queued.WorkTimeSince || len(log.Intervals) != 0 {
				t.Fatalf("a valid retry in the reset's second did not start a new interval: %+v", log)
			}
		})
	}
}

func TestActiveTimeQuotaHistoryUsesLateSavedBoundaries(t *testing.T) {
	ctx := context.Background()
	store, codex, _, base := quotaTimingFixture(t)
	before := readState(t, store).Runs["attempt"].ActiveTimeHistory[0][workerTime]
	if !reflect.DeepEqual(before.Intervals, []activeInterval{{base + 2_000, base + 20_000}}) || before.Native["quota-turn"] == nil {
		t.Fatalf("quota reset lost the pending correction: %+v", before)
	}
	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	codex.store = reopened
	// Delivery can be split or repeated. Reconcile both bounds on the archived turn.
	for _, boundary := range []activeInterval{{End: base + 6_000}, {Start: base + 1_000}, {base + 1_000, base + 6_000}} {
		must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{
			at: nowMillis(), nativeTurn: "quota-turn", start: boundary.Start, end: boundary.End, timestampsOnly: true,
		}, nil))
	}
	state := readState(t, reopened)
	run := state.Runs["attempt"]
	history := run.ActiveTimeHistory[0][workerTime]
	if state.Tasks["task"].Status != TODO || len(run.ActiveTime) != 0 || history.Incomplete || len(history.Native) != 0 ||
		!reflect.DeepEqual(history.Intervals, []activeInterval{{base + 1_000, base + 6_000}}) {
		t.Fatalf("saved boundaries did not resolve the archived interval: %+v; current = %+v", history, run.ActiveTime)
	}
}

func TestActiveTimeQuotaHistoryUsesSavedInventory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store, codex, _, base := quotaTimingFixture(t)
	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	codex.store = reopened
	known := *readState(t, reopened).Sessions["codex:thread"]
	listed := codexThread{ID: known.ID}
	listed.Status.Type = "systemError"
	saved := listed
	saved.Turns = []codexTurn{{ID: "quota-turn", Status: "failed", StartedAt: base/1000 + 1, CompletedAt: base/1000 + 6}}
	reply, err := json.Marshal(map[string]any{"thread": saved})
	must(t, err)
	socketDir, err := socketTestTemp("ade-quota-time-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	codex.socket, codex.version = filepath.Join(socketDir, "codex.sock"), "fixture"
	var reads atomic.Int32
	serveCodexFixture(t, codex.socket, func(message rpcMessage) string {
		if message.Method == "thread/read" {
			reads.Add(1)
			return string(reply)
		}
		return "{}"
	})
	client, err := codex.connected(ctx)
	must(t, err)
	defer client.conn.Close()
	sessions := []Session{codex.threadSession(listed, known)}
	pending := codex.pendingActiveTimeReads(ctx, sessions)
	codex.readInventoryTiming(ctx, client, sessions, pending, map[string]Session{known.ID: known})
	engine := NewEngine(reopened, ProviderConfig{})
	must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: sessions}))
	state := readState(t, reopened)
	run := state.Runs["attempt"]
	archived := run.ActiveTimeHistory[0][workerTime]
	if reads.Load() != 1 || len(archived.Native) != 0 || !reflect.DeepEqual(archived.Intervals, []activeInterval{{base + 1_000, base + 6_000}}) ||
		state.Tasks["task"].Status != TODO || len(run.ActiveTime) != 0 {
		t.Fatalf("inventory made %d saved reads; previous timing = %+v, current timing = %+v, card = %s",
			reads.Load(), archived, run.ActiveTime, state.Tasks["task"].Status)
	}
	if codex.pendingActiveTimeReads(ctx, sessions)[known.ID] {
		t.Fatal("confirmed archived boundaries still require a saved-thread read")
	}
}

func TestActiveTimeMarksUnobservedResumeAfterWait(t *testing.T) {
	const earlierCommand = `{"id":"earlier","type":"commandExecution","status":"completed","exitCode":0}`
	const pendingCommand = `{"id":"approved","type":"commandExecution","status":"inProgress"}`
	const executedCommand = `{"id":"approved","type":"commandExecution","status":"failed","exitCode":1}`
	const declinedCommand = `{"id":"approved","type":"commandExecution","status":"declined"}`
	const executedEdit = `{"id":"approved","type":"fileChange","status":"completed"}`
	const pendingEdit = `{"id":"approved","type":"fileChange","status":"inProgress"}`
	const failedEdit = `{"id":"approved","type":"fileChange","status":"failed","changes":[{"path":"fixture.txt"}]}`
	const declinedEdit = `{"id":"approved","type":"fileChange","status":"declined","changes":[{"path":"fixture.txt"}]}`
	const secondPending = `{"id":"second","type":"commandExecution","status":"inProgress"}`
	const secondExecuted = `{"id":"second","type":"commandExecution","status":"completed","exitCode":0}`
	const secondDeclined = `{"id":"second","type":"commandExecution","status":"declined"}`
	for _, scenario := range []struct {
		name, terminal, pending, result, secondResult string
		resume, legacy, notification, laterWait       bool
		resultDelayed, incomplete                     bool
	}{
		{name: "observed resume", resume: true},
		{name: "completion while offline", incomplete: true},
		{name: "wait recorded by an earlier runner", legacy: true, incomplete: true},
		{name: "completion notification without timestamps", notification: true, incomplete: true},
		{name: "earlier completion arrives during another turn's wait", laterWait: true, incomplete: true},
		{name: "interrupted while waiting", terminal: "interrupted"},
		{name: "offline approval executes before failure", terminal: "failed", pending: pendingCommand, result: executedCommand, incomplete: true},
		{name: "offline approval applies an edit before interruption", terminal: "interrupted", pending: pendingEdit, result: executedEdit, incomplete: true},
		{name: "offline approved edit fails", terminal: "failed", pending: pendingEdit, result: failedEdit, incomplete: true},
		{name: "failure notification precedes approval result", terminal: "failed", pending: pendingCommand, result: executedCommand, resultDelayed: true, incomplete: true},
		{name: "prior work and declined approval", terminal: "interrupted", pending: pendingCommand, result: declinedCommand},
		{name: "declined edit still has proposed changes", terminal: "interrupted", pending: pendingEdit, result: declinedEdit},
		{name: "observed approval resume before failure", terminal: "failed", pending: pendingCommand, result: executedCommand, resume: true},
		{name: "second approval executes before failure", terminal: "failed", pending: pendingCommand, result: declinedCommand,
			secondResult: secondExecuted, resultDelayed: true, incomplete: true},
		{name: "successive approvals are declined", terminal: "interrupted", pending: pendingCommand, result: declinedCommand, secondResult: secondDeclined},
		{name: "first approval executes before another wait and observed resume", terminal: "interrupted", pending: pendingCommand,
			result: executedCommand, secondResult: secondDeclined, resume: true, incomplete: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, root := testStore(t)
			project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
			const attempt, threadID = "attempt", "thread"
			key, taskKey := sessionKey(CodexAgent, threadID), projectTaskKey(project.ID, "APP-01")
			base := time.Now().Unix() - 60
			at := func(offset int64) int64 { return (base + offset) * 1_000 }
			span := func(start, end int64) activeInterval { return activeInterval{at(start), at(end)} }
			must(t, store.Change(ctx, func(state *State) error {
				state.Tasks[taskKey] = &Task{Key: taskKey, ProjectID: project.ID, RunID: attempt, Source: "plan", Published: true, Status: TODO,
					Spec: TaskSpec{ID: "APP-01", Title: "Approved work"}}
				state.Runs[attempt] = &Run{ID: attempt, Agent: CodexAgent, TaskKey: taskKey, SessionID: threadID, Phase: phaseStarting}
				state.Sessions[key] = &Session{ID: threadID, Agent: CodexAgent, Status: SessionUnknown, Managed: true, Owned: true}
				return nil
			}))
			poll := func(seconds int64, status string, flags []string, turns ...codexTurn) {
				t.Helper()
				engine := NewEngine(store, ProviderConfig{})
				known := *readState(t, store).Sessions[key]
				thread := codexThread{ID: threadID, CWD: project.Path, UpdatedAt: base + seconds, Turns: turns}
				thread.Status.Type, thread.Status.Flags = status, flags
				session := engine.providers[CodexAgent].(*Codex).threadSession(thread, known)
				session.activeTime.at = at(seconds)
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}
			restart := func() {
				t.Helper()
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store = reopened
			}
			work := codexTurn{ID: "work", Status: "inProgress", StartedAt: base + 1}
			poll(2, "active", nil, work)
			if scenario.pending != "" {
				work.Items = []json.RawMessage{json.RawMessage(earlierCommand), json.RawMessage(scenario.pending)}
			}
			poll(4, "active", []string{"waitingOnApproval"}, work)
			poll(6, "active", []string{"waitingOnApproval"}, work)
			want := []activeInterval{span(1, 4)}
			log := readState(t, store).Runs[attempt].ActiveTime[workerTime]
			if log == nil || log.Incomplete || log.Open != nil || !reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("waiting should preserve the measured interval: %+v, want %v", log, want)
			}
			if scenario.legacy {
				must(t, store.Change(ctx, func(state *State) error {
					state.Runs[attempt].ActiveTime[workerTime].Native[work.ID].WaitAt = 0
					return nil
				}))
			}
			restart()
			if scenario.secondResult != "" {
				work.Items[1] = json.RawMessage(scenario.result)
				work.Items = append(work.Items, json.RawMessage(secondPending))
				poll(10, "active", []string{"waitingOnApproval"}, work)
				poll(11, "active", []string{"waitingOnApproval"}, work)
				during := readState(t, store).Runs[attempt].ActiveTime[workerTime]
				wait := during.Native[work.ID]
				if wait == nil || wait.WaitAt != at(4) || wait.WaitItem != "approved" || !slices.Equal(wait.OtherWaitItems, []string{"second"}) {
					t.Fatalf("repeated polls should retain both approval identities and the first wait: %+v", wait)
				}
				restart()
			}
			if scenario.resume {
				poll(12, "active", nil, work)
				want = append(want, span(12, 15))
			}
			work.Status, work.CompletedAt = firstNonempty(scenario.terminal, "completed"), base+15
			notifyCompletion := func(status string) {
				t.Helper()
				codex := NewEngine(store, ProviderConfig{}).providers[CodexAgent].(*Codex)
				codex.threadEvents(threadID).costTurn = work.ID
				params, err := json.Marshal(map[string]any{"threadId": threadID, "turn": codexTurn{ID: work.ID, Status: status}})
				must(t, err)
				codex.event(&rpcSocket{done: make(chan struct{})}, rpcMessage{Method: "turn/completed", Params: params})
			}
			if scenario.resultDelayed {
				notifyCompletion(work.Status)
				during := readState(t, store).Runs[attempt].ActiveTime[workerTime]
				if during.Incomplete || during.Native[work.ID] == nil || during.Native[work.ID].WaitItem != "approved" {
					t.Fatalf("failure without saved items should retain the approval: %+v", during)
				}
				restart()
			}
			if scenario.result != "" {
				work.Items[1] = json.RawMessage(scenario.result)
			}
			if scenario.secondResult != "" {
				work.Items[2] = json.RawMessage(scenario.secondResult)
			}
			turns := []codexTurn{work}
			if scenario.laterWait {
				next := codexTurn{ID: "next", Status: "inProgress", StartedAt: base + 19}
				poll(20, "active", nil, next)
				poll(22, "active", []string{"waitingOnApproval"}, next)
				poll(23, "active", []string{"waitingOnApproval"}, work, next)
				log = readState(t, store).Runs[attempt].ActiveTime[workerTime]
				if !log.Incomplete || log.Turn != next.ID || log.Open != nil {
					t.Fatalf("the older completion should mark history during the newer wait: %+v", log)
				}
				next.Status, next.CompletedAt = "interrupted", base+25
				turns = append(turns, next)
				want = append(want, span(19, 22))
			}
			finish := func() {
				if scenario.notification {
					notifyCompletion(work.Status)
					return
				}
				poll(26, "idle", nil, turns...)
			}
			finish()
			restart()
			finish()
			for _, scope := range []string{"", project.ID} {
				board, err := NewEngine(store, ProviderConfig{}).Board(ctx, scope)
				must(t, err)
				card := board.Tasks[taskKey]
				if card == nil || card.RunID != attempt || card.Status != Review {
					t.Fatalf("board %q should retain the attempt in review: %+v", scope, card)
				}
				log := board.Runs[attempt].ActiveTime[workerTime]
				if log == nil || log.Open != nil || log.Incomplete != scenario.incomplete || !reflect.DeepEqual(log.Intervals, want) {
					t.Fatalf("board %q timing = %+v, want %v with incomplete=%v", scope, log, want, scenario.incomplete)
				}
			}
		})
	}
}

func TestActiveTimeMatchesNativeApprovalRequestAfterRestart(t *testing.T) {
	store, newProvider, client := activeTimeCodexFixture(t)
	codex := newProvider()
	event := func(method, id, params string) {
		t.Helper()
		codex.event(client, rpcMessage{Method: method, ID: json.RawMessage(id), Params: json.RawMessage(params)})
	}
	start := time.Now().Unix() - 10
	event("turn/started", "", fmt.Sprintf(`{"threadId":"thread","turn":{"id":"work","status":"inProgress","startedAt":%d}}`, start))
	event("thread/status/changed", "", `{"threadId":"thread","status":{"type":"active","activeFlags":["waitingOnApproval"]}}`)
	event("item/commandExecution/requestApproval", `"permission"`, `{"threadId":"thread","turnId":"work","itemId":"approved"}`)
	event("item/commandExecution/requestApproval", `"permission-2"`, `{"threadId":"thread","turnId":"work","itemId":"second"}`)
	before := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
	if before == nil || before.Open != nil || len(before.Intervals) != 1 || before.Native["work"] == nil ||
		before.Native["work"].WaitItem != "approved" || !slices.Equal(before.Native["work"].OtherWaitItems, []string{"second"}) {
		t.Fatalf("both approval requests should identify their items even without a waiting transcript: %+v", before)
	}
	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	codex = newProvider()
	codex.store = reopened
	codex.threadEvents("thread").costTurn = "work"

	const finished = `{"threadId":"thread","turn":{"id":"work","status":"failed","items":[{"id":"approved","type":"commandExecution","status":"declined"},{"id":"second","type":"commandExecution","status":"completed","exitCode":0}]}}`
	event("turn/completed", "", finished)
	event("turn/completed", "", finished)
	after := readState(t, reopened).Runs["attempt"].ActiveTime[workerTime]
	if after.Open != nil || !after.Incomplete || !reflect.DeepEqual(after.Intervals, before.Intervals) {
		t.Fatalf("replayed completion should qualify the measured interval: got %+v, want %v", after, before.Intervals)
	}
}

func TestActiveTimeRequestResolutionRequiresConfirmation(t *testing.T) {
	for _, scenario := range []struct {
		name, method              string
		idle, anotherRequest      bool
		activeBefore, activeAfter bool
	}{
		{name: "cancelled approval"},
		{name: "idle before resolution", idle: true},
		{name: "permission request without a command", method: "item/permissions/requestApproval"},
		{name: "last resolution is for another request", anotherRequest: true},
		{name: "activity arrives after resolution", activeAfter: true},
		{name: "activity arrives before resolution", activeBefore: true},
		{name: "cancelled native question", method: "item/tool/requestUserInput"},
		{name: "question resumes on working status", method: "item/tool/requestUserInput", activeAfter: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			store, newProvider, client := activeTimeCodexFixture(t)
			codex := newProvider()
			codex.threadEvents("thread").costTurn = "work"
			event := func(method, id, params string) {
				t.Helper()
				codex.event(client, rpcMessage{Method: method, ID: json.RawMessage(id), Params: json.RawMessage(params)})
			}
			read := func() (*activeTimeLog, *Session) {
				t.Helper()
				state := readState(t, store)
				return state.Runs["attempt"].ActiveTime[workerTime], state.Sessions["codex:thread"]
			}
			const request = `{"threadId":"thread","turnId":"work","itemId":"pending"}`
			const resolved = `{"threadId":"thread","requestId":"pending"}`
			const active = `{"threadId":"thread","status":{"type":"active","activeFlags":[]}}`
			start := time.Now().Unix() - 3
			event("turn/started", "", fmt.Sprintf(`{"threadId":"thread","turn":{"id":"work","status":"inProgress","startedAt":%d}}`, start))
			method := firstNonempty(scenario.method, "item/commandExecution/requestApproval")
			event(method, `"pending"`, request)
			wait, _ := read()
			if wait == nil || wait.Open != nil || len(wait.Intervals) != 1 {
				t.Fatalf("the request should close the pre-wait interval: %+v", wait)
			}
			if scenario.anotherRequest {
				event("item/tool/requestUserInput", `"question"`, `{"threadId":"thread","turnId":"work","itemId":"question"}`)
			}
			if scenario.idle {
				event("thread/status/changed", "", `{"threadId":"thread","status":{"type":"idle"}}`)
			}
			if scenario.activeBefore {
				event("thread/status/changed", "", active)
				event(method, `"pending"`, request)
				if log, session := read(); log.Open != nil || session.taskStatus() != SessionWaiting {
					t.Fatalf("the pending request should still exclude wait time: %+v, %s", log, session.Status)
				}
			}
			time.Sleep(2 * time.Millisecond)
			resumeAt := nowMillis()
			event("serverRequest/resolved", "", resolved)
			if scenario.anotherRequest {
				event("serverRequest/resolved", "", `{"threadId":"thread","requestId":"question"}`)
			}
			if log, session := read(); !scenario.activeBefore {
				wantStatus := SessionUnknown
				if scenario.idle {
					wantStatus = SessionIdle
				}
				if !reflect.DeepEqual(log, wait) || session.taskStatus() != wantStatus {
					t.Fatalf("resolution should preserve the closed interval and status %s: %+v, %s", wantStatus, log, session.Status)
				}
			}
			if scenario.activeAfter {
				time.Sleep(2 * time.Millisecond)
				resumeAt = nowMillis()
				event("thread/status/changed", "", active)
			}
			log, _ := read()
			if scenario.activeBefore || scenario.activeAfter {
				if log.Open == nil || log.Open.Start < resumeAt || !reflect.DeepEqual(log.Intervals, wait.Intervals) {
					t.Fatalf("confirmed work should open a fresh interval after the wait: %+v", log)
				}
			}
			event("serverRequest/resolved", "", resolved)
			if replay, _ := read(); !reflect.DeepEqual(replay, log) {
				t.Fatalf("duplicate resolution changed the timing: before %+v, after %+v", log, replay)
			}
			if !scenario.activeBefore && !scenario.activeAfter {
				event("turn/completed", "", `{"threadId":"thread","turn":{"id":"work","status":"interrupted"}}`)
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				after := readState(t, reopened).Runs["attempt"].ActiveTime[workerTime]
				if after.Open != nil || after.Incomplete || !reflect.DeepEqual(after.Intervals, wait.Intervals) {
					t.Fatalf("cancellation and restart should keep the measured span: got %+v, want %v", after, wait.Intervals)
				}
			}
		})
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
	change(func(state *State, run *Run) {
		state.Projects["p"].ReviewTurn = &finishedReviewTurn{TaskKey: run.TaskKey, Result: projectReview{RunID: run.ID},
			Turn: coordinationTurn{ID: "another-review", SessionID: "reviewer", Phase: coordinationSubmitted}}
		observe(state, "reviewer", "another-review", SessionWaiting, 10_000)
	})
	after := readState(t, store).Runs["attempt"].ActiveTime
	if after[workerTime].Incomplete || after[repairTime].Incomplete || !after[reviewerTime].Incomplete ||
		!reflect.DeepEqual(after[reviewerTime].Intervals, run.ActiveTime[reviewerTime].Intervals) {
		t.Fatalf("missing history should belong only to the reviewer: %+v", after)
	}
}

func activeTimeCodexFixture(t *testing.T) (*Store, func() *Codex, *rpcSocket) {
	t.Helper()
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
	return store, createProvider, &rpcSocket{done: make(chan struct{})}
}

func activeTimeInventoryFixture(t *testing.T) (*Store, int64, func(int64, string, codexTurn, ...string)) {
	t.Helper()
	store, createProvider, _ := activeTimeCodexFixture(t)
	engine, codex := NewEngine(store, ProviderConfig{}), createProvider()
	base := time.Now().Unix() - 60
	observe := func(offset int64, status string, turn codexTurn, flags ...string) {
		t.Helper()
		known := *readState(t, store).Sessions["codex:thread"]
		thread := codexThread{ID: known.ID, UpdatedAt: base + offset, Turns: []codexTurn{turn}}
		thread.Status.Type, thread.Status.Flags = status, flags
		session := codex.threadSession(thread, known)
		session.activeTime.at = (base + offset) * 1_000
		must(t, engine.applySnapshot(context.Background(), providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
	}
	return store, base, observe
}

func TestActiveTimeLiveWaitUsesCurrentTurnWithOlderTranscript(t *testing.T) {
	for _, scenario := range []struct {
		name                string
		priorKnown, restart bool
	}{
		{name: "seen prior completion", priorKnown: true},
		{name: "unseen prior completion"},
		{name: "restart after live confirmation", priorKnown: true, restart: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			store, base, observe := activeTimeInventoryFixture(t)
			prior := codexTurn{ID: "prior", Status: "completed", StartedAt: base - 10, CompletedAt: base - 5}
			if scenario.priorKnown {
				observe(-2, "idle", prior)
			}
			work := codexTurn{ID: "work", Status: "inProgress", StartedAt: base}
			observe(1, "active", work)
			observe(4, "active", prior, "waitingOnUserInput")
			observe(9, "active", prior, "waitingOnApproval")
			waiting := readState(t, store)
			session := waiting.Sessions["codex:thread"]
			log := waiting.Runs["attempt"].ActiveTime[workerTime]
			want := []activeInterval{{base * 1_000, (base + 4) * 1_000}}
			if session.taskStatus() != SessionWaiting || session.TurnID != work.ID || log == nil || log.Open != nil || log.Incomplete ||
				!reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("live wait should close the current turn despite the prior transcript: session=%+v timing=%+v", session, log)
			}
			observe(12, "active", prior)
			observe(14, "active", prior)
			observe(14, "active", prior)
			observe(13, "active", prior)
			resumed := readState(t, store)
			current := resumed.Sessions["codex:thread"]
			open := resumed.Runs["attempt"].ActiveTime[workerTime].Open
			interval := activeInterval{(base + 12) * 1_000, (base + 14) * 1_000}
			if current.taskStatus() != SessionActive || current.TurnID != work.ID || open == nil || *open != interval {
				t.Fatalf("resumed timing = %+v for turn %q, want %v for %q", open, current.TurnID, interval, work.ID)
			}
			if scenario.restart {
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				log = readState(t, reopened).Runs["attempt"].ActiveTime[workerTime]
				want = append(want, interval)
				if log.Open != nil || !reflect.DeepEqual(log.Intervals, want) {
					t.Fatalf("restart should retain the confirmed 6000 ms: got %+v, want %v", log, want)
				}
				return
			}
			work.Status, work.CompletedAt = "completed", base+15
			observe(17, "idle", work)
			log = readState(t, store).Runs["attempt"].ActiveTime[workerTime]
			want = append(want, activeInterval{(base + 12) * 1_000, (base + 15) * 1_000})
			if log.Open != nil || log.Incomplete || !reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("timing after the wait = %+v, want exactly 7000 ms from %v", log, want)
			}
		})
	}
}

func TestActiveTimeFirstWaitHistorySurvivesContinuation(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		earlierWork bool
	}{
		{name: "no earlier measurements"},
		{name: "earlier measured turn", earlierWork: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			store, base, observe := activeTimeInventoryFixture(t)
			var want []activeInterval
			if scenario.earlierWork {
				prior := codexTurn{ID: "prior", Status: "inProgress", StartedAt: base - 10}
				observe(-9, "active", prior)
				prior.Status, prior.CompletedAt = "completed", base-5
				observe(-2, "idle", prior)
				want = append(want, activeInterval{(base - 10) * 1_000, (base - 5) * 1_000})
			}
			question := codexTurn{ID: "question", Status: "inProgress", StartedAt: base}
			observe(2, "active", question, "waitingOnUserInput")
			waiting := readState(t, store).Runs["attempt"]
			if log := waiting.ActiveTime[workerTime]; log == nil && !waiting.ActiveTimeMissing[workerTime] || log != nil && !log.Incomplete {
				t.Fatalf("the first wait should record missing worker history: %+v", waiting)
			}
			question.Status, question.CompletedAt = "interrupted", base+5
			observe(6, "idle", question)
			continuation := codexTurn{ID: "continuation", Status: "inProgress", StartedAt: base + 9}
			observe(10, "active", continuation)
			continuation.Status, continuation.CompletedAt = "completed", base+12
			observe(13, "idle", continuation)
			want = append(want, activeInterval{(base + 9) * 1_000, (base + 12) * 1_000})
			check := func(store *Store) {
				t.Helper()
				log := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
				if log == nil || !log.Incomplete || log.Open != nil || !reflect.DeepEqual(log.Intervals, want) {
					t.Fatalf("timing after continuation = %+v, want %v marked incomplete", log, want)
				}
			}
			check(store)
			must(t, store.Close())
			reopened, err := OpenStore(store.dataDir)
			must(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			check(reopened)
		})
	}
}

func TestActiveTimeLiveStatusDoesNotExtendItsSavedCompletedTurn(t *testing.T) {
	store, base, observe := activeTimeInventoryFixture(t)
	work := codexTurn{ID: "work", Status: "inProgress", StartedAt: base}
	observe(1, "active", work)
	work.Status, work.CompletedAt = "completed", base+5
	// The thread is active again, while its last saved turn is the work
	// that was already measured. Its completion still closes that interval.
	observe(8, "active", work)
	observe(9, "active", work)
	log := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
	want := []activeInterval{{base * 1_000, (base + 5) * 1_000}}
	if log == nil || log.Open != nil || !reflect.DeepEqual(log.Intervals, want) {
		t.Fatalf("saved completion should close the measured turn: got %+v, want %v", log, want)
	}
	next := codexTurn{ID: "next", Status: "inProgress", StartedAt: base + 9}
	observe(10, "active", next)
	log = readState(t, store).Runs["attempt"].ActiveTime[workerTime]
	if log.Open == nil || log.Turn != next.ID || log.Open.Start != (base+9)*1_000 || !reflect.DeepEqual(log.Intervals, want) {
		t.Fatalf("the newly identified turn should open its own span: %+v", log)
	}
}

func TestActiveTimeReconcilesSavedInventoryWhenLiveWorkCloses(t *testing.T) {
	for _, scenario := range []struct {
		name                                                                     string
		follow, decline, lateDecline, liveDecline, nextWait, knownWait, thinPoll bool
	}{
		{name: "one detailed read includes a follow-up", follow: true},
		{name: "untimed decline on completion", decline: true},
		{name: "decline for the preceding turn", decline: true, follow: true},
		{name: "decline arrives after thin poll, completion and restart", decline: true, lateDecline: true, thinPoll: true},
		{name: "duplicate decline during the same live turn", decline: true, liveDecline: true},
		{name: "live decline after metadata-only poll", decline: true, liveDecline: true, thinPoll: true},
		{name: "decline discovered during a subsequent approval wait", decline: true, liveDecline: true, nextWait: true},
		{name: "decline for an observed wait", decline: true, knownWait: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, base, observe := activeTimeInventoryFixture(t)
			at := func(offset int64) int64 { return (base + offset) * 1_000 }
			poll := func(seconds int64, status string, turns ...codexTurn) {
				t.Helper()
				engine := NewEngine(store, ProviderConfig{})
				codex := engine.providers[CodexAgent].(*Codex)
				known := readState(t, store).Sessions["codex:thread"]
				thread := codexThread{ID: known.ID, UpdatedAt: base + seconds, Turns: turns}
				thread.Status.Type = status
				session := codex.threadSession(thread, *known)
				session.activeTime.at = at(seconds)
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}
			const decline = `{"id":"edit","type":"fileChange","status":"declined"}`
			initial := codexTurn{ID: "initial", Status: "inProgress", StartedAt: base + 1}
			observe(2, "active", initial)
			if scenario.knownWait {
				initial.Items = []json.RawMessage{json.RawMessage(`{"id":"edit","type":"fileChange","status":"inProgress"}`)}
				observe(3, "active", initial, "waitingOnApproval")
				initial.Items[0] = json.RawMessage(decline)
			}
			observe(4, "active", initial)
			if scenario.thinPoll {
				poll(10, "active")
				codex := NewEngine(store, ProviderConfig{}).providers[CodexAgent].(*Codex)
				session := *readState(t, store).Sessions["codex:thread"]
				if !codex.pendingActiveTimeReads(ctx, []Session{session})[session.ID] {
					t.Fatal("missing approval evidence should still request a detailed read when thread metadata stops advancing")
				}
			}
			resume := int64(15)
			if scenario.liveDecline {
				initial.Items = []json.RawMessage{json.RawMessage(decline)}
				if scenario.nextWait {
					initial.Items = append(initial.Items, json.RawMessage(`{"id":"next-edit","type":"fileChange","status":"inProgress"}`))
					observe(15, "active", initial, "waitingOnApproval")
					resume = 16
				}
				observe(resume, "active", initial)
				observe(17, "active", initial)
				log := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
				want := []activeInterval{{at(1), at(4)}}
				if !log.Incomplete || !reflect.DeepEqual(log.Intervals, want) || log.Open == nil || *log.Open != (activeInterval{at(resume), at(17)}) {
					t.Fatalf("expected the saved decline to split live timing once: %+v", log)
				}
			}
			initial.Status, initial.CompletedAt = "completed", base+19
			if scenario.follow {
				initial.CompletedAt = base + 5
			}
			if scenario.decline && !scenario.lateDecline {
				initial.Items = []json.RawMessage{json.RawMessage(decline)}
			}
			turns := []codexTurn{initial}
			if scenario.follow {
				turns = append(turns, codexTurn{ID: "follow", Status: "completed", StartedAt: base + 8, CompletedAt: base + 11})
			}
			check := func(want []activeInterval, incomplete bool) {
				t.Helper()
				state := readState(t, store)
				log := state.Runs["attempt"].ActiveTime[workerTime]
				if state.Tasks["task"].Status != Review || log == nil || log.Open != nil || log.Incomplete != incomplete ||
					!reflect.DeepEqual(log.Intervals, want) {
					t.Fatalf("got timing %+v, want %v with incomplete=%t in Review", log, want, incomplete)
				}
			}

			poll(20, "idle", turns...)
			if scenario.lateDecline {
				check([]activeInterval{{at(1), at(19)}}, false)
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store = reopened
				turns[0].Items = []json.RawMessage{json.RawMessage(decline)}
				poll(21, "idle", turns...)
				poll(22, "idle", turns...)
			}
			want := []activeInterval{{at(1), initial.CompletedAt * 1_000}}
			incomplete := scenario.decline && !scenario.knownWait
			if incomplete {
				want[0].End = at(4)
			}
			if scenario.knownWait {
				want = []activeInterval{{at(1), at(3)}, {at(4), at(19)}}
			}
			if scenario.liveDecline {
				want = append(want, activeInterval{at(resume), at(19)})
			}
			if scenario.follow {
				want = append(want, activeInterval{at(8), at(11)})
			}
			check(want, incomplete)
			poll(23, "idle") // The next inventory read can omit the transcript.
			check(want, incomplete)
		})
	}
}

func TestActiveTimeRefinesEarlierTurnsInSavedTranscript(t *testing.T) {
	for _, scenario := range []string{"live transcript", "after restart", "stale status"} {
		t.Run(scenario, func(t *testing.T) {
			store, createProvider, _ := activeTimeCodexFixture(t)
			codex := createProvider()
			ctx := context.Background()
			base := time.Now().Unix() - 60
			at := func(offset int64) int64 { return (base + offset) * 1_000 }
			snapshot := func(receipt int64, status string, turns ...codexTurn) Session {
				t.Helper()
				known := *readState(t, store).Sessions["codex:thread"]
				thread := codexThread{ID: known.ID, UpdatedAt: base + receipt, Turns: turns}
				thread.Status.Type = status
				session := codex.threadSession(thread, known)
				session.activeTime.at = at(receipt)
				return session
			}
			apply := func(session Session) {
				t.Helper()
				must(t, NewEngine(store, ProviderConfig{}).applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}
			first := codexTurn{ID: "first", Status: "inProgress", StartedAt: base + 1}
			second := codexTurn{ID: "second", Status: "inProgress"}
			apply(snapshot(2, "active", first))
			apply(snapshot(10, "idle"))
			apply(snapshot(12, "active", second))
			apply(snapshot(20, "idle"))
			estimated := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
			if estimated == nil || estimated.Open != nil || !reflect.DeepEqual(estimated.Intervals, []activeInterval{{at(1), at(10)}, {at(12), at(20)}}) {
				t.Fatalf("expected two intervals with receipt estimates, got %+v", estimated)
			}
			if scenario == "after restart" {
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store, codex.store = reopened, reopened
			}

			unmeasured := codexTurn{ID: "unmeasured", Status: "completed", StartedAt: base - 10, CompletedAt: base - 5}
			first.Status, first.CompletedAt = "completed", base+5
			second.Status, second.StartedAt, second.CompletedAt = "completed", base+11, base+15
			next := codexTurn{ID: "next", Status: "inProgress", StartedAt: base + 21}
			saved := snapshot(22, "active", unmeasured, first, second, next)
			wantOpen := activeInterval{at(21), at(22)}
			if scenario == "stale status" {
				// A newer poll arrived while the full transcript was in flight.
				apply(snapshot(24, "active", next))
				next.StartedAt = 0
				saved = snapshot(22, "active", unmeasured, first, second, next)
				saved.Updated = at(22)
				wantOpen.End = at(24)
			}
			apply(saved)
			apply(saved)
			state := readState(t, store)
			log, session := state.Runs["attempt"].ActiveTime[workerTime], state.Sessions["codex:thread"]
			want := []activeInterval{{at(1), at(5)}, {at(11), at(15)}}
			if log == nil || !reflect.DeepEqual(log.Intervals, want) || log.Open == nil || *log.Open != wantOpen ||
				session.TurnID != next.ID || session.taskStatus() != SessionActive || log.Incomplete {
				t.Fatalf("saved history should refine each measured turn and retain live work: timing=%+v, session=%+v, want %v and open %v", log, session, want, wantOpen)
			}
		})
	}
}

func TestActiveTimeRecoversSavedTranscriptDuringPollingAndDetails(t *testing.T) {
	for _, scenario := range []string{"polling", "lagging transcript", "details"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			store, createProvider, _ := activeTimeCodexFixture(t)
			codex := createProvider()
			engine := NewEngine(store, ProviderConfig{})
			engine.providers[CodexAgent] = codex
			base := time.Now().Unix() - 60
			at := func(offset int64) int64 { return (base + offset) * 1_000 }
			apply := func(sessions ...Session) {
				t.Helper()
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: sessions}))
			}
			observe := func(receipt int64, status string, turns ...codexTurn) {
				t.Helper()
				known := *readState(t, store).Sessions["codex:thread"]
				thread := codexThread{ID: known.ID, UpdatedAt: base + receipt, Turns: turns}
				thread.Status.Type = status
				session := codex.threadSession(thread, known)
				session.activeTime.at = at(receipt)
				apply(session)
			}
			check := func(end int64) {
				t.Helper()
				state := readState(t, store)
				session := state.Sessions["codex:thread"]
				log := state.Runs["attempt"].ActiveTime[workerTime]
				want := []activeInterval{{at(1), at(end)}}
				if session.taskStatus() != SessionActive || session.TurnID != "second" ||
					log == nil || log.Open == nil || log.Open.Start != at(11) || !reflect.DeepEqual(log.Intervals, want) {
					t.Fatalf("timing = %+v and session = %+v, want %v and active second turn", log, session, want)
				}
			}
			first := codexTurn{ID: "first", Status: "inProgress", StartedAt: base + 1}
			second := codexTurn{ID: "second", Status: "inProgress", StartedAt: base + 11}
			observe(2, "active", first)
			observe(10, "idle")
			observe(12, "active", second)
			check(10)

			listed := codexThread{ID: "thread", UpdatedAt: base + 12}
			listed.Status.Type = "active"
			saved := listed
			first.Status = "completed"
			saved.Turns = []codexTurn{first, second}
			encode := func(value any) string {
				t.Helper()
				raw, err := json.Marshal(value)
				must(t, err)
				return string(raw)
			}
			listReply := encode(map[string]any{"data": []codexThread{listed}})
			headerReply := encode(map[string]any{"thread": listed})
			laggingReply := encode(map[string]any{"thread": saved})
			saved.Turns[0].CompletedAt = base + 5
			if scenario == "details" {
				// This full read has the old completion and a stale thread status.
				saved.Status.Type = "idle"
				saved.Turns = saved.Turns[:1]
			}
			historyReply := encode(map[string]any{"thread": saved})
			socketDir, err := socketTestTemp("ade-time-read-")
			must(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
			t.Setenv("CODEX_HOME", socketDir)
			codex.socket, codex.version = filepath.Join(socketDir, "codex.sock"), "fixture"
			var fullReads atomic.Int32
			serveCodexFixture(t, codex.socket, func(message rpcMessage) string {
				switch message.Method {
				case "thread/list":
					return listReply
				case "thread/read":
					var params struct {
						IncludeTurns bool `json:"includeTurns"`
					}
					_ = json.Unmarshal(message.Params, &params)
					if !params.IncludeTurns {
						return headerReply
					}
					if fullReads.Add(1) == 1 && scenario == "lagging transcript" {
						return laggingReply
					}
					return historyReply
				}
				return "{}"
			})
			client, err := codex.connected(ctx)
			must(t, err)
			defer client.conn.Close()
			codex.recordSubscription(client, "thread")
			poll := func() {
				t.Helper()
				known := *readState(t, store).Sessions["codex:thread"]
				sessions, err := codex.Inventory(ctx, []Session{known})
				must(t, err)
				apply(sessions...)
			}
			expireRetry := func() {
				codex.connectMu.Lock()
				defer codex.connectMu.Unlock()
				codex.timingReadAfter["thread"] = time.Now()
			}
			wantReads := int32(1)
			switch scenario {
			case "details":
				before := readState(t, store).Runs["attempt"].ActiveTime[workerTime].Open
				_, err := engine.Details(ctx, "task", false)
				must(t, err)
				check(5)
				if after := readState(t, store).Runs["attempt"].ActiveTime[workerTime].Open; !reflect.DeepEqual(after, before) {
					t.Fatalf("opening details changed the live interval from %v to %v", before, after)
				}
			case "polling":
				poll()
				check(5)
				expireRetry()
				poll()
			case "lagging transcript":
				poll()
				poll()
				check(10)
				if reads := fullReads.Load(); reads != 1 {
					t.Fatalf("two immediate polls made %d full reads, want one", reads)
				}
				expireRetry()
				poll()
				check(5)
				wantReads = 2
			}
			if reads := fullReads.Load(); reads != wantReads {
				t.Fatalf("%s made %d full reads, want %d", scenario, reads, wantReads)
			}
		})
	}
}

func TestActiveTimePollingChecksSavedApprovalAfterCompletion(t *testing.T) {
	t.Run("current attempt", func(t *testing.T) { checkSavedApprovalAfterCompletion(t, false) })
	t.Run("archived attempt after restart", func(t *testing.T) { checkSavedApprovalAfterCompletion(t, true) })
}

func TestActiveTimeBoardFreezesApprovalEvidence(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		checked bool
		end     int64
	}{
		{name: "approval evidence pending", end: 4},
		{name: "saved transcript checked", checked: true, end: 19},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, base, observe := activeTimeInventoryFixture(t)
			project := registerTestProject(t, store, filepath.Join(t.TempDir(), "app"), CodexAgent)
			must(t, store.Change(ctx, func(state *State) error {
				state.Tasks["task"].ProjectID, state.Tasks["task"].Published = project.ID, true
				return nil
			}))
			engine := NewEngine(store, ProviderConfig{})
			codex := engine.providers[CodexAgent].(*Codex)
			at := func(seconds int64) int64 { return (base + seconds) * 1_000 }
			turn := codexTurn{ID: "work", Status: "inProgress", StartedAt: base + 1}
			observe(2, "active", turn)
			observe(4, "active", turn)
			turn.Status, turn.CompletedAt = "completed", base+19
			must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{
				at: at(20), start: at(1), end: at(19), nativeTurn: turn.ID, nativeCompletion: "completed",
			}, func(session *Session) {
				session.Status = SessionDone
				session.rememberActivityEvent(turn.ID, "")
			}))
			check := func(status string, end int64, incomplete bool) {
				t.Helper()
				want := []activeInterval{{at(1), at(end)}}
				for _, scope := range []string{"", project.ID} {
					board, err := engine.Board(ctx, scope)
					must(t, err)
					task, log := board.Tasks["task"], board.Runs["attempt"].ActiveTime[workerTime]
					if task == nil || task.Status != status || log == nil || log.Open != nil || log.Incomplete != incomplete ||
						!reflect.DeepEqual(log.Intervals, want) {
						t.Fatalf("board %q timing in %s = %+v; want %v with incomplete=%t", scope, status, log, want, incomplete)
					}
				}
				stored := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
				if !reflect.DeepEqual(stored.Intervals, []activeInterval{{at(1), at(19)}}) {
					t.Fatalf("the board changed the stored estimate: %+v", stored)
				}
			}
			check(Review, 4, true)
			if scenario.checked {
				observe(21, "idle", turn)
				check(Review, 19, false)
			} else {
				turn.Items = []json.RawMessage{json.RawMessage(`{"id":"edit","type":"fileChange","status":"declined"}`)}
			}
			must(t, engine.accept(ctx, "task", acceptance{Approve: true, RunID: "attempt", Handoff: "Verified fixture"}))
			check(Done, scenario.end, !scenario.checked)
			timing := activeTimeObservation{at: at(22), timestampsOnly: true, fromSavedThread: true}
			timing.addSavedTurnTimes([]codexTurn{turn})
			for range 2 {
				must(t, codex.recordWorkerObservation(ctx, "thread", timing, nil))
			}
			must(t, store.Close())
			reopened, err := OpenStore(store.dataDir)
			must(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			store, engine = reopened, NewEngine(reopened, ProviderConfig{})
			check(Done, scenario.end, !scenario.checked)
		})
	}
}

func checkSavedApprovalAfterCompletion(t *testing.T, quotaRetry bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store, base, observe := activeTimeInventoryFixture(t)
	engine := NewEngine(store, ProviderConfig{})
	codex := engine.providers[CodexAgent].(*Codex)
	readSession := func() Session { return *readState(t, store).Sessions["codex:thread"] }
	turn := codexTurn{ID: "work", Status: "inProgress", StartedAt: base + 1}
	observe(2, "active", turn)
	observe(4, "active", turn)
	turn.Status, turn.CompletedAt = "completed", base+19
	if quotaRetry {
		turn.Status = "failed"
		turn.Error = &struct {
			Message string `json:"message"`
		}{Message: "Codex subscription usage limit reached"}
	}
	listed := codexThread{ID: "thread", UpdatedAt: base + 19}
	listed.Status.Type = "idle"
	saved := listed
	saved.Turns = []codexTurn{turn}
	saved.Turns[0].Items = []json.RawMessage{json.RawMessage(`{"id":"edit","type":"fileChange","status":"declined"}`)}
	encode := func(value any) []byte {
		t.Helper()
		raw, err := json.Marshal(value)
		must(t, err)
		return raw
	}
	listReply := encode(map[string]any{"data": []codexThread{listed}})
	historyReply := encode(map[string]any{"thread": saved})
	socketDir, err := socketTestTemp("ade-time-approval-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	t.Setenv("CODEX_HOME", socketDir)
	codex.socket, codex.version = filepath.Join(socketDir, "codex.sock"), "fixture"
	var fullReads atomic.Int32
	serveCodexFixture(t, codex.socket, func(message rpcMessage) string {
		switch message.Method {
		case "thread/list":
			return string(listReply)
		case "thread/read":
			fullReads.Add(1)
			return string(historyReply)
		}
		return "{}"
	})
	client, err := codex.connected(ctx)
	must(t, err)
	defer client.conn.Close()
	codex.recordSubscription(client, listed.ID)
	codex.event(client, rpcMessage{Method: "turn/completed", Params: encode(map[string]any{"threadId": listed.ID, "turn": turn})})
	if quotaRetry {
		state := readState(t, store)
		run := state.Runs["attempt"]
		if state.Tasks["task"].Status != TODO || len(run.ActiveTimeHistory) != 1 || len(run.ActiveTime) != 0 {
			t.Fatalf("quota retry did not archive the estimate and reset timing: %+v", run)
		}
		must(t, store.Close())
		reopened, err := OpenStore(store.dataDir)
		must(t, err)
		t.Cleanup(func() { _ = reopened.Close() })
		store, codex.store, engine = reopened, reopened, NewEngine(reopened, ProviderConfig{})
	}

	for range 2 {
		sessions, err := codex.Inventory(ctx, []Session{readSession()})
		must(t, err)
		must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: sessions}))
		codex.connectMu.Lock()
		delete(codex.timingReadAfter, listed.ID)
		codex.connectMu.Unlock()
	}
	state := readState(t, store)
	run := state.Runs["attempt"]
	log := run.ActiveTime[workerTime]
	if quotaRetry {
		if state.Tasks["task"].Status != TODO || len(run.ActiveTime) != 0 {
			t.Fatalf("polling the archived turn changed the queued card: %+v", run)
		}
		log = run.ActiveTimeHistory[0][workerTime]
	}
	want := []activeInterval{{(base + 1) * 1_000, (base + 4) * 1_000}}
	if fullReads.Load() != 1 || log == nil || !log.Incomplete || log.Open != nil || !reflect.DeepEqual(log.Intervals, want) {
		t.Fatalf("inventory made %d detailed reads, timing = %+v; want one read and %v marked incomplete", fullReads.Load(), log, want)
	}
}

func TestActiveTimePollingMovesToSavedLiveTurn(t *testing.T) {
	for _, scenario := range []struct {
		name              string
		waitFlag          string
		savedStart        bool
		missingEnd        bool
		unidentifiedWait  bool
		completedFollowUp bool
	}{
		{name: "provisional first start"},
		{name: "saved first start", savedStart: true},
		{name: "completed follow-up before live turn", savedStart: true, completedFollowUp: true},
		{name: "completed follow-up before waiting turn", waitFlag: "waitingOnApproval", savedStart: true, completedFollowUp: true},
		{name: "missing completion time", savedStart: true, missingEnd: true},
		{name: "input wait during read cooldown", waitFlag: "waitingOnUserInput", savedStart: true},
		{name: "approval wait with missing completion time", waitFlag: "waitingOnApproval", savedStart: true, missingEnd: true},
		{name: "wait before history names the new turn", waitFlag: "waitingOnUserInput", missingEnd: true, unidentifiedWait: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			store, createProvider, _ := activeTimeCodexFixture(t)
			codex := createProvider()
			engine := NewEngine(store, ProviderConfig{})
			base := time.Now().Unix() - 60
			at := func(offset int64) int64 { return (base + offset) * 1_000 }
			key := sessionKey(CodexAgent, "thread")
			apply := func(session Session) {
				t.Helper()
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}
			first := codexTurn{ID: "first", Status: "inProgress"}
			if scenario.savedStart {
				first.StartedAt = base + 1
			}
			header := codexThread{ID: "thread", UpdatedAt: base + 2, Turns: []codexTurn{first}}
			header.Status.Type = "active"
			known := *readState(t, store).Sessions[key]
			session := codex.threadSession(header, known)
			session.activeTime.at = at(2)
			apply(session)
			header.UpdatedAt = base + 4
			session = codex.threadSession(header, *readState(t, store).Sessions[key])
			session.activeTime.at = at(4)
			apply(session)

			header.UpdatedAt, header.Turns = base+15, nil
			if scenario.waitFlag != "" {
				// A wait can arrive without the thread's saved metadata advancing.
				header.UpdatedAt = base + 4
				header.Status.Flags = []string{scenario.waitFlag}
			}
			history := header
			first.Status, first.StartedAt, first.CompletedAt = "completed", base+1, base+5
			firstEnd := at(5)
			if scenario.missingEnd {
				first.CompletedAt, firstEnd = 0, at(4)
			}
			next := codexTurn{ID: "second", Status: "inProgress", StartedAt: base + 12}
			history.Turns = []codexTurn{first}
			if scenario.completedFollowUp {
				history.Turns = append(history.Turns, codexTurn{ID: "follow-up", Status: "completed", StartedAt: base + 8, CompletedAt: base + 11})
			}
			if !scenario.unidentifiedWait {
				history.Turns = append(history.Turns, next)
			}
			listReply, err := json.Marshal(map[string]any{"data": []codexThread{header}})
			must(t, err)
			historyReply, err := json.Marshal(map[string]any{"thread": history})
			must(t, err)
			socketDir, err := socketTestTemp("ade-turn-rollover-")
			must(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
			t.Setenv("CODEX_HOME", socketDir)
			codex.socket, codex.version = filepath.Join(socketDir, "codex.sock"), "fixture"
			serveCodexFixture(t, codex.socket, func(message rpcMessage) string {
				switch message.Method {
				case "thread/list":
					return string(listReply)
				case "thread/read":
					return string(historyReply)
				}
				return "{}"
			})
			client, err := codex.connected(ctx)
			must(t, err)
			defer client.conn.Close()
			codex.recordSubscription(client, "thread")
			wantStatus, wantTurn := SessionActive, next.ID
			if scenario.waitFlag != "" {
				wantStatus = SessionWaiting
				codex.connectMu.Lock()
				codex.timingReadAfter = map[string]time.Time{"thread": time.Now().Add(time.Minute)}
				codex.connectMu.Unlock()
			}
			if scenario.unidentifiedWait {
				wantTurn = first.ID
			}
			for range 2 {
				known = *readState(t, store).Sessions[key]
				sessions, err := codex.Inventory(ctx, []Session{known})
				must(t, err)
				if len(sessions) != 1 || sessions[0].TurnID != wantTurn || sessions[0].taskStatus() != wantStatus {
					t.Fatalf("inventory = %+v, want turn %q with status %q", sessions, wantTurn, wantStatus)
				}
				sessions[0].activeTime.at = at(15)
				apply(sessions[0])
			}
			state := readState(t, store)
			log := state.Runs["attempt"].ActiveTime[workerTime]
			want := []activeInterval{{at(1), firstEnd}}
			if scenario.completedFollowUp {
				want = append(want, activeInterval{at(8), at(11)})
			}
			var wantOpen *activeInterval
			wantIncomplete := scenario.missingEnd || scenario.waitFlag != ""
			if wantStatus == SessionActive {
				wantOpen = &activeInterval{at(12), at(15)}
			} else {
				waitTurn := next.ID
				if scenario.unidentifiedWait {
					waitTurn = ""
				}
				if events := state.Sessions[key].activityEvents(); events.LastWaitTurn != waitTurn || events.LastWaitAt != at(15) {
					t.Fatalf("saved wait = %+v, want turn %q at %d", events, waitTurn, at(15))
				}
			}
			if log == nil || log.Incomplete != wantIncomplete || !reflect.DeepEqual(log.Intervals, want) || !reflect.DeepEqual(log.Open, wantOpen) {
				t.Fatalf("polled timing = %+v, want %v and open %v, incomplete=%t", log, want, wantOpen, wantIncomplete)
			}
			if !wantIncomplete {
				return
			}

			must(t, store.Close())
			reopened, err := OpenStore(store.dataDir)
			must(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			store, codex.store, engine = reopened, reopened, NewEngine(reopened, ProviderConfig{})
			if wantOpen != nil {
				want = append(want, *wantOpen)
			} else {
				delayedStart := rpcMessage{Method: "turn/started", Params: json.RawMessage(fmt.Sprintf(
					`{"threadId":"thread","turn":{"id":"second","status":"inProgress","startedAt":%d}}`, next.StartedAt))}
				codex.event(client, delayedStart)
				codex.event(client, delayedStart)
				if waiting := readState(t, store).Sessions[key]; waiting.taskStatus() != SessionWaiting || waiting.TurnID != next.ID {
					t.Fatalf("delayed starts changed the waiting turn: %+v", waiting)
				}
			}
			log = readState(t, store).Runs["attempt"].ActiveTime[workerTime]
			if log.Open != nil || !log.Incomplete || !reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("timing after restart and replay = %+v, want closed intervals %v and incomplete history", log, want)
			}
			if wantStatus == SessionWaiting {
				// An explicit live resume starts timing at its observation.
				header.Status.Flags, header.Turns = nil, []codexTurn{next}
				resumeAt := nowMillis() + 1_000
				header.UpdatedAt = resumeAt / 1_000
				observed := codex.threadSession(header, *readState(t, store).Sessions[key])
				observed.activeTime.at = resumeAt
				apply(observed)
				log = readState(t, store).Runs["attempt"].ActiveTime[workerTime]
				if log.Open == nil || log.Open.Start != resumeAt || !reflect.DeepEqual(log.Intervals, want) {
					t.Fatalf("resume should open a fresh span at %d: %+v", resumeAt, log)
				}
			}
		})
	}
}

func checkActiveTimeAfterWait(t *testing.T, store *Store, runID, role string, want activeInterval) {
	t.Helper()
	check := func(current *Store) {
		t.Helper()
		log := readState(t, current).Runs[runID].ActiveTime[role]
		if log == nil || log.Open != nil || !log.Incomplete || !reflect.DeepEqual(log.Intervals, []activeInterval{want}) {
			t.Fatalf("%s timing = %+v, want %v with earlier history unavailable", role, log, want)
		}
	}
	check(store)
	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	check(reopened)
}

func TestActiveTimeRecognizesSavedBlockingQuestion(t *testing.T) {
	for _, status := range []string{"idle", "notLoaded"} {
		t.Run(status, func(t *testing.T) {
			store, base, observe := activeTimeInventoryFixture(t)
			question := codexTurn{ID: "question", Status: "completed", StartedAt: base, CompletedAt: base + 3,
				Items: []json.RawMessage{json.RawMessage(`{"id":"message","type":"agentMessage","phase":"final_answer","text":"[[dashboard:needs-input]]\nProceed?"}`)}}
			observe(4, status, question)
			waiting := readState(t, store)
			session, run := waiting.Sessions["codex:thread"], waiting.Runs["attempt"]
			if session.taskStatus() != SessionWaiting || !session.Input.pending() || !run.ActiveTimeMissing[workerTime] || run.ActiveTime[workerTime] != nil {
				t.Fatalf("the recovered question should mark the unmeasured wait: session=%+v run=%+v", session, run)
			}
			next := codexTurn{ID: "continuation", Status: "inProgress", StartedAt: base + 12}
			observe(13, "active", next)
			next.Status, next.CompletedAt = "completed", base+15
			observe(16, "idle", next)
			checkActiveTimeAfterWait(t, store, "attempt", workerTime, activeInterval{(base + 12) * 1_000, (base + 15) * 1_000})
		})
	}
}

func TestActiveTimeMarksAnUnobservedAnswerTurn(t *testing.T) {
	const progress = `{"id":"progress","type":"agentMessage","phase":"commentary","text":"I made the first edit."}`
	const finishedCommand = `{"id":"command","type":"commandExecution","status":"completed","exitCode":0}`
	const declinedCommand = `{"id":"command","type":"commandExecution","status":"declined"}`
	for _, scenario := range []struct {
		name, status, item                      string
		observed, legacyWait, legacyDone, later bool
		statusBeforeItems, incomplete           bool
	}{
		{name: "answer completed offline", incomplete: true},
		{name: "observed answer", observed: true},
		{name: "wait saved by an earlier runner", legacyWait: true, incomplete: true},
		{name: "answer saved by an earlier runner", legacyDone: true, incomplete: true},
		{name: "a later turn was observed first", later: true, incomplete: true},
		{name: "failed answer with saved progress", status: "failed", item: progress, incomplete: true},
		{name: "interrupted answer with a finished command", status: "interrupted", item: finishedCommand, incomplete: true},
		{name: "failure arrives before saved progress", status: "failed", item: progress, statusBeforeItems: true, incomplete: true},
		{name: "failed answer with only a user message", status: "failed"},
		{name: "interrupted answer with a declined command", status: "interrupted", item: declinedCommand},
		{name: "observed answer that failed", status: "failed", item: progress, observed: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, _, _ := activeTimeCodexFixture(t)
			base := time.Now().Unix() - 60
			at := func(offset int64) int64 { return (base + offset) * 1_000 }
			poll := func(seconds int64, status string, turns ...codexTurn) {
				t.Helper()
				engine := NewEngine(store, ProviderConfig{})
				known := *readState(t, store).Sessions["codex:thread"]
				thread := codexThread{ID: known.ID, UpdatedAt: base + seconds, Turns: turns}
				thread.Status.Type = status
				session := engine.providers[CodexAgent].(*Codex).threadSession(thread, known)
				session.activeTime.at = at(seconds)
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}
			restart := func() {
				t.Helper()
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store = reopened
			}
			check := func(want []activeInterval, incomplete bool) {
				t.Helper()
				log := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
				if log == nil || log.Open != nil || log.Incomplete != incomplete || !reflect.DeepEqual(log.Intervals, want) {
					t.Fatalf("timing = %+v, want %v with incomplete=%v", log, want, incomplete)
				}
			}
			question := codexTurn{ID: "question", Status: "inProgress", StartedAt: base + 1}
			poll(2, "active", question)
			question.Status, question.CompletedAt = "completed", base+4
			question.Items = []json.RawMessage{json.RawMessage(`{"type":"agentMessage","id":"question-message","phase":"final_answer","text":"[[dashboard:needs-input]]\nProceed?"}`)}
			poll(5, "idle", question)
			want := []activeInterval{{at(1), at(4)}}
			check(want, false)
			if scenario.legacyWait || scenario.legacyDone {
				// The previous format discarded timing metadata after the question turn completed.
				must(t, store.Change(ctx, func(state *State) error {
					delete(state.Runs["attempt"].ActiveTime[workerTime].Native, question.ID)
					return nil
				}))
			}
			if !scenario.legacyDone {
				restart()
			}
			answer := codexTurn{ID: "answer", Status: "inProgress", StartedAt: base + 12,
				Items: []json.RawMessage{json.RawMessage(`{"id":"answer","type":"userMessage","content":[{"type":"text","text":"Proceed."}]}`)}}
			if scenario.observed {
				poll(13, "active", question, answer)
				want = append(want, activeInterval{at(12), at(15)})
			}
			answer.Status, answer.CompletedAt = firstNonempty(scenario.status, "completed"), base+15
			if scenario.later {
				later := codexTurn{ID: "later", Status: "inProgress", StartedAt: base + 20}
				poll(21, "active", later)
				later.Status, later.CompletedAt = "completed", base+23
				poll(24, "idle", question, answer, later)
				want = append(want, activeInterval{at(20), at(23)})
				check(want, scenario.incomplete)
				return
			}
			if scenario.statusBeforeItems {
				poll(16, "idle", question, answer)
				check(want, false)
				restart()
			}
			if scenario.item != "" {
				answer.Items = append(answer.Items, json.RawMessage(scenario.item))
			}
			poll(16, "idle", question, answer)
			check(want, scenario.incomplete && !scenario.legacyDone)
			restart()
			poll(16, "idle", question, answer)
			check(want, scenario.incomplete)
		})
	}
}

func TestActiveTimeTracksFirstWaitForClaudeAndDiscoveredCodex(t *testing.T) {
	t.Run("Claude inventory", func(t *testing.T) {
		store, root := testStore(t)
		engine := NewEngine(store, ProviderConfig{})
		ctx := context.Background()
		const id, task, attempt = "claude-thread", "task", "attempt"
		must(t, store.Change(ctx, func(state *State) error {
			state.Tasks[task] = &Task{Key: task, RunID: attempt, Status: TODO}
			state.Runs[attempt] = &Run{ID: attempt, TaskKey: task, Agent: ClaudeAgent, SessionID: id, Phase: phaseStarting}
			return nil
		}))
		base := nowMillis() - 60_000
		observe := func(offset int64, state, status string) {
			t.Helper()
			at := base + offset
			row := claudeSession{ID: id, Name: "Dashboard " + attempt + " fixture", Kind: "background", CWD: root,
				StartedAt: base, UpdatedAt: at, State: state, Status: status}
			session := row.session()
			session.activeTime.at = at
			must(t, engine.applySnapshot(ctx, providerSnapshot{agent: ClaudeAgent, sessions: []Session{session}}))
		}
		observe(4_000, "blocked", "waiting")
		observe(12_000, "working", "busy")
		observe(15_000, "done", "idle")
		checkActiveTimeAfterWait(t, store, attempt, workerTime, activeInterval{base + 12_000, base + 15_000})
	})
	t.Run("discovered Codex hook", func(t *testing.T) {
		store, root := testStore(t)
		engine := NewEngine(store, ProviderConfig{})
		const id = "discovered-thread"
		base := nowMillis() - 60_000
		hook := func(event string, offset int64) {
			t.Helper()
			writeActiveTimeHook(t, store, HookEvent{Event: event, SessionID: id, CWD: root, Timestamp: base + offset, Prompt: "Discovered work"})
			engine.readHooks(context.Background())
		}
		hook("PermissionRequest", 4_000)
		waiting := readState(t, store).Tasks["external:"+sessionKey(CodexAgent, id)]
		if waiting == nil {
			t.Fatal("the first permission hook should discover the waiting task")
		}
		hook("PostToolUse", 12_000)
		hook("Stop", 15_000)
		checkActiveTimeAfterWait(t, store, waiting.RunID, workerTime, activeInterval{base + 12_000, base + 15_000})
	})
}

func TestActiveTimePreservesClaudeJobAcrossSessionIDUpgrade(t *testing.T) {
	ctx := context.Background()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), ClaudeAgent)
	taskKey := projectTaskKey(project.ID, "APP-01")
	const attempt, token, nativeID = "attempt", "f0f95163", "f0f95163-c4e9-4d9d-96c6-9de763817689"
	must(t, store.Change(ctx, func(state *State) error {
		state.Tasks[taskKey] = &Task{Key: taskKey, RunID: attempt, ProjectID: project.ID, Published: true, Status: TODO}
		state.Runs[attempt] = &Run{ID: attempt, TaskKey: taskKey, Agent: ClaudeAgent, SessionID: token,
			Worktree: project.Path, Phase: phaseStarting, StartRequested: true}
		return nil
	}))
	engine := NewEngine(store, ProviderConfig{})
	base := nowMillis() - 60_000
	observe := func(offset int64, state, id string) {
		t.Helper()
		at := base + offset
		session := claudeSession{ID: token, SessionID: id, Kind: "background", CWD: project.Path, PID: 1234,
			Name: claudeRunNamePrefix(attempt) + "fixture", State: state, UpdatedAt: at}.session()
		session.activeTime.at = at
		must(t, engine.applySnapshot(ctx, providerSnapshot{agent: ClaudeAgent, started: at, sessions: []Session{session}}))
	}
	observe(1_000, "working", "")
	observe(3_000, "working", "")
	observe(7_000, "blocked", nativeID)
	waiting := readState(t, store)
	run := waiting.Runs[attempt]
	preWait := activeInterval{Start: base + 1_000, End: base + 7_000}
	if log := run.ActiveTime[workerTime]; run.SessionID != nativeID || waiting.Tasks[taskKey].ReviewKind != "input" ||
		log == nil || log.Open != nil || log.Incomplete || !slices.Equal(log.Intervals, []activeInterval{preWait}) {
		t.Fatalf("the full ID should close the original job's wait interval: session=%s timing=%+v", run.SessionID, log)
	}
	must(t, store.Close())
	reopened, err := OpenStore(store.dataDir)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	engine = NewEngine(reopened, ProviderConfig{})

	observe(12_000, "working", nativeID)
	observe(12_000, "working", nativeID)
	observe(14_000, "working", nativeID)
	observe(17_000, "done", nativeID)
	want := []activeInterval{preWait, {Start: base + 12_000, End: base + 17_000}}
	for _, scope := range []string{"", project.ID} {
		board, err := engine.Board(ctx, scope)
		must(t, err)
		card, run := board.Tasks[taskKey], board.Runs[attempt]
		if card == nil || card.RunID != attempt || run == nil || run.SessionID != nativeID || len(board.Tasks) != 1 {
			t.Fatalf("replay should keep the original card and full ID in scope %q: card=%+v run=%+v", scope, card, run)
		}
		if log := run.ActiveTime[workerTime]; log == nil || log.Open != nil || log.Incomplete || !slices.Equal(log.Intervals, want) {
			t.Errorf("scope %q timing after replay = %+v, want %v", scope, log, want)
		}
	}
}

func TestActiveTimeBindsUnidentifiedRepairWaitAtReceipt(t *testing.T) {
	store, base, observe := activeTimeInventoryFixture(t)
	engine := NewEngine(store, ProviderConfig{})
	worker := codexTurn{ID: "worker", Status: "inProgress", StartedAt: base - 10}
	observe(-9, "active", worker)
	worker.Status, worker.CompletedAt = "completed", base-5
	observe(-2, "idle", worker)
	must(t, store.Change(context.Background(), func(state *State) error {
		run := state.Runs["attempt"]
		run.Phase = phaseRepairStarting
		run.ApprovalRepairs = []approvalRepair{{ID: "repair", State: repairSending, WorkerTurn: worker.ID}}
		return nil
	}))
	observe(2, "active", worker, "waitingOnApproval")
	engine.settleApprovalRepair(*readState(t, store).Runs["attempt"], "repair-turn", nil)
	receipt := readState(t, store)
	run, session := receipt.Runs["attempt"], receipt.Sessions["codex:thread"]
	if run.Phase != phaseWaiting || !run.ActiveTimeMissing[repairTime] || run.ActiveTime[workerTime].Incomplete ||
		session.activityEvents().LastWaitTurn != "repair-turn" || session.activityEvents().LastWaitAt != (base+2)*1_000 {
		t.Fatalf("receipt should assign the saved wait to the repair: run=%+v, events=%+v", run, session.activityEvents())
	}
	repair := codexTurn{ID: "repair-turn", Status: "inProgress", StartedAt: base + 1}
	observe(9, "active", repair)
	repair.Status, repair.CompletedAt = "completed", base+12
	observe(13, "idle", repair)
	checkActiveTimeAfterWait(t, store, "attempt", repairTime, activeInterval{(base + 9) * 1_000, (base + 12) * 1_000})
}

func TestActiveTimeDoesNotBackfillFirstObservedWait(t *testing.T) {
	for _, scenario := range []struct {
		name                          string
		unidentified, restart, legacy bool
	}{
		{name: "same runner"},
		{name: "before turn identity", unidentified: true},
		{name: "restart during wait", restart: true},
		{name: "restart during legacy wait", restart: true, legacy: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := context.Background()
			store, _, _ := activeTimeCodexFixture(t)
			start := time.Now().Unix() - 60
			observe := func(status string, flags []string, turn codexTurn, at int64) {
				t.Helper()
				engine := NewEngine(store, ProviderConfig{})
				codex := engine.providers[CodexAgent].(*Codex)
				known := *readState(t, store).Sessions["codex:thread"]
				thread := codexThread{ID: known.ID, UpdatedAt: at}
				thread.Status.Type, thread.Status.Flags = status, flags
				if turn.ID != "" {
					thread.Turns = []codexTurn{turn}
				}
				session := codex.threadSession(thread, known)
				session.activeTime.at = at * 1_000
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}
			turn := codexTurn{ID: "work", Status: "inProgress", StartedAt: start}
			waitingTurn := turn
			if scenario.unidentified {
				waitingTurn = codexTurn{}
			}
			observe("active", []string{"waitingOnUserInput"}, waitingTurn, start+2)
			waiting := readState(t, store)
			if waiting.Runs["attempt"].ActiveTime[workerTime] != nil || waiting.Sessions["codex:thread"].activityEvents().LastWaitAt != (start+2)*1_000 {
				t.Fatal("the first wait should persist a boundary before any interval is measured")
			}
			if scenario.legacy {
				must(t, store.Change(ctx, func(state *State) error {
					session := state.Sessions["codex:thread"]
					events := session.activityEvents()
					events.LastWaitAt, events.LastWaitTurn = 0, ""
					session.ActivityEvents = &events
					return nil
				}))
			}
			if scenario.restart {
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store = reopened
				if !scenario.legacy && readState(t, store).Sessions["codex:thread"].activityEvents().LastWaitAt != (start+2)*1_000 {
					t.Fatal("restart changed the saved wait boundary")
				}
			}
			observe("active", nil, turn, start+7)
			turn.Status, turn.CompletedAt = "completed", start+10
			observe("idle", nil, turn, start+12)
			observe("idle", nil, turn, start+12)
			log := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
			want := []activeInterval{{(start + 7) * 1_000, (start + 10) * 1_000}}
			if log == nil || log.Open != nil || !log.Incomplete || !reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("wait-first timing = %+v, want 3000 ms from %v with earlier history unavailable", log, want)
			}
			if !scenario.legacy {
				next := codexTurn{ID: "next", Status: "inProgress", StartedAt: start + 14}
				observe("active", nil, next, start+16)
				next.Status, next.CompletedAt = "completed", start+18
				observe("idle", nil, next, start+20)
				log = readState(t, store).Runs["attempt"].ActiveTime[workerTime]
				want = append(want, activeInterval{(start + 14) * 1_000, (start + 18) * 1_000})
				if log == nil || log.Open != nil || !log.Incomplete || !reflect.DeepEqual(log.Intervals, want) {
					t.Fatalf("the next turn should still use its own saved start: got %+v, want %v", log, want)
				}
			}
		})
	}
}

func TestActiveTimeStopsOnSystemError(t *testing.T) {
	for _, source := range []string{"notification", "inventory", "inventory with earlier turn"} {
		t.Run(source, func(t *testing.T) {
			store, createProvider, client := activeTimeCodexFixture(t)
			codex := createProvider()
			ctx := context.Background()
			if source == "inventory with earlier turn" {
				must(t, store.Change(ctx, func(state *State) error {
					state.Sessions["codex:thread"].rememberActivityEvent("prior", "")
					return nil
				}))
			}
			codex.event(client, rpcMessage{Method: "turn/started", Params: json.RawMessage(`{"threadId":"thread","turn":{"id":"work","status":"inProgress"}}`)})
			first := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
			if first == nil || first.Open == nil {
				t.Fatal("the native start should open an interval")
			}
			engine := NewEngine(store, ProviderConfig{})
			reportError := func(at int64) {
				t.Helper()
				if source == "notification" {
					codex.event(client, rpcMessage{Method: "thread/status/changed", Params: json.RawMessage(`{"threadId":"thread","status":{"type":"systemError"}}`)})
					return
				}
				known := *readState(t, store).Sessions["codex:thread"]
				thread := codexThread{ID: known.ID}
				thread.Status.Type = "systemError"
				if source == "inventory with earlier turn" {
					thread.Turns = []codexTurn{{ID: "prior", Status: "completed"}}
				}
				session := codex.threadSession(thread, known)
				session.activeTime.at, session.Updated = at, at
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
			}
			errorAt := first.Open.Start + 1_000
			reportError(errorAt)
			failed := readState(t, store)
			session, log := failed.Sessions["codex:thread"], failed.Runs["attempt"].ActiveTime[workerTime]
			if session.taskStatus() != SessionFailed || session.TurnID != "work" || log.Open != nil || len(log.Intervals) != 1 {
				t.Fatalf("the error should stop the active turn: session=%+v timing=%+v", session, log)
			}
			if source != "notification" && log.Intervals[0].End != errorAt {
				t.Fatalf("the interval ended at %d, want the first error receipt at %d", log.Intervals[0].End, errorAt)
			}
			reportError(errorAt + 10_000)
			if after := readState(t, store).Runs["attempt"].ActiveTime[workerTime]; !reflect.DeepEqual(after, log) {
				t.Fatalf("repeated failure changed the closed interval: before %+v, after %+v", log, after)
			}
		})
	}
}

func TestActiveTimeDistinctTurnsUseIndependentSavedBoundaries(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		secondStart    int64
		secondReceipt  int64
		lateCompletion bool
	}{
		{name: "first completion receipt overlaps second turn", secondStart: 6_000, secondReceipt: 9_000},
		{name: "first completion follows second start", secondStart: 5_000, secondReceipt: 9_000, lateCompletion: true},
		{name: "both receipts in the same millisecond", secondStart: 6_000, secondReceipt: 8_000},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			store, createProvider, _ := activeTimeCodexFixture(t)
			codex := createProvider()
			ctx := context.Background()
			base := (time.Now().Unix() - 60) * 1_000
			observe := func(turn, status string, receipt, start, end int64) {
				t.Helper()
				must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{
					at: base + receipt, start: start, end: end, nativeTurn: turn,
				}, func(session *Session) {
					session.TurnID, session.Status = turn, status
					if status == SessionDone {
						session.rememberActivityEvent(turn, "")
					}
				}))
			}
			observe("first", SessionActive, 1_000, base, 0)
			if scenario.lateCompletion {
				observe("first", SessionIdle, 8_000, 0, 0)
			} else {
				observe("first", SessionDone, 8_000, base, base+5_000)
			}
			known := *readState(t, store).Sessions["codex:thread"]
			thread := codexThread{ID: known.ID, Turns: []codexTurn{{
				ID: "second", Status: "inProgress", StartedAt: (base + scenario.secondStart) / 1_000,
			}}}
			thread.Status.Type = "active"
			second := codex.threadSession(thread, known)
			second.Updated, second.activeTime.at = base+scenario.secondReceipt, base+scenario.secondReceipt
			must(t, NewEngine(store, ProviderConfig{}).applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{second}}))
			if open := readState(t, store).Runs["attempt"].ActiveTime[workerTime].Open; open == nil || open.Start != base+scenario.secondStart {
				t.Fatalf("live timing should use the second turn's saved start: %+v", open)
			}
			if scenario.lateCompletion {
				must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{
					at: base + 10_000, start: base, end: base + 5_000, nativeTurn: "first", timestampsOnly: true,
				}, nil))
			}
			observe("second", SessionDone, 12_000, base+scenario.secondStart, base+scenario.secondStart+5_000)
			log := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
			want := []activeInterval{{base, base + 5_000}, {base + scenario.secondStart, base + scenario.secondStart + 5_000}}
			if log == nil || log.Open != nil || log.Incomplete || !reflect.DeepEqual(log.Intervals, want) {
				t.Fatalf("distinct turns should retain their own saved boundaries: got %+v, want %v (10000 ms)", log, want)
			}
		})
	}
}

func TestActiveTimeUsesNativeStartAfterActiveStatus(t *testing.T) {
	store, createProvider, client := activeTimeCodexFixture(t)
	codex := createProvider()
	event := func(method, raw string) {
		codex.event(client, rpcMessage{Method: method, Params: json.RawMessage(raw)})
	}
	start := time.Now().Unix() - 60
	event("thread/status/changed", `{"threadId":"thread","status":{"type":"active","activeFlags":[]}}`)
	event("turn/started", fmt.Sprintf(`{"threadId":"thread","turn":{"id":"work","status":"inProgress","startedAt":%d}}`, start))
	open := readState(t, store).Runs["attempt"].ActiveTime[workerTime].Open
	if open == nil || open.Start != start*1_000 {
		t.Fatalf("the live timer did not adopt the saved start: %+v", open)
	}
	event("turn/completed", fmt.Sprintf(`{"threadId":"thread","turn":{"id":"work","status":"completed","completedAt":%d}}`, start+5))
	log := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
	want := []activeInterval{{start * 1_000, (start + 5) * 1_000}}
	if log.Open != nil || !reflect.DeepEqual(log.Intervals, want) {
		t.Fatalf("activity from saved native boundaries = %+v, want %v", log, want)
	}
}

func TestActiveTimeUsesSavedEndAfterIdle(t *testing.T) {
	for _, scenario := range []string{"completion", "completion replay", "restart", "next turn", "next session", "timestamps delivered separately", "saved thread"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			store, createProvider, client := activeTimeCodexFixture(t)
			codex := createProvider()
			notify := func(method, raw string) {
				t.Helper()
				codex.event(client, rpcMessage{Method: method, Params: json.RawMessage(raw)})
			}
			start := time.Now().Unix() - 20
			started := fmt.Sprintf(`{"threadId":"thread","turn":{"id":"work","status":"inProgress","startedAt":%d}}`, start)
			first := started
			if scenario == "timestamps delivered separately" {
				first = `{"threadId":"thread","turn":{"id":"work","status":"inProgress"}}`
			}
			notify("turn/started", first)
			notify("thread/status/changed", `{"threadId":"thread","status":{"type":"idle"}}`)
			if log := readState(t, store).Runs["attempt"].ActiveTime[workerTime]; log.Open != nil || len(log.Intervals) != 1 {
				t.Fatalf("idle should stop the timer before completion arrives: %+v", log)
			}
			if scenario == "restart" {
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store = reopened
				codex = createProvider()
				codex.store = store
			}
			if scenario == "next turn" {
				time.Sleep(2 * time.Millisecond)
				notify("turn/started", `{"threadId":"thread","turn":{"id":"next","status":"inProgress"}}`)
				before := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
				notify("turn/started", started)
				after := readState(t, store)
				if !reflect.DeepEqual(after.Runs["attempt"].ActiveTime[workerTime], before) || after.Sessions["codex:thread"].TurnID != "next" {
					t.Fatalf("a prior start changed the current turn before completion: %+v", after.Sessions["codex:thread"])
				}
			}
			if scenario == "next session" {
				time.Sleep(2 * time.Millisecond)
				must(t, store.Change(ctx, func(state *State) error {
					run := state.Runs["attempt"]
					run.SessionID = "new-thread"
					session := &Session{ID: run.SessionID, Agent: CodexAgent, TurnID: "next", Status: SessionActive, Managed: true, Owned: true}
					session.activeTime = activeTimeObservation{at: nowMillis(), runID: run.ID}
					state.Sessions[sessionKey(CodexAgent, session.ID)] = session
					updateRunFromSession(state, state.Tasks["task"], run, *session)
					return nil
				}))
			}
			if scenario == "completion replay" {
				notify("turn/completed", `{"threadId":"thread","turn":{"id":"work","status":"completed"}}`)
			}
			before := readState(t, store).Runs["attempt"].ActiveTime[workerTime].Open
			completion := fmt.Sprintf(`{"threadId":"thread","turn":{"id":"work","status":"completed","completedAt":%d}}`, start+5)
			if scenario == "saved thread" {
				known := *readState(t, store).Sessions["codex:thread"]
				thread := codexThread{ID: known.ID, Turns: []codexTurn{{ID: "work", Status: "completed", CompletedAt: start + 5}}}
				thread.Status.Type = "idle"
				engine := NewEngine(store, ProviderConfig{})
				must(t, engine.applySnapshot(ctx, providerSnapshot{agent: CodexAgent, sessions: []Session{codex.threadSession(thread, known)}}))
			} else {
				notify("turn/completed", completion)
			}
			if scenario == "timestamps delivered separately" {
				notify("turn/started", started)
			}
			notify("turn/completed", completion)
			state := readState(t, store)
			log := state.Runs["attempt"].ActiveTime[workerTime]
			want := []activeInterval{{start * 1_000, (start + 5) * 1_000}}
			if !reflect.DeepEqual(log.Intervals, want) || !reflect.DeepEqual(log.Open, before) {
				t.Fatalf("activity after saved completion and replay = %+v, want %v and prior open interval %v", log, want, before)
			}
			if session := state.Sessions["codex:thread"]; scenario == "next turn" && (before == nil || session.TurnID != "next" || session.taskStatus() != SessionActive) {
				t.Fatalf("late completion changed the newer turn: %+v", session)
			}
			if scenario == "next session" && (before == nil || log.Session != "codex:new-thread" || log.Turn != "next") {
				t.Fatalf("late completion changed the newer session: %+v", log)
			}
		})
	}
}

func TestActiveTimeUsesSavedEndAfterConfirmationLoss(t *testing.T) {
	for _, cause := range []string{"newer inventory", "older saved inventory", "missing inventory", "restart"} {
		t.Run(cause, func(t *testing.T) {
			ctx := context.Background()
			store, createProvider, client := activeTimeCodexFixture(t)
			codex := createProvider()
			notify := func(method, raw string) {
				t.Helper()
				codex.event(client, rpcMessage{Method: method, Params: json.RawMessage(raw)})
			}
			inventory := func(status string, turn codexTurn) {
				t.Helper()
				known := *readState(t, store).Sessions["codex:thread"]
				thread := codexThread{ID: known.ID, Turns: []codexTurn{turn}}
				thread.Status.Type = status
				must(t, NewEngine(store, ProviderConfig{}).applySnapshot(ctx, providerSnapshot{
					agent: CodexAgent, sessions: []Session{codex.threadSession(thread, known)},
				}))
			}
			start := time.Now().Unix() - 20
			started := fmt.Sprintf(`{"threadId":"thread","turn":{"id":"first","status":"inProgress","startedAt":%d}}`, start)
			notify("turn/started", started)
			switch cause {
			case "restart":
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store = reopened
				codex = createProvider()
				codex.store = store
			case "missing inventory":
				must(t, NewEngine(store, ProviderConfig{}).applySnapshot(ctx, providerSnapshot{agent: CodexAgent, started: nowMillis()}))
			default:
				time.Sleep(2 * time.Millisecond)
				inventory("active", codexTurn{ID: "next", Status: "inProgress"})
			}

			before := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
			if len(before.Intervals) != 1 || !before.Incomplete {
				t.Fatalf("expected a closed interval after losing confirmation: %+v", before)
			}
			notify("turn/started", started)
			if after := readState(t, store).Runs["attempt"].ActiveTime[workerTime]; !reflect.DeepEqual(after, before) {
				t.Fatalf("a replayed start changed timing after confirmation was lost: %+v", after)
			}

			completion := fmt.Sprintf(`{"threadId":"thread","turn":{"id":"first","status":"completed","completedAt":%d}}`, start+5)
			if cause == "older saved inventory" {
				// This reply describes the older turn alone. A live active
				// snapshot can also confirm current work while refining history.
				inventory("idle", codexTurn{ID: "first", Status: "completed", StartedAt: start, CompletedAt: start + 5})
			} else {
				notify("turn/completed", completion)
			}
			check := func() {
				t.Helper()
				state := readState(t, store)
				log := state.Runs["attempt"].ActiveTime[workerTime]
				want := []activeInterval{{start * 1_000, (start + 5) * 1_000}}
				if !reflect.DeepEqual(log.Intervals, want) || !reflect.DeepEqual(log.Open, before.Open) {
					t.Fatalf("late completion should correct only the closed interval: got %+v, want %v", log, want)
				}
				if before.Open != nil && state.Sessions["codex:thread"].TurnID != "next" {
					t.Fatalf("late completion replaced the newer turn: %+v", state.Sessions["codex:thread"])
				}
			}
			check()
			notify("turn/completed", completion)
			check()
		})
	}
}

func TestActiveTimeSavedEndCapsEverySpanOfItsTurn(t *testing.T) {
	store, createProvider, client := activeTimeCodexFixture(t)
	codex := createProvider()
	event := func(method, id, raw string) {
		t.Helper()
		codex.event(client, rpcMessage{Method: method, ID: json.RawMessage(id), Params: json.RawMessage(raw)})
	}
	start := time.Now().Unix() - 20
	event("turn/started", "", fmt.Sprintf(`{"threadId":"thread","turn":{"id":"work","status":"inProgress","startedAt":%d}}`, start))
	event("item/tool/requestUserInput", `"question"`, `{"threadId":"thread","turnId":"work","itemId":"decision","questions":[{"id":"input","question":"Proceed?"}]}`)
	time.Sleep(2 * time.Millisecond)
	event("serverRequest/resolved", "", `{"threadId":"thread","requestId":"question"}`)
	event("thread/status/changed", "", `{"threadId":"thread","status":{"type":"active"}}`)
	event("turn/completed", "", fmt.Sprintf(`{"threadId":"thread","turn":{"id":"work","status":"completed","completedAt":%d}}`, start+5))
	log := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
	if want := (activeInterval{start * 1_000, (start + 5) * 1_000}); log.Open != nil || len(log.Intervals) != 2 ||
		log.Intervals[0] != want || log.Intervals[1].Start != log.Intervals[1].End {
		t.Fatalf("expected a total of 5000 ms after capping all spans at the saved end: %+v", log)
	}
}

func TestActiveTimeUsesSavedStartAfterLaunchReceipt(t *testing.T) {
	for _, afterWait := range []bool{false, true} {
		t.Run(fmt.Sprintf("start arrives while waiting=%t", afterWait), func(t *testing.T) {
			store, createProvider, client := activeTimeCodexFixture(t)
			codex := createProvider()
			event := func(method, id, raw string) {
				t.Helper()
				codex.event(client, rpcMessage{Method: method, ID: json.RawMessage(id), Params: json.RawMessage(raw)})
			}
			start := time.Now().Unix() - 5
			must(t, store.Change(context.Background(), func(state *State) error {
				session := state.Sessions["codex:thread"]
				session.TurnID, session.Status, session.Updated = "work", SessionActive, nowMillis()
				session.activeTime = activeTimeObservation{at: session.Updated, runID: "attempt"}
				updateRunFromSession(state, state.Tasks["task"], state.Runs["attempt"], *session)
				return nil
			}))
			started := fmt.Sprintf(`{"threadId":"thread","turn":{"id":"work","status":"inProgress","startedAt":%d}}`, start)
			if !afterWait {
				event("turn/started", "", started)
			}
			event("item/tool/requestUserInput", `"question"`, `{"threadId":"thread","turnId":"work","itemId":"decision","questions":[{"id":"input","question":"Proceed?"}]}`)
			event("turn/started", "", started)
			waiting := readState(t, store)
			log := waiting.Runs["attempt"].ActiveTime[workerTime]
			if waiting.Sessions["codex:thread"].taskStatus() != SessionWaiting || log.Open != nil || len(log.Intervals) != 1 || log.Intervals[0].Start != start*1_000 {
				t.Fatalf("saved start should update the first interval and preserve the input wait: %+v", log)
			}
			time.Sleep(2 * time.Millisecond)
			event("serverRequest/resolved", "", `{"threadId":"thread","requestId":"question"}`)
			event("thread/status/changed", "", `{"threadId":"thread","status":{"type":"active"}}`)
			event("turn/completed", "", fmt.Sprintf(`{"threadId":"thread","turn":{"id":"work","status":"completed","startedAt":%d}}`, start))
			finished := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
			if len(finished.Intervals) != 2 || finished.Intervals[0] != log.Intervals[0] || finished.Intervals[1].Start <= log.Intervals[0].End {
				t.Fatalf("completion should preserve both intervals and the gap between them: %+v", finished)
			}
		})
	}
}

func TestActiveTimeLateNativeStartPreservesWait(t *testing.T) {
	for _, scenario := range []struct {
		name                      string
		restart, replay, nextTurn bool
	}{
		{name: "same runner"},
		{name: "restart with request replay", restart: true, replay: true},
		{name: "restart before request replay", restart: true},
		{name: "new turn replaces the old wait", nextTurn: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			store, createProvider, client := activeTimeCodexFixture(t)
			codex := createProvider()
			event := func(method, id, raw string) {
				codex.event(client, rpcMessage{Method: method, ID: json.RawMessage(id), Params: json.RawMessage(raw)})
			}
			const question = `{"threadId":"thread","turnId":"work","itemId":"decision","questions":[{"id":"input","question":"Proceed?"}]}`
			event("item/tool/requestUserInput", `"question"`, question)
			if scenario.restart {
				must(t, store.Close())
				reopened, err := OpenStore(store.dataDir)
				must(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store = reopened
				codex = createProvider()
				codex.store = reopened
				if scenario.replay {
					event("item/tool/requestUserInput", `"question"`, question)
				}
			}
			start := time.Now().Unix() - 20
			if scenario.nextTurn {
				event("turn/started", "", `{"threadId":"thread","turn":{"id":"next","status":"inProgress"}}`)
				state := readState(t, store)
				session := state.Sessions["codex:thread"]
				log := state.Runs["attempt"].ActiveTime[workerTime]
				if session.taskStatus() != SessionActive || log == nil || log.Open == nil || log.Turn != "next" ||
					len(codex.withPendingRequests(SessionDetails{Session: *session}).Requests) != 0 {
					t.Fatalf("a distinct turn should replace the old wait: session=%+v, timing=%+v", session, log)
				}
				return
			}
			event("turn/started", "", fmt.Sprintf(`{"threadId":"thread","turn":{"id":"work","status":"inProgress","startedAt":%d}}`, start))
			state := readState(t, store)
			session := state.Sessions["codex:thread"]
			if log := state.Runs["attempt"].ActiveTime[workerTime]; session.taskStatus() != SessionWaiting || session.TurnID != "work" ||
				(log != nil && (log.Open != nil || len(log.Intervals) != 0)) {
				t.Fatalf("a late start should identify the waiting turn without opening an interval: session=%+v, timing=%+v", session, log)
			}
			if scenario.restart && !scenario.replay {
				event("item/tool/requestUserInput", `"question"`, question)
			}
			if requests := codex.withPendingRequests(SessionDetails{Session: *session}).Requests; len(requests) != 1 {
				t.Fatalf("the question should still be answerable: %+v", requests)
			}
			thread := codexThread{ID: session.ID, Turns: []codexTurn{{ID: "work", Status: "inProgress"}}}
			thread.Status.Type = "active"
			if snapshot := codex.threadSession(thread, *session); snapshot.taskStatus() != SessionWaiting {
				t.Fatalf("the pending request should still block an active inventory result: %+v", snapshot)
			}
			event("serverRequest/resolved", "", `{"threadId":"thread","requestId":"question"}`)
			resolved := readState(t, store)
			if log := resolved.Runs["attempt"].ActiveTime[workerTime]; resolved.Sessions["codex:thread"].taskStatus() == SessionActive ||
				(log != nil && log.Open != nil) {
				t.Fatalf("resolving a request after a late start should wait for activity: %+v", log)
			}
			resumeAt := nowMillis()
			event("thread/status/changed", "", `{"threadId":"thread","status":{"type":"active"}}`)
			resumed := readState(t, store)
			log := resumed.Runs["attempt"].ActiveTime[workerTime]
			if resumed.Sessions["codex:thread"].taskStatus() != SessionActive || log == nil || log.Open == nil ||
				log.Open.Start < resumeAt || len(log.Intervals) != 0 {
				t.Fatalf("working status should start the first active interval: %+v", log)
			}
		})
	}
}

func TestActiveTimeUsesLiveWaitFlagsDespiteCachedActiveStatus(t *testing.T) {
	store, createProvider, client := activeTimeCodexFixture(t)
	codex := createProvider()
	engine := NewEngine(store, ProviderConfig{})
	codex.event(client, rpcMessage{Method: "turn/started", Params: json.RawMessage(`{"threadId":"thread","turn":{"id":"work","status":"inProgress"}}`)})
	first := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
	if first == nil || first.Open == nil {
		t.Fatal("the native start should open the first interval")
	}
	start := first.Open.Start
	observe := func(at int64, status, turnStatus string, flags ...string) {
		t.Helper()
		known := *readState(t, store).Sessions["codex:thread"]
		thread := codexThread{ID: known.ID, Turns: []codexTurn{{ID: "work", Status: turnStatus}}}
		thread.Status.Type, thread.Status.Flags = status, flags
		session := codex.threadSession(thread, known)
		session.activeTime.at, session.Updated = at, at
		must(t, engine.applySnapshot(context.Background(), providerSnapshot{agent: CodexAgent, sessions: []Session{session}}))
	}
	observe(start+1_000, "active", "inProgress", "waitingOnUserInput")
	observe(start+11_000, "active", "inProgress", "waitingOnApproval")
	waiting := readState(t, store)
	log := waiting.Runs["attempt"].ActiveTime[workerTime]
	want := []activeInterval{{start, start + 1_000}}
	if waiting.Sessions["codex:thread"].taskStatus() != SessionWaiting || log.Open != nil || !reflect.DeepEqual(log.Intervals, want) {
		t.Fatalf("the first live wait should close the interval: got %+v, want %v", log, want)
	}
	codex.event(client, rpcMessage{Method: "thread/status/changed", Params: json.RawMessage(`{"threadId":"thread","status":{"type":"active","activeFlags":["waitingOnApproval"]}}`)})
	observe(start+12_000, "active", "inProgress")
	observe(start+15_000, "idle", "completed")
	log = readState(t, store).Runs["attempt"].ActiveTime[workerTime]
	want = append(want, activeInterval{start + 12_000, start + 15_000})
	if log.Open != nil || !reflect.DeepEqual(log.Intervals, want) {
		t.Fatalf("clearing the wait flags should start a separate interval: got %+v, want %v", log, want)
	}
}

func TestActiveTimeRepairReceiptPreservesNativeWait(t *testing.T) {
	store, createProvider, client := activeTimeCodexFixture(t)
	codex := createProvider()
	engine := NewEngine(store, ProviderConfig{})
	must(t, store.Change(context.Background(), func(state *State) error {
		run, session := state.Runs["attempt"], state.Sessions["codex:thread"]
		run.Phase = phaseRepairStarting
		run.ApprovalRepairs = []approvalRepair{{ID: "repair", State: repairSending, WorkerTurn: "prior"}}
		session.Status, session.TurnID = SessionDone, "prior"
		return nil
	}))
	codex.event(client, rpcMessage{Method: "item/tool/requestUserInput", ID: json.RawMessage(`"question"`),
		Params: json.RawMessage(`{"threadId":"thread","turnId":"repair","itemId":"decision","questions":[{"id":"input","question":"Proceed?"}]}`)})
	engine.settleApprovalRepair(*readState(t, store).Runs["attempt"], "repair", nil)
	waiting := readState(t, store)
	session, run := waiting.Sessions["codex:thread"], waiting.Runs["attempt"]
	if session.taskStatus() != SessionWaiting || run.Phase != phaseWaiting || run.ActiveTime[repairTime] != nil ||
		!run.ActiveTimeMissing[repairTime] || len(run.ActiveTimeMissing) != 1 {
		t.Fatalf("the repair receipt should preserve the active question: session=%+v, run=%+v", session, run)
	}
	codex.event(client, rpcMessage{Method: "serverRequest/resolved", Params: json.RawMessage(`{"threadId":"thread","requestId":"question"}`)})
	codex.event(client, rpcMessage{Method: "thread/status/changed", Params: json.RawMessage(`{"threadId":"thread","status":{"type":"active"}}`)})
	resumed := readState(t, store).Runs["attempt"]
	log := resumed.ActiveTime[repairTime]
	if resumed.Phase != phaseActive || log == nil || !log.Incomplete || log.Open == nil ||
		log.Turn != "repair" || len(log.Intervals) != 0 || len(resumed.ActiveTimeMissing) != 0 {
		t.Fatalf("working status should start the repair interval: run=%+v, timing=%+v", resumed, log)
	}
}

func TestActiveTimeIgnoresRequestFromInterruptedTurn(t *testing.T) {
	store, createProvider, client := activeTimeCodexFixture(t)
	codex := createProvider()
	event := func(method, id, raw string) {
		codex.event(client, rpcMessage{Method: method, ID: json.RawMessage(id), Params: json.RawMessage(raw)})
	}
	const question = `{"threadId":"thread","turnId":"old","itemId":"decision","questions":[{"id":"input","question":"Proceed?"}]}`
	event("turn/started", "", `{"threadId":"thread","turn":{"id":"old","status":"inProgress"}}`)
	event("item/tool/requestUserInput", `"original"`, question)
	event("turn/completed", "", `{"threadId":"thread","turn":{"id":"old","status":"interrupted"}}`)
	codex = createProvider()
	time.Sleep(2 * time.Millisecond)
	event("turn/started", "", `{"threadId":"thread","turn":{"id":"new","status":"inProgress"}}`)
	before := readState(t, store).Runs["attempt"].ActiveTime[workerTime]
	if before == nil || before.Open == nil || before.Turn != "new" {
		t.Fatalf("the new turn did not start its own interval: %+v", before)
	}
	event("item/tool/requestUserInput", `"replayed"`, question)
	event("item/tool/requestUserInput", `"turn-only"`, `{"threadId":"thread","turnId":"old","questions":[{"id":"input","question":"Proceed?"}]}`)
	state := readState(t, store)
	if after := state.Runs["attempt"].ActiveTime[workerTime]; !reflect.DeepEqual(before, after) || state.Sessions["codex:thread"].taskStatus() != SessionActive {
		t.Fatalf("an old request changed the new turn's timing or status: before %+v, after %+v", before, after)
	}
}

func TestActiveTimeIgnoresReplayedNativeEvents(t *testing.T) {
	store, createProvider, client := activeTimeCodexFixture(t)
	codex := createProvider()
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
	event("thread/status/changed", "", `{"threadId":"thread","status":{"type":"active"}}`)
	resumed, session := read()
	if resumed.Open == nil || session.taskStatus() != SessionActive {
		t.Fatalf("working status did not resume timing: %+v, %s", resumed, session.Status)
	}
	writeActiveTimeHook(t, store, HookEvent{Event: "PermissionRequest", SessionID: session.ID, Timestamp: resumed.Observed + 1})
	NewEngine(store, ProviderConfig{}).readHooks(context.Background())
	if log, current := read(); !reflect.DeepEqual(log, resumed) || current.taskStatus() != SessionActive {
		t.Fatalf("an external hook changed the owned turn: %+v, %s", log, current.Status)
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
