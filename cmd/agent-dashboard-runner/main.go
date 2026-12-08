package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"agentdashboard/internal/dashboard"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: agent-dashboard-runner serve|hook|chat-intake [--data-dir <directory>]")
	}
	if args[0] == "--version" {
		fmt.Println(dashboard.Version)
		return nil
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	dataDir := flags.String("data-dir", "", "Agent Dashboard data directory")
	codex := flags.String("codex", "", "Path to the Codex CLI")
	claude := flags.String("claude", "", "Path to the Claude Code CLI")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if args[0] == "chat-intake" && *dataDir == "" {
		*dataDir = os.Getenv("AGENT_DASHBOARD_DATA_DIR")
		if *dataDir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			*dataDir = filepath.Join(home, "Library", "Application Support", "Agent Dashboard")
		}
	}
	if *dataDir == "" || !filepath.IsAbs(*dataDir) {
		return errors.New("pass an absolute --data-dir path")
	}
	switch args[0] {
	case "serve":
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return dashboard.Serve(ctx, dashboard.ServerOptions{DataDir: *dataDir, Executable: executable, Codex: *codex, Claude: *claude})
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
	default:
		return fmt.Errorf("unknown runner command %q", args[0])
	}
}
