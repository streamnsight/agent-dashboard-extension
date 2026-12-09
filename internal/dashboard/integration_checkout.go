// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

func advanceIntegrationWithoutCheckout(ctx context.Context, repo, branch, ref, head, candidate string, changed error) error {
	// Register a temporary owner so Git refuses new checkout attempts while
	// approval updates the ref. The worktree can stay empty.
	checkout, remove, err := addApprovalWorktree(ctx, repo, branch, "--no-checkout", "--no-guess-remote")
	if err != nil {
		if active, _ := integrationCheckout(ctx, repo, ref); active != "" {
			return changed
		}
		return err
	}
	defer remove()
	reserved, err := gitText(ctx, checkout, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	listed, err := gitOutput(ctx, checkout, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	owner := []byte("\x00branch " + ref + "\x00")
	if bytes.Count(listed, owner) != 1 {
		return changed
	}
	main, linked, err := approvalCheckoutHeads(listed, reserved)
	if err != nil {
		return err
	}
	scope, updates := checkout, integrationRefUpdate(ref, head, candidate)
	if main.path != "" {
		// The main checkout's HEAD and the branch belong to the same
		// transaction so they can share a reftable lock.
		scope, updates = main.path, main.verify()+updates
	}
	err = withPreparedRefTransaction(ctx, scope, updates, func(commit func() error) error {
		// A switch that started before the reservation can still be updating
		// an index, or can be about to attach HEAD after releasing that index.
		for _, other := range append([]approvalCheckoutHead{main}, linked...) {
			if other.path == "" {
				continue
			}
			_, lock, err := lockIntegrationIndex(ctx, other.path)
			if err != nil {
				return err
			}
			defer os.Remove(lock.Name())
			if err := lock.Close(); err != nil {
				return err
			}
		}
		return withLockedCheckoutHeads(ctx, linked, func() error {
			current, err := gitOutput(ctx, checkout, "worktree", "list", "--porcelain", "-z")
			if err != nil {
				return err
			}
			// All previously listed checkouts are guarded. If another one
			// appeared or changed during setup, reassess it on a fresh review.
			if !bytes.Equal(current, listed) {
				return changed
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return commit()
		})
	})
	if err != nil {
		if current, listErr := gitOutput(ctx, checkout, "worktree", "list", "--porcelain", "-z"); listErr == nil && bytes.Count(current, owner) != 1 {
			return changed
		}
	}
	return err
}

type approvalCheckoutHead struct {
	path string
	head string
}

func (checkout approvalCheckoutHead) verify() string {
	return "option no-deref\nverify HEAD " + checkout.head + "\n"
}

func approvalCheckoutHeads(worktrees []byte, reservation string) (approvalCheckoutHead, []approvalCheckoutHead, error) {
	var main approvalCheckoutHead
	var linked []approvalCheckoutHead
	for i, record := range strings.Split(string(worktrees), "\x00\x00") {
		entry, details, _ := strings.Cut(record, "\x00")
		directory, ok := strings.CutPrefix(entry, "worktree ")
		if !ok || filepath.Clean(directory) == filepath.Clean(reservation) || strings.Contains(record, "\x00prunable") {
			continue
		}
		line, _, _ := strings.Cut(details, "\x00")
		head, ok := strings.CutPrefix(line, "HEAD ")
		if !ok { // A bare repository has no checkout to guard.
			continue
		}
		if _, err := os.Stat(directory); errors.Is(err, os.ErrNotExist) {
			continue // Git still lists worktrees on disks that are offline.
		} else if err != nil {
			return main, nil, err
		}
		checkout := approvalCheckoutHead{path: directory, head: head}
		if i == 0 {
			main = checkout
		} else {
			linked = append(linked, checkout)
		}
	}
	return main, linked, nil
}

func withLockedCheckoutHeads(ctx context.Context, checkouts []approvalCheckoutHead, apply func() error) error {
	if len(checkouts) == 0 {
		return apply()
	}
	checkout := checkouts[0]
	return withPreparedRefTransaction(ctx, checkout.path, checkout.verify(), func(_ func() error) error {
		return withLockedCheckoutHeads(ctx, checkouts[1:], apply)
	})
}

func lockIntegrationIndex(ctx context.Context, checkout string) (string, *os.File, error) {
	index, err := gitText(ctx, checkout, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return "", nil, err
	}
	file, err := os.OpenFile(index+".lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return "", nil, fmt.Errorf("Git could not lock the index in %q. Finish the other Git operation and retry approval: %w", checkout, err)
	}
	return index, file, nil
}

func fastForwardIntegrationCheckout(ctx context.Context, checkout, ref, head, candidate string, changed error) error {
	index, file, err := lockIntegrationIndex(ctx, checkout)
	if err != nil {
		return err
	}
	// Git can prepare the replacement index at the locked path.
	lock := file.Name()
	published := false
	defer func() {
		if !published {
			_ = os.Remove(lock + ".lock")
			_ = os.Remove(lock)
		}
	}()
	data, err := os.ReadFile(index)
	if err == nil {
		_, err = file.Write(data)
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}

	return withPreparedRefTransaction(ctx, checkout, integrationRefUpdate(ref, head, candidate), func(commit func() error) error {
		// The prepared transaction locks the named ref at head and holds its
		// checkout's HEAD for the reflog update. Recheck the branch under both locks.
		if current, err := gitText(ctx, checkout, "symbolic-ref", "HEAD"); err != nil || current != ref {
			return changed
		}
		for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "sequencer", "rebase-merge", "rebase-apply"} {
			if _, err := os.Stat(filepath.Join(filepath.Dir(index), marker)); err == nil {
				return fmt.Errorf("Finish the Git operation in %q before approving (%s).", checkout, marker)
			}
		}
		paths, err := gitOutput(ctx, checkout, "diff", "--name-only", "--no-renames", "--ignore-submodules=none", "-z", head, candidate, "--")
		if err != nil {
			return err
		}
		var changedPaths []string
		if len(paths) != 0 {
			changedPaths = strings.Split(strings.TrimSuffix(string(paths), "\x00"), "\x00")
		}
		ignoreCase, _ := gitText(ctx, checkout, "config", "--bool", "--get", "core.ignorecase")
		if err := checkIntegrationOverlap(ctx, checkout, head, changedPaths, ignoreCase == "true"); err != nil {
			return err
		}
		if _, err := runGitWithIndex(ctx, checkout, lock, "read-tree", "--dry-run", "-m", "-u", head, candidate); err != nil {
			return integrationCheckoutError(checkout, err)
		}
		if err := checkIntegrationFilters(ctx, checkout, filepath.Dir(index), candidate, changedPaths); err != nil {
			return integrationCheckoutError(checkout, err)
		}
		backup, err := saveIntegrationFiles(checkout, filepath.Dir(index), changedPaths, ignoreCase == "true")
		if err != nil {
			return fmt.Errorf("Save checkout files before approval: %w", err)
		}
		keepBackup := false
		defer func() {
			if !keepBackup {
				backup.remove()
			}
		}()
		restore := func(cause error) error {
			// A second Git checkout could fail in the same filter. Restore the
			// original working file contents directly while the index is locked.
			if err := backup.restore(); err != nil {
				keepBackup = true
				return errors.Join(cause, fmt.Errorf("Restore checkout files. Originals remain in %q: %w", backup.directory, err))
			}
			return cause
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// An editor can save an ignored draft while filters or backup copies
		// run. Recheck the live paths before read-tree can replace them.
		if err := checkIntegrationOverlap(ctx, checkout, head, changedPaths, ignoreCase == "true"); err != nil {
			return err
		}

		// Finish publishing or restoring the checkout together with the ref update.
		applyCtx := context.WithoutCancel(ctx)
		if _, err := runGitWithIndex(applyCtx, checkout, lock, "read-tree", "-m", "-u", head, candidate); err != nil {
			problem := integrationCheckoutError(checkout, err)
			if isCheckoutOverlap(err) {
				// Git rejected a late edit before updating the working tree.
				return problem
			}
			return restore(problem)
		}
		if err := commit(); err != nil {
			if current, _ := gitText(applyCtx, checkout, "rev-parse", "--verify", ref); current != candidate {
				return restore(err)
			}
		}
		if err := os.Rename(lock, index); err != nil {
			if _, refErr := gitText(applyCtx, checkout, "update-ref", "-m", "Restore after failed index update", ref, head, candidate); refErr != nil {
				keepBackup = true
				return errors.Join(err, fmt.Errorf("Restore the integration ref. Original checkout files remain in %q: %w", backup.directory, refErr))
			}
			return restore(err)
		}
		published = true
		return nil
	})
}

func isCheckoutOverlap(err error) bool {
	message := err.Error()
	return strings.Contains(message, "not uptodate. Cannot merge.") || strings.Contains(message, "would be overwritten by merge.") ||
		strings.Contains(message, "would be removed by merge.") || strings.Contains(message, "would lose untracked files")
}

func integrationCheckoutError(checkout string, err error) error {
	if isCheckoutOverlap(err) {
		return fmt.Errorf("Your local changes would be overwritten by merge in %q. Set them aside and retry approval: %w", checkout, err)
	}
	return fmt.Errorf("Fast-forward in %q: %w", checkout, err)
}

func integrationRefUpdate(ref, head, candidate string) string {
	return fmt.Sprintf("update %s %s %s\n", ref, candidate, head)
}

// Git holds the ref transaction open while the caller rechecks and updates the checkout.
func withPreparedRefTransaction(ctx context.Context, checkout, updates string, apply func(func() error) error) error {
	refCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	cmd := gitCommand(refCtx, checkout, "update-ref", "--stdin", "-m", "Agent Dashboard approval")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Cancel = input.Close
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	waited := false
	wait := func() error {
		_ = input.Close()
		err := cmd.Wait()
		waited = true
		if err != nil && stderr.Len() > 0 {
			err = fmt.Errorf("git update-ref: %s", bounded(strings.TrimSpace(stderr.String()), 600))
		}
		return err
	}
	defer func() {
		if !waited {
			// Closing stdin before commit aborts the prepared transaction.
			_ = wait()
		}
	}()
	if _, err := fmt.Fprintf(input, "start\n%sprepare\n", updates); err != nil {
		return errors.Join(err, wait())
	}
	reply := bufio.NewReader(output)
	for _, expected := range []string{"start: ok\n", "prepare: ok\n"} {
		if line, err := reply.ReadString('\n'); err != nil || line != expected {
			return errors.Join(fmt.Errorf("git update-ref did not confirm the integration transaction"), wait())
		}
	}
	return apply(func() error {
		_, err := fmt.Fprintln(input, "commit")
		return errors.Join(err, wait())
	})
}

func checkIntegrationOverlap(ctx context.Context, checkout, head string, changed []string, ignoreCase bool) error {
	if len(changed) == 0 {
		return nil
	}
	files, directories := map[string]bool{}, map[string]bool{}
	for _, name := range changed {
		if ignoreCase {
			name = strings.ToLower(name)
		}
		files[name] = true
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			directories[dir] = true
		}
	}
	for _, local := range []struct {
		kind string
		args []string
	}{
		// Git can fold identical staged content into the new HEAD.
		{"staged changes", []string{"diff", "--cached", "--name-only", "--no-renames", "--ignore-submodules=none", "-z", head, "--"}},
		// read-tree protects ordinary untracked files and can replace ignored files.
		{"ignored drafts", []string{"ls-files", "--others", "--ignored", "--exclude-standard", "-z"}},
	} {
		out, err := gitOutput(ctx, checkout, local.args...)
		if err != nil {
			return err
		}
		for _, name := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
			key := name
			if ignoreCase {
				key = strings.ToLower(name)
			}
			overlap := files[key] || directories[key]
			for dir := path.Dir(key); !overlap && dir != "."; dir = path.Dir(dir) {
				overlap = files[dir]
			}
			if overlap {
				return fmt.Errorf("Set aside the %s before approving. The candidate overlaps %q in %q.", local.kind, name, checkout)
			}
		}
	}
	return nil
}
