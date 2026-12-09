// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"agentdashboard/internal/runnerplatform"
)

type Claude struct {
	binary    string
	versionMu sync.Mutex
	version   string
}

func newClaude(configured string) *Claude {
	return &Claude{binary: runnerplatform.Executable(ClaudeAgent, configured)}
}

func claudeEnvironment() []string {
	return sanitizedEnv("ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_CUSTOM_HEADERS", "CLAUDE_CODE_OAUTH_TOKEN",
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY", "CLAUDE_CODE_SKIP_BEDROCK_AUTH",
		"CLAUDE_CODE_SKIP_VERTEX_AUTH", "CLAUDE_CODE_SKIP_FOUNDRY_AUTH", "CLAUDECODE")
}

func (c *Claude) Check(ctx context.Context, directory string) ProviderHealth {
	c.versionMu.Lock()
	if c.version == "" {
		out, err := command(ctx, 5*time.Second, c.binary, "", claudeEnvironment(), "--version")
		if err != nil || !strings.Contains(string(out), "Claude Code") {
			c.versionMu.Unlock()
			return ProviderHealth{Reason: "Install Claude Code and set its executable path in Settings if needed"}
		}
		c.version = strings.TrimSpace(string(out))
	}
	version := c.version
	c.versionMu.Unlock()
	result := ProviderHealth{Version: version}
	out, _ := command(ctx, 8*time.Second, c.binary, directory, claudeEnvironment(), "--setting-sources", "", "auth", "status")
	var auth struct {
		LoggedIn     bool   `json:"loggedIn"`
		Method       string `json:"authMethod"`
		Provider     string `json:"apiProvider"`
		Subscription string `json:"subscriptionType"`
	}
	if json.Unmarshal(out, &auth) != nil || !auth.LoggedIn {
		result.Reason = "Sign in to Claude Code with a paid subscription"
		return result
	}
	if auth.Method != "claude.ai" || auth.Provider != "firstParty" || auth.Subscription == "" || auth.Subscription == "free" {
		result.Reason = "Claude Code is using a login other than a paid Claude subscription"
		return result
	}
	result.Ready = true
	return result
}

type claudeSession struct {
	ID         string `json:"id"`
	SessionID  string `json:"sessionId"`
	Name       string `json:"name"`
	Title      string `json:"title"`
	Prompt     string `json:"prompt"`
	CWD        string `json:"cwd"`
	Kind       string `json:"kind"`
	PID        int    `json:"pid"`
	StartedAt  int64  `json:"startedAt"`
	State      string `json:"state"`
	Status     string `json:"status"`
	WaitingFor string `json:"waitingFor"`
	Detail     string `json:"detail"`
	Summary    string `json:"summary"`
	UpdatedAt  int64  `json:"updatedAt"`
}

const claudeUsageLimitReason = "Claude Code reported a usage limit"

func (c *Claude) Inventory(ctx context.Context, tracked []Session) ([]Session, error) {
	out, err := command(ctx, 12*time.Second, c.binary, "", claudeEnvironment(), "agents", "--json", "--all")
	if err != nil {
		return nil, errors.New("Claude Code Agent View inventory is unavailable")
	}
	var rows []claudeSession
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("unexpected Claude Code Agent View inventory: %w", err)
	}
	known := make(map[string]Session, len(tracked))
	for _, session := range tracked {
		known[session.ID] = session
	}
	var sessions []Session
	for _, row := range rows {
		session := row.session()
		if row.Kind == "interactive" && claudeVSCodeSession(row.PID, row.SessionID) {
			session.Launcher = "claude-vscode"
		}
		previous := known[session.ID]
		if previous.ID == "" {
			previous = known[session.Token]
		}
		if previous.Managed && finishedSession(session) {
			if reason := needsInputReason(latestWorkerResponse(claudeTranscriptActivity(session))); reason != "" {
				session.Status, session.Reason = SessionWaiting, reason
			}
		}
		if row.Kind == "background" && (session.Managed || previous.Managed) &&
			(session.Status == SessionWaiting || (session.Status == SessionActive && previous.QuotaLimited)) {
			limited, observed := claudeTranscriptUsageLimit(session)
			session.QuotaLimited = limited || (!observed && previous.QuotaLimited)
			if session.QuotaLimited {
				session.Reason = claudeUsageLimitReason
			}
		}
		if session.ID != "" {
			sessions = append(sessions, session)
		}
	}
	return sessions, nil
}

// Agent View supplies ID and activity. Its optional PID record identifies the owning client.
func claudeVSCodeSession(pid int, id string) bool {
	if pid <= 0 || id == "" {
		return false
	}
	directory := claudeConfigDirectory()
	if directory == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(directory, "sessions", strconv.Itoa(pid)+".json"))
	if err != nil {
		return false
	}
	var native struct {
		PID        int    `json:"pid"`
		SessionID  string `json:"sessionId"`
		Entrypoint string `json:"entrypoint"`
	}
	return json.Unmarshal(data, &native) == nil && native.PID == pid && native.SessionID == id && native.Entrypoint == "claude-vscode"
}

func claudeConfigDirectory() string {
	directory := os.Getenv("CLAUDE_CONFIG_DIR")
	if directory == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		directory = filepath.Join(home, ".claude")
	}
	if !filepath.IsAbs(directory) {
		return ""
	}
	return directory
}

func (row claudeSession) session() Session {
	s := Session{
		ID: firstNonempty(row.SessionID, row.ID), Agent: ClaudeAgent, Title: firstNonempty(row.Name, row.Title, row.Prompt, row.Summary),
		CWD: row.CWD, Updated: row.UpdatedAt, PID: row.PID, Launcher: "claude-" + row.Kind,
		Token: row.ID, Status: SessionUnknown, Managed: strings.HasPrefix(row.Name, "Dashboard "),
	}
	if s.Updated == 0 {
		s.Updated = row.StartedAt
	}
	switch {
	case row.State == "blocked" || row.Status == "waiting":
		s.Status = SessionWaiting
		s.Reason = bounded(firstNonempty(row.Detail, row.WaitingFor, "Waiting for input in Claude Code"), 600)
	case row.State == "working" || row.Status == "busy":
		s.Status = SessionActive
	case row.State == "done":
		s.Status = SessionDone
		s.Reason = bounded(firstNonempty(row.Detail, row.Summary), 600)
	case row.State == "failed" || row.State == "stopped":
		s.Status = SessionFailed
		s.Reason = bounded(firstNonempty(row.Detail, row.Summary, "Claude Code session "+row.State), 600)
	case row.Status == "idle":
		s.Status = SessionIdle
	}
	return s
}

var claudeAttachment = regexp.MustCompile(`(?:claude attach\s+)([A-Za-z0-9-]+)`)

func claudeRunNamePrefix(runID string) string {
	return "Dashboard " + runID + " "
}

func (c *Claude) Start(ctx context.Context, launch Launch, bind func(Session) error) error {
	health := c.Check(ctx, launch.Directory)
	if !health.Ready {
		return &HoldError{Kind: "subscription", Reason: health.Reason}
	}
	session := Session{Agent: ClaudeAgent, CWD: launch.Directory, Title: launch.Title,
		Status: SessionUnknown, Launcher: "claude-background", Managed: true, Owned: true, Updated: nowMillis()}
	if err := bind(session); err != nil {
		return err
	}
	// The native login is stored separately from optional settings sources that can inject API credentials.
	args := []string{"--setting-sources", "", "--bg", "--name", claudeRunNamePrefix(launch.RunID) + launch.Title,
		"--permission-mode", "manual", "--", launch.Prompt}
	out, err := command(ctx, 30*time.Second, c.binary, launch.Directory, claudeEnvironment(), args...)
	if err != nil {
		message := strings.ToLower(err.Error())
		switch {
		case strings.Contains(message, "workspace not trusted") || strings.Contains(message, "trust this"):
			return &HoldError{Kind: "trust", Reason: "Trust this worktree in Claude Code, then retry the task"}
		case quotaMessage(message):
			return &HoldError{Kind: "quota", Reason: claudeUsageLimitReason}
		case strings.Contains(message, "not logged in") || strings.Contains(message, "/login"):
			return &HoldError{Kind: "subscription", Reason: "Sign in to Claude Code with your subscription"}
		default:
			return fmt.Errorf("Claude Code background launch: %w", err)
		}
	}
	match := claudeAttachment.FindSubmatch(out)
	if len(match) < 2 {
		return errors.New("Claude Code did not report a background job ID")
	}
	session.ID, session.Token = string(match[1]), string(match[1])
	session.Status = SessionActive
	return bind(session)
}

func (c *Claude) Details(ctx context.Context, session Session) (SessionDetails, error) {
	result := SessionDetails{Session: session}
	if activity := claudeTranscriptActivity(session); len(activity) > 0 {
		result.Activity, result.Tests = activity, testEvidence(activity)
		result.completionResponse = latestWorkerResponse(activity)
		if session.Managed && finishedSession(session) {
			if reason := needsInputReason(result.completionResponse); reason != "" {
				result.Session.Status, result.Session.Reason = SessionWaiting, reason
			}
		}
		return result, nil
	}
	id := firstNonempty(session.Token, session.ID)
	if id == "" || !strings.HasPrefix(session.Launcher, "claude-background") {
		return result, nil
	}
	out, err := command(ctx, 10*time.Second, c.binary, "", claudeEnvironment(), "logs", id)
	if err == nil && len(out) > 0 {
		text := stripANSI(string(out))
		if len(text) > 36000 {
			text = "…\n" + strings.ToValidUTF8(text[len(text)-36000:], "")
		}
		result.Activity = append(result.Activity, Activity{Kind: "assistant", Text: strings.TrimSpace(text)})
		result.Tests = testEvidence(result.Activity)
		result.logOnly = true
	}
	return result, nil
}

func (c *Claude) Reply(context.Context, Session, Reply) error {
	return errors.New("reply in the existing Claude Code session using Open Session")
}

var ansiEscape = regexp.MustCompile(`\x1B\[[0-?]*[ -/]*[@-~]`)

func stripANSI(text string) string { return ansiEscape.ReplaceAllString(text, "") }

func quotaMessage(text string) bool {
	text = strings.ToLower(text)
	return strings.Contains(text, "usage limit") || strings.Contains(text, "rate limit reached") ||
		strings.Contains(text, "rate limit exceeded") || strings.Contains(text, "insufficient_quota") ||
		strings.Contains(text, "usage credits")
}
