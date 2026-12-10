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

	"agentdashboard/internal/runnerplatform"
)

func advanceIntegrationWithoutCheckout(ctx context.Context, repo, branch, ref, head, candidate string, changed error, journal *integrationJournal) error {
	// Register a temporary owner so Git refuses new checkout attempts while
	// approval updates the ref. The worktree can stay empty.
	var checkout string
	var err error
	if journal == nil {
		var remove func()
		checkout, remove, err = addApprovalWorktree(ctx, repo, branch, "--no-checkout", "--no-guess-remote")
		if err == nil {
			defer remove()
		}
	} else {
		checkout, err = journal.reservation()
		if err == nil {
			_, err = gitText(ctx, repo, "worktree", "add", "--no-checkout", "--no-guess-remote", "--", checkout, branch)
		}
	}
	if err != nil {
		if active, _ := integrationCheckout(ctx, repo, ref); active != "" {
			return changed
		}
		return err
	}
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
			if journal == nil {
				_, lock, err := lockIntegrationIndex(ctx, other.path)
				if err != nil {
					return err
				}
				defer os.Remove(lock.Name())
				if err := lock.Close(); err != nil {
					return err
				}
			} else {
				index, err := integrationIndexPath(ctx, other.path)
				if err != nil {
					return err
				}
				_, lock, err := journal.lockIndex(index, other.path)
				if err != nil {
					return err
				}
				defer lock.Close()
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
			if journal == nil {
				return commit()
			}
			if err := journal.save(integrationPrepared); err != nil {
				return err
			}
			if err := commit(); err != nil {
				current, readErr := gitText(context.WithoutCancel(ctx), repo, "rev-parse", "--verify", ref)
				if readErr == nil && current == head {
					return errors.Join(err, journal.save(""))
				}
				if readErr != nil || current != candidate {
					return errors.Join(err, readErr)
				}
			}
			return journal.save(integrationPublished)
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
	index, err := integrationIndexPath(ctx, checkout)
	if err != nil {
		return "", nil, err
	}
	file, err := os.OpenFile(index+".lock", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return "", nil, integrationIndexLockError(checkout, err)
	}
	return index, file, nil
}

func integrationIndexLockError(checkout string, err error) error {
	return fmt.Errorf("Git could not lock the index in %q. Finish the other Git operation and retry approval: %w", checkout, err)
}

func fastForwardIntegrationCheckout(ctx context.Context, checkout, ref, head, candidate string, changed error, journal *integrationJournal) error {
	index, err := integrationIndexPath(ctx, checkout)
	if err != nil {
		return err
	}
	var file *os.File
	var directory string
	keepFiles, keepLock := false, false
	if journal == nil {
		_, file, err = lockIntegrationIndex(ctx, checkout)
		if err != nil {
			return err
		}
		defer func() {
			if !keepLock {
				_ = releaseIntegrationIndex(file)
			} else {
				_ = file.Close()
			}
			if directory != "" && !keepFiles {
				_ = os.RemoveAll(directory)
			}
		}()
		if err := runnerplatform.LockFile(file); err != nil {
			return err
		}
		directory, err = os.MkdirTemp(filepath.Dir(index), integrationIndexPrefix)
		if err != nil {
			return err
		}
	} else {
		guard, lock, err := journal.lockIndex(index, checkout)
		if err != nil {
			return err
		}
		directory, file = guard.Directory, lock
		defer file.Close()
	}
	prepared := filepath.Join(directory, "index")
	data, err := os.ReadFile(index)
	if err == nil {
		err = os.WriteFile(prepared, data, 0o666)
	}
	if err != nil {
		return err
	}

	return withPreparedRefTransaction(ctx, checkout, integrationRefUpdate(ref, head, candidate), func(commit func() error) error {
		// The prepared transaction locks the named ref at head and holds its
		// checkout's HEAD for the reflog update. Recheck the branch under both locks.
		if current, err := gitText(ctx, checkout, "symbolic-ref", "HEAD"); err != nil || current != ref {
			return changed
		}
		if err := checkIntegrationCheckoutOperation(checkout, index); err != nil {
			return err
		}
		changedPaths, err := integrationChangedPaths(ctx, checkout, head, candidate)
		if err != nil {
			return err
		}
		ignoreCase, _ := gitText(ctx, checkout, "config", "--bool", "--get", "core.ignorecase")
		if err := checkIntegrationOverlap(ctx, checkout, head, changedPaths, ignoreCase == "true"); err != nil {
			return err
		}
		if _, err := runGitWithIndex(ctx, checkout, prepared, "read-tree", "--dry-run", "-m", "-u", head, candidate); err != nil {
			return integrationCheckoutError(checkout, err)
		}
		if err := checkIntegrationFilters(ctx, checkout, filepath.Dir(index), candidate, changedPaths); err != nil {
			return integrationCheckoutError(checkout, err)
		}
		backup, err := saveIntegrationFiles(checkout, directory, changedPaths, ignoreCase == "true")
		if err != nil {
			return fmt.Errorf("Save checkout files before approval: %w", err)
		}
		restore := func(cause error) error {
			// A second Git checkout could fail in the same filter. Restore the
			// original working file contents directly while the index is locked.
			if err := backup.restore(); err != nil {
				keepFiles = true
				return errors.Join(cause, fmt.Errorf("Restore checkout files. Originals remain in %q: %w", backup.directory, err))
			}
			if journal != nil {
				return errors.Join(cause, journal.save(""))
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
		if journal != nil {
			if err := journal.save(integrationUpdating); err != nil {
				return err
			}
		}
		if _, err := runGitWithIndex(applyCtx, checkout, prepared, "read-tree", "-m", "-u", head, candidate); err != nil {
			problem := integrationCheckoutError(checkout, err)
			if isCheckoutOverlap(err) {
				// Git rejected a late edit before updating the working tree.
				if journal != nil {
					return errors.Join(problem, journal.save(""))
				}
				return problem
			}
			return restore(problem)
		}
		// The receipt and prepared index must survive a stop after Git commits
		// the ref. Keep the standard index lock until the index is published.
		if journal != nil {
			var updated []byte
			updated, err = os.ReadFile(prepared)
			if err == nil {
				journal.Original, journal.Prepared = revisionOf(data), revisionOf(updated)
				err = journal.save(integrationPrepared)
			}
		} else {
			err = saveIntegrationIndexReceipt(file, prepared, ref, head, candidate, revisionOf(data))
		}
		if err != nil {
			return restore(err)
		}
		if err := commit(); err != nil {
			current, readErr := gitText(applyCtx, checkout, "rev-parse", "--verify", ref)
			if readErr == nil && current == head {
				return restore(err)
			}
			if readErr != nil || current != candidate {
				keepFiles, keepLock = true, true
				return errors.Join(err, readErr)
			}
		}
		keepFiles, keepLock = true, true
		if err := checkIntegrationPublicationRef(applyCtx, checkout, ref, candidate); err != nil {
			return fmt.Errorf("Finish publishing the integration index in %q: %w", checkout, err)
		}
		if journal != nil {
			if err := installIntegrationIndex(file, index, prepared); err != nil {
				return fmt.Errorf("Finish publishing the integration index in %q: %w", checkout, err)
			}
			return journal.save(integrationPublished)
		}
		if err := publishIntegrationIndex(file, index, prepared); err != nil {
			return fmt.Errorf("Finish publishing the integration index in %q: %w", checkout, err)
		}
		keepFiles = false
		return nil
	})
}

func checkIntegrationCheckoutOperation(checkout, index string) error {
	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "sequencer", "rebase-merge", "rebase-apply"} {
		if _, err := os.Stat(filepath.Join(filepath.Dir(index), marker)); err == nil {
			return fmt.Errorf("Finish the Git operation in %q before approving (%s).", checkout, marker)
		}
	}
	return nil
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
	overlaps := integrationPathOverlap(changed, ignoreCase)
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
			if overlaps(name) {
				return fmt.Errorf("Set aside the %s before approving. The candidate overlaps %q in %q.", local.kind, name, checkout)
			}
		}
	}
	return nil
}

func integrationPathOverlap(changed []string, ignoreCase bool) func(string) bool {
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
	return func(name string) bool {
		if ignoreCase {
			name = strings.ToLower(name)
		}
		if files[name] || directories[name] {
			return true
		}
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if files[dir] {
				return true
			}
		}
		return false
	}
}
