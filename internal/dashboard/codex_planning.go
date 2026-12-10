// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func (c *Codex) loadPlanningInstructions(ctx context.Context, setup codexPlanningSetup, markAttempt func() error) error {
	id := setup.Session.ID
	client, err := c.connected(ctx)
	if err != nil {
		return err
	}
	if err := c.restoreSubscription(ctx, client, id); err != nil {
		return fmt.Errorf("resume Codex Planning Chat %s: %w", id, err)
	}
	if setup.GuideUnsent {
		// Record possible delivery before the append so a lost response or runner restart can be reconciled.
		if err := markAttempt(); err != nil {
			return err
		}
	} else {
		// App Server serializes thread/read with appends to this thread.
		thread, err := readCodexThread(ctx, client, id, false)
		if err != nil {
			return fmt.Errorf("confirm saved guide for Codex Planning Chat %s: %w", id, err)
		}
		saved, err := savedCodexPlanningGuide(ctx, thread, setup.Instructions)
		if err != nil {
			return fmt.Errorf("confirm saved guide for Codex Planning Chat %s: %w", id, err)
		}
		if saved {
			return nil
		}
	}
	items := []map[string]any{{"type": "message", "role": "developer", "content": []map[string]string{
		{"type": "input_text", "text": setup.Instructions},
	}}}
	if err := client.call(ctx, "thread/inject_items", map[string]any{"threadId": id, "items": items}, nil); err != nil {
		return fmt.Errorf("load Codex planning instructions: %w", err)
	}
	return nil
}

// App Server stores injected developer messages in the rollout before the first user turn.
func savedCodexPlanningGuide(ctx context.Context, thread codexThread, instructions string) (bool, error) {
	if !filepath.IsAbs(thread.Path) || !strings.HasSuffix(filepath.Base(thread.Path), "-"+thread.ID+".jsonl") {
		return false, errors.New("Codex rollout path is unavailable")
	}
	info, err := os.Lstat(thread.Path)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("Codex rollout must be a regular file")
	}
	file, err := os.Open(thread.Path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	lines.Buffer(make([]byte, 64<<10), 32<<20)
	var verifiedThread bool
	for lines.Scan() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var record struct {
			Type    string
			Payload struct {
				ID      string
				Type    string
				Role    string
				Content json.RawMessage
			}
		}
		if err := json.Unmarshal(lines.Bytes(), &record); err != nil {
			return false, err
		}
		if record.Type == "session_meta" {
			if record.Payload.ID != thread.ID {
				return false, errors.New("Codex rollout belongs to a different thread")
			}
			verifiedThread = true
		}
		if verifiedThread && record.Type == "response_item" && record.Payload.Type == "message" && record.Payload.Role == "developer" {
			var content []struct{ Type, Text string }
			if err := json.Unmarshal(record.Payload.Content, &content); err != nil {
				return false, err
			}
			if len(content) == 1 && content[0].Type == "input_text" && content[0].Text == instructions {
				return true, nil
			}
		}
	}
	if err := lines.Err(); err != nil {
		return false, err
	}
	if !verifiedThread {
		return false, errors.New("Codex rollout does not identify the reserved thread")
	}
	return false, nil
}
