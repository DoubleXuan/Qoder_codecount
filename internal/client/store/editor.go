package store

import (
	"database/sql"
	"strings"
	"time"

	"qoder-codecount/pkg/attribution"
	"qoder-codecount/pkg/model"
)

// Negative timestamps mark provisionally withdrawn evidence. Either direction
// may restore an exact match (e.g. Undo of a human edit to an Agent line),
// but neither may reactivate evidence already consumed by a commit.
func (s *Store) ReviseCompletion(root, path string, ev model.CompletionEvent) error {
	if ev.StartLine < 1 || ev.EndLine < ev.StartLine {
		return nil
	}
	now := time.Now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if ev.Source == "undo" || (ev.Source == "redo" && ev.Text == "") {
		_, err = tx.Exec(`UPDATE ai_snapshots SET consumed_at=? WHERE repo_root=? AND file_path=? AND line_number BETWEEN ? AND ? AND consumed_at=0 AND created_at>=?`, -now, root, path, ev.StartLine, ev.EndLine, now-3600)
		if err != nil {
			return err
		}
	}
	if ev.LineDelta != 0 && ev.ShiftFromLine >= 1 {
		if _, err = tx.Exec(`UPDATE ai_snapshots SET line_number = line_number + ? WHERE repo_root=? AND file_path=? AND consumed_at=0 AND line_number >= ? AND line_number + ? >= 1`,
			ev.LineDelta, root, path, ev.ShiftFromLine, ev.LineDelta); err != nil {
			return err
		}
	}
	// An empty payload is a deletion, not a restored empty line. Never
	// recover evidence for a row outside the reported revision either.
	for i, line := range strings.Split(strings.ReplaceAll(ev.Text, "\r\n", "\n"), "\n") {
		if i > ev.EndLine-ev.StartLine {
			break
		}
		norm := attribution.NormalizeLine(line)
		if norm == "" {
			continue
		}
		fp := attribution.Fingerprint(norm)
		n := ev.StartLine + i
		// Check the latest occurrence even if consumed. An older parked row
		// with identical text must not stand in for already committed evidence.
		var id, withdrawn int64
		err := tx.QueryRow(`SELECT id, consumed_at FROM ai_snapshots WHERE repo_root=? AND file_path=? AND line_number=? AND fingerprint=? ORDER BY id DESC LIMIT 1`, root, path, n, fp).Scan(&id, &withdrawn)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return err
		}
		if withdrawn >= 0 || withdrawn > -(now-3600) {
			continue
		}
		if ev.Source == "redo" {
			// The older completion restored by undo may still be active. A
			// forward revision can replace it, but not newer or Agent evidence.
			_, err = tx.Exec(`UPDATE ai_snapshots SET consumed_at=? WHERE repo_root=? AND file_path=? AND line_number=? AND consumed_at=0 AND id<? AND source=?`, -now, root, path, n, id, model.SourceCompletion)
			if err != nil {
				return err
			}
		}
		_, err = tx.Exec(`UPDATE ai_snapshots SET consumed_at=0 WHERE id=? AND NOT EXISTS (SELECT 1 FROM ai_snapshots WHERE repo_root=? AND file_path=? AND line_number=? AND consumed_at=0)`, id, root, path, n)
		if err != nil {
			return err
		}
	}
	_, err = tx.Exec(`DELETE FROM ai_snapshots WHERE consumed_at<0 AND consumed_at>?`, -(now - 3600))
	if err != nil {
		return err
	}
	return tx.Commit()
}
