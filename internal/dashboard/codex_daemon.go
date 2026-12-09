// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"agentdashboard/internal/runnerplatform"
)

func codexDaemonSocket() string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = filepath.Join(userHome, ".codex")
	}
	socket, _ := filepath.Abs(filepath.Join(home, "app-server-control", "app-server-control.sock"))
	return socket
}

func (c *Codex) connectDaemon(ctx context.Context) (*rpcSocket, error) {
	socket := codexDaemonSocket()
	if socket == "" {
		return nil, errors.New("the local Codex daemon socket is unavailable")
	}
	// Codex on macOS can publish a symlink to a shorter Unix socket path.
	path, err := filepath.EvalSymlinks(socket)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !runnerplatform.OwnedSocket(path, info) {
		return nil, errors.New("the local Codex daemon socket is unavailable")
	}
	if managed, err := os.Stat(c.socket); err == nil && os.SameFile(info, managed) {
		return nil, errors.New("the local Codex daemon socket belongs to the dashboard runner")
	}
	client, err := dialRPC(ctx, path, nil)
	if err != nil {
		return nil, err
	}
	if err := initializeCodexRPC(ctx, client, "agent_dashboard_observer"); err != nil {
		_ = client.conn.Close()
		return nil, err
	}
	return client, nil
}

func (c *Codex) daemonInventory(ctx context.Context, tracked map[string]Session) []Session {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	client, err := c.connectDaemon(ctx)
	if err != nil {
		return nil
	}
	defer client.conn.Close()

	var loaded struct {
		Data []string `json:"data"`
	}
	if err := client.call(ctx, "thread/loaded/list", struct{}{}, &loaded); err != nil {
		return nil
	}
	var sessions []Session
	for _, id := range loaded.Data {
		if ctx.Err() != nil {
			break
		}
		if id == "" || tracked[id].Owned {
			continue
		}
		var result struct {
			Thread codexThread `json:"thread"`
		}
		if err := client.call(ctx, "thread/read", map[string]any{"threadId": id, "includeTurns": false}, &result); err != nil {
			continue
		}
		if result.Thread.ID != id || result.Thread.Status.Type == "notLoaded" {
			continue
		}
		var source struct {
			Subagent json.RawMessage `json:"subAgent"`
		}
		_ = json.Unmarshal(result.Thread.Source, &source)
		if len(source.Subagent) != 0 {
			continue
		}
		session := c.threadSession(result.Thread, tracked[id])
		session.Launcher = codexDaemonLauncher
		sessions = append(sessions, session)
	}
	return sessions
}
