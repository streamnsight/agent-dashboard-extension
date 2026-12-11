// Copyright (c) 2020-2022 Oracle and/or its affiliates. All rights reserved.
// Licensed under the Universal Permissive License v 1.0 as shown at http://oss.oracle.com/licenses/upl.

package dashboard

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"agentdashboard/internal/runnerplatform"
	_ "github.com/mattn/go-sqlite3"
)

const databaseName = "dashboard.sqlite"
const workspaceName = "Dashboard.code-workspace"

type Store struct {
	dataDir string
	db      *sql.DB
	mu      sync.Mutex
}

func OpenStore(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	if err := createFile(filepath.Join(dataDir, workspaceName), []byte("{\n  \"folders\": []\n}\n")); err != nil {
		return nil, err
	}
	dsn := runnerplatform.DatabaseURI(filepath.Join(dataDir, databaseName))
	dsn.RawQuery = "_txlock=immediate&_busy_timeout=5000&_journal_mode=WAL"
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	seed, err := json.Marshal(initialState())
	if err == nil {
		_, err = db.Exec(`CREATE TABLE IF NOT EXISTS dashboard_state (
			id INTEGER PRIMARY KEY CHECK (id = 1), payload BLOB NOT NULL
		);
		CREATE TABLE IF NOT EXISTS published_revisions (
			project_id TEXT NOT NULL, revision TEXT NOT NULL, markdown BLOB NOT NULL, published_at INTEGER NOT NULL,
			PRIMARY KEY (project_id, revision)
		);`)
	}
	if err == nil {
		_, err = db.Exec(`INSERT OR IGNORE INTO dashboard_state (id, payload) VALUES (1, ?)`, seed)
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	store := &Store{dataDir: dataDir, db: db}
	var state State
	// Restore persisted activity and legacy dispatch holds before serving the boards.
	if err := store.Change(context.Background(), func(loaded *State) error {
		loaded.restoreActiveTime()
		state = *loaded
		return nil
	}); err != nil {
		_ = db.Close()
		return nil, err
	}
	store.projectMarkdown(state)
	return store, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Read(ctx context.Context) (State, error) {
	var payload []byte
	err := s.db.QueryRowContext(ctx, "SELECT payload FROM dashboard_state WHERE id = 1").Scan(&payload)
	if err != nil {
		return State{}, err
	}
	return decodeStoredState(payload)
}

func decodeStoredState(payload []byte) (State, error) {
	state := initialState()
	stored := struct {
		*State
		Settings struct {
			*Settings
			DispatchEnabled *bool `json:"dispatchEnabled"`
		} `json:"settings"`
	}{State: &state}
	stored.Settings.Settings = &state.Settings
	if err := json.Unmarshal(payload, &stored); err != nil {
		return State{}, err
	}
	// The old field is absent after the first write with the new Settings type.
	if stored.Settings.DispatchEnabled != nil && !*stored.Settings.DispatchEnabled {
		for _, project := range state.Projects {
			project.setPaused(true)
		}
	}
	return state, nil
}

func (s *Store) Change(ctx context.Context, fn func(*State) error) error {
	return s.change(ctx, func(state *State, _ *sql.Tx) error { return fn(state) })
}

func (s *Store) change(ctx context.Context, fn func(*State, *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var before []byte
	if err := tx.QueryRowContext(ctx, "SELECT payload FROM dashboard_state WHERE id = 1").Scan(&before); err != nil {
		return err
	}
	state, err := decodeStoredState(before)
	if err != nil {
		return err
	}
	previousStatus := make(map[string]string, len(state.Tasks))
	for key, task := range state.Tasks {
		previousStatus[key] = task.Status
	}
	if err := fn(&state, tx); err != nil {
		return err
	}
	state.recordActiveTime()
	for key, status := range previousStatus {
		if task := state.Tasks[key]; task != nil && status != TODO && task.Status == TODO {
			state.resetWorkTime(task)
		}
	}
	after, err := json.Marshal(state)
	if err != nil {
		return err
	}
	changed := !bytes.Equal(before, after)
	if changed {
		if _, err := tx.ExecContext(ctx, "UPDATE dashboard_state SET payload = ? WHERE id = 1", after); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if changed {
		s.projectMarkdown(state)
	}
	return nil
}

func (s *Store) projectMarkdown(state State) {
	content := []byte(globalMarkdown(state))
	path := filepath.Join(s.dataDir, "GLOBAL_PLAN.md")
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, content) {
		return
	}
	if err := replaceFile(path, content); err != nil {
		slog.Warn("write global plan", "error", err)
	}
}

func createFile(path string, content []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if os.IsExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = file.Write(content)
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

func replaceFile(path string, content []byte) error {
	return replaceFileRevision(path, content, 0o600, nil)
}

func replaceFileRevision(path string, content []byte, mode os.FileMode, expected []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".dashboard-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = file.Chmod(mode); err == nil {
		_, err = file.Write(content)
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if expected != nil {
		current, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, expected) {
			return errors.New("the saved plan changed during chat intake. Retry the same request")
		}
	}
	return os.Rename(file.Name(), path)
}

func globalMarkdown(state State) string {
	var result strings.Builder
	result.WriteString("# Global plan\n\nGenerated by Agent Dashboard. Edit each project's PLAN.md to change its draft.\n")
	projects := make([]*Project, 0, len(state.Projects)+1)
	for _, project := range state.Projects {
		projects = append(projects, project)
	}
	slices.SortFunc(projects, func(a, b *Project) int {
		return strings.Compare(a.Name+"\x00"+a.ID, b.Name+"\x00"+b.ID)
	})
	projects = append(projects, &Project{Name: "Unassigned"})
	for _, project := range projects {
		tasks := visibleTasks(state, project.ID)
		if len(tasks) == 0 && project.ID == "" {
			continue
		}
		fmt.Fprintf(&result, "\n## %s\n\n", markdownLabel(project.Name))
		if project.Path != "" {
			fmt.Fprintf(&result, "Project folder `%s`\n\n", strings.ReplaceAll(project.Path, "`", ""))
		}
		for _, group := range []struct{ status, label string }{{TODO, "TODO"}, {InProgress, "In Progress"}, {Review, "Review"}, {Done, "Done"}} {
			fmt.Fprintf(&result, "### %s\n\n", group.label)
			for _, task := range tasks {
				if task.Status != group.status {
					continue
				}
				fmt.Fprintf(&result, "- **%s** %s", markdownLabel(task.Spec.ID), markdownLabel(task.Spec.Title))
				if run := state.Runs[task.RunID]; run != nil && run.SessionID != "" {
					fmt.Fprintf(&result, " · %s `%s`", run.Agent, markdownLabel(run.SessionID))
				}
				if reason := task.Reason; reason != "" {
					fmt.Fprintf(&result, " · %s", markdownLabel(reason))
				}
				if len(task.Spec.Dependencies) > 0 {
					fmt.Fprintf(&result, " · depends on %s", strings.Join(task.Spec.Dependencies, ", "))
				}
				result.WriteByte('\n')
			}
			result.WriteByte('\n')
		}
	}
	return result.String()
}

func markdownLabel(value string) string {
	return strings.NewReplacer("\r", " ", "\n", " ", "<", "&lt;", ">", "&gt;").Replace(value)
}

func visibleTasks(state State, projectID string) []*Task {
	var result []*Task
	for _, task := range state.Tasks {
		if task.ProjectID == projectID && (task.Published || task.Source == "imported" || task.Status == InProgress || task.Status == Review) {
			result = append(result, task)
		}
	}
	slices.SortFunc(result, func(a, b *Task) int {
		return strings.Compare(a.Spec.ID+"\x00"+a.Key, b.Spec.ID+"\x00"+b.Key)
	})
	return result
}
