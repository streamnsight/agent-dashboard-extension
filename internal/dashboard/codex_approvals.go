// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

type codexApprovals struct {
	Policy   *json.RawMessage `json:"approval_policy"`
	Reviewer string           `json:"approvals_reviewer"`

	planningSettingsRead bool
}

func (c *Codex) projectApprovals(ctx context.Context, client *rpcSocket, project *Project) codexApprovals {
	var approvals codexApprovals
	if project == nil {
		return approvals
	}
	approvals.planningSettingsRead = !project.coordinates()
	if project.PlanningAgent == CodexAgent && project.PlanningSession != "" {
		var snapshot struct{ Thread codexThread }
		id := project.PlanningSession
		if err := client.call(ctx, "thread/read", map[string]any{"threadId": id, "includeTurns": false}, &snapshot); err == nil && snapshot.Thread.ID == id {
			saved, read := savedCodexApprovals(snapshot.Thread.Path, id)
			approvals = saved
			approvals.planningSettingsRead = read
		}
	}
	approvals.Reviewer = firstNonempty(project.CodexApprovalReviewer, approvals.Reviewer)
	if approvals.Policy == nil || approvals.Reviewer == "" {
		var effective struct{ Config codexApprovals }
		if err := client.call(ctx, "config/read", map[string]any{"cwd": project.Path, "includeLayers": false}, &effective); err == nil {
			if approvals.Policy == nil {
				approvals.Policy = effective.Config.Policy
			}
			approvals.Reviewer = firstNonempty(approvals.Reviewer, effective.Config.Reviewer)
		}
	}
	return approvals
}

func savedCodexApprovals(path, id string) (codexApprovals, bool) {
	var approvals codexApprovals
	if path == "" {
		return approvals, true // This thread has no saved rollout yet.
	}
	if !filepath.IsAbs(path) || !strings.HasSuffix(filepath.Base(path), "-"+id+".jsonl") {
		return approvals, false
	}
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return approvals, false
	}
	file, err := os.Open(path)
	if err != nil {
		return approvals, false
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	lines.Buffer(make([]byte, 64<<10), 32<<20)
	for lines.Scan() {
		line := lines.Bytes()
		if !bytes.Contains(line, []byte(`"turn_context"`)) {
			continue
		}
		var record struct {
			Type    string
			Payload codexApprovals
		}
		if json.Unmarshal(line, &record) == nil && record.Type == "turn_context" {
			approvals = record.Payload
		}
	}
	return approvals, lines.Err() == nil
}

type projectReviewerHold string

func (hold projectReviewerHold) Error() string { return string(hold) }

func (e *Engine) checkProjectReviewer(ctx context.Context, project *Project) error {
	reviewer := project.CodexApprovalReviewer
	if reviewer == "" {
		if codex, ok := e.providers[CodexAgent].(*Codex); ok {
			if client, err := codex.connected(ctx); err == nil {
				approvals := codex.projectApprovals(ctx, client, project)
				// A default cannot establish the inherited reviewer when the pin could not be read.
				if approvals.planningSettingsRead {
					reviewer = approvals.Reviewer
				}
			}
		}
	}
	if reason := projectApprovalHold(reviewer); reason != "" {
		return projectReviewerHold(reason)
	}
	return nil
}

func (a codexApprovals) apply(params map[string]any) {
	if a.Policy == nil {
		params["approvalPolicy"] = "on-request"
	} else {
		params["approvalPolicy"] = a.Policy
	}
	if a.Reviewer != "" {
		params["approvalsReviewer"] = a.Reviewer
	}
}
