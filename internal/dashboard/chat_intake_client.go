// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"agentdashboard/internal/runnerplatform"
)

// RunChatIntake is the bundled runner's entry point from a local Codex chat.
func RunChatIntake(dataDir string, args []string, input io.Reader, output io.Writer) error {
	if len(args) != 1 || (args[0] != "status" && args[0] != "capture") {
		return errors.New("usage: agent-dashboard-runner chat-intake [--data-dir directory] status|capture")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	request := apiRequest{Action: "chatIntake", Path: cwd, SessionID: os.Getenv("CODEX_THREAD_ID")}
	if args[0] == "capture" {
		request.Capture, err = readLocalRequest[chatTaskRequest](input)
		if err != nil {
			return err
		}
	}
	return callLocalRunner(dataDir, request, output)
}

func RunProjectAgent(dataDir string, args []string, input io.Reader, output io.Writer) error {
	if len(args) != 3 || (args[0] != "claim" && args[0] != "review") {
		return errors.New("usage: agent-dashboard-runner project-agent --data-dir directory claim|review turn-id task-id")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	request := apiRequest{Action: "claimAssignment", Path: cwd,
		SessionID: os.Getenv("CODEX_THREAD_ID"), AssignmentID: args[1], TaskID: args[2]}
	if args[0] == "review" {
		request.Action = "submitProjectReview"
		request.Review, err = readLocalRequest[projectReviewReport](input)
		if err != nil {
			return err
		}
	}
	return callLocalRunner(dataDir, request, output)
}

func readLocalRequest[T any](input io.Reader) (*T, error) {
	decoder := json.NewDecoder(io.LimitReader(input, 1<<20))
	decoder.DisallowUnknownFields()
	var request *T
	if err := decoder.Decode(&request); err != nil {
		return nil, fmt.Errorf("read JSON from stdin: %w", err)
	}
	if request == nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errors.New("pass exactly one JSON object on stdin")
	}
	return request, nil
}

func callLocalRunner(dataDir string, request apiRequest, output io.Writer) error {
	directory, err := canonicalDirectory(dataDir)
	if err != nil {
		return errors.New("start the Agent Dashboard runner and retry the request")
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return runnerplatform.DialRunner(ctx, directory)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 55 * time.Second}
	return postLocalRunner(context.Background(), client, request, output)
}

func postLocalRunner(ctx context.Context, client *http.Client, request apiRequest, output io.Writer) error {
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	rpc, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/rpc", bytes.NewReader(body))
	if err != nil {
		return err
	}
	rpc.Header.Set("Content-Type", "application/json")
	response, err := client.Do(rpc)
	if err != nil {
		return fmt.Errorf("check that the Agent Dashboard runner is started, then retry the same request (%w)", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		var failure struct{ Error string }
		if err := json.NewDecoder(response.Body).Decode(&failure); err != nil {
			return fmt.Errorf("Agent Dashboard returned %s", response.Status)
		}
		return errors.New(failure.Error)
	}
	_, err = io.Copy(output, response.Body)
	return err
}
