package store

import (
	"database/sql"
	"fmt"

	"qoder-codecount/pkg/model"
)

// Publish atomically records the evidence, supersession and durable upload.
// Each successful rewrite group may be retried independently.
func (s *Store) Publish(root string, reports []model.CommitReport, ids []int64, rw model.RewriteReport, resolved []model.RewriteMapping, batches []model.GenerationBatch) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range reports {
		if r.CommitSHA == "" {
			return fmt.Errorf("missing commit SHA")
		}
		if err := saveRecord(tx, root, r); err != nil {
			return err
		}
	}
	if err := consume(tx, ids, "", ""); err != nil {
		return err
	}
	for _, b := range batches {
		if err := enqueueGenerations(tx, b); err != nil {
			return err
		}
	}
	replaced := map[string]bool{}
	for _, m := range rw.Mappings {
		if m.NewSHA == m.OldSHA {
			continue
		}
		if _, err := tx.Exec("UPDATE commit_records SET status='superseded' WHERE repo_root=? AND commit_sha=?", root, m.OldSHA); err != nil {
			return err
		}
		replaced[m.NewSHA] = true
	}
	for _, r := range reports {
		if replaced[r.CommitSHA] {
			rw.NewCommits = append(rw.NewCommits, r)
		} else if err := enqueue(tx, "/api/v1/commits", r); err != nil {
			return err
		}
	}
	if len(rw.NewCommits) > 0 || rw.Reason == "abandoned_local" {
		if err := enqueue(tx, "/api/v1/rewrites", rw); err != nil {
			return err
		}
	}
	for _, m := range resolved {
		if _, err := tx.Exec("DELETE FROM pending_rewrites WHERE repo_root=? AND old_sha=? AND new_sha=?", root, m.OldSHA, m.NewSHA); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Bound each HTTP request even when a generated file has millions of short lines.
func enqueueGenerations(tx *sql.Tx, b model.GenerationBatch) error {
	for ids := b.IDs; len(ids) > 0; {
		n := min(len(ids), 50000)
		b.IDs, ids = ids[:n], ids[n:]
		if err := enqueue(tx, "/api/v1/generations", b); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) PendingSnapshotPaths(root string) ([]string, error) {
	rows, err := s.db.Query("SELECT DISTINCT file_path FROM ai_snapshots WHERE repo_root=? AND consumed_at<=0", root)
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
