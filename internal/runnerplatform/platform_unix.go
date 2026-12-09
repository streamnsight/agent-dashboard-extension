//go:build darwin || linux

// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package runnerplatform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
)

func lockFile(file *os.File) error {
	err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrRunnerRunning
	}
	return err
}

func owned(info os.FileInfo) bool {
	owner, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(owner.Uid) == os.Getuid()
}

func OwnedSocket(_ string, info os.FileInfo) bool {
	return info.Mode()&os.ModeSocket != 0 && owned(info)
}

func LegacySocketIdentity(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !OwnedSocket(path, info) {
		return "", errors.New("the previous runner socket is unavailable")
	}
	stat := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("socket:%d:%d:%d", uint64(stat.Dev), stat.Ino, info.ModTime().UnixNano()), nil
}

func SocketDirectory(dataDir string) (string, error) {
	info, err := os.Stat(dataDir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || !owned(info) || info.Mode().Perm()&0o022 != 0 {
		return "", errors.New("the runner data directory must be owned and writable only by the current user")
	}
	if len(filepath.Join(dataDir, "runner.sock")) < 100 && info.Mode().Perm()&0o077 == 0 {
		return dataDir, nil
	}
	path := fmt.Sprintf("/tmp/agent-dashboard-%d-%s", os.Getuid(), socketDirectoryHash(dataDir))
	if err := os.Mkdir(path, 0o700); err != nil && !os.IsExist(err) {
		return "", err
	}
	info, err = os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || !owned(info) || info.Mode().Perm() != 0o700 {
		return "", errors.New("the runner socket directory is unavailable")
	}
	return path, nil
}

func ListenRunner(_ string, socketDir string) (net.Listener, func(), error) {
	path := filepath.Join(socketDir, "runner.sock")
	if err := RemoveSocket(path); err != nil {
		return nil, nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		return nil, nil, err
	}
	return listener, func() { _ = listener.Close() }, nil
}

func DialRunner(ctx context.Context, dataDir string) (net.Conn, error) {
	socketDir, err := SocketDirectory(dataDir)
	if err != nil {
		return nil, err
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(socketDir, "runner.sock"))
}

func Command(ctx context.Context, binary string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, binary, args...)
}

func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func RunInPlace(binary string, args []string) error {
	return syscall.Exec(binary, append([]string{binary}, args...), os.Environ())
}

func LookPath(name string) (string, error) { return exec.LookPath(name) }

func executableCandidates(name string) []string {
	home, _ := os.UserHomeDir()
	var candidates []string
	if home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", name))
	}
	if runtime.GOOS == "darwin" {
		candidates = append(candidates, filepath.Join("/opt/homebrew/bin", name))
	}
	candidates = append(candidates, filepath.Join("/usr/local/bin", name), filepath.Join("/usr/bin", name))
	if name == "codex" {
		arch := "linux-x86_64"
		if runtime.GOOS == "darwin" {
			arch = "macos-aarch64"
			if runtime.GOARCH == "amd64" {
				arch = "macos-x86_64"
			}
		}
		if home != "" {
			candidates = append(candidates, filepath.Join(home, ".codex", "bin", "codex"))
			bundled, _ := filepath.Glob(filepath.Join(home, ".vscode", "extensions", "openai.chatgpt-*", "bin", arch, "codex"))
			slices.Reverse(bundled)
			candidates = append(candidates, bundled...)
		}
		if runtime.GOOS == "darwin" {
			candidates = append(candidates, "/Applications/ChatGPT.app/Contents/Resources/codex-cli/bin/codex")
		}
	}
	return candidates
}

func HookCommand(binary, dataDir string) string {
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	return quote(binary) + " hook --data-dir " + quote(dataDir)
}
