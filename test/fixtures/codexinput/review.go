// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package codexinput

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// ReviewServer exposes controllable turns so tests can stop the runner between
// native events, Git updates, and card transitions.
type ReviewServer struct {
	mu      sync.Mutex
	threads map[string]*reviewThread
}

type reviewThread struct {
	ID        string `json:"id"`
	CWD       string `json:"cwd"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	UpdatedAt int64  `json:"updatedAt"`
	Status    row    `json:"status"`
	Turns     []row  `json:"turns"`
	question  string
	requestID string
	clients   map[*websocket.Conn]bool
}

func (s *ReviewServer) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodPost && req.URL.Path == "/turn" {
		s.controlTurn(w, req)
		return
	}
	conn, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
	if err != nil {
		return
	}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, thread := range s.threads {
			delete(thread.clients, conn)
		}
		_ = conn.Close()
	}()
	for {
		var rpc struct {
			ID     json.RawMessage
			Method string
			Params struct {
				ThreadID, CWD, Name string
				IncludeTurns        bool
				Input               []row
			}
			Result struct {
				Answers map[string]struct{ Answers []string }
			}
		}
		if conn.ReadJSON(&rpc) != nil {
			return
		}
		s.mu.Lock()
		thread := s.threads[rpc.Params.ThreadID]
		result := row{}
		switch rpc.Method {
		case "account/read":
			result["account"] = row{"type": "chatgpt"}
		case "account/rateLimits/read":
			result["ordinaryUsageAllowed"] = true
			result["rateLimits"] = row{"primary": row{"usedPercent": 5}}
		case "config/read":
			result["config"] = row{"approvals_reviewer": "auto_review"}
		case "thread/start":
			if s.threads == nil {
				s.threads = make(map[string]*reviewThread)
			}
			id := fmt.Sprintf("fixture-%d", len(s.threads)+1)
			thread = &reviewThread{ID: id, CWD: rpc.Params.CWD, clients: map[*websocket.Conn]bool{conn: true}, Status: row{"type": "idle"},
				Path: filepath.Join(filepath.Dir(rpc.Params.CWD), "rollout-"+id+".jsonl")}
			_ = os.WriteFile(thread.Path, nil, 0o600)
			s.threads[id], result["thread"] = thread, thread
		case "thread/name/set":
			thread.Name = rpc.Params.Name
		case "thread/list":
			var summaries []reviewThread
			for _, item := range s.threads {
				copy := *item
				copy.Turns = nil
				summaries = append(summaries, copy)
			}
			result["data"] = summaries
		case "thread/read", "thread/resume":
			if thread != nil {
				if rpc.Method == "thread/resume" {
					thread.clients[conn] = true
					thread.requestInput(conn)
				}
				copy := *thread
				if !rpc.Params.IncludeTurns {
					copy.Turns = nil
				}
				result["thread"] = copy
			}
		case "turn/start":
			thread.clients[conn] = true
			id := fmt.Sprintf("%s-turn-%d", thread.ID, len(thread.Turns)+1)
			turn := row{"id": id, "status": "inProgress", "items": []row{
				{"type": "userMessage", "id": id + "-user", "content": rpc.Params.Input},
			}}
			thread.Status, thread.UpdatedAt = row{"type": "active"}, time.Now().Unix()
			thread.Turns = append(thread.Turns, turn)
			result["turn"] = turn
		case "":
			for _, item := range s.threads {
				answers := rpc.Result.Answers["resolution"].Answers
				if item.question != "" && string(rpc.ID) == fmt.Sprintf("%q", item.requestID) && len(answers) == 1 && answers[0] == "Use the proposed result" {
					item.question, item.Status = "", row{"type": "active"}
					item.notify(row{"method": "serverRequest/resolved", "params": row{"requestId": item.requestID, "threadId": item.ID}})
				}
			}
		}
		if len(rpc.ID) != 0 && rpc.Method != "" {
			err = conn.WriteJSON(row{"id": rpc.ID, "result": result})
		}
		s.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (s *ReviewServer) controlTurn(w http.ResponseWriter, req *http.Request) {
	var control struct{ Thread, Question, Finish string }
	if err := json.NewDecoder(req.Body).Decode(&control); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	thread := s.threads[control.Thread]
	if thread == nil || len(thread.Turns) == 0 {
		http.Error(w, "the fixture thread has no turn", http.StatusConflict)
		return
	}
	turn := thread.Turns[len(thread.Turns)-1]
	switch {
	case control.Question != "":
		thread.question, thread.requestID = control.Question, turn["id"].(string)+"-question"
		thread.Status = row{"type": "active", "activeFlags": []string{"waitingOnUserInput"}}
		for client := range thread.clients {
			thread.requestInput(client)
		}
	case control.Finish != "":
		if thread.question != "" || turn["status"] != "inProgress" {
			http.Error(w, "finish the pending native request first", http.StatusConflict)
			return
		}
		turn["items"] = append(turn["items"].([]row), row{"type": "agentMessage", "id": "result", "text": control.Finish})
		turn["status"], thread.Status, thread.UpdatedAt = "completed", row{"type": "idle"}, time.Now().Unix()
		thread.notify(row{"method": "turn/completed", "params": row{"threadId": thread.ID, "turn": turn}})
	}
	_ = json.NewEncoder(w).Encode(thread.Turns)
}

func (t *reviewThread) notify(message row) {
	for client := range t.clients {
		_ = client.WriteJSON(message)
	}
}

func (t *reviewThread) requestInput(client *websocket.Conn) {
	if t.question != "" {
		_ = client.WriteJSON(row{"method": "item/tool/requestUserInput", "id": t.requestID, "params": row{
			"threadId": t.ID, "turnId": t.Turns[len(t.Turns)-1]["id"], "itemId": "choose-resolution",
			"questions": []row{{"id": "resolution", "question": t.question,
				"options": []row{{"label": "Use the proposed result"}, {"label": "Keep discussing"}}}},
		}})
	}
}
