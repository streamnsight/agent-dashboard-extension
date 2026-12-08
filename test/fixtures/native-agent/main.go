package main

import (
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
	case "serve-input-fixture":
		listener, err := net.Listen("unix", args[1])
		if err != nil {
			return err
		}
		defer listener.Close()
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
	default:
		return errors.New("unexpected agent command")
	}
	return nil
}
