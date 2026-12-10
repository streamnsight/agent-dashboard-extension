// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"agentdashboard/internal/runnerplatform"
)

const (
	integrationUpdating  = "updating"
	integrationPrepared  = "prepared"
	integrationPublished = "published"
)

// The journal lives beside the review checkout. Its publication record must
// survive the Git operation until SQLite commits the acceptance and handoff.
type integrationJournal struct {
	directory string

	Ref, Head, Commit, Checkout string
	Phase                       string
	Guards                      []integrationIndexGuard
	Original, Prepared          string
}

type integrationIndexGuard struct {
	Index, Directory string
}

func (e *Engine) integrationJournal(intent *reviewIntegration) *integrationJournal {
	return &integrationJournal{
		directory: e.reviewDirectory(intent.ReviewID) + ".integration",
		Ref:       "refs/heads/" + intent.Branch, Head: intent.Target, Commit: intent.Commit, Checkout: intent.Checkout,
	}
}

func (journal *integrationJournal) load() (bool, error) {
	data, err := os.ReadFile(filepath.Join(journal.directory, "state"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var saved integrationJournal
	if err := json.Unmarshal(data, &saved); err != nil {
		return false, err
	}
	if saved.Ref != journal.Ref || saved.Head != journal.Head || saved.Commit != journal.Commit || saved.Checkout != journal.Checkout {
		return false, errors.New("the saved Git operation belongs to a different integration")
	}
	for _, guard := range saved.Guards {
		if !validIntegrationIndexDirectory(guard.Index, guard.Directory) {
			return false, errors.New("the saved Git index directory is invalid")
		}
	}
	saved.directory = journal.directory
	*journal = saved
	return true, nil
}

func (journal *integrationJournal) save(phase string) error {
	if err := os.MkdirAll(journal.directory, 0o700); err != nil {
		return err
	}
	current := journal.Phase
	journal.Phase = phase
	data, err := json.Marshal(journal)
	if err == nil {
		err = replaceFile(filepath.Join(journal.directory, "state"), data)
	}
	if err != nil {
		journal.Phase = current
	}
	return err
}

func (guard integrationIndexGuard) owner() string { return filepath.Join(guard.Directory, "owner") }

func (journal *integrationJournal) lockIndex(index, checkout string) (integrationIndexGuard, *os.File, error) {
	directory, err := os.MkdirTemp(filepath.Dir(index), integrationIndexPrefix)
	if err != nil {
		return integrationIndexGuard{}, nil, err
	}
	guard := integrationIndexGuard{Index: index, Directory: directory}
	journal.Guards = append(journal.Guards, guard)
	if err := journal.save(journal.Phase); err != nil {
		journal.Guards = journal.Guards[:len(journal.Guards)-1]
		_ = os.Remove(directory)
		return guard, nil, err
	}
	if err := os.WriteFile(guard.owner(), nil, 0o600); err != nil {
		return guard, nil, err
	}
	// Linking the owner file creates Git's normal exclusive lock atomically.
	// After a restart its identity distinguishes our lock from another Git operation.
	if err := os.Link(guard.owner(), index+".lock"); err != nil {
		return guard, nil, integrationIndexLockError(checkout, err)
	}
	lock, err := guard.openLock()
	if lock == nil && err == nil {
		err = errors.New("the integration index lock changed")
	}
	return guard, lock, err
}

func (guard integrationIndexGuard) openLock() (*os.File, error) {
	owner, err := os.Lstat(guard.owner())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	path := guard.Index + ".lock"
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !owner.Mode().IsRegular() || !os.SameFile(owner, info) {
		return nil, nil
	}
	lock, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	if actual, err := lock.Stat(); err != nil || !os.SameFile(owner, actual) {
		_ = lock.Close()
		return nil, errors.New("the integration index lock changed")
	}
	if err := runnerplatform.LockFile(lock); err != nil {
		_ = lock.Close()
		return nil, errors.New("Git is still working with the index")
	}
	return lock, nil
}

func (journal *integrationJournal) reservation() (string, error) {
	directory, err := filepath.EvalSymlinks(journal.directory)
	return filepath.Join(directory, "checkout"), err
}

func (journal *integrationJournal) releaseReservation(ctx context.Context, repo string) error {
	checkout, err := journal.reservation()
	if err != nil {
		return err
	}
	listed, err := gitOutput(ctx, repo, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	for _, record := range strings.Split(string(listed), "\x00\x00") {
		entry, details, _ := strings.Cut(record, "\x00")
		if entry != "worktree "+checkout {
			continue
		}
		files, err := os.ReadDir(checkout)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if !strings.Contains("\x00"+details+"\x00", "\x00branch "+journal.Ref+"\x00") ||
			len(files) > 1 || (len(files) == 1 && files[0].Name() != ".git") {
			return fmt.Errorf("Inspect the temporary integration worktree in %q. Its checkout changed", checkout)
		}
		if len(files) != 0 {
			index, err := integrationIndexPath(ctx, checkout)
			if err != nil {
				return err
			}
			if _, err := os.Lstat(index); !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("Inspect the temporary integration worktree in %q. It now has a Git index", checkout)
			}
		}
		_, err = gitText(ctx, repo, "worktree", "remove", "--force", "--", checkout)
		return err
	}
	return nil
}

func (journal *integrationJournal) cleanup(ctx context.Context, repo string) error {
	for _, guard := range journal.Guards {
		lock, err := guard.openLock()
		if err == nil && lock != nil {
			err = releaseIntegrationIndex(lock)
		}
		if err != nil {
			return err
		}
		if err := os.RemoveAll(guard.Directory); err != nil {
			return err
		}
	}
	if journal.Checkout == "" {
		if err := journal.releaseReservation(ctx, repo); err != nil {
			return err
		}
	}
	return nil
}

func (journal *integrationJournal) discard() error {
	if err := os.Remove(filepath.Join(journal.directory, "state")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// If a process died during a journal write, it may have left a temp file.
	_ = os.Remove(journal.directory)
	return nil
}

func (journal *integrationJournal) recover(ctx context.Context, repo string, applied bool) error {
	if (journal.Phase == integrationUpdating || (journal.Phase == integrationPrepared && journal.Checkout != "")) && len(journal.Guards) != 1 {
		return errors.New("the saved integration index is unavailable")
	}
	switch journal.Phase {
	case integrationUpdating:
		return fmt.Errorf("Inspect the interrupted checkout update in %q. The original files are saved in %q", journal.Checkout, journal.Guards[0].Directory)
	case integrationPrepared:
		if !applied {
			current, err := gitText(ctx, repo, "rev-parse", "--verify", journal.Ref)
			if err != nil {
				return err
			}
			if journal.Checkout != "" {
				// Resume an uncommitted checkout only through the normal approval gates.
				checkout, err := integrationCheckout(ctx, repo, journal.Ref)
				if err != nil || current != journal.Head || checkout != journal.Checkout {
					return fmt.Errorf("The target or checkout changed during the update in %q. Inspect the prepared index and saved files in %q", journal.Checkout, journal.Guards[0].Directory)
				}
				return nil
			}
			// Wait for any surviving Git process to release the prepared ref.
			return withPreparedRefTransaction(ctx, repo, "verify "+journal.Ref+" "+current+"\n", func(_ func() error) error {
				if err := journal.cleanup(ctx, repo); err != nil {
					return err
				}
				return journal.discard()
			})
		}
		if journal.Checkout != "" {
			if err := journal.recoverIndex(ctx, false); err != nil {
				return err
			}
		} else if err := journal.save(integrationPublished); err != nil {
			return err
		}
	case "", integrationPublished:
	default:
		return errors.New("the saved integration phase is invalid")
	}
	if err := journal.cleanup(ctx, repo); err != nil {
		return err
	}
	if journal.Phase != integrationPublished {
		return journal.discard()
	}
	if !applied {
		return fmt.Errorf("The integration was published. Inspect %s, which no longer contains the reviewed commit %s", journal.Ref, journal.Commit)
	}
	return nil
}

func (journal *integrationJournal) recoverIndex(ctx context.Context, resume bool) error {
	if len(journal.Guards) != 1 {
		return errors.New("the saved integration index is unavailable")
	}
	guard := journal.Guards[0]
	index, err := integrationIndexPath(ctx, journal.Checkout)
	if err != nil || guard.Index != index {
		return errors.New("the integration checkout's index moved")
	}
	lock, err := guard.openLock()
	if err != nil {
		return err
	}
	if lock == nil {
		return errors.New("the prepared integration index lock is unavailable")
	}
	defer lock.Close()
	prepared := filepath.Join(guard.Directory, "index")
	if resume {
		updates := integrationRefUpdate(journal.Ref, journal.Head, journal.Commit)
		if err := withPreparedRefTransaction(ctx, journal.Checkout, updates, func(commit func() error) error {
			if err := checkIntegrationPublicationRef(ctx, journal.Checkout, journal.Ref, journal.Head); err != nil {
				return err
			}
			if err := checkIntegrationCheckoutOperation(journal.Checkout, index); err != nil {
				return err
			}
			data, err := os.ReadFile(index)
			if err != nil {
				return err
			}
			if err := checkPreparedIndex(revisionOf(data), prepared, journal.Original, journal.Prepared); err != nil {
				return err
			}
			if err := currentIntegrationIndexLock(lock); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return commit()
		}); err != nil {
			return err
		}
	}
	if err := checkIntegrationPublicationRef(ctx, journal.Checkout, journal.Ref, journal.Commit); err != nil {
		return err
	}
	if err := installPreparedIntegrationIndex(lock, index, prepared, journal.Original, journal.Prepared); err != nil {
		return err
	}
	return journal.save(integrationPublished)
}
