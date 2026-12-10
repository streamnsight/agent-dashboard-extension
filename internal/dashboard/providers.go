// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"agentdashboard/internal/runnerplatform"
)

type Provider interface {
	Check(context.Context, string) ProviderHealth
	Inventory(context.Context, []Session) ([]Session, error)
	Start(context.Context, Launch, func(Session) error) error
	Details(context.Context, Session) (SessionDetails, error)
	Reply(context.Context, Session, Reply) error
}

type Launch struct {
	RunID        string
	Token        string
	Title        string
	Directory    string
	Prompt       string
	Instructions string
	project      *Project
	beforeTurn   func() error
}

type Reply struct {
	Text      string              `json:"text"`
	RequestID string              `json:"requestId"`
	Decision  string              `json:"decision"`
	Answers   map[string][]string `json:"answers"`

	project    *Project
	beforeTurn func() error
}

type Activity struct {
	Kind       string `json:"kind"`
	Text       string `json:"text"`
	Status     string `json:"status,omitempty"`
	commentary bool
}

type Question struct {
	ID      string   `json:"id"`
	Text    string   `json:"text"`
	Options []string `json:"options,omitempty"`
	Other   bool     `json:"other,omitempty"`
}

type Request struct {
	ID        string     `json:"id"`
	Type      string     `json:"type"`
	Text      string     `json:"text"`
	Decisions []string   `json:"decisions,omitempty"`
	Questions []Question `json:"questions,omitempty"`
}

type SessionDetails struct {
	Session            Session         `json:"session"`
	Activity           []Activity      `json:"activity"`
	Requests           []Request       `json:"requests"`
	Tests              []string        `json:"tests"`
	HandoffDraft       string          `json:"handoffDraft,omitempty"`
	ImportedReview     *importedReview `json:"importedReview,omitempty"`
	ReviewerSession    string          `json:"reviewerSession,omitempty"`
	ReviewerRequests   []Request       `json:"reviewerRequests,omitempty"`
	logOnly            bool
	completionResponse string
}

type HoldError struct {
	Kind   string
	Reason string
}

func (e *HoldError) Error() string { return e.Reason }

type ProviderConfig struct {
	Codex     string
	Claude    string
	DataDir   string
	SocketDir string
	Signal    func()
}

func command(ctx context.Context, timeout time.Duration, binary, directory string, env []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := runnerplatform.Command(ctx, binary, args...)
	cmd.Dir, cmd.Env = directory, env
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			message := strings.TrimSpace(string(exit.Stderr))
			if message == "" {
				message = strings.TrimSpace(string(out))
			}
			if message != "" {
				return out, errors.New(bounded(message, 900))
			}
		}
		return out, err
	}
	return out, nil
}

func workerPrompt(run Run, project Project) string {
	return fmt.Sprintf(`Work on task %s in the Git worktree already prepared for this task.

%s

%s

Acceptance criteria:
- %s

Review instructions:
- Work on the current task branch. Keep unrelated changes out of this task. Commit completed code changes to this branch.
- Run the relevant tests and record their command and result in your final response under "Tests".
- In your normal completion response, include a short "## Handoff" section summarizing decisions, changed files or deliverables, test results, and any open caveats.
%s
- Leave integration with %s to the reviewer.`, run.Spec.ID, run.Spec.Title, run.Spec.Description,
		strings.Join(run.Spec.Acceptance, "\n- "), workerInputInstructions(run.Agent),
		firstNonempty(project.IntegrationBranch, "the integration branch")) + verificationInstructions(run)
}

func workerInputInstructions(agent string) string {
	if agent != CodexAgent {
		return "- If human input is needed and a native question or approval is unavailable, end your response with [[dashboard:needs-input]] and state the question."
	}
	return `- For blocking input, use a native Codex question or approval if it pauses the turn. If there is no blocking native request, put [[dashboard:needs-input]] on its own line in your final response and state the exact question.
- The request_user_input_async tool (and send_message_to_user_async) can return while the turn continues without creating a pending request on the board. Use the Dashboard signals for any such question you need the board to show.
- If you can continue while waiting, begin a standalone progress message with [[dashboard:input-request:ID]] on its own line, then state the exact question. Replace ID with a short identifier unique in this session using letters, digits, hyphens, or underscores. Keep one Dashboard question open at a time.
- A board reply or cancellation arrives in this session with [[dashboard:input-resolved:ID]] followed by the answer or cancellation. If you receive the answer elsewhere or withdraw the question, send the same resolution marker as a standalone progress message.`
}

func firstNonempty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func testEvidence(activity []Activity) []string {
	var tests []string
	for _, entry := range activity {
		if entry.Kind == "command" {
			value := strings.ToLower(entry.Text)
			if strings.Contains(value, " test") || strings.Contains(value, "pytest") || strings.Contains(value, "lint") || strings.Contains(value, "typecheck") {
				tests = append(tests, bounded(entry.Text+" "+entry.Status, 1000))
			}
		}
		if entry.Kind == "assistant" {
			for _, line := range strings.Split(entry.Text, "\n") {
				plain := strings.Trim(strings.TrimSpace(line), "#* ")
				if strings.HasPrefix(strings.ToLower(plain), "tests:") || strings.HasPrefix(strings.ToLower(plain), "test results:") {
					tests = append(tests, bounded(line, 1000))
				}
			}
		}
	}
	return tests
}
