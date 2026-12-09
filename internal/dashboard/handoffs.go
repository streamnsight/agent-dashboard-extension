// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"fmt"
	"strings"
)

func prerequisiteResults(state State, task *Task) []PrerequisiteResult {
	var results []PrerequisiteResult
	for _, id := range task.Spec.Dependencies {
		dependency := state.Tasks[projectTaskKey(task.ProjectID, id)]
		if dependency == nil || dependency.Status != Done {
			continue
		}
		result := PrerequisiteResult{TaskID: id, RunID: dependency.RunID, Integration: dependency.Integration,
			Deliverable: bounded(dependency.Deliverable, 1000)}
		if run := state.Runs[dependency.RunID]; run != nil && run.Phase == phaseDone {
			result.Handoff = bounded(run.Handoff, 2000)
		}
		results = append(results, result)
	}
	return results
}

func prerequisitePrompt(results []PrerequisiteResult) string {
	if len(results) == 0 {
		return ""
	}
	var prompt strings.Builder
	prompt.WriteString("\n\n## Accepted prerequisite results\n\nReview these handoffs and verify the relevant changes in your checkout.\n")
	for _, result := range results {
		fmt.Fprintf(&prompt, "\n### %s\n", result.TaskID)
		if result.RunID != "" {
			fmt.Fprintf(&prompt, "Source run: %s\n", result.RunID)
		}
		if result.Integration != "" {
			fmt.Fprintf(&prompt, "Integration commit: %s\n", result.Integration)
		}
		if result.Deliverable != "" {
			fmt.Fprintf(&prompt, "Accepted deliverable: %s\n", result.Deliverable)
		}
		if result.Handoff != "" {
			fmt.Fprintf(&prompt, "Reviewed handoff:\n%s\n", result.Handoff)
		}
	}
	return prompt.String()
}
