package dashboard

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

// CodexSidebar connects the official extension's stdio client to the Codex App Server
// the dashboard already uses. Other CLI commands use the original executable.
func CodexSidebar(dataDir, binary string, args []string) error {
	if slices.Contains(args, "app-server") && slices.Contains(args, "--analytics-default-enabled") {
		dir, err := SocketDirectory(dataDir)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		conn, err := dialCodexSocket(ctx, filepath.Join(dir, "codex.sock"))
		cancel()
		if err == nil {
			defer conn.Close()
			shutdown, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			go func() {
				<-shutdown.Done()
				_ = conn.Close()
			}()
			marker := filepath.Join(dir, fmt.Sprintf("codex-sidebar-%d", os.Getppid()))
			if err := os.WriteFile(marker, []byte(fmt.Sprint(os.Getpid())), 0o600); err != nil {
				return err
			}
			defer os.Remove(marker)
			return relayCodexSidebar(conn)
		}
	}
	native, err := exec.LookPath(defaultExecutable(CodexAgent, binary))
	if err != nil && binary != "" {
		native, err = exec.LookPath(defaultExecutable(CodexAgent, ""))
	}
	if err != nil {
		return err
	}
	return syscall.Exec(native, append([]string{native}, args...), os.Environ())
}

func relayCodexSidebar(conn *websocket.Conn) error {
	go func() {
		defer conn.Close()
		input := bufio.NewScanner(os.Stdin)
		input.Buffer(make([]byte, 64<<10), 32<<20)
		for input.Scan() {
			if conn.SetWriteDeadline(time.Now().Add(6*time.Second)) != nil || conn.WriteMessage(websocket.TextMessage, input.Bytes()) != nil {
				return
			}
		}
	}()
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			return nil
		}
		if _, err := fmt.Fprintln(os.Stdout, string(message)); err != nil {
			return err
		}
	}
}
