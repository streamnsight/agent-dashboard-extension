// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"agentdashboard/internal/runnerplatform"
)

const integrationIndexPrefix = "agent-dashboard-index-"
const integrationIndexFormat = "agent-dashboard-index-v1"

// The standard Git lock protects the index. Its receipt identifies the private
// index prepared before the ref transaction could commit.
type integrationIndexReceipt struct {
	Format, Directory  string
	Ref, Head, Commit  string
	Original, Prepared string
}

func integrationIndexPath(ctx context.Context, checkout string) (string, error) {
	return gitText(ctx, checkout, "rev-parse", "--path-format=absolute", "--git-path", "index")
}

func integrationChangedPaths(ctx context.Context, checkout, head, candidate string) ([]string, error) {
	paths, err := gitOutput(ctx, checkout, "diff", "--name-only", "--no-renames", "--ignore-submodules=none", "-z", head, candidate, "--")
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(paths), "\x00"), "\x00"), nil
}

func saveIntegrationIndexReceipt(lock *os.File, prepared, ref, head, commit, original string) error {
	data, err := os.ReadFile(prepared)
	if err != nil {
		return err
	}
	receipt := integrationIndexReceipt{Format: integrationIndexFormat, Directory: filepath.Base(filepath.Dir(prepared)),
		Ref: ref, Head: head, Commit: commit, Original: original, Prepared: revisionOf(data)}
	if err := json.NewEncoder(lock).Encode(receipt); err != nil {
		return err
	}
	return lock.Sync()
}

func currentIntegrationIndexLock(lock *os.File) error {
	info, err := lock.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(lock.Name())
	if err != nil {
		return err
	}
	if !current.Mode().IsRegular() || !os.SameFile(info, current) {
		return errors.New("the integration index lock changed")
	}
	return nil
}

func releaseIntegrationIndex(lock *os.File) error {
	if err := errors.Join(currentIntegrationIndexLock(lock), lock.Close()); err != nil {
		return err
	}
	return os.Remove(lock.Name())
}

func publishIntegrationIndex(lock *os.File, index, prepared string) error {
	if err := installIntegrationIndex(lock, index, prepared); err != nil {
		return err
	}
	return releaseIntegrationIndex(lock)
}

func installIntegrationIndex(lock *os.File, index, prepared string) error {
	if err := currentIntegrationIndexLock(lock); err != nil {
		return err
	}
	if prepared != "" {
		return os.Rename(prepared, index)
	}
	return nil
}

func checkIntegrationPublicationRef(ctx context.Context, checkout, ref, commit string) error {
	branch, err := gitText(ctx, checkout, "symbolic-ref", "HEAD")
	current, headErr := gitText(ctx, checkout, "rev-parse", "--verify", ref)
	if err != nil || headErr != nil || branch != ref || current != commit {
		return errors.New("the checkout moved before the prepared index could be published")
	}
	return nil
}

func recoverIntegrationIndex(ctx context.Context, checkout, index, ref, head, commit string) error {
	lock, err := os.OpenFile(index+".lock", os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := currentIntegrationIndexLock(lock); err != nil {
		return err
	}
	if err := runnerplatform.LockFile(lock); err != nil {
		return errors.New("Git is still working with the index")
	}
	data, err := io.ReadAll(io.LimitReader(lock, 4096))
	var receipt integrationIndexReceipt
	if err != nil || json.Unmarshal(data, &receipt) != nil || receipt.Format != integrationIndexFormat {
		return errors.New("finish the Git operation holding index.lock")
	}
	directory := filepath.Join(filepath.Dir(index), receipt.Directory)
	if receipt.Directory != filepath.Base(directory) || !validIntegrationIndexDirectory(index, directory) || receipt.Ref != ref || receipt.Commit != commit ||
		(head != "" && receipt.Head != head) {
		return errors.New("the prepared index belongs to a different integration")
	}
	if info, err := os.Lstat(directory); err != nil || !info.IsDir() {
		return errors.New("the saved integration index directory is unavailable")
	}
	if err := checkIntegrationPublicationRef(ctx, checkout, ref, commit); err != nil {
		return err
	}
	if err := installPreparedIntegrationIndex(lock, index, filepath.Join(directory, "index"), receipt.Original, receipt.Prepared); err != nil {
		return err
	}
	if err := releaseIntegrationIndex(lock); err != nil {
		return err
	}
	_ = os.RemoveAll(directory)
	return nil
}

func validIntegrationIndexDirectory(index, directory string) bool {
	suffix, ok := strings.CutPrefix(filepath.Base(directory), integrationIndexPrefix)
	return filepath.IsAbs(index) && filepath.Dir(index) == filepath.Dir(directory) && ok &&
		suffix != "" && strings.Trim(suffix, "0123456789") == ""
}

func installPreparedIntegrationIndex(lock *os.File, index, prepared, original, expected string) error {
	data, err := os.ReadFile(index)
	if err != nil {
		return err
	}
	current := revisionOf(data)
	if current == expected {
		return currentIntegrationIndexLock(lock)
	}
	if err := checkPreparedIndex(current, prepared, original, expected); err != nil {
		return err
	}
	return installIntegrationIndex(lock, index, prepared)
}

func checkPreparedIndex(current, prepared, original, expected string) error {
	if current != original {
		return errors.New("the checkout index changed after approval")
	}
	if info, err := os.Lstat(prepared); err != nil || !info.Mode().IsRegular() {
		return errors.New("the prepared integration index is unavailable")
	}
	if data, err := os.ReadFile(prepared); err != nil || revisionOf(data) != expected {
		return errors.New("the prepared integration index changed after approval")
	}
	return nil
}

func confirmAppliedIntegration(ctx context.Context, project Project, branch, previousCheckout, head, commit string) error {
	ref := "refs/heads/" + branch
	checkout, err := integrationCheckout(ctx, project.Path, ref)
	if err != nil {
		return err
	}
	if previousCheckout != "" && previousCheckout != checkout {
		index, err := integrationIndexPath(ctx, previousCheckout)
		if err != nil {
			return fmt.Errorf("Check the original integration checkout in %q: %w", previousCheckout, err)
		}
		if _, err := os.Lstat(index + ".lock"); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("Finish the Git operation in the original integration checkout %q before confirming the result", previousCheckout)
		}
	}
	if checkout == "" {
		return nil
	}
	index, err := integrationIndexPath(ctx, checkout)
	if err != nil {
		return err
	}
	if info, err := os.Stat(index); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("Inspect the integration checkout in %q. Its Git index is unavailable", checkout)
	}
	if lock, err := os.Lstat(index + ".lock"); err == nil {
		if !lock.Mode().IsRegular() {
			return fmt.Errorf("Finish the Git operation holding index.lock in %q before confirming the result", checkout)
		}
		if err := recoverIntegrationIndex(ctx, checkout, index, ref, head, commit); err != nil {
			return fmt.Errorf("Finish publishing the integration index in %q: %w", checkout, err)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Older runners saved no index receipt. A missing lock alone cannot prove
	// publication if a user cleared the lock but the index still has the old files.
	paths, err := integrationChangedPaths(ctx, checkout, head, commit)
	if err != nil || len(paths) == 0 {
		return err
	}
	staged, err := gitOutput(ctx, checkout, "diff", "--cached", "--name-only", "--no-renames", "--ignore-submodules=none", "-z", ref, "--")
	if err != nil || len(staged) == 0 {
		return err
	}
	ignoreCase, _ := gitText(ctx, checkout, "config", "--bool", "--get", "core.ignorecase")
	overlaps := integrationPathOverlap(paths, ignoreCase == "true")
	for _, name := range strings.Split(strings.TrimSuffix(string(staged), "\x00"), "\x00") {
		if overlaps(name) {
			return fmt.Errorf("Inspect the Git index in %q before confirming integration. It has staged changes at %q", checkout, name)
		}
	}
	return nil
}
