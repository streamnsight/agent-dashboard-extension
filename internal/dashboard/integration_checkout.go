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
	return withPreparedIntegrationRef(ctx, checkout, ref, head, candidate, func(commit func() error) error {
		if current, err := gitText(ctx, checkout, "symbolic-ref", "HEAD"); err != nil || current != ref {
			return changed
		}
		worktrees, err := gitOutput(ctx, checkout, "worktree", "list", "--porcelain", "-z")
		if err != nil {
			return err
		}
		// A checkout already in progress can appear after the reservation.
		if bytes.Count(worktrees, []byte("\x00branch "+ref+"\x00")) != 1 {
			return changed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return commit()
	})
}

func fastForwardIntegrationCheckout(ctx context.Context, checkout, ref, head, candidate string, changed error) error {
	index, err := gitText(ctx, checkout, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return err
	}

	// Use Git's index lock to exclude add, reset, and checkout throughout the
	// operation. Git can prepare the replacement index at the locked path.
	lock := index + ".lock"
	file, err := os.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return fmt.Errorf("Git could not lock the index in %q. Finish the other Git operation and retry approval: %w", checkout, err)
	}
	published := false
	defer func() {
		if !published {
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

	return withPreparedIntegrationRef(ctx, checkout, ref, head, candidate, func(commit func() error) error {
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
		if err := checkIntegrationOverlap(ctx, checkout, head, candidate); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		// Finish publishing or restoring the checkout together with the ref update.
		applyCtx := context.WithoutCancel(ctx)
		if _, err := runGitWithIndex(applyCtx, checkout, lock, "read-tree", "-m", "-u", head, candidate); err != nil {
			if strings.Contains(err.Error(), "not uptodate. Cannot merge.") {
				return fmt.Errorf("Your local changes would be overwritten by merge in %q. Set them aside and retry approval: %w", checkout, err)
			}
			return fmt.Errorf("Fast-forward in %q: %w", checkout, err)
		}
		restore := func(cause error) error {
			_, err := runGitWithIndex(applyCtx, checkout, lock, "read-tree", "-m", "-u", candidate, head)
			return errors.Join(cause, err)
		}
		if err := commit(); err != nil {
			if current, _ := gitText(applyCtx, checkout, "rev-parse", "--verify", ref); current != candidate {
				return restore(err)
			}
		}
		if err := os.Rename(lock, index); err != nil {
			if _, refErr := gitText(applyCtx, checkout, "update-ref", "-m", "Restore after failed index update", ref, head, candidate); refErr != nil {
				return errors.Join(err, refErr)
			}
			return restore(err)
		}
		published = true
		return nil
	})
}

// Git holds the ref transaction open while the caller rechecks and updates the checkout.
func withPreparedIntegrationRef(ctx context.Context, checkout, ref, head, candidate string, apply func(func() error) error) error {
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
	if _, err := fmt.Fprintf(input, "start\nupdate %s %s %s\nprepare\n", ref, candidate, head); err != nil {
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

func checkIntegrationOverlap(ctx context.Context, checkout, head, candidate string) error {
	changed, err := gitOutput(ctx, checkout, "diff", "--name-only", "--no-renames", "--ignore-submodules=none", "-z", head, candidate, "--")
	if err != nil || len(changed) == 0 {
		return err
	}
	ignoreCase, _ := gitText(ctx, checkout, "config", "--bool", "--get", "core.ignorecase")
	files, directories := map[string]bool{}, map[string]bool{}
	for _, name := range strings.Split(strings.TrimSuffix(string(changed), "\x00"), "\x00") {
		if ignoreCase == "true" {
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
			if ignoreCase == "true" {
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
