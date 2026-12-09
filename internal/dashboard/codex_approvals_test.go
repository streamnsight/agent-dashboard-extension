// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCodexWorkerUsesPlanningApprovalSettings(t *testing.T) {
	root, err := socketTestTemp("ade-approvals-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	rollout := filepath.Join(root, "rollout-fixture-planner.jsonl")
	write(t, rollout, `{"type":"turn_context","payload":{"approval_policy":"on-request","approvals_reviewer":"user"}}
{"type":"turn_context","payload":{"approval_policy":"on-request","approvals_reviewer":"auto_review"}}
`)
	socket := filepath.Join(root, "codex.sock")
	listener, err := net.Listen("unix", socket)
	must(t, err)
	defer listener.Close()
	calls := make(chan string, 12)
	upgrader := websocket.Upgrader{}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer connection.Close()
		for {
			var message rpcMessage
			if connection.ReadJSON(&message) != nil {
				return
			}
			if len(message.ID) == 0 {
				continue
			}
			var result any = map[string]any{}
			switch message.Method {
			case "account/read":
				result = json.RawMessage(`{"account":{"type":"chatgpt"}}`)
			case "account/rateLimits/read":
				result = json.RawMessage(`{"ordinaryUsageAllowed":true,"rateLimits":{}}`)
			case "thread/read":
				result = map[string]any{"thread": map[string]string{"id": "planner", "path": rollout}}
			case "config/read":
				var params struct{ CWD string }
				_ = json.Unmarshal(message.Params, &params)
				calls <- "config/read:" + params.CWD
				result = json.RawMessage(`{"config":{"approval_policy":"on-request","approvals_reviewer":"user"}}`)
			case "thread/start", "thread/resume", "turn/start":
				var params struct{ ApprovalPolicy, ApprovalsReviewer, Sandbox, ThreadID string }
				_ = json.Unmarshal(message.Params, &params)
				calls <- message.Method + ":" + params.ApprovalPolicy + ":" + params.ApprovalsReviewer + ":" + params.Sandbox + ":" + params.ThreadID
				result = json.RawMessage(`{"thread":{"id":"worker"}}`)
			}
			if connection.WriteJSON(map[string]any{"id": message.ID, "result": result}) != nil {
				return
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	provider := &Codex{socket: socket, version: "fixture", events: make(map[string]*codexEvents)}
	defer func() {
		if provider.client != nil {
			_ = provider.client.conn.Close()
		}
	}()
	project := Project{Path: root, PlanningAgent: CodexAgent, PlanningSession: "planner"}
	var session Session
	must(t, provider.Start(ctx, Launch{Directory: filepath.Join(root, "worker"), Prompt: "Run the fixture", project: &project}, func(started Session) error {
		session = started
		return nil
	}))
	waitFor(t, calls, "thread/start:on-request:auto_review:workspace-write:")
	waitFor(t, calls, "turn/start:on-request:auto_review::worker")

	write(t, rollout, `{"type":"turn_context","payload":{"approval_policy":"on-request","approvals_reviewer":"user"}}`)
	paused := errors.New("repair no longer eligible for dispatch")
	err = provider.Reply(ctx, session, Reply{Text: "Repair the Git result", project: &project,
		beforeTurn: func() error { return paused }})
	if !errors.Is(err, paused) {
		t.Fatalf("the native reply ignored the repair dispatch check: %v", err)
	}
	waitFor(t, calls, "thread/resume:on-request:user:workspace-write:worker")
	if len(calls) != 0 {
		t.Fatal("the paused repair started a native turn")
	}
	authorized := false
	must(t, provider.Reply(ctx, session, Reply{Text: "Repair the Git result", project: &project,
		beforeTurn: func() error {
			authorized = true
			return nil
		}}))
	waitFor(t, calls, "thread/resume:on-request:user:workspace-write:worker")
	waitFor(t, calls, "turn/start:on-request:user::worker")
	if !authorized {
		t.Fatal("the repair used the original thread before getting dispatch authorization")
	}

	project.PlanningSession = ""
	project.CodexApprovalReviewer = "auto_review"
	must(t, provider.Reply(ctx, session, Reply{Text: "Continue with the project reviewer", project: &project}))
	waitFor(t, calls, "config/read:"+root)
	waitFor(t, calls, "thread/resume:on-request:auto_review:workspace-write:worker")
	waitFor(t, calls, "turn/start:on-request:auto_review::worker")
}
