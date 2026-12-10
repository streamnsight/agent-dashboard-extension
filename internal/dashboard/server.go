// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"agentdashboard/internal/runnerplatform"
)

type ServerOptions struct {
	DataDir         string
	Executable      string
	Codex           string
	Claude          string
	ReplaceIdentity string
	ReplaceVersion  string
}

type Runtime struct {
	Version           string `json:"version"`
	PID               int    `json:"pid"`
	DataDir           string `json:"dataDir"`
	WorkspacePath     string `json:"workspacePath"`
	CodexSocket       string `json:"codexSocket"`
	CodexDaemonSocket string `json:"codexDaemonSocket,omitempty"`
	Codex             string `json:"codex"`
	Claude            string `json:"claude"`
}

func Serve(ctx context.Context, options ServerOptions) error {
	if err := os.MkdirAll(options.DataDir, 0o700); err != nil {
		return err
	}
	dataDir, err := canonicalDirectory(options.DataDir)
	if err != nil {
		return err
	}
	socketDir, err := runnerplatform.SocketDirectory(dataDir)
	if err != nil {
		return err
	}
	lock, err := lockRunnerForServe(ctx, dataDir, socketDir, options)
	if err != nil {
		return err
	}
	defer lock.Close()
	store, err := OpenStore(dataDir)
	if err != nil {
		return err
	}
	defer store.Close()
	listener, closeEndpoint, err := runnerplatform.ListenRunner(dataDir, socketDir)
	if err != nil {
		return err
	}
	defer closeEndpoint()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	runtime := Runtime{Version: Version, PID: os.Getpid(), DataDir: dataDir, WorkspacePath: filepath.Join(dataDir, workspaceName),
		CodexSocket: filepath.Join(socketDir, "codex.sock"), CodexDaemonSocket: codexDaemonSocket(),
		Codex: runnerplatform.Executable(CodexAgent, options.Codex), Claude: runnerplatform.Executable(ClaudeAgent, options.Claude)}
	engine := NewEngine(store, ProviderConfig{DataDir: dataDir, SocketDir: socketDir, Codex: runtime.Codex, Claude: runtime.Claude})
	engine.executable = options.Executable
	api := &localAPI{engine: engine, runtime: runtime, executable: options.Executable, stop: cancel}
	server := &http.Server{Handler: api, ReadHeaderTimeout: 3 * time.Second, IdleTimeout: 12 * time.Second, MaxHeaderBytes: 8192}
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		engine.Loop(ctx)
	}()
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdown, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
	}()
	err = server.Serve(listener)
	cancel()
	<-shutdownDone
	<-loopDone
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

type localAPI struct {
	engine     *Engine
	runtime    Runtime
	executable string
	stop       func()
}

type apiRequest struct {
	Action                string               `json:"action"`
	Paused                *bool                `json:"paused"`
	ProjectID             string               `json:"projectId"`
	TaskID                string               `json:"taskId"`
	TaskKey               string               `json:"taskKey"`
	TargetKey             string               `json:"targetKey"`
	Path                  string               `json:"path"`
	Agent                 string               `json:"agent"`
	Title                 string               `json:"title"`
	SessionID             string               `json:"sessionId"`
	AssignmentID          string               `json:"assignmentId"`
	Replace               bool                 `json:"replace"`
	Revision              string               `json:"revision"`
	Start                 bool                 `json:"start"`
	Branch                string               `json:"branch"`
	Settings              Settings             `json:"settings"`
	Reply                 Reply                `json:"reply"`
	RepairID              string               `json:"repairId"`
	CodexApprovalReviewer string               `json:"codexApprovalReviewer"`
	RefreshCost           bool                 `json:"refreshCost"`
	Instructions          string               `json:"instructions"`
	Capture               *chatTaskRequest     `json:"capture,omitempty"`
	Review                *projectReviewReport `json:"review,omitempty"`
	reviewPolicyUpdate
	acceptance
}

func (api *localAPI) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if req.URL.Path != "/rpc" || req.Method != http.MethodPost {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "unknown runner endpoint"})
		return
	}
	var input apiRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&input); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid runner request"})
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 50*time.Second)
	defer cancel()
	result, err := api.invoke(ctx, input)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(result)
	if input.Action == "stop" {
		go api.stop()
	}
}

func (api *localAPI) invoke(ctx context.Context, in apiRequest) (any, error) {
	e := api.engine
	switch in.Action {
	case "health", "stop":
		return api.runtime, nil
	case "board":
		return e.Board(ctx, in.ProjectID)
	case "register":
		return e.store.Register(ctx, in.Path, in.Agent)
	case "completeProject":
		return e.SetProjectCompleted(ctx, in.ProjectID, true)
	case "restoreProject":
		return e.SetProjectCompleted(ctx, in.ProjectID, false)
	case "projectRunState":
		if in.Paused == nil {
			return nil, errors.New("choose Run or Pause for this project")
		}
		return nil, e.SetProjectPaused(ctx, in.ProjectID, *in.Paused)
	case "projectSettings":
		err := e.store.ConfigureProject(ctx, in.ProjectID, in.Agent, in.Branch)
		e.Signal()
		return nil, err
	case "projectCodexApprovals":
		return nil, e.store.ConfigureCodexReviewer(ctx, in.ProjectID, in.CodexApprovalReviewer)
	case "resolveProject":
		state, err := e.store.Read(ctx)
		if err != nil {
			return nil, err
		}
		return resolveProject(ctx, state, in.Path), nil
	case "preview":
		return e.store.Preview(ctx, in.ProjectID)
	case "publish":
		revision, err := e.store.Publish(ctx, in.ProjectID, in.Revision, in.Start)
		if err == nil {
			e.Signal()
		}
		return revision, err
	case "queueTask":
		task, err := e.store.QueueTask(ctx, in.ProjectID, in.TaskID, in.Revision)
		if err == nil {
			e.Signal()
		}
		return task, err
	case "claimAssignment":
		return e.claimAssignment(ctx, in.Path, in.SessionID, in.AssignmentID, in.TaskID)
	case "submitProjectReview":
		return e.submitProjectReview(ctx, in.Path, in.SessionID, in.AssignmentID, in.TaskID, in.Review)
	case "chatIntake":
		if in.Capture == nil {
			return e.chatStatus(ctx, in.Path, in.SessionID)
		}
		installed, err := os.Stat(filepath.Join(e.store.dataDir, "skills", "agent-dashboard-intake", "SKILL.md"))
		if err != nil || !installed.Mode().IsRegular() {
			return nil, errors.New("enable Codex Chat Intake in Agent Dashboard before capturing requests")
		}
		result, changed, err := e.store.captureChatTask(ctx, in.Path, in.SessionID, *in.Capture)
		if err == nil && changed {
			e.Signal()
		}
		return result, err
	case "settings":
		return nil, e.Settings(ctx, in.Settings)
	case "reviewPolicy":
		return nil, e.syncReviewPolicy(ctx, in.reviewPolicyUpdate)
	case "resetBudget":
		return nil, e.resetTokenBudget(ctx)
	case "planning":
		return e.Planning(ctx, in.ProjectID, in.Agent, in.SessionID, in.Instructions, in.Replace)
	case "codexPlanningSession":
		return e.codexPlanningSession(ctx, in.ProjectID, in.SessionID)
	case "planningChoices":
		return e.SessionsForPlanning(ctx, in.ProjectID, in.Path)
	case "details":
		return e.Details(ctx, in.TaskKey, in.RefreshCost)
	case "watchCodex":
		return e.watchCodex(ctx, in.TaskKey, in.SessionID)
	case "reply":
		if in.SessionID != "" {
			return nil, e.replyToReviewer(ctx, in.TaskKey, in.SessionID, in.Reply)
		}
		return nil, e.Reply(ctx, in.TaskKey, in.Reply)
	case "reviewDraft":
		return nil, e.saveReviewDraft(ctx, in.TaskKey, in.RunID, in.Handoff)
	case "accept":
		err := e.accept(ctx, in.TaskKey, in.acceptance)
		var repair *approvalRepairRequested
		if errors.As(err, &repair) {
			return repair, nil
		}
		return nil, err
	case "reviewedPatch":
		return e.reviewedPatch(ctx, in.TaskKey, in.ResultID)
	case "prepareResult":
		return e.prepareImportedResult(ctx, in.TaskKey, in.RunID)
	case "prepareRepair":
		return e.prepareApprovalRepair(ctx, in.TaskKey, in.RepairID)
	case "recordCompleted":
		return nil, e.RecordCompleted(ctx, in.TaskKey, in.Revision, in.Commit, in.Deliverable)
	case "retry":
		return nil, e.Retry(ctx, in.TaskKey)
	case "changes":
		return e.Changes(ctx, in.TaskKey)
	case "originalFile":
		run, err := e.Worktree(ctx, in.TaskKey)
		if err != nil {
			return nil, err
		}
		return originalFile(ctx, run, in.Path)
	case "link":
		return nil, e.LinkImported(ctx, in.TaskKey, in.TargetKey)
	case "rename":
		return nil, e.RenameImported(ctx, in.TaskKey, in.Title)
	case "discoveryConfig":
		return DiscoveryConfig(api.executable, api.runtime.DataDir), nil
	default:
		return nil, errors.New("unknown Agent Dashboard action")
	}
}
