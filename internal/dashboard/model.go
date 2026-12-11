// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

const (
	TODO        = "todo"
	InProgress  = "in_progress"
	Review      = "review"
	Done        = "done"
	CodexAgent  = "codex"
	ClaudeAgent = "claude"
)

type Settings struct {
	MaxConcurrent              int    `json:"maxConcurrent"`
	AllowCodexWorkspaceCredits *bool  `json:"allowCodexWorkspaceCredits"`
	TokenLimit                 *int64 `json:"tokenLimit"`
}

func (s Settings) codexWorkspaceCreditsAllowed() bool {
	return s.TokenLimit != nil && *s.TokenLimit > 0 && s.AllowCodexWorkspaceCredits != nil && *s.AllowCodexWorkspaceCredits
}

type Project struct {
	ID                    string                  `json:"id"`
	Name                  string                  `json:"name"`
	Path                  string                  `json:"path"`
	DefaultAgent          string                  `json:"defaultAgent"`
	Paused                bool                    `json:"paused"`
	Completed             bool                    `json:"completed,omitempty"`
	HoldNewStarts         bool                    `json:"holdNewStarts,omitempty"`
	IntegrationBranch     string                  `json:"integrationBranch,omitempty"`
	Revision              string                  `json:"revision,omitempty"`
	PlanningAgent         string                  `json:"planningAgent,omitempty"`
	PlanningSession       string                  `json:"planningSession,omitempty"`
	PendingCodexPlanning  *codexPlanningSetup     `json:"pendingCodexPlanning,omitempty"`
	CodexApprovalReviewer string                  `json:"codexApprovalReviewer"`
	Coordination          *projectCoordination    `json:"coordination,omitempty"`
	ReviewTurn            *finishedReviewTurn     `json:"reviewTurn,omitempty"`
	ReviewPolicy          projectPreference[bool] `json:"reviewPolicy"`
	AgentLimit            projectPreference[int]  `json:"agentLimit"`

	WaitingReviews map[string]*finishedReviewTurn `json:"waitingReviews,omitempty"`
}

type codexPlanningSetup struct {
	Session      Session `json:"session"`
	Instructions string  `json:"instructions,omitempty"`
	// Older pending setups without this flag may already have sent the guide.
	GuideUnsent bool `json:"guideUnsent,omitempty"`
}

type Task struct {
	Key         string   `json:"key"`
	ProjectID   string   `json:"projectId"`
	Spec        TaskSpec `json:"spec"`
	Revision    string   `json:"revision,omitempty"`
	Source      string   `json:"source"`
	Published   bool     `json:"published"`
	Status      string   `json:"status"`
	RunID       string   `json:"runId,omitempty"`
	ReviewKind  string   `json:"reviewKind,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	Integration string   `json:"integration,omitempty"`
	Deliverable string   `json:"deliverable,omitempty"`
	RetryAt     int64    `json:"retryAt,omitempty"`
	Created     int64    `json:"created"`

	// Zero identifies the first timing cycle, including attempts in older stores.
	WorkTimeSince int64 `json:"workTimeSince,omitempty"`
}

type PrerequisiteResult struct {
	TaskID      string `json:"taskId"`
	RunID       string `json:"runId,omitempty"`
	Integration string `json:"integration,omitempty"`
	Deliverable string `json:"deliverable,omitempty"`
	Handoff     string `json:"handoff,omitempty"`
}

type Run struct {
	ID             string               `json:"id"`
	TaskKey        string               `json:"taskKey"`
	Spec           TaskSpec             `json:"spec"`
	Revision       string               `json:"revision,omitempty"`
	Agent          string               `json:"agent"`
	SessionID      string               `json:"sessionId,omitempty"`
	Worktree       string               `json:"worktree,omitempty"`
	Branch         string               `json:"branch,omitempty"`
	Base           string               `json:"base,omitempty"`
	Token          string               `json:"token,omitempty"`
	Phase          string               `json:"phase"`
	StartRequested bool                 `json:"startRequested,omitempty"`
	Created        int64                `json:"created"`
	Updated        int64                `json:"updated"`
	Imported       bool                 `json:"imported,omitempty"`
	Integration    string               `json:"integration,omitempty"`
	Deliverable    string               `json:"deliverable,omitempty"`
	Handoff        string               `json:"handoff,omitempty"`
	Prerequisites  []PrerequisiteResult `json:"prerequisites,omitempty"`
	Assignment     string               `json:"assignment,omitempty"`
	AcceptedAt     int64                `json:"acceptedAt,omitempty"`
	TokensUsed     int64                `json:"tokensUsed,omitempty"`

	// Retain the interrupted native turn until the original session advances.
	ProjectPauseTurn string `json:"projectPauseTurn,omitempty"`

	ApprovalRepairs   []approvalRepair    `json:"approvalRepairs,omitempty"`
	ReviewDraft       *string             `json:"reviewDraft,omitempty"`
	Completion        *completionEvidence `json:"completion,omitempty"`
	CompletionIssue   string              `json:"completionIssue,omitempty"`
	ProjectReviews    []projectReview     `json:"projectReviews,omitempty"`
	ReviewIntegration *reviewIntegration  `json:"reviewIntegration,omitempty"`

	// This run was linked or resumed with an explicit task association.
	ExplicitAssociation bool `json:"explicitAssociation,omitempty"`

	Usage             *RunUsage                   `json:"usage,omitempty"`
	WorkTimeSince     int64                       `json:"workTimeSince,omitempty"`
	ActiveTime        map[string]*activeTimeLog   `json:"activeTime,omitempty"`
	ActiveTimeMissing map[string]bool             `json:"activeTimeMissing,omitempty"`
	ActiveTimeHistory []map[string]*activeTimeLog `json:"activeTimeHistory,omitempty"`
}

type Session struct {
	ID           string `json:"id"`
	Agent        string `json:"agent"`
	Title        string `json:"title,omitempty"`
	CWD          string `json:"cwd,omitempty"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	Launcher     string `json:"launcher,omitempty"`
	Managed      bool   `json:"managed,omitempty"`
	Owned        bool   `json:"owned,omitempty"`
	Updated      int64  `json:"updated"`
	TaskID       string `json:"-"` // An explicit association on this observation.
	Token        string `json:"token,omitempty"`
	PID          int    `json:"pid,omitempty"`
	FromHook     bool   `json:"fromHook,omitempty"`
	QuotaLimited bool   `json:"quotaLimited,omitempty"`

	// Dashboard-created Claude chats use the guide on every launch. Keep the stored JSON key for existing pins.
	ClaudePlanningGuide bool `json:"planningGuidePending,omitempty"`
	// A successful Agent View inventory omitted this recorded background job.
	AgentViewMissing bool `json:"agentViewMissing,omitempty"`

	Input           *codexInput `json:"input,omitempty"`
	TurnID          string      `json:"turnId,omitempty"`
	TurnInterrupted bool        `json:"turnInterrupted,omitempty"`

	ActivityEvents *codexActivityEvents `json:"activityEvents,omitempty"`
	activeTime     activeTimeObservation
}

const (
	SessionActive  = "active"
	SessionWaiting = "waiting"
	SessionIdle    = "idle"
	SessionDone    = "done"
	SessionUnknown = "unknown"
	SessionFailed  = "failed"
)

type ProviderHealth struct {
	Ready     bool   `json:"ready"`
	Reason    string `json:"reason,omitempty"`
	Version   string `json:"version,omitempty"`
	HoldUntil int64  `json:"holdUntil,omitempty"`
}

type State struct {
	Settings                 Settings                  `json:"settings"`
	Projects                 map[string]*Project       `json:"projects"`
	Tasks                    map[string]*Task          `json:"tasks"`
	Runs                     map[string]*Run           `json:"runs"`
	Sessions                 map[string]*Session       `json:"sessions"`
	Providers                map[string]ProviderHealth `json:"providers"`
	BudgetTokensUsed         int64                     `json:"budgetTokensUsed"`
	ReviewDefault            *bool                     `json:"reviewDefault,omitempty"`
	ProjectAgentLimitDefault int                       `json:"projectAgentLimitDefault"`
}

func initialState() State {
	return State{
		Settings: Settings{MaxConcurrent: 5},
		Projects: map[string]*Project{}, Tasks: map[string]*Task{}, Runs: map[string]*Run{},
		Sessions: map[string]*Session{}, Providers: map[string]ProviderHealth{},
	}
}

func nowMillis() int64 { return time.Now().UnixMilli() }

func sessionKey(agent, id string) string { return agent + ":" + id }

func projectTaskKey(project, id string) string { return project + ":" + id }

func validAgent(agent string) bool { return agent == CodexAgent || agent == ClaudeAgent }

func newID() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	bytes[6] = (bytes[6] & 0x0f) | 0x40
	bytes[8] = (bytes[8] & 0x3f) | 0x80
	value := hex.EncodeToString(bytes[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", value[:8], value[8:12], value[12:16], value[16:20], value[20:]), nil
}
