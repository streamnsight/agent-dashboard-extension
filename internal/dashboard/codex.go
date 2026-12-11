// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"agentdashboard/internal/runnerplatform"
)

type codexRequest struct {
	Request
	method  string
	id      json.RawMessage
	data    json.RawMessage
	client  *rpcSocket
	itemID  string
	turnID  string
	replied bool
}

type codexEvents struct {
	requests       map[string]codexRequest
	items          map[string]Activity
	order          []string
	status         string
	reason         string
	lastAssistant  string
	turnID         string
	client         *rpcSocket
	budgetStopTurn string
	costTurn       string

	projectStopTurn string
}

type Codex struct {
	binary     string
	socket     string
	dataDir    string
	signal     func()
	connectMu  sync.Mutex
	client     *rpcSocket
	subscribed map[string]bool // Subscriptions on client, guarded by connectMu.
	version    string
	quotaMu    sync.Mutex
	quotaAt    time.Time
	quota      codexQuota
	store      *Store
	eventsMu   sync.Mutex
	events     map[string]*codexEvents
	replyMu    sync.Mutex

	timingReadAfter map[string]time.Time // Guarded by connectMu.
}

const (
	codexDaemonLauncher     = "codex-daemon"
	codexSessionErrorReason = "Codex reported a session error"
)

func newCodex(config ProviderConfig) *Codex {
	return &Codex{binary: runnerplatform.Executable(CodexAgent, config.Codex), socket: filepath.Join(config.SocketDir, "codex.sock"),
		dataDir: config.DataDir, signal: config.Signal, events: make(map[string]*codexEvents)}
}

func codexEnvironment() []string {
	return sanitizedEnv("OPENAI_API_KEY", "CODEX_API_KEY", "OPENAI_BASE_URL", "OPENAI_ORG_ID", "OPENAI_PROJECT",
		"AZURE_OPENAI_API_KEY", "AZURE_OPENAI_ENDPOINT", "CODEX_THREAD_ID")
}

func (c *Codex) connected(ctx context.Context) (*rpcSocket, error) {
	c.connectMu.Lock()
	defer c.connectMu.Unlock()
	if c.client != nil && !c.client.closed() {
		return c.client, nil
	}
	if c.version == "" {
		output, err := command(ctx, 5*time.Second, c.binary, "", codexEnvironment(), "--version")
		if err != nil {
			return nil, errors.New("install Codex or set the Codex executable path in Settings")
		}
		c.version = strings.TrimSpace(string(output))
	}
	client, err := dialRPC(ctx, c.socket, c.event)
	if err != nil {
		probe, probeErr := net.DialTimeout("unix", c.socket, 500*time.Millisecond)
		if probeErr == nil {
			_ = probe.Close()
			return nil, fmt.Errorf("connect to the Codex App Server: %w", err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err := prepareCodexSocket(c.socket, probeErr); err != nil {
			return nil, err
		}
		if err := c.startServer(); err != nil {
			return nil, err
		}
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) && ctx.Err() == nil {
			if client, err = dialRPC(ctx, c.socket, c.event); err == nil {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(125 * time.Millisecond):
			}
		}
		if err != nil {
			return nil, errors.New("Codex App Server could not start; see logs/codex.log in Agent Dashboard's data folder")
		}
	}
	if err := initializeCodexRPC(ctx, client, "agent_dashboard"); err != nil {
		_ = client.conn.Close()
		return nil, err
	}
	c.client = client
	c.subscribed = make(map[string]bool)
	c.timingReadAfter = nil
	return client, nil
}

func prepareCodexSocket(socket string, probeErr error) error {
	info, err := os.Lstat(socket)
	if err == nil && info.Mode()&os.ModeSocket != 0 && os.Geteuid() >= 0 &&
		(!errors.Is(probeErr, syscall.ECONNREFUSED) || !runnerplatform.OwnedSocket(socket, info)) {
		return fmt.Errorf("the Codex socket path %s is occupied", socket)
	}
	if err != nil || info.Mode()&os.ModeSymlink == 0 || os.Geteuid() < 0 {
		return runnerplatform.RemoveSocket(socket)
	}
	// Codex hashes the canonical advertised path to bind a short per-user
	// socket. A crashed server can leave that exact alias behind.
	parent, err := filepath.EvalSymlinks(filepath.Dir(socket))
	if err != nil {
		return err
	}
	tmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(filepath.Join(parent, filepath.Base(socket))))
	expected := filepath.Join(tmp, fmt.Sprintf("codex-daemon-%d", os.Geteuid()), fmt.Sprintf("%x", digest))
	target, err := os.Readlink(socket)
	if err != nil {
		return err
	}
	if target == expected {
		// Recheck the alias before changing it. Codex owns the short socket
		// and its startup lock.
		current, err := os.Lstat(socket)
		if err == nil && os.SameFile(info, current) {
			short, err := os.Lstat(target)
			if errors.Is(err, os.ErrNotExist) {
				return os.Remove(socket)
			}
			if err == nil && errors.Is(probeErr, syscall.ECONNREFUSED) && runnerplatform.OwnedSocket(target, short) {
				// Let native startup validate and recover the refused endpoint
				// under its own lock.
				return nil
			}
		}
	}
	return fmt.Errorf("the Codex socket path %s is occupied", socket)
}

func (c *Codex) recordSubscription(client *rpcSocket, id string) {
	c.connectMu.Lock()
	defer c.connectMu.Unlock()
	if c.client == client {
		c.subscribed[id] = true
	}
}

func (c *Codex) restoreSubscription(ctx context.Context, client *rpcSocket, id string) error {
	c.connectMu.Lock()
	defer c.connectMu.Unlock()
	if c.client != client || c.subscribed[id] {
		return nil
	}
	// Resuming the thread lets Codex replay pending requests on this connection.
	var resumed struct {
		Thread codexThread `json:"thread"`
	}
	if err := client.call(ctx, "thread/resume", map[string]any{"threadId": id, "excludeTurns": true}, &resumed); err != nil {
		return err
	}
	if resumed.Thread.ID != id {
		return errors.New("Codex returned a different thread while restoring the subscription")
	}
	c.subscribed[id] = true
	return nil
}

func initializeCodexRPC(ctx context.Context, client *rpcSocket, name string) error {
	initialize := map[string]any{"clientInfo": map[string]string{"name": name, "title": "Agent Dashboard", "version": Version},
		"capabilities": map[string]bool{"experimentalApi": true}}
	if err := client.call(ctx, "initialize", initialize, nil); err != nil {
		return err
	}
	return client.send(map[string]string{"method": "initialized"})
}

func (c *Codex) startServer() error {
	logDir := filepath.Join(c.dataDir, "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(logDir, "codex.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := runnerplatform.Command(context.Background(), c.binary, "app-server", "--listen", "unix://"+c.socket, "-c", `model_provider="openai"`)
	cmd.Dir = c.dataDir
	cmd.Env = codexEnvironment()
	cmd.Stdout, cmd.Stderr = log, log
	runnerplatform.Detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start Codex App Server: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func (c *Codex) Check(ctx context.Context, _ string) ProviderHealth {
	client, err := c.connected(ctx)
	if err != nil {
		return ProviderHealth{Reason: err.Error()}
	}
	health := ProviderHealth{Version: c.version}
	var account struct {
		Account *struct {
			Type string `json:"type"`
		} `json:"account"`
	}
	if err := client.call(ctx, "account/read", map[string]bool{"refreshToken": false}, &account); err != nil || account.Account == nil || account.Account.Type != "chatgpt" {
		health.Reason = "Sign in to Codex with ChatGPT to use subscription dispatch"
		return health
	}
	allowCredits := false
	if c.store != nil {
		state, err := c.store.Read(ctx)
		if err != nil {
			health.Reason = "Runner usage settings could not be read"
			return health
		}
		allowCredits = state.Settings.codexWorkspaceCreditsAllowed()
	}
	c.quotaMu.Lock()
	quota, fresh := c.quota, time.Since(c.quotaAt) < 25*time.Second
	c.quotaMu.Unlock()
	if !fresh {
		var latest codexQuota
		if err := client.call(ctx, "account/rateLimits/read", nil, &latest); err == nil {
			quota = latest
			c.quotaMu.Lock()
			c.quotaAt, c.quota = time.Now(), quota
			c.quotaMu.Unlock()
		} else if !allowCredits {
			health.Reason = "Codex usage could not be verified"
			return health
		}
	}
	health.Reason = quota.holdReason(allowCredits)
	health.Ready = health.Reason == ""
	return health
}

type codexLimit struct {
	UsedPercent float64 `json:"usedPercent"`
}

type codexQuota struct {
	Allowed *bool `json:"ordinaryUsageAllowed"`
	Limit   *struct {
		Primary              *codexLimit `json:"primary"`
		Secondary            *codexLimit `json:"secondary"`
		SpendControlReached  bool        `json:"spendControlReached"`
		RateLimitReachedType string      `json:"rateLimitReachedType"`
		Credits              *struct {
			HasCredits bool `json:"hasCredits"`
			Unlimited  bool `json:"unlimited"`
		} `json:"credits"`
	} `json:"rateLimits"`
}

func (q codexQuota) holdReason(allowWorkspaceCredits bool) string {
	if q.Limit == nil {
		if allowWorkspaceCredits {
			return ""
		}
		return "Set a Runner token limit in Settings to run Codex when included usage is unknown."
	}
	if q.Limit.SpendControlReached || q.Limit.RateLimitReachedType != "" {
		return "Codex reported a usage or spending limit"
	}
	if credit := q.Limit.Credits; credit != nil && (credit.HasCredits || credit.Unlimited) {
		if allowWorkspaceCredits {
			return ""
		}
		return "You're signed in with ChatGPT. New runs may use shared workspace credits. Set a positive Runner token limit in Settings to start them."
	}
	if (q.Allowed != nil && !*q.Allowed) ||
		(q.Limit.Primary != nil && q.Limit.Primary.UsedPercent >= 100) || (q.Limit.Secondary != nil && q.Limit.Secondary.UsedPercent >= 100) {
		return "Codex subscription usage limit reached"
	}
	if !allowWorkspaceCredits && q.Allowed == nil && q.Limit.Primary == nil && q.Limit.Secondary == nil {
		return "Set a Runner token limit in Settings to run Codex when included usage is unknown."
	}
	return ""
}

type codexThread struct {
	ID         string          `json:"id"`
	Path       string          `json:"path"`
	Name       string          `json:"name"`
	Preview    string          `json:"preview"`
	CWD        string          `json:"cwd"`
	Source     json.RawMessage `json:"source"`
	Originator string          `json:"originator"`
	CreatedAt  int64           `json:"createdAt"`
	UpdatedAt  int64           `json:"updatedAt"`
	Status     struct {
		Type  string   `json:"type"`
		Flags []string `json:"activeFlags"`
	} `json:"status"`
	Turns []codexTurn `json:"turns"`
}

type codexTurn struct {
	ID          string            `json:"id"`
	Status      string            `json:"status"`
	StartedAt   int64             `json:"startedAt"`
	CompletedAt int64             `json:"completedAt"`
	Items       []json.RawMessage `json:"items"`
	Error       *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (turn codexTurn) finished() bool {
	return turn.Status == "completed" || turn.Status == "failed" || turn.Status == "interrupted"
}

type codexTimingItem struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Text     string `json:"text"`
	Status   string `json:"status"`
	ExitCode *int   `json:"exitCode"`
}

func readCodexTimingItem(raw json.RawMessage) codexTimingItem {
	var item codexTimingItem
	if json.Unmarshal(raw, &item) != nil {
		return codexTimingItem{}
	}
	return item
}

func (turn codexTurn) hasSavedWork() bool {
	return slices.ContainsFunc(turn.Items, func(raw json.RawMessage) bool {
		item := readCodexTimingItem(raw)
		switch item.Type {
		case "agentMessage", "plan":
			return strings.TrimSpace(item.Text) != ""
		case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall":
			return item.ExitCode != nil || item.Status == "completed" || item.Status == "failed"
		case "webSearch":
			return true
		}
		return false
	})
}

func (item codexTimingItem) canRequireApproval() bool {
	return item.Type == "commandExecution" || item.Type == "fileChange"
}

func (item codexTimingItem) declinedApproval() bool {
	return item.canRequireApproval() && item.Status == "declined"
}

func (saved nativeTurnTiming) hasDeclinedApproval(observed map[string]bool) bool {
	return slices.ContainsFunc(saved.items, func(raw json.RawMessage) bool {
		item := readCodexTimingItem(raw)
		return item.declinedApproval() && !observed[item.ID]
	})
}

func (saved nativeTurnTiming) pendingApprovalItem() string {
	if saved.completion != "" {
		return ""
	}
	// The live approval flag can accompany a transcript without a request ID.
	// Only a single pending command or edit identifies the item in that case.
	var pending string
	for _, raw := range saved.items {
		item := readCodexTimingItem(raw)
		if item.ID == "" || !item.canRequireApproval() || item.Status != "inProgress" || item.ExitCode != nil {
			continue
		}
		if pending != "" && pending != item.ID {
			return ""
		}
		pending = item.ID
	}
	return pending
}

func (saved nativeTurnTiming) approvalResults(first string, others []string) (executed, resolved bool) {
	if first == "" {
		return false, true
	}
	if len(saved.items) == 0 {
		return false, false
	}
	pending := map[string]bool{first: true}
	for _, item := range others {
		pending[item] = true
	}
	for _, raw := range saved.items {
		item := readCodexTimingItem(raw)
		if !pending[item.ID] || !item.canRequireApproval() {
			continue
		}
		switch {
		case item.Status == "declined":
			delete(pending, item.ID)
		case item.ExitCode != nil || item.Status == "completed" || (item.Type == "fileChange" && item.Status == "failed"):
			// A failed file change records an attempted edit.
			return true, true
		}
	}
	return false, len(pending) == 0
}

func (obs *activeTimeObservation) addSavedTurnTimes(turns []codexTurn) {
	for i, turn := range turns {
		if turn.ID == "" || (turn.StartedAt <= 0 && turn.CompletedAt <= 0 && !turn.finished() && len(turn.Items) == 0) {
			continue
		}
		if obs.savedTurns == nil {
			obs.savedTurns = &map[string]nativeTurnTiming{}
		}
		saved := (*obs.savedTurns)[turn.ID]
		if turn.StartedAt > 0 {
			saved.Start = turn.StartedAt * 1000
		}
		if turn.CompletedAt > 0 {
			saved.End = turn.CompletedAt * 1000
		}
		if turn.finished() {
			saved.completion = turn.Status
			saved.hasWork = saved.hasWork || turn.Status == "completed" || turn.hasSavedWork()
		}
		if len(turn.Items) != 0 {
			saved.items = turn.Items
		}
		if i+1 < len(turns) && turns[i+1].ID != "" {
			saved.nextTurn = turns[i+1].ID
		}
		(*obs.savedTurns)[turn.ID] = saved
	}
}

func (c *Codex) threadSession(thread codexThread, known Session) Session {
	result := known
	result.activeTime = activeTimeObservation{at: nowMillis()}
	result.Agent, result.ID, result.CWD = CodexAgent, thread.ID, firstNonempty(thread.CWD, known.CWD)
	result.Title = bounded(firstNonempty(thread.Name, thread.Preview, known.Title), 220)
	result.Updated = max(known.Updated, thread.UpdatedAt*1000, thread.CreatedAt*1000)
	if !result.Owned {
		var source string
		_ = json.Unmarshal(thread.Source, &source)
		switch {
		case thread.Originator == "Codex Desktop":
			result.Launcher = "codex-desktop"
		case source == "vscode":
			result.Launcher = "codex-vscode"
		case source == "cli" || source == "exec" || result.Launcher == codexDaemonLauncher:
			result.Launcher = "codex-cli"
		}
	}
	result.Status, result.Reason, result.FromHook = SessionUnknown, "", false
	systemError := thread.Status.Type == "systemError"
	switch thread.Status.Type {
	case "active":
		result.Status = SessionActive
		result.activeTime.waitApproval = slices.Contains(thread.Status.Flags, "waitingOnApproval")
		if result.activeTime.waitApproval || slices.Contains(thread.Status.Flags, "waitingOnUserInput") {
			result.Status, result.Reason = SessionWaiting, "Waiting for Codex input"
		}
	case "idle":
		result.Status = SessionIdle
	case "systemError":
		result.Status, result.Reason = SessionFailed, codexSessionErrorReason
		result.activeTime.status = SessionFailed
	}
	if result.Status == SessionUnknown && known.Input.pending() {
		result.Status, result.Reason = known.Status, known.Reason
	}
	liveWaiting := result.Status == SessionWaiting
	if liveWaiting && known.Status == SessionWaiting {
		result.Reason = firstNonempty(known.Reason, result.Reason)
	}
	c.eventsMu.Lock()
	if event := c.events[result.ID]; event != nil && !systemError {
		if thread.Status.Type != "active" && event.status != "" && (event.client == nil || !event.client.closed()) &&
			(result.Status != SessionActive || event.status == SessionWaiting) {
			result.Status, result.Reason = event.status, event.reason
		}
		if status, reason, request := event.requestStatus(liveWaiting); status != "" {
			result.Status, result.Reason = status, reason
			result.activeTime.waitTurn, result.activeTime.waitItem = request.turnID, request.timingApprovalItem()
		}
	}
	c.eventsMu.Unlock()
	if len(thread.Turns) > 0 {
		last := thread.Turns[len(thread.Turns)-1]
		finished := last.finished()
		if result.Managed && result.Owned {
			result.activeTime.fromSavedThread = true
			result.activeTime.addSavedTurnTimes(thread.Turns)
		}
		if finished && result.Managed && result.Owned && thread.Status.Type != "active" && result.taskStatus() != SessionWaiting &&
			!known.turnFinished(last.ID) && last.ID != "" {
			result.rememberActivityEvent(last.ID, "")
		}
		if result.Status == SessionIdle || result.Status == SessionUnknown {
			switch last.Status {
			case "completed":
				result.Status = SessionDone
			case "failed", "interrupted":
				result.Status = SessionFailed
				if last.Error != nil {
					result.Reason = bounded(last.Error.Message, 650)
				}
			}
		}
		if result.Managed && result.Owned {
			liveStatus := thread.Status.Type == "active" || result.activeTime.waitTurn != ""
			olderTranscript := finished || last.ID == "" || known.supersededTurn(last.ID)
			keepTurn := (liveStatus && olderTranscript) || (systemError && known.TurnID != "" && last.ID != known.TurnID)
			// A live status applies to the current turn. Saved times
			// from earlier turns can still refine their own intervals.
			if !keepTurn {
				result.TurnID, result.TurnInterrupted = last.ID, last.Status == "interrupted"
				result.Input = replayCodexInput(known.Input, last)
			}
		} else if known.Input.pending() && result.Owned {
			result.Input = replayCodexInput(known.Input, last)
		} else if result.Status == SessionDone {
			for _, raw := range last.Items {
				activity, _ := codexItem(raw)
				if activity.Kind == "assistant" && strings.Contains(activity.Text, blockingInputMarker) {
					result.Status, result.Reason = SessionWaiting, bounded(strings.TrimSpace(strings.ReplaceAll(activity.Text, blockingInputMarker, "")), 650)
				}
			}
		}
		// Resolve saved input before deciding how the transcript ends timing.
		if finished && result.activeTime.status == "" && result.taskStatus() != SessionWaiting {
			switch {
			case thread.Status.Type != "active":
				result.activeTime.status = SessionDone
				if !result.Managed || !result.Owned || last.ID == "" {
					result.activeTime.end = last.CompletedAt * 1000
				}
			case result.Managed && result.Owned && last.ID != "" && last.ID == result.TurnID:
				// The thread is active, but its identified turn has ended.
				// Timing can start again when the next turn is identified.
				result.finishInventoryTurn()
			}
		}
	}
	if thread.Status.Type == "idle" && result.taskStatus() == SessionActive && result.activeTime.status == "" {
		result.activeTime.status = SessionIdle
	}
	if thread.Status.Type == "notLoaded" && result.activeTime.status == "" && result.taskStatus() != SessionWaiting {
		result.activeTime.status = SessionUnknown
	}
	return result
}

func (c *Codex) Inventory(ctx context.Context, tracked []Session) ([]Session, error) {
	known := make(map[string]Session, len(tracked))
	for _, session := range tracked {
		known[session.ID] = session
	}
	result := c.daemonInventory(ctx, known)
	seen := make(map[string]bool)
	for _, session := range result {
		seen[session.ID] = true
	}
	client, err := c.connected(ctx)
	if err != nil {
		return result, err
	}
	var list struct {
		Data []codexThread `json:"data"`
	}
	if err := client.call(ctx, "thread/list", map[string]any{"limit": 100, "archived": false, "currentAccountOnly": true}, &list); err != nil {
		return result, err
	}
	for _, thread := range list.Data {
		if thread.ID != "" && !seen[thread.ID] {
			seen[thread.ID] = true
			result = append(result, c.threadSession(thread, known[thread.ID]))
		}
	}
	for _, session := range tracked {
		if seen[session.ID] || (!session.Owned && (!session.FromHook || !fresh(session.Updated))) {
			continue
		}
		// An editor's live thread may still be missing from the saved-thread list.
		if details, err := c.readThread(ctx, client, session, false); err == nil {
			result = append(result, details.Session)
		}
	}
	var timingReads map[string]bool
	if len(tracked) > 0 {
		timingReads = c.pendingActiveTimeReads(ctx, result)
	}
	for index, session := range result {
		if session.Owned && session.Managed && (session.TurnInterrupted || session.Status == SessionUnknown ||
			(session.Status == SessionActive && session.turnFinished(session.TurnID))) {
			delete(timingReads, session.ID)
			if details, err := c.readThread(ctx, client, session, true); err == nil {
				session, result[index] = details.Session, details.Session
			}
		}
		if session.Owned && (session.taskStatus() == SessionActive || session.taskStatus() == SessionWaiting ||
			(session.Managed && session.Status == SessionIdle)) {
			c.connectMu.Lock()
			reconnecting := !c.subscribed[session.ID]
			c.connectMu.Unlock()
			if err := c.restoreSubscription(ctx, client, session.ID); err == nil &&
				(session.Input.pending() || (session.Managed && (reconnecting || session.Status == SessionIdle))) {
				delete(timingReads, session.ID)
				if details, err := c.readThread(ctx, client, session, true); err == nil {
					result[index] = details.Session
				}
			}
		}
	}
	c.readInventoryTiming(ctx, client, result, timingReads, known)
	return result, nil
}

func (c *Codex) pendingActiveTimeReads(ctx context.Context, observed []Session) map[string]bool {
	if c.store == nil {
		return nil
	}
	state, err := c.store.Read(ctx)
	if err != nil {
		return nil
	}
	pending := make(map[string]bool)
	live := make(map[string]Session)
	advanced := make(map[string]string)
	for _, session := range observed {
		key := sessionKey(session.Agent, session.ID)
		previous := state.Sessions[key]
		waiting := session.Status == SessionWaiting
		if !session.Managed || !session.Owned || (session.taskStatus() != SessionActive && !waiting) {
			continue
		}
		live[key] = session
		if session.TurnID != "" && previous != nil && session.TurnID == previous.TurnID &&
			(session.Updated > previous.Updated || (waiting && previous.Status != SessionWaiting)) {
			advanced[key] = session.TurnID
		}
	}
	addSession := func(key string) {
		if session := state.Sessions[key]; session != nil && session.Agent == CodexAgent && session.Managed && session.Owned {
			pending[session.ID] = true
		}
	}
	addPendingReads := func(log *activeTimeLog) {
		// A header can miss a turn change or an approval outcome while the transcript read is deferred.
		if session := live[log.Session]; log.Open != nil && log.Turn != "" && session.TurnID == log.Turn {
			if advanced[log.Session] == log.Turn || log.approvalBoundary() < log.Open.End {
				addSession(log.Session)
			}
		}
		for _, bounds := range log.Native {
			addSession(bounds.Session)
		}
		// A terminal notification can include timestamps before saved approval outcomes.
		for _, recovered := range log.RecoveredTurns {
			if !recovered.ApprovalChecked {
				addSession(recovered.Session)
			}
		}
		for _, estimates := range log.NativeEndEstimates {
			for _, estimate := range estimates {
				if !estimate.ApprovalChecked {
					addSession(estimate.Session)
				}
			}
		}
	}
	for _, run := range state.Runs {
		if !state.workTimeFrozen(run) {
			key := sessionKey(run.Agent, run.SessionID)
			task, session := state.Tasks[run.TaskKey], live[key]
			if task != nil && task.RunID == run.ID && session.ID != "" && !run.Imported && run.WorkTimeSince > 0 &&
				run.needsRetryTurnTime(task, state.Sessions[key], firstNonempty(session.activeTime.waitTurn, session.TurnID), session.activeTime) {
				pending[session.ID] = true
			}
			for _, log := range run.ActiveTime {
				addPendingReads(log)
			}
		}
		for _, history := range run.ActiveTimeHistory {
			for _, log := range history {
				addPendingReads(log)
			}
		}
	}
	return pending
}

func (c *Codex) readInventoryTiming(ctx context.Context, client *rpcSocket, sessions []Session, pending map[string]bool, known map[string]Session) {
	if len(pending) == 0 {
		return
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for i := range sessions {
		if probe.Err() != nil {
			return
		}
		session := &sessions[i]
		if !pending[session.ID] || !session.Managed || !session.Owned {
			continue
		}
		c.connectMu.Lock()
		now := time.Now()
		// Check a newly reported wait promptly when the poll lacks its turn ID.
		newWait := session.Status == SessionWaiting && session.activeTime.waitTurn == "" && known[session.ID].Status != SessionWaiting
		due := c.client == client && (newWait || !now.Before(c.timingReadAfter[session.ID]))
		if due {
			if c.timingReadAfter == nil {
				c.timingReadAfter = make(map[string]time.Time)
			}
			// A saved transcript can lag the live status or omit timestamps.
			c.timingReadAfter[session.ID] = now.Add(30 * time.Second)
		}
		c.connectMu.Unlock()
		if due {
			if thread, err := readCodexThread(probe, client, session.ID, true); err == nil {
				session.applyInventoryTiming(thread.Turns)
			}
		}
	}
}

func (session *Session) applyInventoryTiming(turns []codexTurn) {
	session.activeTime.fromSavedThread = true
	session.activeTime.addSavedTurnTimes(turns)
	if session.TurnID == "" || (session.taskStatus() != SessionActive && session.Status != SessionWaiting) {
		return
	}
	// The transcript identifies the turn. The live poll supplies its status.
	current := slices.IndexFunc(turns, func(turn codexTurn) bool { return turn.ID == session.TurnID })
	if current < 0 || !turns[current].finished() || turns[current].CompletedAt*1000 > session.activeTime.at {
		return
	}
	last := turns[len(turns)-1]
	if waitTurn := session.activeTime.waitTurn; waitTurn != "" && (waitTurn != last.ID || last.Status != "inProgress") {
		return
	}
	if current < len(turns)-1 && last.Status == "inProgress" && last.ID != "" && last.ID != session.TurnID &&
		!session.supersededTurn(last.ID) && last.StartedAt*1000 <= session.activeTime.at {
		session.TurnID, session.TurnInterrupted = last.ID, false
		session.Input = replayCodexInput(session.Input, last)
		session.activeTime.status = ""
		return
	}
	session.finishInventoryTurn()
}

func (session *Session) finishInventoryTurn() {
	if !session.turnFinished(session.TurnID) {
		session.rememberActivityEvent(session.TurnID, "")
	}
	if session.taskStatus() == SessionWaiting {
		return
	}
	session.activeTime.status = SessionUnknown
	if session.activeTime.savedNativeEnd(session.TurnID) > 0 {
		session.activeTime.status = SessionDone
	}
}

func (c *Codex) Start(ctx context.Context, launch Launch, bind func(Session) error) error {
	if launch.Prompt != "" {
		if err := c.checkTurn(ctx, launch.Directory); err != nil {
			return err
		}
	}
	client, err := c.connected(ctx)
	if err != nil {
		return err
	}
	var started struct {
		Thread codexThread `json:"thread"`
	}
	approvals := c.projectApprovals(ctx, client, launch.project)
	params := map[string]any{"cwd": launch.Directory, "modelProvider": "openai", "sandbox": "workspace-write", "ephemeral": false}
	approvals.apply(params)
	if err := client.call(ctx, "thread/start", params, &started); err != nil {
		return err
	}
	if started.Thread.ID == "" {
		return errors.New("Codex App Server returned no thread ID")
	}
	c.recordSubscription(client, started.Thread.ID)
	session := Session{ID: started.Thread.ID, Agent: CodexAgent, Title: launch.Title, CWD: launch.Directory,
		Status: SessionUnknown, Launcher: "codex-app-server", Managed: launch.Prompt != "", Owned: true, Updated: nowMillis()}
	if err := bind(session); err != nil {
		return err
	}
	if launch.Title != "" {
		_ = client.call(ctx, "thread/name/set", map[string]string{"threadId": session.ID, "name": launch.Title}, nil)
	}
	if launch.Prompt == "" {
		return nil
	}
	turnID, err := c.startTurn(ctx, client, session, Reply{Text: launch.Prompt, beforeTurn: launch.beforeTurn}, approvals)
	if err != nil {
		if quotaMessage(err.Error()) {
			return &HoldError{Kind: "quota", Reason: "Codex subscription usage limit reached"}
		}
		return err
	}
	session.Status, session.TurnID = SessionActive, turnID
	session.Updated = nowMillis()
	session.activeTime.at = session.Updated
	return bind(session)
}

func (c *Codex) startTurn(ctx context.Context, client *rpcSocket, session Session, reply Reply, approvals codexApprovals) (string, error) {
	if err := c.checkTurn(ctx, session.CWD); err != nil {
		return "", err
	}
	params := map[string]any{"threadId": session.ID, "cwd": session.CWD, "input": []map[string]any{
		{"type": "text", "text": reply.Text, "textElements": []any{}},
	}}
	approvals.apply(params)
	if reply.beforeTurn != nil {
		if err := reply.beforeTurn(); err != nil {
			return "", err
		}
	}
	var result struct{ Turn codexTurn }
	err := client.call(ctx, "turn/start", params, &result)
	return result.Turn.ID, err
}

func (c *Codex) checkTurn(ctx context.Context, directory string) error {
	health := c.Check(ctx, directory)
	if !health.Ready {
		return &HoldError{Kind: "subscription", Reason: health.Reason}
	}
	if c.store != nil {
		state, err := c.store.Read(ctx)
		if err != nil {
			return err
		}
		if reason := state.tokenBudgetHold(CodexAgent); reason != "" {
			return &HoldError{Kind: "deferred", Reason: reason}
		}
	}
	return nil
}

func readCodexThread(ctx context.Context, client *rpcSocket, threadID string, turns bool) (codexThread, error) {
	var read struct {
		Thread codexThread `json:"thread"`
	}
	if err := client.call(ctx, "thread/read", map[string]any{"threadId": threadID, "includeTurns": turns}, &read); err != nil {
		return codexThread{}, err
	}
	if read.Thread.ID != threadID {
		return codexThread{}, errors.New("Codex returned a different thread")
	}
	return read.Thread, nil
}

func (c *Codex) readPlanningSession(ctx context.Context, session Session) (*Session, error) {
	if !session.Owned && session.Launcher == codexDaemonLauncher {
		if client, err := c.connectDaemon(ctx); err == nil {
			defer client.conn.Close()
			thread, err := readCodexThread(ctx, client, session.ID, false)
			if err == nil && thread.Status.Type != "notLoaded" {
				observed := c.threadSession(thread, session)
				observed.Launcher = codexDaemonLauncher
				return &observed, nil
			}
		}
	}
	client, err := c.connected(ctx)
	if err != nil {
		return nil, err
	}
	thread, err := readCodexThread(ctx, client, session.ID, false)
	if err != nil {
		if missingCodexThread(err, session.ID) {
			// A live native editor or desktop chat can be absent from saved
			// history until its first turn. Keep its original client route.
			if !session.Owned && session.FromHook && fresh(session.Updated) &&
				(session.Launcher == "codex-vscode" || session.Launcher == "codex-desktop") {
				return &session, nil
			}
			return nil, nil
		}
		return nil, fmt.Errorf("read the pinned Codex chat: %w", err)
	}
	if thread.Status.Type == "notLoaded" && filepath.IsAbs(thread.Path) {
		// The thread index can retain metadata after the saved rollout is gone.
		if _, err := os.Stat(thread.Path); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	observed := c.threadSession(thread, session)
	return &observed, nil
}

func missingCodexThread(err error, id string) bool {
	var rpc *rpcError
	if !errors.As(err, &rpc) {
		return false
	}
	message := strings.ToLower(rpc.Message)
	return strings.Contains(message, strings.ToLower(id)) &&
		(strings.Contains(message, "no rollout found for thread id ") ||
			strings.HasPrefix(message, "thread not loaded: ") ||
			strings.HasPrefix(message, "thread not found: "))
}

func (c *Codex) readThread(ctx context.Context, client *rpcSocket, session Session, turns bool) (SessionDetails, error) {
	thread, err := readCodexThread(ctx, client, session.ID, turns)
	if err != nil {
		return SessionDetails{}, err
	}
	result := SessionDetails{Session: c.threadSession(thread, session)}
	recent := thread.Turns[max(0, len(thread.Turns)-5):]
	for i, turn := range recent {
		start := len(result.Activity)
		for _, raw := range turn.Items[max(0, len(turn.Items)-80):] {
			if activity, _ := codexItem(raw); activity.Text != "" {
				result.Activity = append(result.Activity, activity)
			}
		}
		if i == len(recent)-1 && turn.Status == "completed" {
			result.completionResponse = latestWorkerResponse(result.Activity[start:])
		}
	}
	return result, nil
}

func (c *Codex) Details(ctx context.Context, session Session) (SessionDetails, error) {
	if session.Launcher == codexDaemonLauncher && !session.Owned {
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if daemon, err := c.connectDaemon(probe); err == nil {
			details, readErr := c.readThread(probe, daemon, session, true)
			_ = daemon.conn.Close()
			if readErr == nil {
				details.Session.Launcher = codexDaemonLauncher
				details.Tests = testEvidence(details.Activity)
				return details, nil
			}
		}
	}
	client, err := c.connected(ctx)
	if err != nil {
		return c.withPendingRequests(SessionDetails{Session: session}), nil
	}
	if session.Owned && session.Managed {
		_ = c.restoreSubscription(ctx, client, session.ID)
	}
	result, err := c.readThread(ctx, client, session, true)
	if err != nil {
		result = SessionDetails{Session: session}
	} else if timing := result.Session.activeTime; timing.hasSavedNativeTime() {
		timing.timestampsOnly = true
		c.persistWorkerObservation(session.ID, timing, nil)
	}
	return c.withPendingRequests(result), nil
}

func (c *Codex) withPendingRequests(result SessionDetails) SessionDetails {
	session := result.Session
	c.eventsMu.Lock()
	if events := c.events[session.ID]; events != nil {
		if len(result.Activity) == 0 || result.Session.Status == SessionActive || result.Session.Status == SessionWaiting {
			for _, key := range events.order {
				if entry := events.items[key]; entry.Text != "" && !slices.Contains(result.Activity, entry) {
					result.Activity = append(result.Activity, entry)
				}
			}
		}
		for _, request := range events.requests {
			if !request.client.closed() || session.Status == SessionWaiting {
				result.Requests = append(result.Requests, request.Request)
			}
		}
	}
	c.eventsMu.Unlock()
	if session.Input.pending() {
		result.Requests = append(result.Requests, Request{ID: session.Input.requestID(session.ID), Type: "dashboard-input", Text: session.Input.Question})
	}
	slices.SortFunc(result.Requests, func(a, b Request) int { return strings.Compare(a.ID, b.ID) })
	result.Activity = result.Activity[max(0, len(result.Activity)-80):]
	result.Tests = testEvidence(result.Activity)
	return result
}

func (c *Codex) Reply(ctx context.Context, session Session, reply Reply) error {
	if reply.RequestID != "" {
		c.replyMu.Lock()
		defer c.replyMu.Unlock()
		if strings.HasPrefix(reply.RequestID, dashboardInputPrefix) {
			return c.replyToInput(ctx, session, reply)
		}
		if session.Managed && session.Owned {
			client, err := c.connected(ctx)
			if err != nil {
				return err
			}
			if err := c.restoreSubscription(ctx, client, session.ID); err != nil {
				return err
			}
		}
		c.eventsMu.Lock()
		var request codexRequest
		if events := c.events[session.ID]; events != nil {
			request = events.requests[reply.RequestID]
		}
		c.eventsMu.Unlock()
		if request.client == nil || request.client.closed() || request.replied {
			return errors.New("the Codex request is no longer pending")
		}
		var result any
		switch request.Type {
		case "approval":
			if !slices.Contains(request.Decisions, reply.Decision) {
				return errors.New("choose an approval decision offered by Codex")
			}
			if request.method == "item/permissions/requestApproval" {
				permissions := json.RawMessage(`{}`)
				if reply.Decision == "accept" && len(request.data) != 0 {
					permissions = request.data
				}
				result = map[string]any{"permissions": permissions, "scope": "turn"}
			} else {
				result = map[string]any{"decision": reply.Decision}
			}
		case "question":
			answers := make(map[string]map[string][]string)
			for _, question := range request.Questions {
				answer := reply.Answers[question.ID]
				if len(answer) == 0 || slices.ContainsFunc(answer, func(value string) bool { return strings.TrimSpace(value) == "" }) {
					return errors.New("answer every question")
				}
				answers[question.ID] = map[string][]string{"answers": answer}
			}
			result = map[string]any{"answers": answers}
		default:
			return errors.New("address this request in the native Codex session")
		}
		if err := request.client.send(map[string]any{"id": request.id, "result": result}); err != nil {
			return err
		}
		c.eventsMu.Lock()
		// Keep displaying the request until Codex confirms it was answered or canceled.
		if current, exists := c.events[session.ID].requests[reply.RequestID]; exists && current.client == request.client {
			current.replied = true
			c.events[session.ID].requests[reply.RequestID] = current
		}
		c.eventsMu.Unlock()
		return nil
	}
	_, err := c.replyTurn(ctx, session, reply)
	return err
}

func (c *Codex) replyTurn(ctx context.Context, session Session, reply Reply) (string, error) {
	if !session.Owned {
		return "", errors.New("reply in the original Codex session")
	}
	if strings.TrimSpace(reply.Text) == "" {
		return "", errors.New("enter a follow-up message")
	}
	if err := c.checkTurn(ctx, session.CWD); err != nil {
		return "", err
	}
	client, err := c.connected(ctx)
	if err != nil {
		return "", err
	}
	approvals := c.projectApprovals(ctx, client, reply.project)
	if err := c.resumeThread(ctx, client, session, approvals); err != nil {
		return "", err
	}
	nativeID, err := c.startTurn(ctx, client, session, reply, approvals)
	var rejected *rpcError
	if reply.beforeTurn != nil && errors.As(err, &rejected) && quotaMessage(err.Error()) {
		return "", &HoldError{Kind: "quota", Reason: "Codex subscription usage limit reached"}
	}
	return nativeID, err
}

func (c *Codex) resumeThread(ctx context.Context, client *rpcSocket, session Session, approvals codexApprovals) error {
	params := map[string]any{"threadId": session.ID, "modelProvider": "openai", "cwd": session.CWD, "sandbox": "workspace-write"}
	approvals.apply(params)
	if err := client.call(ctx, "thread/resume", params, nil); err != nil {
		return err
	}
	c.recordSubscription(client, session.ID)
	return nil
}
