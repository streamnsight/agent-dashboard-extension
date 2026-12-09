// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package runnerplatform

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func TestRunnerPipeAndRendezvousArePrivate(t *testing.T) {
	directory := t.TempDir()
	listener, closeEndpoint, err := ListenRunner(directory, "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeEndpoint()

	accepted := make(chan error, 1)
	release := make(chan struct{})
	defer close(release)
	go func() {
		conn, err := listener.Accept()
		accepted <- err
		if err == nil {
			<-release
			_ = conn.Close()
		}
	}()
	endpoint := filepath.Join(directory, "runner.endpoint")
	pipe, err := os.ReadFile(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client, err := winio.DialPipeAccess(ctx, string(pipe), windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	select {
	case err := <-accepted:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	handle := windows.Handle(client.(interface{ Fd() uintptr }).Fd())
	pipeACL, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	fileACL, err := windows.GetNamedSecurityInfo(endpoint, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	sid, err := userSID()
	if err != nil {
		t.Fatal(err)
	}
	expected, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + sid.String() + ")")
	if err != nil {
		t.Fatal(err)
	}
	_, trustee, _ := strings.Cut(expected.String(), ";;;")
	for _, descriptor := range []*windows.SECURITY_DESCRIPTOR{pipeACL, fileACL} {
		sddl := descriptor.String()
		if strings.Count(sddl, "(") != 1 || !strings.HasSuffix(sddl, ";;;"+trustee) {
			t.Fatalf("wanted an ACL with only the current user, got %s", sddl)
		}
	}
}

func TestGitForWindowsDiscoveryWithoutPath(t *testing.T) {
	base := filepath.Join(t.TempDir(), "Program Files")
	t.Setenv("ProgramW6432", base)
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("PATH", "")
	want := filepath.Join(base, "Git", "cmd", "git.exe")
	if err := os.MkdirAll(filepath.Dir(want), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Executable("git", ""); got != want {
		t.Fatalf("Git path is %q, want %q", got, want)
	}
}

func TestDatabaseURIUsesAnEscapedDrivePath(t *testing.T) {
	uri := DatabaseURI(`C:\Users\Space Name\History #100%\dashboard.sqlite`)
	want := "file:///C:/Users/Space%20Name/History%20%23100%25/dashboard.sqlite"
	if got := uri.String(); got != want {
		t.Fatalf("SQLite URI is %q, want %q", got, want)
	}
}
