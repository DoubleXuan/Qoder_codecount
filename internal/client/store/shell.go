package store

import (
	"database/sql"
	"time"
)

// ShellCommit is short-lived evidence for git-hook post-commit, which can run
// before PostToolUse. Never persist raw shell commands (they can contain secrets).
type ShellCommit struct {
	Root, Key, Session, Base, Tool, Model string
}

func (s *Store) BeginShellCommit(c ShellCommit) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO pending_shell_commits VALUES(?,?,?,?,?,?,?)`, c.Root, c.Key, c.Session, c.Base, c.Tool, c.Model, time.Now().Unix())
	return err
}

func (s *Store) PendingShellCommit(root, base string) (ShellCommit, bool) {
	var c ShellCommit
	// Do not guess if multiple sessions intend to commit on the same parent.
	err := s.db.QueryRow(`SELECT repo_root,call_key,session_id,base_sha,tool_name,model_name FROM pending_shell_commits WHERE repo_root=? AND base_sha=? AND started_at>=? GROUP BY repo_root HAVING count(*)=1`, root, base, time.Now().Unix()-600).Scan(&c.Root, &c.Key, &c.Session, &c.Base, &c.Tool, &c.Model)
	return c, err == nil
}

func (s *Store) ClearShell(root, key string) error {
	if key == "" {
		key = "default"
	}
	if _, err := s.db.Exec(`DELETE FROM pending_shell_commits WHERE repo_root=? AND (call_key=? OR started_at<?)`, root, key, time.Now().Unix()-600); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM pre_tool_snapshots_v2 WHERE repo_root=? AND session_id=?`, root, key)
	return err
}

func (s *Store) PreToolContent(root, key, path string) (string, bool, error) {
	if key == "" {
		key = "default"
	}
	var value string
	err := s.db.QueryRow(`SELECT content FROM pre_tool_snapshots_v2 WHERE repo_root=? AND session_id=? AND file_path=?`, root, key, path).Scan(&value)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return value, err == nil, err
}

// PreToolPaths includes files that are no longer listed by git status after the command.
func (s *Store) PreToolPaths(root, key string) ([]string, error) {
	rows, err := s.db.Query(`SELECT file_path FROM pre_tool_snapshots_v2 WHERE repo_root=? AND session_id=? AND file_path<>''`, root, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}
