// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCodexRecoversDanglingSocketAndDispatchesWithOriginalPlanningChat(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Codex publishes a short socket alias on Unix")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	store, root := testStore(t)
	project := registerTestProject(t, store, filepath.Join(root, "project repo"), CodexAgent)
	profile := filepath.Join(root, "codex-profile")
	t.Setenv("CODEX_HOME", profile)
	must(t, os.Mkdir(profile, 0o700))
	const config = "model = \"saved-model\"\n"
	configFile := filepath.Join(profile, "config.toml")
	write(t, configFile, config)

	dir, err := socketTestTemp("ade45-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket, backend := filepath.Join(dir, "codex.sock"), filepath.Join(dir, "server.sock")
	listener, err := net.Listen("unix", backend)
	must(t, err)
	fixture := &projectAgentFixture{socketDir: dir, threads: map[string]*codexThread{}}
	server := &http.Server{Handler: http.HandlerFunc(fixture.serve)}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	must(t, os.Symlink(backend, socket))

	engine := fixture.engine(t, store)
	codex := engine.providers[CodexAgent].(*Codex)
	codex.binary = filepath.Join(dir, "fixture-codex")
	t.Setenv("ADE45_FIXTURE_BACKEND", backend)
	must(t, os.WriteFile(codex.binary, []byte(`#!/bin/sh
set -eu
[ "$1" = app-server ] && [ "$2" = --listen ]
socket=${3#unix://}
[ ! -L "$socket" ]
ln -s "$ADE45_FIXTURE_BACKEND" "$socket"
`), 0o700))
	planning, err := engine.Planning(ctx, project.ID, CodexAgent, "", "", false)
	must(t, err)
	if target, err := os.Readlink(socket); err != nil || target != backend {
		t.Fatalf("the live endpoint changed: %q, %v", target, err)
	}
	original := codex.client
	must(t, original.conn.Close())
	<-original.done
	must(t, os.Remove(socket))
	parent, err := filepath.EvalSymlinks(dir)
	must(t, err)
	tmp, err := filepath.EvalSymlinks("/tmp")
	must(t, err)
	hash := sha256.Sum256([]byte(filepath.Join(parent, "codex.sock")))
	short := filepath.Join(tmp, fmt.Sprintf("codex-daemon-%d", os.Geteuid()), fmt.Sprintf("%x", hash))
	must(t, os.Symlink(short, socket))

	reopened, err := engine.codexPlanningSession(ctx, project.ID, planning.ID)
	must(t, err)
	if reopened == nil || reopened.ID != planning.ID || reopened.CWD != project.Path || codex.client == original {
		t.Fatalf("the runner did not reconnect to the original Planning Chat: %+v", reopened)
	}
	if target, err := os.Readlink(socket); err != nil || target != backend {
		t.Fatalf("the runner did not recreate the endpoint: %q, %v", target, err)
	}
	if data, err := os.ReadFile(configFile); err != nil || string(data) != config {
		t.Fatalf("recovery changed Codex settings: %v", err)
	}

	must(t, engine.Settings(ctx, Settings{MaxConcurrent: 2, DispatchEnabled: true}))
	saveCoordinationPlan(t, engine.store, project, "APP-01")
	runCycle(t, engine)
	state := readState(t, store)
	turn := state.Projects[project.ID].coordinationTurn()
	if turn == nil || turn.NativeID == "" || len(fixture.prompts(planning.ID)) != 1 {
		t.Fatal("dispatch did not reach the original Planning Chat after recovery")
	}
	receipt, err := engine.claimAssignment(ctx, project.Path, planning.ID, turn.ID, "APP-01")
	must(t, err)
	runCycle(t, engine)
	state = readState(t, store)
	run := state.Runs[receipt.RunID]
	if run == nil || run.SessionID == "" || run.SessionID == planning.ID || state.Tasks[projectTaskKey(project.ID, "APP-01")].Status != InProgress {
		t.Fatalf("dispatch did not start a managed worker: %+v", run)
	}

	// The saved metadata can still refer to a rollout that no longer exists.
	fixture.setStatus(planning.ID, "notLoaded")
	must(t, os.Remove(filepath.Join(dir, "rollout-"+planning.ID+".jsonl")))
	missing, err := engine.codexPlanningSession(ctx, project.ID, planning.ID)
	must(t, err)
	if missing != nil || readState(t, store).Projects[project.ID].PlanningSession != planning.ID {
		t.Fatalf("an unavailable rollout should be reported without changing the pin: %+v", missing)
	}
}

func TestCodexLeavesProtectedSocketPathsInPlace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the protected path cases exercise Unix socket behavior")
	}
	dir, err := socketTestTemp("ade45-protected-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "codex.sock")
	for _, link := range []bool{false, true} {
		name := "regular file"
		if link {
			name = "unrelated dangling link"
		}
		t.Run(name, func(t *testing.T) {
			if link {
				must(t, os.Symlink(filepath.Join(dir, "missing.sock"), socket))
			} else {
				must(t, os.WriteFile(socket, []byte("keep this file"), 0o600))
			}
			defer os.Remove(socket)
			original, err := os.Lstat(socket)
			must(t, err)
			codex := &Codex{socket: socket, version: "fixture"}
			if _, err := codex.connected(context.Background()); err == nil || !strings.Contains(err.Error(), "is occupied") {
				t.Fatalf("expected a protected endpoint error, got %v", err)
			}
			current, err := os.Lstat(socket)
			must(t, err)
			if !os.SameFile(original, current) {
				t.Fatalf("recovery replaced the %s", name)
			}
		})
	}
}
