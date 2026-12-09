// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type rpcMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (r *rpcError) Error() string { return bounded(r.Message, 900) }

type rpcSocket struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  atomic.Uint64
	pending map[string]chan rpcMessage
	done    chan struct{}
	onEvent func(*rpcSocket, rpcMessage)
}

func dialCodexSocket(ctx context.Context, socket string) (*websocket.Conn, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second, NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	conn, response, err := dialer.DialContext(ctx, "ws://localhost/", nil)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return nil, err
	}
	conn.SetReadLimit(32 << 20)
	return conn, nil
}

func dialRPC(ctx context.Context, socket string, onEvent func(*rpcSocket, rpcMessage)) (*rpcSocket, error) {
	conn, err := dialCodexSocket(ctx, socket)
	if err != nil {
		return nil, err
	}
	r := &rpcSocket{conn: conn, pending: make(map[string]chan rpcMessage), done: make(chan struct{}), onEvent: onEvent}
	go r.read()
	return r, nil
}

func (r *rpcSocket) read() {
	defer close(r.done)
	defer r.conn.Close()
	for {
		var message rpcMessage
		if err := r.conn.ReadJSON(&message); err != nil {
			return
		}
		if message.Method != "" {
			if r.onEvent != nil {
				r.onEvent(r, message)
			}
			continue
		}
		key := string(message.ID)
		r.mu.Lock()
		waiting := r.pending[key]
		delete(r.pending, key)
		r.mu.Unlock()
		if waiting != nil {
			waiting <- message
		}
	}
}

func (r *rpcSocket) closed() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (r *rpcSocket) send(value any) error {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if err := r.conn.SetWriteDeadline(time.Now().Add(6 * time.Second)); err != nil {
		return err
	}
	return r.conn.WriteJSON(value)
}

func (r *rpcSocket) call(ctx context.Context, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	id := fmt.Sprint(r.nextID.Add(1))
	response := make(chan rpcMessage, 1)
	r.mu.Lock()
	r.pending[id] = response
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.pending, id)
		r.mu.Unlock()
	}()
	request := map[string]any{"id": json.RawMessage(id), "method": method}
	if params != nil {
		request["params"] = params
	}
	if err := r.send(request); err != nil {
		return err
	}
	select {
	case reply := <-response:
		if reply.Error != nil {
			return reply.Error
		}
		if result != nil {
			return json.Unmarshal(reply.Result, result)
		}
		return nil
	case <-r.done:
		return errors.New("Codex App Server disconnected")
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", method, ctx.Err())
	}
}
