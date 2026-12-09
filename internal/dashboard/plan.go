// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const DraftTemplate = `# Project plan

Describe the product, decisions, and scope here. Add executable tasks under the following heading.

## Tasks

<!--
### PROJECT-01 Describe the deliverable

- Depends on: none
- Agent: codex

Describe the work and its boundaries.

#### Acceptance criteria

- Describe how the reviewer can verify the result.
-->
`

type TaskSpec struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Description  string   `json:"description"`
	Acceptance   []string `json:"acceptance"`
	Dependencies []string `json:"dependencies"`
	Agent        string   `json:"agent,omitempty"`
	Hold         string   `json:"hold,omitempty"`

	OriginSession string `json:"originSession,omitempty"`
}

func (s TaskSpec) equal(other TaskSpec) bool {
	return s.ID == other.ID && s.Title == other.Title && s.Description == other.Description &&
		s.Agent == other.Agent && s.Hold == other.Hold && s.OriginSession == other.OriginSession && slices.Equal(s.Acceptance, other.Acceptance) &&
		slices.Equal(s.Dependencies, other.Dependencies)
}

type PlanIssue struct {
	Line   int    `json:"line"`
	Task   string `json:"task,omitempty"`
	Reason string `json:"reason"`
}

type Draft struct {
	Revision string      `json:"revision"`
	Tasks    []TaskSpec  `json:"tasks"`
	Issues   []PlanIssue `json:"issues"`

	tasksLine   int
	insertAfter int
	taskLines   map[string]taskLines
}

var taskHeading = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9_-]{0,79}):?\s+(.+)$`)
var listItem = regexp.MustCompile(`^(?:[-*+] |[0-9]+[.)] )(.+)$`)
var codexChatID = regexp.MustCompile(`^[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

type taskLines struct{ first, last int }

type draftTask struct {
	TaskSpec
	taskLines
	description []string
	metadata    map[string]bool
	criteria    bool
}

func ParsePlan(content []byte) Draft {
	draft := Draft{Revision: revisionOf(content), Tasks: []TaskSpec{}, Issues: []PlanIssue{}, taskLines: map[string]taskLines{}}
	if !utf8.Valid(content) {
		draft.Issues = append(draft.Issues, PlanIssue{Line: 1, Reason: "Save the plan as UTF-8."})
		return draft
	}
	var items []*draftTask
	var task *draftTask
	var inTasks, sawTasks, inComment bool
	var fence string
	lines := strings.Split(string(content), "\n")
	for index, raw := range lines {
		line, number := strings.TrimSpace(raw), index+1
		if inComment || strings.HasPrefix(line, "<!--") {
			inComment = !strings.Contains(line, "-->")
			continue
		}
		if fence != "" {
			if strings.HasPrefix(line, fence) && strings.Trim(line, fence[:1]) == "" {
				fence = ""
			}
			if inTasks && task != nil && !task.criteria {
				task.description = append(task.description, strings.TrimRight(raw, "\r"))
				task.last = number
			}
			continue
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fence = line[:3]
			if inTasks && task != nil && !task.criteria {
				task.description = append(task.description, line)
				task.last = number
			}
			continue
		}
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "# ") {
			if inTasks && draft.insertAfter == 0 {
				draft.insertAfter = index
			}
			inTasks = strings.EqualFold(line, "## Tasks")
			if inTasks && sawTasks {
				draft.issue(number, "", "Use one Tasks section per project.")
			}
			if inTasks && !sawTasks {
				draft.tasksLine = number
			}
			sawTasks = sawTasks || inTasks
			task = nil
			continue
		}
		if !inTasks {
			continue
		}
		if heading, ok := strings.CutPrefix(line, "### "); ok {
			match := taskHeading.FindStringSubmatch(heading)
			if match == nil {
				draft.issue(number, "", "Write the task heading as ### TASK-01 Task title.")
				task = nil
				continue
			}
			title := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(match[2]), "- "))
			if draft.insertAfter == 0 {
				draft.insertAfter = index
			}
			task = &draftTask{TaskSpec: TaskSpec{ID: match[1], Title: title}, taskLines: taskLines{number, number}, metadata: map[string]bool{}}
			items = append(items, task)
			continue
		}
		if task == nil {
			continue
		}
		if strings.EqualFold(line, "#### Acceptance criteria") {
			task.criteria = true
			task.last = number
			continue
		}
		if item := listItem.FindStringSubmatch(line); item != nil {
			if task.criteria {
				task.Acceptance = append(task.Acceptance, strings.TrimSpace(item[1]))
				task.last = number
				continue
			}
			field, value, _ := strings.Cut(item[1], ":")
			field, value = strings.ToLower(strings.TrimSpace(field)), strings.TrimSpace(value)
			if field == "depends on" || field == "agent" || field == "hold" || field == "codex chat" {
				if task.metadata[field] {
					draft.issue(number, task.ID, "Specify "+field+" once.")
				}
				task.metadata[field] = true
				task.last = number
				switch {
				case field == "agent":
					task.Agent = strings.ToLower(value)
					if !validAgent(task.Agent) {
						draft.issue(number, task.ID, "Use codex or claude for the agent override.")
					}
				case field == "hold":
					task.Hold = value
					if value == "" {
						draft.issue(number, task.ID, "Describe what needs to be resolved in the hold reason.")
					}
				case field == "codex chat":
					task.OriginSession = strings.ToLower(value)
					if !codexChatID.MatchString(value) {
						draft.issue(number, task.ID, "Use the originating Codex chat ID.")
					}
				case value != "" && !strings.EqualFold(value, "none"):
					for _, id := range strings.Fields(strings.ReplaceAll(value, ",", " ")) {
						id = strings.Trim(id, "`")
						if !slices.Contains(task.Dependencies, id) {
							task.Dependencies = append(task.Dependencies, id)
						}
					}
				}
				continue
			}
		}
		if !task.criteria {
			task.description = append(task.description, strings.TrimRight(raw, "\r"))
			if line != "" {
				task.last = number
			}
		}
	}
	if !sawTasks {
		draft.issue(1, "", "Add a ## Tasks section.")
	} else if draft.insertAfter == 0 {
		draft.insertAfter = len(lines)
	}
	byID := make(map[string]*draftTask, len(items))
	for _, item := range items {
		item.Description = strings.TrimSpace(strings.Join(item.description, "\n"))
		if byID[item.ID] != nil {
			draft.issue(item.first, item.ID, "This task ID is already used in this plan.")
			continue
		}
		byID[item.ID] = item
		if item.Title == "" || (item.Hold == "" && (item.Description == "" || len(item.Acceptance) == 0)) {
			draft.issue(item.first, item.ID, "Provide a title, description, and at least one acceptance criterion.")
		}
		draft.taskLines[item.ID] = item.taskLines
		draft.Tasks = append(draft.Tasks, item.TaskSpec)
	}
	for _, item := range items {
		for _, id := range item.Dependencies {
			if byID[id] == nil {
				draft.issue(item.first, item.ID, fmt.Sprintf("Prerequisite %s is missing from this plan.", id))
			}
		}
	}
	marks := make(map[string]uint8, len(byID))
	var visit func(*draftTask)
	visit = func(item *draftTask) {
		marks[item.ID] = 1
		for _, id := range item.Dependencies {
			if marks[id] == 1 {
				draft.issue(item.first, item.ID, "Dependency cycle through "+id+".")
			} else if dependency := byID[id]; dependency != nil && marks[id] == 0 {
				visit(dependency)
			}
		}
		marks[item.ID] = 2
	}
	for _, item := range items {
		if marks[item.ID] == 0 {
			visit(item)
		}
	}
	return draft
}

func (d Draft) taskForQueue(id string) (TaskSpec, error) {
	byID := make(map[string]TaskSpec, len(d.Tasks))
	for _, spec := range d.Tasks {
		byID[spec.ID] = spec
	}
	related := map[string]bool{}
	var include func(string)
	include = func(id string) {
		if related[id] {
			return
		}
		related[id] = true
		for _, dependency := range byID[id].Dependencies {
			include(dependency)
		}
	}
	include(id)
	for _, issue := range d.Issues {
		if issue.Task == "" || related[issue.Task] {
			return TaskSpec{}, fmt.Errorf("line %d: %s", issue.Line, issue.Reason)
		}
	}
	spec, ok := byID[id]
	if !ok {
		return TaskSpec{}, fmt.Errorf("task %q is missing from the saved plan", id)
	}
	return spec, nil
}

func (d *Draft) issue(line int, task, reason string) {
	d.Issues = append(d.Issues, PlanIssue{Line: line, Task: task, Reason: reason})
}

func revisionOf(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
