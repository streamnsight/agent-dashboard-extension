// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"agentdashboard/internal/dashboard"
	"agentdashboard/internal/runnerplatform"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: agent-dashboard-runner serve|hook|chat-intake|project-agent [--data-dir <directory>]")
	}
	if args[0] == "--version" {
		fmt.Println(dashboard.Version)
		return nil
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	dataDir := flags.String("data-dir", "", "Agent Dashboard data directory")
	codex := flags.String("codex", "", "Path to the Codex CLI")
	claude := flags.String("claude", "", "Path to the Claude Code CLI")
	replaceIdentity := flags.String("replace-identity", "", "Process or socket identity of the runner to replace")
	replaceVersion := flags.String("replace-version", "", "Version of the running process to replace")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if (args[0] == "chat-intake" || args[0] == "project-agent") && *dataDir == "" {
		*dataDir = os.Getenv("AGENT_DASHBOARD_DATA_DIR")
	}
	if *dataDir == "" || !filepath.IsAbs(*dataDir) {
		return errors.New("pass an absolute --data-dir path")
	}
	switch args[0] {
	case "serve":
		if (*replaceIdentity == "") != (*replaceVersion == "") {
			return errors.New("pass both --replace-identity and --replace-version to replace a running version")
		}
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		ctx, cancel := runnerplatform.ShutdownContext()
		defer cancel()
		return dashboard.Serve(ctx, dashboard.ServerOptions{DataDir: *dataDir, Executable: executable,
			Codex: *codex, Claude: *claude, ReplaceIdentity: *replaceIdentity, ReplaceVersion: *replaceVersion})
	case "hook":
		input, err := io.ReadAll(io.LimitReader(os.Stdin, 2<<20))
		if err != nil {
			return err
		}
		return dashboard.SaveHook(*dataDir, input)
	case "codex-sidebar":
		return dashboard.CodexSidebar(*dataDir, *codex, flags.Args())
	case "chat-intake":
		return dashboard.RunChatIntake(*dataDir, flags.Args(), os.Stdin, os.Stdout)
	case "project-agent":
		return dashboard.RunProjectAgent(*dataDir, flags.Args(), os.Stdin, os.Stdout)
	default:
		return fmt.Errorf("unknown runner command %q", args[0])
	}
}
