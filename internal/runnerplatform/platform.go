// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package runnerplatform

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

var ErrRunnerRunning = errors.New("an Agent Dashboard runner is already using this data directory")

func LockRunner(directory string) (*os.File, error) {
	return lockRunnerFile(directory, "runner.lock")
}

func LockRunnerStartup(directory string) (*os.File, error) {
	return lockRunnerFile(directory, "runner-startup.lock")
}

// LockFile acquires a nonblocking exclusive lock until file is closed.
func LockFile(file *os.File) error { return lockFile(file) }

func lockRunnerFile(directory, filename string) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(directory, filename), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(lock); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

func socketDirectoryHash(directory string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(directory)))[:20]
}

// RemoveSocket only removes a socket. A regular file or symlink at the path
// must be left alone.
func RemoveSocket(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("the socket path %s is occupied", path)
	}
	return os.Remove(path)
}

func ShutdownContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func DatabaseURI(filename string) url.URL {
	path := filepath.ToSlash(filename)
	if filepath.VolumeName(filename) != "" && !strings.HasPrefix(path, "/") {
		// SQLite expects drive paths in file:///C:/... form.
		path = "/" + path
	}
	return url.URL{Scheme: "file", Path: path}
}

func Executable(name, configured string) string {
	if configured != "" {
		if binary, err := LookPath(configured); err == nil {
			return binary
		}
		return configured
	}
	if binary, err := LookPath(name); err == nil {
		return binary
	}
	for _, candidate := range executableCandidates(name) {
		if binary, err := LookPath(candidate); err == nil {
			return binary
		}
	}
	return name
}
