// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentdashboard/test/fixtures/codexinput"
)

func TestActiveTimeConfirmedAnswerAfterQuotaRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	store, codex, client, _ := quotaTimingFixture(t)
	start := nowMillis()
	input := blockingInput("[[dashboard:needs-input]]\nCan I continue?", "retry-work")
	must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{at: start, start: start, nativeTurn: input.TurnID}, func(session *Session) {
		session.TurnID, session.Status = input.TurnID, SessionActive
	}))
	finish := nowMillis()
	must(t, codex.recordWorkerObservation(ctx, "thread", activeTimeObservation{
		at: finish, end: finish, nativeTurn: input.TurnID, nativeCompletion: "completed",
	}, func(session *Session) {
		session.Status, session.Input = SessionDone, input
		session.rememberActivityEvent(input.TurnID, "")
	}))
	before := readState(t, store)
	beforeLog := before.Runs["attempt"].ActiveTime[workerTime]
	if before.Tasks["task"].Status != Review || beforeLog == nil || beforeLog.Open != nil {
		t.Fatal("the retry must wait in Review with timing paused")
	}

	socketDir, err := socketTestTemp("ade-answer-retry-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	codex.socket, codex.version = filepath.Join(socketDir, "codex.sock"), "fixture"
	var starts atomic.Int32
	serveCodexFixture(t, codex.socket, func(message rpcMessage) string {
		switch message.Method {
		case "account/read":
			return `{"account":{"type":"chatgpt"}}`
		case "account/rateLimits/read":
			return `{"rateLimits":{"primary":{"usedPercent":0}}}`
		case "thread/read", "thread/resume":
			return `{"thread":{"id":"thread","status":{"type":"idle"},"turns":[{"id":"retry-work","status":"completed","items":[{"type":"agentMessage","text":"[[dashboard:needs-input]]\nCan I continue?"}]}]}}`
		case "turn/start":
			starts.Add(1)
			// A poll refreshed the same pending question before the receipt arrived.
			if err := store.Change(ctx, func(state *State) error {
				state.Sessions["codex:thread"].Updated++
				return nil
			}); err != nil {
				t.Error(err)
			}
			return `{"turn":{"id":"answer-work","status":"inProgress"}}`
		}
		return "{}"
	})
	engine := NewEngine(store, ProviderConfig{})
	engine.providers[CodexAgent] = codex
	must(t, engine.Reply(ctx, "task", Reply{RequestID: input.requestID("thread"), Text: "Continue."}))
	codex.event(client, rpcMessage{Method: "turn/started", Params: json.RawMessage(`{"threadId":"thread","turn":{"id":"unconfirmed-turn"}}`)})
	after := readState(t, store)
	session, run := after.Sessions["codex:thread"], after.Runs["attempt"]
	log := run.ActiveTime[workerTime]
	if starts.Load() != 1 || after.Tasks["task"].Status != InProgress || session.TurnID != "answer-work" || session.Input.pending() ||
		log == nil || log.Open == nil || log.Open.Start < finish || !reflect.DeepEqual(log.Intervals, beforeLog.Intervals) ||
		run.WorkTimeSince != before.Runs["attempt"].WorkTimeSince {
		t.Fatalf("answer receipt left card=%s turn=%q pending=%t timing=%+v", after.Tasks["task"].Status, session.TurnID, session.Input.pending(), log)
	}
}

func TestManagedCodexQuestionsStayWithOriginalRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "app"), CodexAgent)
	write(t, filepath.Join(project.Path, "PLAN.md"), "## Tasks\n"+taskMarkdown("APP-01", "none", "codex"))
	publishTestPlan(t, store, project)
	key := projectTaskKey(project.ID, "APP-01")
	socketDir, err := socketTestTemp("ade-input-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	t.Setenv("CODEX_HOME", socketDir)
	listener, err := net.Listen("unix", filepath.Join(socketDir, "codex.sock"))
	must(t, err)
	fixture := &codexinput.Server{}
	server := &http.Server{Handler: fixture}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()

	startRunner := func() *Engine {
		e := NewEngine(store, ProviderConfig{SocketDir: socketDir, DataDir: store.dataDir})
		delete(e.providers, ClaudeAgent)
		e.providers[CodexAgent].(*Codex).version = "fixture"
		return e
	}
	engine := startRunner()
	closeClient := func() {
		provider := engine.providers[CodexAgent].(*Codex)
		provider.connectMu.Lock()
		client := provider.client
		provider.connectMu.Unlock()
		if client != nil {
			_ = client.conn.Close()
			<-client.done
		}
	}
	defer closeClient()
	reconnect := func() {
		closeClient()
		engine = startRunner()
		runCycle(t, engine)
	}
	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 1}))
	runCycle(t, engine)
	runID := readState(t, store).Tasks[key].RunID
	checkBoard := func(status, reviewKind, question string, running int) {
		t.Helper()
		for _, scope := range []string{"", project.ID} {
			board, err := engine.Board(ctx, scope)
			must(t, err)
			task := board.Tasks[key]
			run := board.Runs[task.RunID]
			session := board.Sessions[sessionKey(CodexAgent, run.SessionID)]
			if task.Status != status || task.ReviewKind != reviewKind || run.ID != runID || run.SessionID != codexinput.ThreadID ||
				board.Running != running || board.Available != 1-running {
				t.Fatalf("board %q changed the run or capacity: task=%+v run=%+v running=%d available=%d", scope, task, run, board.Running, board.Available)
			}
			if status == InProgress && ((question == "" && session.Input.pending()) ||
				(question != "" && (!session.Input.pending() || session.Input.Question != question))) {
				t.Fatalf("board %q active question = %+v, want %q", scope, session.Input, question)
			}
			if status == Review && question != "" && !strings.Contains(task.Reason, question) {
				t.Fatalf("board %q review reason = %q, want %q", scope, task.Reason, question)
			}
		}
	}
	details := func(condition func(SessionDetails) bool) SessionDetails {
		t.Helper()
		for ctx.Err() == nil {
			result, err := engine.Details(ctx, key, false)
			must(t, err)
			if condition(result) {
				return result
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for fixture activity or a pending request")
		return SessionDetails{}
	}
	pending := func(kind, text string) Request {
		t.Helper()
		return details(func(result SessionDetails) bool {
			if len(result.Requests) != 1 || result.Requests[0].Type != kind {
				return false
			}
			request := result.Requests[0]
			return request.Text == text || (len(request.Questions) == 1 && request.Questions[0].Text == text)
		}).Requests[0]
	}
	advance := func() {
		t.Helper()
		result := httptest.NewRecorder()
		fixture.ServeHTTP(result, httptest.NewRequest(http.MethodPost, "/advance", nil))
		if result.Code != http.StatusOK {
			t.Fatalf("advance fixture: %s", result.Body.String())
		}
	}
	forbidden := func() {
		t.Helper()
		for _, approve := range []bool{false, true} {
			if err := engine.accept(ctx, key, acceptance{Approve: approve, RunID: runID}); err == nil {
				t.Fatal("pending input must prevent final acceptance")
			}
		}
	}

	first := pending("question", codexinput.NativeQuestion)
	checkBoard(Review, "input", codexinput.NativeQuestion, 0)
	forbidden()
	reconnect()
	native := pending("question", codexinput.NativeQuestion)
	if native.ID == first.ID || !slices.Equal(native.Questions[0].Options, []string{"Desktop 1", "Desktop 2"}) {
		t.Fatalf("native question was not replayed on the new connection: %+v", native)
	}
	must(t, engine.Reply(ctx, key, Reply{RequestID: native.ID, Answers: map[string][]string{"desktop": {"Desktop 2"}}}))
	details(func(result SessionDetails) bool {
		return len(result.Requests) == 0 && slices.ContainsFunc(result.Activity, func(item Activity) bool {
			return item.Kind == "tool" && strings.Contains(item.Text, "request_user_input_async")
		})
	})
	runCycle(t, engine) // Confirm the resumed thread through inventory.
	checkBoard(InProgress, "", "", 1)

	advance()
	handoff := pending("dashboard-input", codexinput.FallbackQuestion)
	checkBoard(Review, "input", codexinput.FallbackQuestion, 0)
	forbidden()
	reconnect()
	if replay := pending("dashboard-input", codexinput.FallbackQuestion); replay.ID != handoff.ID {
		t.Fatalf("the fallback changed after reconnect: %+v", replay)
	}
	must(t, engine.Reply(ctx, key, Reply{RequestID: handoff.ID, Text: "Desktop 2 is assigned."}))
	checkBoard(InProgress, "", "", 1)
	forbidden()
	advance()

	active := pending("dashboard-input", codexinput.ActiveQuestion)
	checkBoard(InProgress, "", codexinput.ActiveQuestion, 1)
	forbidden()
	reconnect()
	if replay := pending("dashboard-input", codexinput.ActiveQuestion); replay.ID != active.ID {
		t.Fatalf("the active question changed after reconnect: %+v", replay)
	}
	checkBoard(InProgress, "", codexinput.ActiveQuestion, 1)
	must(t, engine.Reply(ctx, key, Reply{RequestID: active.ID, Text: "Global first."}))
	details(func(result SessionDetails) bool {
		return len(result.Requests) == 0 && slices.ContainsFunc(result.Activity, func(item Activity) bool {
			return item.Kind == "assistant" && item.Text == codexinput.OrdinaryQuestion
		})
	})
	checkBoard(InProgress, "", "", 1)

	advance()
	cancelQuestion := pending("dashboard-input", codexinput.CancelQuestion)
	if err := engine.Reply(ctx, key, Reply{RequestID: active.ID, Decision: "cancel"}); err == nil {
		t.Fatal("a stale cancellation should leave the current question pending")
	}
	checkBoard(InProgress, "", codexinput.CancelQuestion, 1)
	must(t, engine.Reply(ctx, key, Reply{RequestID: cancelQuestion.ID, Decision: "cancel"}))
	reconnect()
	details(func(result SessionDetails) bool { return len(result.Requests) == 0 })
	checkBoard(Review, "final", "", 1)
	runCycle(t, engine)
	checkBoard(Review, "final", "", 0)
}
