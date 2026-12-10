// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"agentdashboard/test/fixtures/codexinput"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	switch args[0] {
	case "serve-input-fixture", "serve-review-fixture":
		listener, err := net.Listen("unix", args[1])
		if err != nil {
			return err
		}
		defer listener.Close()
		if args[0] == "serve-review-fixture" {
			return http.Serve(listener, &codexinput.ReviewServer{})
		}
		return http.Serve(listener, &codexinput.Server{})
	case "--version":
		fmt.Println("2.1.337 (Claude Code)")
	case "--setting-sources":
		switch {
		case slices.Contains(args, "auth"):
			fmt.Println(`{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","subscriptionType":"max"}`)
		case slices.Contains(args, "--bg") && !slices.Contains(args, "--session-id"):
			fmt.Println("backgrounded · 0b94fdbb · Dashboard fixture\n  claude attach 0b94fdbb    open in this terminal")
		default:
			return errors.New("unexpected Claude arguments")
		}
	case "agents":
		data, err := os.ReadFile(filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "inventory.json"))
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(data)
		return err
	case "app-server":
		data, err := json.Marshal(args)
		if err != nil {
			return err
		}
		return os.WriteFile(os.Getenv("AGENT_DASHBOARD_TEST_CODEX_ARGS"), data, 0o600)
	case "resume":
		receipt := os.Getenv("AGENT_DASHBOARD_TEST_PLANNING_RESUME")
		if receipt == "" {
			return errors.New("unexpected Codex resume")
		}
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		_, previous := os.Stat(receipt)
		file, err := os.OpenFile(receipt, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		err = json.NewEncoder(file).Encode(map[string]any{"args": args, "cwd": cwd})
		_ = file.Close()
		if err != nil {
			return err
		}
		if os.IsNotExist(previous) {
			return errors.New("fixture terminal failed during startup")
		}
		fmt.Println("Codex fixture resumed")
		_ = bufio.NewScanner(os.Stdin).Scan()
	default:
		return errors.New("unexpected agent command")
	}
	return nil
}
