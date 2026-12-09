// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package runnerplatform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const runnerPipePrefix = `\\.\pipe\agent-dashboard-`

func LegacySocketIdentity(_ string) (string, error) {
	return "", errors.New("the previous runner did not report a process ID")
}

func lockFile(file *os.File) error {
	err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return ErrRunnerRunning
	}
	return err
}

func userSID() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return user.User.Sid, nil
}

func OwnedSocket(path string, info os.FileInfo) bool {
	if info.Mode()&os.ModeSocket == 0 {
		return false
	}
	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := descriptor.Owner()
	sid, sidErr := userSID()
	return err == nil && sidErr == nil && owner != nil && owner.Equals(sid)
}

func SocketDirectory(dataDir string) (string, error) {
	// Native Codex creates and secures the parent of its own AF_UNIX socket.
	// Leave this directory separate from the dashboard's named pipe and state.
	directory := filepath.Join(dataDir, "codex")
	if len(filepath.Join(directory, "codex.sock")) >= 100 {
		directory = filepath.Join(os.TempDir(), "ade-"+socketDirectoryHash(dataDir)[:12])
	}
	return directory, nil
}

func ListenRunner(dataDir string, _ string) (net.Listener, func(), error) {
	sid, err := userSID()
	if err != nil {
		return nil, nil, err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, nil, err
	}
	pipe := runnerPipePrefix + hex.EncodeToString(nonce[:])
	private := "D:P(A;;GA;;;" + sid.String() + ")"
	listener, err := winio.ListenPipe(pipe, &winio.PipeConfig{SecurityDescriptor: private})
	if err != nil {
		return nil, nil, err
	}
	// The random name prevents pre-creation of the pipe. Publish it in the
	// per-user data directory after the listener has acquired the name.
	endpoint := filepath.Join(dataDir, "runner.endpoint")
	if err := publishPipe(endpoint, pipe, private); err != nil {
		_ = listener.Close()
		return nil, nil, err
	}
	return listener, func() {
		_ = listener.Close()
		_ = os.Remove(endpoint)
	}, nil
}

func DialRunner(ctx context.Context, dataDir string) (net.Conn, error) {
	endpoint, err := os.ReadFile(filepath.Join(dataDir, "runner.endpoint"))
	if err != nil {
		return nil, err
	}
	pipe := string(endpoint)
	nonce, ok := strings.CutPrefix(pipe, runnerPipePrefix)
	if !ok || len(nonce) != 32 {
		return nil, errors.New("the runner pipe endpoint is invalid")
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return nil, errors.New("the runner pipe endpoint is invalid")
	}
	return winio.DialPipeContext(ctx, pipe)
}

func publishPipe(endpoint, pipe, private string) error {
	descriptor, err := windows.SecurityDescriptorFromString(private)
	if err != nil {
		return err
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(endpoint), ".runner-endpoint-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := file.Close(); err != nil {
		return err
	}
	if err := windows.SetNamedSecurityInfo(file.Name(), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		return err
	}
	if err := os.WriteFile(file.Name(), []byte(pipe), 0o600); err != nil {
		return err
	}
	return os.Rename(file.Name(), endpoint)
}

func Command(ctx context.Context, binary string, args ...string) *exec.Cmd {
	path, err := LookPath(binary)
	if err == nil {
		binary = path
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	if err != nil {
		cmd.Err = err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd
}

func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP}
}

func RunInPlace(binary string, args []string) error {
	cmd := exec.Command(binary, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func LookPath(name string) (string, error) {
	switch extension := filepath.Ext(name); {
	case extension == "":
		name += ".exe"
	case !strings.EqualFold(extension, ".exe"):
		return "", fmt.Errorf("use a native .exe path for %s", name)
	}
	return exec.LookPath(name)
}

func executableCandidates(name string) []string {
	var candidates []string
	home, _ := os.UserHomeDir()
	if home != "" {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", name+".exe"))
	}
	if name == "git" {
		for _, base := range []string{os.Getenv("ProgramW6432"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
			if base != "" {
				candidates = append(candidates, filepath.Join(base, "Git", "cmd", "git.exe"))
			}
		}
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			candidates = append(candidates, filepath.Join(local, "Programs", "Git", "cmd", "git.exe"))
		}
	}
	if name == "codex" && home != "" {
		candidates = append(candidates, filepath.Join(home, ".codex", "bin", "codex.exe"))
		bundled, _ := filepath.Glob(filepath.Join(home, ".vscode", "extensions", "openai.chatgpt-*", "bin", "windows-x86_64", "codex.exe"))
		slices.Reverse(bundled)
		candidates = append(candidates, bundled...)
	}
	return candidates
}

func HookCommand(binary, dataDir string) string {
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	return "& " + quote(binary) + " hook --data-dir " + quote(dataDir)
}
