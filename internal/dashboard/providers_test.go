package dashboard

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCodexWebSocketKeepsRequestOnOwningConnection(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "dashboard-protocol-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	socket := filepath.Join(root, "codex.sock")
	listener, err := net.Listen("unix", socket)
	must(t, err)
	defer listener.Close()
	answered := make(chan string, 1)
	turns := make(chan string, 4)
	resumed := make(chan string, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		upgrader := websocket.Upgrader{}
		client, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer client.Close()
		for {
			var message rpcMessage
			if client.ReadJSON(&message) != nil {
				return
			}
			if len(message.ID) == 0 {
				continue
			}
			var result any = map[string]any{}
			switch message.Method {
			case "account/read":
				result = map[string]any{"account": map[string]string{"type": "chatgpt"}}
			case "account/rateLimits/read":
				result = map[string]any{"ordinaryUsageAllowed": true, "rateLimits": map[string]any{"primary": map[string]int{"usedPercent": 10}}}
			case "thread/start", "thread/read":
				result = map[string]any{"thread": map[string]any{"id": "exact-thread", "cwd": root, "status": map[string]string{"type": "active"}}}
			case "thread/resume":
				resumed <- eventThread(message.Params)
			case "turn/start":
				turns <- eventThread(message.Params)
			case "":
				var response struct{ Decision string }
				_ = json.Unmarshal(message.Result, &response)
				answered <- response.Decision
				continue
			}
			if client.WriteJSON(map[string]any{"id": message.ID, "result": result}) != nil {
				return
			}
			if message.Method == "turn/start" {
				_ = client.WriteJSON(map[string]any{"id": "fixture-request", "method": "item/commandExecution/requestApproval", "params": map[string]string{
					"threadId": "exact-thread", "command": "go test ./..."}})
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	provider := &Codex{socket: socket, version: "fixture", events: map[string]*codexEvents{}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer func() {
		if provider.client != nil {
			_ = provider.client.conn.Close()
		}
	}()
	var session Session
	must(t, provider.Start(ctx, Launch{Directory: root, Title: "Fixture", Prompt: "Run the fixture"}, func(started Session) error {
		session = started
		return nil
	}))
	waitFor(t, turns, "exact-thread")
	if session.ID != "exact-thread" || !session.Owned {
		t.Fatalf("wrong bound session: %+v", session)
	}
	var details SessionDetails
	for i := 0; i < 20; i++ {
		details, err = provider.Details(ctx, session)
		must(t, err)
		if len(details.Requests) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(details.Requests) != 1 || details.Requests[0].Text != "go test ./..." {
		t.Fatalf("missing the exact request: %+v", details.Requests)
	}
	must(t, provider.Reply(ctx, session, Reply{RequestID: details.Requests[0].ID, Decision: "accept"}))
	waitFor(t, answered, "accept")
	must(t, provider.Reply(ctx, session, Reply{Text: "Continue the fixture"}))
	waitFor(t, resumed, "exact-thread")
	waitFor(t, turns, "exact-thread")
}

func TestProviderSubscriptionAndClaudeInventory(t *testing.T) {
	var credits, exhausted, available codexQuota
	must(t, json.Unmarshal([]byte(`{"rateLimits":{"credits":{"hasCredits":true}}}`), &credits))
	must(t, json.Unmarshal([]byte(`{"rateLimits":{"secondary":{"usedPercent":100}}}`), &exhausted))
	must(t, json.Unmarshal([]byte(`{"ordinaryUsageAllowed":true,"rateLimits":{"primary":{"usedPercent":12}}}`), &available))
	if credits.holdReason() == "" || exhausted.holdReason() == "" || available.holdReason() != "" {
		t.Fatal("unexpected included usage verification")
	}
	var row claudeSession
	must(t, json.Unmarshal([]byte(`{"id":"short-id","sessionId":"full-native-id","cwd":"/repo","kind":"background","name":"Run task","state":"blocked","waitingFor":"permission prompt"}`), &row))
	session := row.session()
	if session.ID != "full-native-id" || session.Token != "short-id" || session.Status != SessionWaiting || session.Reason != "permission prompt" {
		t.Fatalf("incorrect Claude Agent View session: %+v", session)
	}
}

func eventThread(params json.RawMessage) string {
	var payload struct {
		ThreadID string `json:"threadId"`
	}
	_ = json.Unmarshal(params, &payload)
	return payload.ThreadID
}

func waitFor(t *testing.T, ch <-chan string, expected string) {
	t.Helper()
	select {
	case value := <-ch:
		if value != expected {
			t.Fatalf("got %q, expected %q", value, expected)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %q", expected)
	}
}
