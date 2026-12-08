package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type ServerOptions struct {
	DataDir    string
	Executable string
	Codex      string
	Claude     string
}

type Runtime struct {
	Version           string `json:"version"`
	DataDir           string `json:"dataDir"`
	WorkspacePath     string `json:"workspacePath"`
	CodexSocket       string `json:"codexSocket"`
	CodexDaemonSocket string `json:"codexDaemonSocket,omitempty"`
	Codex             string `json:"codex"`
	Claude            string `json:"claude"`
}

func SocketDirectory(dataDir string) (string, error) {
	if len(filepath.Join(dataDir, "runner.sock")) < 100 {
		return dataDir, nil
	}
	path := fmt.Sprintf("/tmp/agent-dashboard-%d-%s", os.Getuid(), revisionOf([]byte(dataDir))[:20])
	if err := os.Mkdir(path, 0o700); err != nil && !os.IsExist(err) {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if stat, valid := info.Sys().(*syscall.Stat_t); !valid || int(stat.Uid) != os.Getuid() || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return "", errors.New("the runner socket directory is unavailable")
	}
	return path, nil
}

func Serve(ctx context.Context, options ServerOptions) error {
	if err := os.MkdirAll(options.DataDir, 0o700); err != nil {
		return err
	}
	dataDir, err := canonicalDirectory(options.DataDir)
	if err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dataDir, "runner.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("an Agent Dashboard runner is already using this data directory")
	}
	socketDir, err := SocketDirectory(dataDir)
	if err != nil {
		return err
	}
	store, err := OpenStore(dataDir)
	if err != nil {
		return err
	}
	defer store.Close()
	path := filepath.Join(socketDir, "runner.sock")
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return errors.New("the runner socket path is occupied")
		}
		if err = os.Remove(path); err != nil {
			return err
		}
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	runtime := Runtime{Version: Version, DataDir: dataDir, WorkspacePath: filepath.Join(dataDir, workspaceName),
		CodexSocket: filepath.Join(socketDir, "codex.sock"), CodexDaemonSocket: codexDaemonSocket(),
		Codex: defaultExecutable(CodexAgent, options.Codex), Claude: defaultExecutable(ClaudeAgent, options.Claude)}
	engine := NewEngine(store, ProviderConfig{DataDir: dataDir, SocketDir: socketDir, Codex: runtime.Codex, Claude: runtime.Claude})
	api := &localAPI{engine: engine, runtime: runtime, executable: options.Executable, stop: cancel}
	server := &http.Server{Handler: api, ReadHeaderTimeout: 3 * time.Second, IdleTimeout: 12 * time.Second, MaxHeaderBytes: 8192}
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		engine.Loop(ctx)
	}()
	go func() {
		<-ctx.Done()
		shutdown, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_ = server.Shutdown(shutdown)
	}()
	err = server.Serve(listener)
	cancel()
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
	Action                string   `json:"action"`
	ProjectID             string   `json:"projectId"`
	TaskID                string   `json:"taskId"`
	TaskKey               string   `json:"taskKey"`
	TargetKey             string   `json:"targetKey"`
	Path                  string   `json:"path"`
	Agent                 string   `json:"agent"`
	Title                 string   `json:"title"`
	SessionID             string   `json:"sessionId"`
	Replace               bool     `json:"replace"`
	Revision              string   `json:"revision"`
	Branch                string   `json:"branch"`
	Settings              Settings `json:"settings"`
	Reply                 Reply    `json:"reply"`
	RepairID              string   `json:"repairId"`
	CodexApprovalReviewer string   `json:"codexApprovalReviewer"`
	RefreshCost           bool     `json:"refreshCost"`
	Instructions          string   `json:"instructions"`

	Capture *chatTaskRequest `json:"capture,omitempty"`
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
		revision, err := e.store.Publish(ctx, in.ProjectID, in.Revision)
		e.Signal()
		return revision, err
	case "queueTask":
		task, err := e.store.QueueTask(ctx, in.ProjectID, in.TaskID, in.Revision)
		if err == nil {
			e.Signal()
		}
		return task, err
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
	case "resetBudget":
		return nil, e.resetTokenBudget(ctx)
	case "planning":
		return e.Planning(ctx, in.ProjectID, in.Agent, in.SessionID, in.Instructions, in.Replace)
	case "planningChoices":
		return e.SessionsForPlanning(ctx, in.ProjectID, in.Path)
	case "details":
		return e.Details(ctx, in.TaskKey, in.RefreshCost)
	case "watchCodex":
		return nil, e.watchCodex(ctx, in.TaskKey)
	case "reply":
		return nil, e.Reply(ctx, in.TaskKey, in.Reply)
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
