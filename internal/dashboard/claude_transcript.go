// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const claudeTranscriptTail = 256 << 10

var claudeSessionUUID = regexp.MustCompile(`(?i)^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var claudeDirectorySeparator = regexp.MustCompile(`[^A-Za-z0-9]`)

func claudeTranscript(session Session) []claudeTranscriptEntry {
	if file := claudeTranscriptPath(session); file != "" {
		return readClaudeTranscript(file, session.ID)
	}
	return nil
}

func claudeTranscriptPath(session Session) string {
	config := claudeConfigDirectory()
	if config == "" || !claudeSessionUUID.MatchString(session.ID) {
		return ""
	}
	projects := filepath.Join(config, "projects")
	filename := strings.ToLower(session.ID) + ".jsonl"
	if session.CWD != "" {
		project := claudeDirectorySeparator.ReplaceAllString(filepath.Clean(session.CWD), "-")
		if file := filepath.Join(projects, project, filename); claudeSavedTranscript(file) {
			return file
		}
	}
	// Claude can store sessions from a worktree under another directory for the repository.
	directories, _ := os.ReadDir(projects)
	for _, directory := range directories {
		if !directory.IsDir() {
			continue
		}
		if file := filepath.Join(projects, directory.Name(), filename); claudeSavedTranscript(file) {
			return file
		}
	}
	return ""
}

func claudeSavedTranscript(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

type claudeContentBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"`
	IsError bool            `json:"is_error"`
}

type claudeTranscriptEntry struct {
	Type      string          `json:"type"`
	SessionID string          `json:"sessionId"`
	Sidechain bool            `json:"isSidechain"`
	APIError  bool            `json:"isApiErrorMessage"`
	Error     json.RawMessage `json:"error"`
	Message   struct {
		ID      string          `json:"id"`
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// Look for the first real model reply. Local commands and synthetic errors also write transcripts.
func claudeHasModelReply(ctx context.Context, path, id string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return false
	}
	lines := bufio.NewScanner(file)
	lines.Buffer(make([]byte, 64<<10), 32<<20)
	for ctx.Err() == nil && lines.Scan() {
		var entry claudeTranscriptEntry
		if json.Unmarshal(lines.Bytes(), &entry) == nil && strings.EqualFold(entry.SessionID, id) &&
			entry.Type == "assistant" && !entry.Sidechain && !entry.APIError &&
			entry.Message.ID != "" && entry.Message.Model != "" && entry.Message.Model != "<synthetic>" {
			return true
		}
	}
	return false
}

func readClaudeTranscript(path, id string) []claudeTranscriptEntry {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	offset := max(0, info.Size()-claudeTranscriptTail)
	contents, err := io.ReadAll(io.NewSectionReader(file, offset, claudeTranscriptTail))
	if err != nil {
		return nil
	}
	if offset > 0 {
		_, contents, _ = bytes.Cut(contents, []byte{'\n'})
	}
	var transcript []claudeTranscriptEntry
	for _, line := range bytes.Split(contents, []byte{'\n'}) {
		var entry claudeTranscriptEntry
		if json.Unmarshal(line, &entry) != nil || entry.Sidechain ||
			(entry.SessionID != "" && !strings.EqualFold(entry.SessionID, id)) ||
			(entry.Type != "user" && entry.Type != "assistant") {
			continue
		}
		transcript = append(transcript, entry)
	}
	return transcript
}

func claudeTranscriptUsageLimit(session Session) (limited, observed bool) {
	transcript := claudeTranscript(session)
	for i := len(transcript) - 1; i >= 0; i-- {
		entry := transcript[i]
		if entry.Type == "assistant" {
			var category string
			return entry.APIError && json.Unmarshal(entry.Error, &category) == nil && category == "rate_limit", true
		}
	}
	return false, false
}

func claudeTranscriptActivity(session Session) []Activity {
	var activity []Activity
	for _, entry := range claudeTranscript(session) {
		var direct string
		if json.Unmarshal(entry.Message.Content, &direct) == nil {
			if text := bounded(strings.TrimSpace(direct), 12000); text != "" {
				activity = append(activity, Activity{Kind: entry.Type, Text: text})
			}
			continue
		}
		var blocks []claudeContentBlock
		if json.Unmarshal(entry.Message.Content, &blocks) == nil {
			for _, block := range blocks {
				item := block.activity(entry.Type)
				if item.Text != "" {
					activity = append(activity, item)
				}
			}
		}
	}
	return activity[max(0, len(activity)-80):]
}

func (block claudeContentBlock) activity(role string) Activity {
	item := Activity{Kind: role}
	switch block.Type {
	case "text":
		item.Text = block.Text
	case "tool_use":
		item.Kind, item.Text = "tool", block.Name
		if block.Name == "Bash" {
			var input struct{ Command string }
			if json.Unmarshal(block.Input, &input) == nil && input.Command != "" {
				item.Kind, item.Text = "command", input.Command
			}
		}
	case "tool_result":
		item.Kind = "output"
		if block.IsError {
			item.Status = "error"
		}
		if json.Unmarshal(block.Content, &item.Text) != nil {
			var chunks []claudeContentBlock
			_ = json.Unmarshal(block.Content, &chunks)
			var text []string
			for _, chunk := range chunks {
				if chunk.Type == "text" && chunk.Text != "" {
					text = append(text, chunk.Text)
				}
			}
			item.Text = strings.Join(text, "\n")
		}
	}
	item.Text = bounded(strings.TrimSpace(item.Text), 12000)
	return item
}
