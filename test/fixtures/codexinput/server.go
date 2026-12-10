// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

// Package codexinput simulates the App Server for Dashboard input and review tests.
package codexinput

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/gorilla/websocket"
)

const (
	ThreadID         = "ade-39-fixture-thread"
	NativeQuestion   = "Which desktop should the test app use?"
	FallbackQuestion = "Can you confirm the test app is assigned to Desktop 2 in the Dock?"
	ActiveQuestion   = "Which board should I check first?"
	OrdinaryQuestion = "The checks are running. Could they finish before lunch?"
	CancelQuestion   = "Should I capture a second screenshot?"
	secondRequestID  = "second-input"
)

type row = map[string]any

type Server struct {
	mu        sync.Mutex
	client    *websocket.Conn
	cwd       string
	stage     string
	turns     []row
	nativeID  string
	requestNo int
	reviews   map[string]row
}

func (s *Server) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodPost && req.URL.Path == "/advance" {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.advance() {
			http.Error(w, "the fixture is not ready to advance", http.StatusConflict)
		}
		return
	}
	upgrader := websocket.Upgrader{}
	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	for {
		var rpc struct {
			ID     json.RawMessage
			Method string
			Params struct {
				ThreadID       string
				ExpectedTurnID string
				CWD            string
				IncludeTurns   bool
				Input          []struct{ Text string }
			}
			Result struct {
				Answers map[string]struct{ Answers []string }
			}
		}
		if err := conn.ReadJSON(&rpc); err != nil {
			return
		}
		s.mu.Lock()
		s.client = conn
		result := row{}
		var failure string
		switch rpc.Method {
		case "account/read":
			result = row{"account": row{"type": "chatgpt"}}
		case "account/rateLimits/read":
			result = row{"ordinaryUsageAllowed": true, "rateLimits": row{"primary": row{"usedPercent": 5}}}
		case "config/read":
			result = row{"config": row{"approvals_reviewer": "auto_review"}}
		case "thread/start":
			if filepath.Base(filepath.Dir(rpc.Params.CWD)) == "reviews" {
				result = row{"thread": s.newReview(rpc.Params.CWD)}
				break
			}
			s.cwd = rpc.Params.CWD
			result = row{"thread": s.thread(false)}
		case "thread/read", "thread/resume":
			if review := s.reviews[rpc.Params.ThreadID]; review != nil {
				result = row{"thread": review}
				break
			}
			if rpc.Params.ThreadID != ThreadID {
				failure = "wrong thread"
			}
			result = row{"thread": s.thread(rpc.Params.IncludeTurns)}
			if rpc.Method == "thread/resume" && s.stage == "native" {
				s.requestNative()
			}
		case "thread/list":
			threads := make([]row, 0, len(s.reviews)+1)
			if s.cwd != "" {
				threads = append(threads, s.thread(false))
			}
			for _, review := range s.reviews {
				threads = append(threads, review)
			}
			result = row{"data": threads}
		case "turn/start":
			if review := s.reviews[rpc.Params.ThreadID]; review != nil && len(rpc.Params.Input) == 1 {
				turn, err := s.checkReview(review, rpc.Params.Input[0].Text)
				if err != nil {
					failure = err.Error()
				} else {
					result = row{"turn": turn}
				}
				break
			}
			switch {
			case rpc.Params.ThreadID != ThreadID || len(rpc.Params.Input) != 1:
				failure = "expected a turn in the original thread"
			case s.stage == "":
				prompt := rpc.Params.Input[0].Text
				if !strings.Contains(prompt, "request_user_input_async") || !strings.Contains(prompt, "[[dashboard:needs-input]]") {
					failure = "the worker prompt must explain the ADE-38 fallback"
					break
				}
				s.startTurn("dock-turn", "native")
				s.requestNative()
			case s.stage == "fallback" && rpc.Params.Input[0].Text == "[[dashboard:input-resolved:fallback-dock-turn]]\nDesktop 2 is assigned.":
				result = row{"turn": s.startTurn("boards-turn", "follow-up")}
			default:
				failure = "unexpected new turn or an incorrect reply to the fallback"
			}
		case "turn/steer":
			if rpc.Params.ThreadID != ThreadID || rpc.Params.ExpectedTurnID != "boards-turn" || len(rpc.Params.Input) != 1 {
				failure = "expected an input for the original active turn"
				break
			}
			switch text := rpc.Params.Input[0].Text; {
			case s.stage == "active" && text == "[[dashboard:input-resolved:boards]]\nGlobal first.":
				s.userItem("board-answer", text)
				s.item(row{"id": "ordinary", "type": "agentMessage", "text": OrdinaryQuestion})
				s.stage = "answered"
			case s.stage == "cancel" && strings.HasPrefix(text, "[[dashboard:input-resolved:screenshot]]\nThe user canceled"):
				s.userItem("screenshot-canceled", text)
				s.finish("done")
			default:
				failure = "unexpected answer or question ID"
			}
			result = row{"turnId": "boards-turn"}
		case "":
			if string(rpc.ID) == fmt.Sprintf("%q", secondRequestID) && slices.Equal(rpc.Result.Answers["board"].Answers, []string{"Global Board"}) {
				s.notify("serverRequest/resolved", row{"requestId": secondRequestID})
				break
			}
			answers := rpc.Result.Answers["desktop"].Answers
			if s.stage == "native" && string(rpc.ID) == fmt.Sprintf("%q", s.nativeID) && len(answers) == 1 && answers[0] == "Desktop 2" {
				s.stage = "tool-accepted"
				s.notify("serverRequest/resolved", row{"requestId": s.nativeID})
				s.item(row{"id": "async-tool", "type": "mcpToolCall", "server": "functions", "tool": "request_user_input_async",
					"status": "completed", "result": row{"content": []row{{"type": "text", "text": "Question accepted while work continues"}}}})
				s.item(row{"id": "progress", "type": "agentMessage", "text": "Could the visual check use a separate test app?"})
			}
		}
		if len(rpc.ID) != 0 && rpc.Method != "" {
			response := row{"id": rpc.ID, "result": result}
			if failure != "" {
				response = row{"id": rpc.ID, "error": row{"code": -32000, "message": failure}}
			}
			err = conn.WriteJSON(response)
		}
		s.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (s *Server) newReview(cwd string) row {
	if s.reviews == nil {
		s.reviews = map[string]row{}
	}
	id := filepath.Base(cwd)
	thread := row{"id": id, "cwd": cwd, "status": row{"type": "idle"},
		"path": filepath.Join(filepath.Dir(cwd), "rollout-"+id+".jsonl")}
	s.reviews[id] = thread
	return thread
}

func (s *Server) checkReview(review row, prompt string) (row, error) {
	cwd := review["cwd"].(string)
	git := func(args ...string) (string, error) {
		command := exec.Command("git", args...)
		command.Dir = cwd
		output, err := command.Output()
		return strings.TrimSpace(string(output)), err
	}
	head, err := git("rev-parse", "HEAD")
	if err != nil || !strings.HasPrefix(prompt, "Agent Dashboard review ") || !strings.Contains(prompt, "Confirm HEAD is "+head) {
		return nil, fmt.Errorf("the fixture reviewer expected an isolated checkout at the offered commit")
	}
	if _, err := git("diff", "--exit-code", "HEAD", "--"); err != nil {
		return nil, err
	}
	const handoff = "Added verified.txt. The repository check passed."
	report := row{"decision": "integrate", "commit": head, "summary": "Checked the exact fixture result.", "handoff": handoff}
	content, err := git("show", "HEAD:verified.txt")
	if err == nil && slices.Contains([]string{"completed by the Claude fixture", "resolved and verified by the fixture"}, content) {
		report["checks"] = []row{{"command": "git show HEAD:verified.txt", "status": "passed", "detail": "Read the expected fixture content."}}
		report["criteria"] = []row{{"status": "passed", "detail": "The verified file contains the expected fixture content."}}
		report["deliverable"] = "Verified the prerequisite file in the successor checkout."
	} else if s.stage == "done" {
		report["checks"] = []row{{"command": "Inspect fixture input events", "status": "passed", "detail": "The cancellation completed the original turn."}}
		report["criteria"] = []row{{"status": "passed", "detail": "The original fixture turn handled each input."}}
		report["deliverable"] = "Verified the fixture input sequence."
	} else {
		report["decision"], report["summary"] = "revise", "verified.txt does not contain the expected fixture result."
		report["checks"] = []row{{"command": "git show HEAD:verified.txt", "status": "failed", "detail": "Unexpected fixture content."}}
		report["criteria"] = []row{{"status": "failed", "detail": "Correct verified.txt in the worker checkout."}}
	}
	body, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(review["path"].(string), nil, 0o600); err != nil {
		return nil, err
	}
	turn := row{"id": review["id"].(string) + "-turn", "status": "completed", "items": []row{
		{"type": "userMessage", "id": "prompt", "content": []row{{"type": "text", "text": prompt}}},
		{"type": "agentMessage", "id": "report", "text": "Dashboard review: " + string(body)},
	}}
	review["turns"] = []row{turn}
	return turn, nil
}

func (s *Server) advance() bool {
	switch s.stage {
	case "native":
		_ = s.client.WriteJSON(row{"method": "item/tool/requestUserInput", "id": secondRequestID, "params": row{
			"threadId": ThreadID, "turnId": "dock-turn", "itemId": "select-board",
			"questions": []row{{"id": "board", "question": "Which board should retain this request?",
				"options": []row{{"label": "Global Board"}, {"label": "Project Board"}}}},
		}})
	case "tool-accepted":
		s.item(row{"id": "dock-handoff", "type": "agentMessage", "text": "[[dashboard:needs-input]]\n" + FallbackQuestion})
		s.finish("fallback")
	case "follow-up":
		s.stage = "active"
		s.notify("turn/started", row{"turn": s.turns[len(s.turns)-1]})
		s.userItem("dock-answer", "[[dashboard:input-resolved:fallback-dock-turn]]\nDesktop 2 is assigned.")
		s.item(row{"id": "board-question", "type": "agentMessage", "text": "[[dashboard:input-request:boards]]\n" + ActiveQuestion})
	case "answered":
		s.stage = "cancel"
		s.item(row{"id": "screenshot-question", "type": "agentMessage", "text": "[[dashboard:input-request:screenshot]]\n" + CancelQuestion})
	default:
		return false
	}
	return true
}

func (s *Server) thread(includeTurns bool) row {
	status := row{"type": "idle"}
	if s.stage == "native" {
		status = row{"type": "active", "activeFlags": []string{"waitingOnUserInput"}}
	} else if len(s.turns) > 0 && s.turns[len(s.turns)-1]["status"] == "inProgress" {
		status = row{"type": "active"}
	}
	thread := row{"id": ThreadID, "cwd": s.cwd, "status": status}
	if includeTurns {
		thread["turns"] = s.turns
	}
	return thread
}

func (s *Server) requestNative() {
	s.requestNo++
	s.nativeID = fmt.Sprintf("dock-input-%d", s.requestNo)
	_ = s.client.WriteJSON(row{"method": "item/tool/requestUserInput", "id": s.nativeID, "params": row{
		"threadId": ThreadID, "turnId": "dock-turn", "itemId": "select-desktop",
		"questions": []row{{"id": "desktop", "question": NativeQuestion, "options": []row{{"label": "Desktop 1"}, {"label": "Desktop 2"}}}},
	}})
}

func (s *Server) notify(method string, params row) {
	params["threadId"] = ThreadID
	_ = s.client.WriteJSON(row{"method": method, "params": params})
}

func (s *Server) startTurn(id, stage string) row {
	s.stage = stage
	turn := row{"id": id, "status": "inProgress", "items": []row{}}
	s.turns = append(s.turns, turn)
	if stage != "follow-up" {
		s.notify("turn/started", row{"turn": turn})
	}
	return turn
}

func (s *Server) finish(stage string) {
	s.stage = stage
	turn := s.turns[len(s.turns)-1]
	turn["status"] = "completed"
	s.notify("turn/completed", row{"turn": row{"id": turn["id"], "status": "completed"}})
}

func (s *Server) item(item row) {
	turn := s.turns[len(s.turns)-1]
	turn["items"] = append(turn["items"].([]row), item)
	s.notify("item/completed", row{"turnId": turn["id"], "item": item})
}

func (s *Server) userItem(id, text string) {
	s.item(row{"id": id, "type": "userMessage", "content": []row{{"type": "text", "text": text}}})
}
