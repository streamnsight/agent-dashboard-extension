// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"agentdashboard/internal/runnerplatform"
)

func lockRunnerForServe(ctx context.Context, directory, socketDir string, options ServerOptions) (*os.File, error) {
	// Hold the startup lock across shutdown and acquisition of the normal server
	// lock. The OS releases both locks if their owner exits during the handoff.
	startup, err := runnerplatform.LockRunnerStartup(directory)
	if err != nil {
		return nil, err
	}
	defer startup.Close()
	if options.ReplaceIdentity == "" {
		return runnerplatform.LockRunner(directory)
	}
	if err := stopRunnerForUpgrade(ctx, directory, socketDir, options); err != nil {
		return nil, fmt.Errorf("stop the previous runner for upgrade: %w", err)
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		lock, err := runnerplatform.LockRunner(directory)
		if !errors.Is(err, runnerplatform.ErrRunnerRunning) {
			return lock, err
		}
		select {
		case <-ticker.C:
		case <-wait.Done():
			return nil, errors.New("the previous runner did not finish shutting down in time")
		}
	}
}

func stopRunnerForUpgrade(ctx context.Context, directory, socketDir string, options ServerOptions) error {
	// Check identity and stop on the same connection. In particular, an older
	// runner's stop RPC has no precondition and a Unix socket path can be reused.
	var dialed atomic.Bool
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		if !dialed.CompareAndSwap(false, true) {
			return nil, errors.New("the previous runner connection closed")
		}
		return runnerplatform.DialRunner(ctx, directory)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	var response bytes.Buffer
	if err := postLocalRunner(ctx, client, apiRequest{Action: "health"}, &response); err != nil {
		return err
	}
	var current Runtime
	if err := json.Unmarshal(response.Bytes(), &current); err != nil {
		return err
	}
	identity := fmt.Sprintf("pid:%d", current.PID)
	if current.PID == 0 {
		var err error
		identity, err = runnerplatform.LegacySocketIdentity(filepath.Join(socketDir, "runner.sock"))
		if err != nil {
			return err
		}
	}
	if identity != options.ReplaceIdentity || current.Version != options.ReplaceVersion || !sameDirectory(directory, current.DataDir) {
		return errors.New("the running process changed before shutdown")
	}
	return postLocalRunner(ctx, client, apiRequest{Action: "stop"}, io.Discard)
}
