package dashboard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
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
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Status string `json:"status,omitempty"`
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
	Session        Session         `json:"session"`
	Activity       []Activity      `json:"activity"`
	Requests       []Request       `json:"requests"`
	Tests          []string        `json:"tests"`
	HandoffDraft   string          `json:"handoffDraft,omitempty"`
	ImportedReview *importedReview `json:"importedReview,omitempty"`
	logOnly        bool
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

func defaultExecutable(agent, configured string) string {
	if configured != "" {
		return configured
	}
	if binary, err := exec.LookPath(agent); err == nil {
		return binary
	}
	home, _ := os.UserHomeDir()
	common := []string{filepath.Join(home, ".local", "bin", agent), filepath.Join("/opt/homebrew/bin", agent), filepath.Join("/usr/local/bin", agent)}
	if agent == CodexAgent {
		common = append(common, filepath.Join(home, ".codex", "bin", "codex"))
		bundled, _ := filepath.Glob(filepath.Join(home, ".vscode", "extensions", "openai.chatgpt-*", "bin", "macos-aarch64", "codex"))
		slices.Sort(bundled)
		slices.Reverse(bundled)
		common = append(common, bundled...)
		common = append(common, "/Applications/ChatGPT.app/Contents/Resources/codex-cli/bin/codex")
	}
	for _, candidate := range common {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0 {
			return candidate
		}
	}
	return agent
}

func command(ctx context.Context, timeout time.Duration, binary, directory string, env []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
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

func workerPrompt(task *Task, project Project) string {
	return fmt.Sprintf(`Work on task %s in the Git worktree already prepared for this task.

%s

%s

Acceptance criteria:
- %s

Review instructions:
- Work on the current task branch. Keep unrelated changes out of this task. Commit completed code changes to this branch.
- Run the relevant tests and record their command and result in your final response under "Tests".
- In your normal completion response, include a short "## Handoff" section summarizing decisions, changed files or deliverables, test results, and any open caveats.
- If human input is needed and a native question or approval is unavailable, end your response with [[dashboard:needs-input]] and state the question.
- Leave integration with %s to the reviewer.`, task.Spec.ID, task.Spec.Title, task.Spec.Description,
		strings.Join(task.Spec.Acceptance, "\n- "), firstNonempty(project.IntegrationBranch, "the integration branch"))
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
