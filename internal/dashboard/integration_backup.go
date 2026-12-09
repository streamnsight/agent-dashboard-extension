// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

func checkIntegrationFilters(ctx context.Context, checkout, gitDir, candidate string, changed []string) error {
	if len(changed) == 0 {
		return nil
	}
	out, err := gitOutput(ctx, checkout, "config", "--type=bool", "--get-regexp", `^filter\..*\.required$`)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil
		}
		return err
	}
	if !slices.Contains(strings.Fields(string(out)), "true") {
		return nil
	}

	// Check required filters with the checkout's configuration and a candidate
	// index. Leave the original files and their index stat entries untouched.
	directory, err := os.MkdirTemp(gitDir, "agent-dashboard-filter-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	index := filepath.Join(directory, "index")
	if _, err := runGitWithIndex(ctx, checkout, index, "read-tree", candidate); err != nil {
		return err
	}
	files, err := runGitWithIndex(ctx, checkout, index, "ls-files", "-z")
	if err != nil {
		return err
	}
	var inputs []byte
	paths := map[string]bool{}
	for _, name := range changed {
		paths[name] = true
	}
	for _, name := range strings.Split(strings.TrimSuffix(string(files), "\x00"), "\x00") {
		if paths[name] {
			inputs = append(append(inputs, name...), 0)
		}
	}
	if len(inputs) == 0 {
		return nil
	}
	if sparse, _ := gitText(ctx, checkout, "config", "--bool", "--get", "core.sparseCheckout"); sparse == "true" {
		// Only preflight paths this checkout can materialize. Older Git
		// versions can still apply and roll back without check-rules.
		inputs, err = runGitWithIndexInput(ctx, checkout, index, inputs, "sparse-checkout", "check-rules", "-z")
		if err != nil || len(inputs) == 0 {
			return nil
		}
	}
	prefix := filepath.ToSlash(filepath.Join(directory, "files")) + "/"
	_, err = runGitWithIndexInput(ctx, checkout, index, inputs, "checkout-index", "--prefix="+prefix, "-z", "--stdin")
	return err
}

type integrationBackup struct {
	directory string
	checkout  string
	paths     []string
	touched   []string
}

func saveIntegrationFiles(checkout, gitDir string, changed []string, ignoreCase bool) (*integrationBackup, error) {
	backup := &integrationBackup{checkout: checkout}
	if len(changed) == 0 {
		return backup, nil
	}
	directory, err := os.MkdirTemp(gitDir, "agent-dashboard-checkout-")
	if err != nil {
		return nil, err
	}
	backup.directory = directory
	complete := false
	defer func() {
		if !complete {
			backup.remove()
		}
	}()

	// Back up an ancestor once if the candidate replaces it with a file or
	// directory. Also record the first missing parent so rollback removes it.
	paths := map[string]bool{}
	for _, name := range changed {
		if name == "." || !filepath.IsLocal(filepath.FromSlash(name)) {
			return nil, fmt.Errorf("invalid integration path %q", name)
		}
		paths[name] = true
	}
	saved := map[string]bool{}
	touched := map[string]bool{}
	spellings := map[string]map[string]string{}
	for _, name := range changed {
		var root, actual string
		for _, component := range strings.Split(name, "/") {
			root = path.Join(root, component)
			parent := filepath.Join(checkout, filepath.FromSlash(actual))
			current := filepath.Join(parent, component)
			info, err := os.Lstat(current)
			if err == nil && ignoreCase {
				component, err = integrationPathSpelling(parent, component, spellings)
				current = filepath.Join(parent, component)
			}
			actual = path.Join(actual, component)
			switch {
			case errors.Is(err, os.ErrNotExist):
				saved[actual] = true
			case err != nil:
				return nil, err
			case paths[root] || paths[actual]:
				if !saved[actual] {
					if err := copyIntegrationPath(current, filepath.Join(directory, filepath.FromSlash(actual))); err != nil {
						return nil, err
					}
					saved[actual] = true
				}
			case !info.IsDir():
				return nil, fmt.Errorf("the project checkout changed at %q during approval", root)
			default:
				continue
			}
			for changed := name; changed != path.Dir(root); changed = path.Dir(changed) {
				touched[changed] = true
			}
			break
		}
	}
	for name := range saved {
		backup.paths = append(backup.paths, name)
	}
	slices.Sort(backup.paths)
	for name := range touched {
		backup.touched = append(backup.touched, name)
	}
	// Remove children before the folders a failed checkout created for them.
	slices.SortFunc(backup.touched, func(a, b string) int {
		if difference := strings.Count(b, "/") - strings.Count(a, "/"); difference != 0 {
			return difference
		}
		return strings.Compare(a, b)
	})
	complete = true
	return backup, nil
}

func integrationPathSpelling(directory, name string, cache map[string]map[string]string) (string, error) {
	names, ok := cache[directory]
	if !ok {
		entries, err := os.ReadDir(directory)
		if err != nil {
			return "", err
		}
		names = map[string]string{}
		for _, entry := range entries {
			names[strings.ToLower(entry.Name())] = entry.Name()
		}
		for _, entry := range entries {
			names[entry.Name()] = entry.Name()
		}
		cache[directory] = names
	}
	return firstNonempty(names[name], names[strings.ToLower(name)], name), nil
}

func (backup *integrationBackup) remove() {
	if backup.directory != "" {
		_ = os.RemoveAll(backup.directory)
	}
}

func (backup *integrationBackup) restore() error {
	var problems []error
	// Clear the applied paths first so a case-only rename restores the old name.
	for _, name := range backup.touched {
		if err := removeIntegrationPath(backup.checkout, name); err != nil {
			problems = append(problems, err)
		}
	}
	for _, name := range backup.paths {
		saved := filepath.Join(backup.directory, filepath.FromSlash(name))
		if _, err := os.Lstat(saved); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			problems = append(problems, err)
			continue
		}
		current := filepath.Join(backup.checkout, filepath.FromSlash(name))
		if err := copyIntegrationPath(saved, current); err != nil {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

func removeIntegrationPath(checkout, name string) error {
	parts := strings.Split(name, "/")
	for i, component := range parts {
		checkout = filepath.Join(checkout, component)
		info, err := os.Lstat(checkout)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if i+1 < len(parts) {
			if !info.IsDir() {
				return nil
			}
			continue
		}
		if info.IsDir() {
			entries, err := os.ReadDir(checkout)
			if err != nil || len(entries) != 0 {
				return err
			}
		}
		return os.Remove(checkout)
	}
	return nil
}

func copyIntegrationPath(source, destination string) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(source)
		if err != nil {
			return err
		}
		return os.Symlink(target, destination)
	case info.IsDir():
		entries, err := os.ReadDir(source)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(destination, 0o700); err != nil {
			return err
		}
		for _, entry := range entries {
			if err := copyIntegrationPath(filepath.Join(source, entry.Name()), filepath.Join(destination, entry.Name())); err != nil {
				return err
			}
		}
	case info.Mode().IsRegular():
		input, err := os.Open(source)
		if err != nil {
			return err
		}
		defer input.Close()
		output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(output, input)
		if err := errors.Join(err, output.Close()); err != nil {
			return err
		}
	default:
		return fmt.Errorf("cannot back up the non-regular checkout entry %q", source)
	}
	if err := os.Chmod(destination, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(destination, info.ModTime(), info.ModTime())
}
