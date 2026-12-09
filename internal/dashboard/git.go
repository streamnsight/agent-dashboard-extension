// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"agentdashboard/internal/runnerplatform"
)

func gitOutput(ctx context.Context, root string, args ...string) ([]byte, error) {
	output, err := runGit(ctx, root, args...)
	if err != nil {
		return nil, err
	}
	return output, nil
}

func runGit(ctx context.Context, root string, args ...string) ([]byte, error) {
	return runGitWithIndex(ctx, root, "", args...)
}

func runGitWithIndex(ctx context.Context, root, index string, args ...string) ([]byte, error) {
	return runGitWithIndexInput(ctx, root, index, nil, args...)
}

func runGitWithIndexInput(ctx context.Context, root, index string, input []byte, args ...string) ([]byte, error) {
	if root == "" {
		return nil, errors.New("Git working directory is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := gitCommand(ctx, root, args...)
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	if len(input) != 0 {
		cmd.Stdin = bytes.NewReader(input)
	}
	output, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return output, fmt.Errorf("git %s: %s", args[0], bounded(strings.TrimSpace(string(exit.Stderr)), 600))
		}
		return output, fmt.Errorf("git %s: %w", args[0], err)
	}
	return output, nil
}

func gitCommand(ctx context.Context, root string, args ...string) *exec.Cmd {
	cmd := runnerplatform.Command(ctx, runnerplatform.Executable("git", ""), args...)
	cmd.Dir = root
	cmd.Env = sanitizedEnv("GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_CONFIG_COUNT")
	return cmd
}

func gitText(ctx context.Context, root string, args ...string) (string, error) {
	out, err := gitOutput(ctx, root, args...)
	return strings.TrimSpace(string(out)), err
}

func gitLocation(ctx context.Context, directory string) (commonDir, prefix string) {
	out, err := gitOutput(ctx, directory, "rev-parse", "--path-format=absolute", "--git-common-dir", "--show-prefix")
	if err != nil {
		return "", ""
	}
	commonDir, prefix, _ = strings.Cut(strings.TrimSuffix(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n"), "\n")
	return commonDir, prefix
}

func defaultIntegration(ctx context.Context, root string) string {
	for _, branch := range []string{"dev", "main", "master"} {
		if _, err := gitText(ctx, root, "show-ref", "--verify", "refs/heads/"+branch); err == nil {
			return branch
		}
	}
	branch, _ := gitText(ctx, root, "symbolic-ref", "--quiet", "--short", "HEAD")
	return branch
}

func integrationBranch(ctx context.Context, project Project) string {
	if project.IntegrationBranch != "" {
		return project.IntegrationBranch
	}
	return defaultIntegration(ctx, project.Path)
}

func integrationHead(ctx context.Context, project Project) (string, error) {
	branch := integrationBranch(ctx, project)
	if branch != "" {
		if head, err := gitText(ctx, project.Path, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}"); err == nil {
			return head, nil
		}
	}
	return "", errors.New("create an initial Git commit and select an existing integration branch in Project Settings")
}

func prepareWorktree(ctx context.Context, project Project, run Run) error {
	if info, err := os.Stat(run.Worktree); err == nil && info.IsDir() {
		root, rootErr := gitText(ctx, run.Worktree, "rev-parse", "--show-toplevel")
		branch, branchErr := gitText(ctx, run.Worktree, "symbolic-ref", "--short", "HEAD")
		if rootErr == nil && branchErr == nil && inside(run.Worktree, root) && inside(root, run.Worktree) && branch == run.Branch {
			return nil
		}
		return errors.New("the worktree path exists with a different Git checkout")
	}
	if err := os.MkdirAll(filepath.Dir(run.Worktree), 0o700); err != nil {
		return err
	}
	if _, err := gitText(ctx, project.Path, "show-ref", "--verify", "refs/heads/"+run.Branch); err == nil {
		_, err = gitText(ctx, project.Path, "worktree", "add", "--", run.Worktree, run.Branch)
		return err
	}
	_, err := gitText(ctx, project.Path, "worktree", "add", "-b", run.Branch, "--", run.Worktree, run.Base)
	return err
}

type ChangedFile struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

func changedFiles(ctx context.Context, run Run) ([]ChangedFile, error) {
	base := run.Base
	if base == "" {
		base = "HEAD"
	}
	out, err := gitOutput(ctx, run.Worktree, "diff", "--name-status", "--no-renames", "-z", base, "--")
	if err != nil {
		return nil, err
	}
	untracked, err := gitOutput(ctx, run.Worktree, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	var files []ChangedFile
	parts := strings.Split(string(out), "\x00")
	for i := 0; i+1 < len(parts) && parts[i] != ""; i += 2 {
		files = append(files, ChangedFile{Path: parts[i+1], Status: parts[i]})
	}
	for _, name := range strings.Split(string(untracked), "\x00") {
		if name != "" {
			files = append(files, ChangedFile{Path: name, Status: "?"})
		}
	}
	slices.SortFunc(files, func(a, b ChangedFile) int { return strings.Compare(a.Path, b.Path) })
	return files, nil
}

func originalFile(ctx context.Context, run Run, name string) (string, error) {
	if run.Worktree == "" || name == "." || filepath.IsAbs(name) || !inside(run.Worktree, filepath.Join(run.Worktree, name)) {
		return "", errors.New("file is outside this worktree")
	}
	base := run.Base
	if base == "" {
		base = "HEAD"
	}
	content, err := gitOutput(ctx, run.Worktree, "show", base+":"+filepath.ToSlash(filepath.Clean(name)))
	if err != nil {
		return "", err
	}
	return string(content), nil
}

var commitID = regexp.MustCompile(`^[a-fA-F0-9]{7,64}$`)

func verifyIntegration(ctx context.Context, project *Project, run *Run, commit, deliverable string) (string, error) {
	if project == nil || run == nil || run.Worktree == "" {
		if strings.TrimSpace(deliverable) == "" {
			return "", errors.New("record the accepted deliverable")
		}
		return "", nil
	}
	files, changesErr := changedFiles(ctx, *run)
	if changesErr != nil && !run.Imported {
		return "", changesErr
	}
	if len(files) == 0 && strings.TrimSpace(commit) == "" {
		if strings.TrimSpace(deliverable) == "" {
			return "", errors.New("record the accepted deliverable or the integration commit")
		}
		return "", nil
	}
	accepted, err := integratedCommit(ctx, *project, commit)
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return accepted, nil
	}
	status, err := gitOutput(ctx, run.Worktree, "status", "--porcelain", "-z")
	if err != nil {
		return "", err
	}
	if len(status) != 0 {
		return "", errors.New("commit the reviewed changes in the worktree before accepting them")
	}
	last, err := gitText(ctx, run.Worktree, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if _, err := gitText(ctx, project.Path, "merge-base", "--is-ancestor", last, accepted); err == nil {
		return accepted, nil
	}
	args := []string{"diff", "--quiet", last, accepted, "--"}
	for _, file := range files {
		args = append(args, ":(top,literal)"+file.Path)
	}
	if _, err := gitOutput(ctx, project.Path, args...); err != nil {
		return "", errors.New("the accepted commit does not contain the reviewed worktree changes")
	}
	return accepted, nil
}

func integratedCommit(ctx context.Context, project Project, commit string) (string, error) {
	commit = strings.TrimSpace(commit)
	if !commitID.MatchString(commit) {
		return "", errors.New("enter the Git commit that includes these changes on the integration branch")
	}
	integration, err := integrationHead(ctx, project)
	if err != nil {
		return "", err
	}
	accepted, err := gitText(ctx, project.Path, "rev-parse", "--verify", commit+"^{commit}")
	if err != nil {
		return "", errors.New("the integration commit could not be resolved")
	}
	if _, err := gitText(ctx, project.Path, "merge-base", "--is-ancestor", accepted, integration); err != nil {
		return "", errors.New("that commit is outside the project's integration branch")
	}
	return accepted, nil
}

func sanitizedEnv(omit ...string) []string {
	var result []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if !slices.Contains(omit, key) {
			result = append(result, entry)
		}
	}
	return result
}

func bounded(value string, length int) string {
	if len(value) <= length {
		return value
	}
	return strings.ToValidUTF8(value[:length], "") + "…"
}
