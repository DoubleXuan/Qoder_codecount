package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"qoder-codecount/pkg/model"
)

// Store manages the client-side SQLite database (~/.qoder-codecount/local.db).
type Store struct {
	db *sql.DB
}

// Open initializes (and migrates) the local SQLite database.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir db dir: %w", err)
	}
	// All explicit transactions write. Acquire the writer lock up front so
	// concurrent migrations cannot race a deferred read-to-write upgrade.
	dsn := dbPath + "?_busy_timeout=5000&_txlock=immediate&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying DB connection.
func (s *Store) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

// Bump this version when changing the client schema. A hook is a new
// process each time, so probing every table on every open is expensive.
const clientSchemaVersion = 1

func (s *Store) migrate() error {
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version >= clientSchemaVersion {
		return err
	}
	// Serialize first use across simultaneous IDE/Git hooks. The version
	// and schema become visible together, even if a migration fails.
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	schema := `
	CREATE TABLE IF NOT EXISTS pre_tool_snapshots_v2 (
		repo_root   TEXT NOT NULL,
		session_id  TEXT NOT NULL,
		file_path   TEXT NOT NULL,
		content     TEXT NOT NULL,
		captured_at INTEGER NOT NULL,
		PRIMARY KEY (repo_root, session_id, file_path)
	);

	CREATE TABLE IF NOT EXISTS turn_snapshots_v2 (
		repo_root   TEXT NOT NULL,
		session_id  TEXT NOT NULL,
		file_path   TEXT NOT NULL,
		content     TEXT NOT NULL,
		captured_at INTEGER NOT NULL,
		PRIMARY KEY (repo_root, session_id, file_path)
	);

	CREATE TABLE IF NOT EXISTS turn_state (
		repo_root   TEXT NOT NULL,
		session_id  TEXT NOT NULL,
		
		started_at  INTEGER NOT NULL,
		PRIMARY KEY (repo_root, session_id)
	);

	CREATE TABLE IF NOT EXISTS hook_events (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		event_type  TEXT NOT NULL,
		tool_name   TEXT NOT NULL DEFAULT '',
		repo_root   TEXT NOT NULL DEFAULT '',
		lines_added INTEGER NOT NULL DEFAULT 0,
		note        TEXT NOT NULL DEFAULT '',
		created_at  INTEGER NOT NULL
	);

	CREATE TABLE IF NOT EXISTS ai_snapshots (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		repo_root   TEXT NOT NULL,
		file_path   TEXT NOT NULL,
		line_number INTEGER NOT NULL,
		content     TEXT NOT NULL,
		normalized  TEXT NOT NULL,
		fingerprint TEXT NOT NULL,
		source      TEXT NOT NULL,
		tool_name   TEXT NOT NULL DEFAULT '',
		model_name  TEXT NOT NULL DEFAULT '',
		session_id  TEXT NOT NULL DEFAULT '',
		consumed_at INTEGER NOT NULL DEFAULT 0,
		created_at  INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_ai_snapshots_repo_file ON ai_snapshots(repo_root, file_path);

	CREATE INDEX IF NOT EXISTS idx_ai_snapshot_position ON ai_snapshots(repo_root,file_path,line_number);
    CREATE TABLE IF NOT EXISTS pending_shell_commits (
        repo_root TEXT NOT NULL, call_key TEXT NOT NULL, session_id TEXT NOT NULL,
        base_sha TEXT NOT NULL, tool_name TEXT NOT NULL, model_name TEXT NOT NULL,
        started_at INTEGER NOT NULL, PRIMARY KEY(repo_root,call_key)
    );
    CREATE TABLE IF NOT EXISTS turn_touched (
        repo_root TEXT NOT NULL,session_id TEXT NOT NULL,file_path TEXT NOT NULL,
        PRIMARY KEY(repo_root,session_id,file_path)
    );
    CREATE TABLE IF NOT EXISTS pending_git_ops (
		repo_root   TEXT PRIMARY KEY,
		op_type     TEXT NOT NULL,
		source_sha  TEXT NOT NULL DEFAULT '',
		recorded_at INTEGER NOT NULL
	);

	CREATE TABLE IF NOT EXISTS commit_records (
		repo_root    TEXT NOT NULL,
		repo_name    TEXT NOT NULL DEFAULT '',
		commit_sha   TEXT NOT NULL,
		patch_id     TEXT NOT NULL DEFAULT '',
		payload_json TEXT NOT NULL,
		status       TEXT NOT NULL DEFAULT 'active',
		created_at   INTEGER NOT NULL,
		PRIMARY KEY (repo_root, commit_sha)
	);
	CREATE INDEX IF NOT EXISTS idx_commit_records_patch_id ON commit_records(patch_id);
	CREATE INDEX IF NOT EXISTS idx_commit_records_sha ON commit_records(commit_sha);

	CREATE TABLE IF NOT EXISTS pending_rewrites (
		repo_root  TEXT NOT NULL,
		reason     TEXT NOT NULL DEFAULT 'rebase',
		old_sha    TEXT NOT NULL,
		new_sha    TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		PRIMARY KEY (repo_root, old_sha, new_sha)
	);

	CREATE TABLE IF NOT EXISTS upload_queue (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		endpoint      TEXT NOT NULL,
		payload_json  TEXT NOT NULL,
		status        TEXT NOT NULL DEFAULT 'pending',
		attempts      INTEGER NOT NULL DEFAULT 0,
		next_retry_at INTEGER NOT NULL DEFAULT 0,
		last_error    TEXT NOT NULL DEFAULT '',
		created_at    INTEGER NOT NULL
	);
	`
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version >= clientSchemaVersion {
		return err
	}
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	for _, col := range []struct{ table, name, definition string }{
		{"commit_records", "status", "TEXT NOT NULL DEFAULT 'active'"},
		{"commit_records", "repo_name", "TEXT NOT NULL DEFAULT ''"},
		{"ai_snapshots", "consumed_at", "INTEGER NOT NULL DEFAULT 0"},
		{"upload_queue", "status", "TEXT NOT NULL DEFAULT 'pending'"},
		{"ai_snapshots", "generation_id", "TEXT NOT NULL DEFAULT ''"},
		{"ai_snapshots", "joined_generation_id", "TEXT NOT NULL DEFAULT ''"},
		{"ai_snapshots", "base_head", "TEXT NOT NULL DEFAULT ''"},
		{"ai_snapshots", "base_branch", "TEXT NOT NULL DEFAULT ''"},
		{"ai_snapshots", "staged_blob", "TEXT NOT NULL DEFAULT ''"},
		{"ai_snapshots", "file_identity", "TEXT NOT NULL DEFAULT ''"},
	} {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)", col.table, col.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec("ALTER TABLE " + col.table + " ADD COLUMN " + col.name + " " + col.definition); err != nil {
				return err
			}
		}
	}
	if err := migrateCommitRecordsCompositePK(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_commit_records_repo_status ON commit_records(repo_root, status, created_at);
		CREATE INDEX IF NOT EXISTS idx_commit_records_recent ON commit_records(created_at) WHERE status='active';
		CREATE INDEX IF NOT EXISTS idx_ai_snapshot_consumed ON ai_snapshots(consumed_at) WHERE consumed_at>0;
		CREATE INDEX IF NOT EXISTS idx_ai_snapshot_withdrawn ON ai_snapshots(consumed_at) WHERE consumed_at<0;
		CREATE INDEX IF NOT EXISTS idx_pre_tool_path ON pre_tool_snapshots_v2(repo_root,file_path,captured_at);`); err != nil {
		return err
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", clientSchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func migrateCommitRecordsCompositePK(tx *sql.Tx) error {
	var pkCount int
	if err := tx.QueryRow("SELECT COUNT(*) FROM pragma_table_info('commit_records') WHERE pk>0").Scan(&pkCount); err != nil || pkCount >= 2 {
		return err
	}
	stmts := []string{
		`CREATE TABLE commit_records_v2 (
			repo_root    TEXT NOT NULL,
			repo_name    TEXT NOT NULL DEFAULT '',
			commit_sha   TEXT NOT NULL,
			patch_id     TEXT NOT NULL DEFAULT '',
			payload_json TEXT NOT NULL,
			status       TEXT NOT NULL DEFAULT 'active',
			created_at   INTEGER NOT NULL,
			PRIMARY KEY (repo_root, commit_sha)
		)`,
		`INSERT OR REPLACE INTO commit_records_v2(repo_root, repo_name, commit_sha, patch_id, payload_json, status, created_at)
		 SELECT repo_root, COALESCE(json_extract(payload_json, '$.repo_name'), repo_name, ''), commit_sha, patch_id, payload_json, status, created_at
		 FROM commit_records`,
		`DROP TABLE commit_records`,
		`ALTER TABLE commit_records_v2 RENAME TO commit_records`,
		`CREATE INDEX IF NOT EXISTS idx_commit_records_patch_id ON commit_records(patch_id)`,
		`CREATE INDEX IF NOT EXISTS idx_commit_records_sha ON commit_records(commit_sha)`,
	}
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// SavePreToolSnapshot stores the file contents right before an AI Agent tool modifies it (isolated per session).
func (s *Store) SavePreToolSnapshot(repoRoot, sessionID, filePath, content string) error {
	if sessionID == "" {
		sessionID = "default"
	}
	now := time.Now().Unix()
	_, err := s.db.Exec(`
		INSERT INTO pre_tool_snapshots_v2(repo_root, session_id, file_path, content, captured_at)
		VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(repo_root, session_id, file_path) DO UPDATE SET content=excluded.content, captured_at=excluded.captured_at
	`, repoRoot, sessionID, filePath, content, now)
	return err
}

// PopPreToolSnapshot retrieves and removes the stored pre-tool snapshot for a file in this session.
func (s *Store) PopPreToolSnapshot(repoRoot, sessionID, filePath string) (string, bool, error) {
	if sessionID == "" {
		sessionID = "default"
	}
	key, content, err := s.TakeToolBaseline(repoRoot, "", sessionID, filePath)
	return content, key != "", err
}

// TakeToolBaseline claims a single pre-image atomically. Prefer an exact call
// ID; otherwise require one recent candidate and a missing ID on one side.
// An empty session disables fallback. Shell callers claim the empty-path
// marker and use the returned key for all per-file reads and cleanup.
func (s *Store) TakeToolBaseline(root, session, key, path string) (string, string, error) {
	var matched, content string
	err := s.db.QueryRow(`
		WITH candidates AS (
			SELECT rowid AS id, session_id AS k FROM pre_tool_snapshots_v2
			WHERE repo_root=?1 AND file_path=?2 AND (
				session_id=?3 OR (?4!='' AND captured_at>=?5 AND
				(session_id=?4 OR instr(session_id,?4||char(31))=1)))
		)
		DELETE FROM pre_tool_snapshots_v2 WHERE rowid=(
			SELECT id FROM candidates WHERE (k=?3 AND ?3!=?4)
			OR ((SELECT count(*) FROM candidates)=1 AND (k=?4 OR ?3=?4))
		) RETURNING session_id,content`, root, path, key, session, time.Now().Unix()-600).Scan(&matched, &content)
	if err == sql.ErrNoRows {
		return "", "", nil
	}
	return matched, content, err
}

// HasActivePreToolForFile reports whether an explicit file-editing Agent tool is currently
// mid-flight (between PreToolUse and PostToolUse within the last 15s) on this exact file.
// Shell worktree captures (identified by their empty-path marker row file_path=”) are excluded
// so running an Agent test/build command never suppresses an employee's genuine Tab completion (#10).
func (s *Store) HasActivePreToolForFile(repoRoot, filePath string) bool {
	if filePath == "" {
		return false
	}
	var ok int
	err := s.db.QueryRow(
		`SELECT 1 FROM pre_tool_snapshots_v2 p
		 WHERE p.repo_root=? AND p.file_path=? AND p.captured_at>=?
		   AND NOT EXISTS (
		     SELECT 1 FROM pre_tool_snapshots_v2 m
		     WHERE m.repo_root=p.repo_root AND m.session_id=p.session_id AND m.file_path=''
		   )
		 LIMIT 1`,
		repoRoot, filePath, time.Now().Unix()-15,
	).Scan(&ok)
	return err == nil
}

// EarliestLocalAICommitTime returns the earliest unix timestamp among active local commits
// in repoRoot that contain AI lines, or 0 if none exist (allowing git blame to be skipped in 0ms).
func (s *Store) EarliestLocalAICommitTime(repoRoot string) int64 {
	var ts sql.NullInt64
	err := s.db.QueryRow(
		`SELECT MIN(created_at) FROM commit_records WHERE repo_root=? AND status='active'`,
		repoRoot,
	).Scan(&ts)
	if err != nil || !ts.Valid || ts.Int64 <= 0 {
		return 0
	}
	// Subtract 60s clock-skew buffer so git blame --since never misses the boundary commit.
	if ts.Int64 > 60 {
		return ts.Int64 - 60
	}
	return 1
}

// StartTurn initializes a session-isolated turn state on UserPromptSubmit.
func (s *Store) StartTurn(repoRoot, sessionID string) error {
	if sessionID == "" {
		sessionID = "default"
	}
	now := time.Now().Unix()
	_, _ = s.db.Exec(`DELETE FROM turn_touched WHERE repo_root=? AND session_id=?`, repoRoot, sessionID)
	_, _ = s.db.Exec(`DELETE FROM turn_snapshots_v2 WHERE repo_root=? AND session_id=?`, repoRoot, sessionID)
	// Clean stale turns and snapshots left by cancelled/missing tool callbacks.
	_, _ = s.db.Exec(`DELETE FROM pre_tool_snapshots_v2 WHERE captured_at < ?`, now-21600)
	_, _ = s.db.Exec(`DELETE FROM pending_shell_commits WHERE started_at < ?`, now-600)
	_, _ = s.db.Exec(`DELETE FROM ai_snapshots WHERE consumed_at<0 AND consumed_at>?`, -(now - 3600))
	_, _ = s.db.Exec(`DELETE FROM turn_snapshots_v2 WHERE captured_at < ?`, now-21600)
	_, _ = s.db.Exec(`DELETE FROM turn_state WHERE started_at < ?`, now-21600)
	_, _ = s.db.Exec(`DELETE FROM turn_touched WHERE NOT EXISTS (SELECT 1 FROM turn_state t WHERE t.repo_root=turn_touched.repo_root AND t.session_id=turn_touched.session_id)`)
	_, err := s.db.Exec(`
		INSERT INTO turn_state(repo_root, session_id, started_at)
		VALUES(?, ?, ?)
		ON CONFLICT(repo_root, session_id) DO UPDATE SET started_at=excluded.started_at
	`, repoRoot, sessionID, now)
	return err
}

// TouchTurnFile excludes files with tool-level evidence from the weaker Stop fallback.
func (s *Store) TouchTurnFile(root, session, path string) {
	if session == "" {
		session = "default"
	}
	_, _ = s.db.Exec(`INSERT OR IGNORE INTO turn_touched SELECT repo_root,session_id,? FROM turn_state WHERE repo_root=? AND session_id=?`, path, root, session)
}

func (s *Store) CanUseTurnBaseline(root, session, path string) bool {
	if session == "" {
		session = "default"
	}
	var ok int
	return s.db.QueryRow(`SELECT 1 FROM turn_state t WHERE repo_root=? AND session_id=? AND started_at>=?
        AND NOT EXISTS (SELECT 1 FROM turn_touched f WHERE f.repo_root=t.repo_root AND f.session_id=t.session_id AND file_path=?)`, root, session, time.Now().Unix()-21600, path).Scan(&ok) == nil
}

// SaveTurnSnapshot stores a file's pre-Agent-turn baseline (isolated by sessionID).
func (s *Store) SaveTurnSnapshot(repoRoot, sessionID, filePath, content string) error {
	if sessionID == "" {
		sessionID = "default"
	}
	now := time.Now().Unix()
	_, err := s.db.Exec(`
		INSERT INTO turn_snapshots_v2(repo_root, session_id, file_path, content, captured_at)
		VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(repo_root, session_id, file_path) DO UPDATE SET content=excluded.content, captured_at=excluded.captured_at
	`, repoRoot, sessionID, filePath, content, now)
	return err
}

// ClearTurnSnapshots clears turn state and snapshots for a session after Stop.
func (s *Store) ClearTurnSnapshots(repoRoot, sessionID string) error {
	if sessionID == "" {
		sessionID = "default"
	}
	_, _ = s.db.Exec(`DELETE FROM turn_touched WHERE repo_root=? AND session_id=?`, repoRoot, sessionID)
	_, _ = s.db.Exec(`DELETE FROM turn_state WHERE repo_root=? AND session_id=?`, repoRoot, sessionID)
	_, err := s.db.Exec(`DELETE FROM turn_snapshots_v2 WHERE repo_root=? AND session_id=?`, repoRoot, sessionID)
	return err
}

// GetTurnSnapshot retrieves a file's pre-turn baseline for this session.
func (s *Store) GetTurnSnapshot(repoRoot, sessionID, filePath string) (string, bool, error) {
	if sessionID == "" {
		sessionID = "default"
	}
	var content string
	err := s.db.QueryRow(`SELECT content FROM turn_snapshots_v2 WHERE repo_root=? AND session_id=? AND file_path=?`,
		repoRoot, sessionID, filePath).Scan(&content)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return content, true, nil
}

// HookEventLog represents a lightweight diagnostic record in hook_events.
type HookEventLog struct {
	EventType  string
	ToolName   string
	RepoRoot   string
	LinesAdded int
	Note       string
	CreatedAt  time.Time
}

// RecordHookEvent appends a diagnostic hook event and keeps only the latest 100 rows.
func (s *Store) RecordHookEvent(eventType, toolName, repoRoot string, linesAdded int, note string) {
	now := time.Now().Unix()
	res, err := s.db.Exec(`
		INSERT INTO hook_events(event_type, tool_name, repo_root, lines_added, note, created_at)
		VALUES(?, ?, ?, ?, ?, ?)
	`, eventType, toolName, repoRoot, linesAdded, note, now)
	if err == nil {
		if id, err := res.LastInsertId(); err == nil && id%25 == 0 {
			_, _ = s.db.Exec(`DELETE FROM hook_events WHERE id <= ?`, id-100)
		}
	}
}

// RecentHookEvents returns the latest N hook events for `qoder-codecount doctor`.
func (s *Store) RecentHookEvents(limit int) ([]HookEventLog, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.Query(`
		SELECT event_type, tool_name, repo_root, lines_added, note, created_at
		FROM hook_events ORDER BY id DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HookEventLog
	for rows.Next() {
		var e HookEventLog
		var ts int64
		if err := rows.Scan(&e.EventType, &e.ToolName, &e.RepoRoot, &e.LinesAdded, &e.Note, &ts); err != nil {
			return nil, err
		}
		e.CreatedAt = time.Unix(ts, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

// AddAISnapshots upserts a batch of AI-generated lines into the working tree snapshot table.
func (s *Store) AddAISnapshots(lines []model.AISnapshotLine) error {
	return s.ApplySnapshotEdit(nil, lines)
}

// RecordCompletionSnapshots atomically deduplicates Agent echoes / duplicate IDE completion events,
// shifts surviving snapshots below an insertion/replacement, and records incoming completion lines
// inside a single SQLite transaction (#1, #5).
func (s *Store) RecordCompletionSnapshots(repoRoot, filePath string, startLine, shiftFrom, lineDelta int, diskFPs []string, snaps []model.AISnapshotLine) (int, error) {
	if len(snaps) == 0 && lineDelta == 0 {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().Unix()

	checkStmt, err := tx.Prepare(`SELECT fingerprint, source, created_at FROM ai_snapshots WHERE repo_root=? AND file_path=? AND line_number=? AND consumed_at=0 LIMIT 1`)
	if err != nil {
		return 0, err
	}
	defer checkStmt.Close()

	// 1. Pre-shift echo & duplicate-event check (#1):
	// Before shifting any line numbers, check if incoming completion lines are merely a delayed IDE echo
	// of an already-recorded Agent edit (or a duplicate delivery of the exact same completion event).
	if len(snaps) > 0 {
		allMatchAtPos := true
		anyAgentAtPos := false
		allAgentRecent := true
		for _, l := range snaps {
			var fp, src string
			var ts int64
			if qErr := checkStmt.QueryRow(repoRoot, filePath, l.LineNumber).Scan(&fp, &src, &ts); qErr != nil || fp != l.Fingerprint {
				allMatchAtPos = false
				break
			}
			if src == string(model.SourceAgent) {
				anyAgentAtPos = true
				if ts < now-30 {
					allAgentRecent = false
				}
			}
		}
		if allMatchAtPos {
			// An explicit IDE acceptance can confirm a heuristic observation
			// without duplicating it or downgrading a stronger Agent event.
			for _, l := range snaps {
				if l.ToolName == "inline_completion" {
					if _, err := tx.Exec(`UPDATE ai_snapshots SET tool_name='inline_completion'
                        WHERE repo_root=? AND file_path=? AND line_number=? AND fingerprint=?
                        AND source='completion' AND tool_name='inferred_completion' AND consumed_at=0`, repoRoot, filePath, l.LineNumber, l.Fingerprint); err != nil {
						return 0, err
					}
				}
			}
			// Recent Agent snapshot at the exact same lines ALWAYS wins over a delayed heuristic IDE echo
			// (even if the employee already pasted an identical copy on the next line!).
			if anyAgentAtPos && allAgentRecent {
				return 0, tx.Commit()
			}
			// Determine effective downward push delta to check whether prior lines were genuinely pushed down
			// by a second identical upward completion, vs a duplicate delivery of the same event.
			effDelta := lineDelta
			if effDelta == 0 {
				effDelta = len(snaps)
			}
			if lineDelta <= 0 && len(diskFPs) == 0 {
				return 0, tx.Commit()
			}
			pushedOnDisk := false
			if effDelta > 0 && len(diskFPs) > 0 {
				for _, l := range snaps {
					targetLine := l.LineNumber + effDelta
					if targetLine >= 1 && targetLine <= len(diskFPs) && diskFPs[targetLine-1] == l.Fingerprint {
						var targetFP string
						var targetSrc string
						var targetTS int64
						// Only counts as genuinely pushed if targetLine doesn't already hold an active snapshot with this fingerprint.
						if checkStmt.QueryRow(repoRoot, filePath, targetLine).Scan(&targetFP, &targetSrc, &targetTS) != nil || targetFP != l.Fingerprint {
							pushedOnDisk = true
							break
						}
					}
				}
			}
			if !pushedOnDisk {
				return 0, tx.Commit()
			}
		} else {
			// Also guard out-of-order delayed IDE echoes when a subsequent Agent edit already shifted the Agent lines:
			// if every incoming fingerprint exists among recent (<=15s) active Agent snapshots AND the on-disk file
			// no longer even has the incoming line at snaps[0].LineNumber (or has no more copies than Agent already recorded), skip!
			incomingCounts := make(map[string]int, len(snaps))
			for _, l := range snaps {
				incomingCounts[l.Fingerprint]++
			}
			allCoveredByRecentAgent := true
			for fp, need := range incomingCounts {
				var agentCnt int
				_ = tx.QueryRow(
					`SELECT COUNT(*) FROM ai_snapshots WHERE repo_root=? AND file_path=? AND fingerprint=? AND source='agent' AND consumed_at=0 AND created_at>=?`,
					repoRoot, filePath, fp, now-15,
				).Scan(&agentCnt)
				if agentCnt < need {
					allCoveredByRecentAgent = false
					break
				}
				if len(diskFPs) > 0 {
					diskCnt := 0
					for _, dfp := range diskFPs {
						if dfp == fp {
							diskCnt++
						}
					}
					if diskCnt > agentCnt {
						allCoveredByRecentAgent = false
						break
					}
				}
			}
			if allCoveredByRecentAgent && len(diskFPs) > 0 {
				return 0, tx.Commit()
			}
		}
	}

	// 2. Shift existing active snapshots atomically inside the same transaction (#5).
	if lineDelta != 0 {
		sf := shiftFrom
		if sf <= 0 {
			sf = startLine
		}
		if sf >= 1 {
			if _, err := tx.Exec(
				`UPDATE ai_snapshots SET line_number = line_number + ? WHERE repo_root=? AND file_path=? AND consumed_at=0 AND line_number >= ? AND line_number + ? >= 1`,
				lineDelta, repoRoot, filePath, sf, lineDelta,
			); err != nil {
				return 0, err
			}
		}
	} else if len(snaps) > 0 && len(diskFPs) >= startLine && startLine >= 1 && diskFPs[startLine-1] == snaps[0].Fingerprint {
		// Disk fallback when caller omitted LineDelta: shift only if an existing snapshot in [startLine..endIncoming]
		// moved downward by len(snaps) on disk.
		endIncoming := startLine + len(snaps) - 1
		delta := len(snaps)
		rows, err := tx.Query(
			`SELECT line_number, fingerprint FROM ai_snapshots WHERE repo_root=? AND file_path=? AND consumed_at=0 AND line_number BETWEEN ? AND ?`,
			repoRoot, filePath, startLine, endIncoming,
		)
		if err != nil {
			return 0, err
		}
		pushed := false
		for rows.Next() {
			var ln int
			var fp string
			if err := rows.Scan(&ln, &fp); err == nil {
				targetIdx := ln + delta - 1
				if targetIdx >= 0 && targetIdx < len(diskFPs) && diskFPs[targetIdx] == fp && fp != snaps[ln-startLine].Fingerprint {
					pushed = true
					break
				}
			}
		}
		_ = rows.Close()
		if pushed {
			if _, err := tx.Exec(
				`UPDATE ai_snapshots SET line_number = line_number + ? WHERE repo_root=? AND file_path=? AND consumed_at=0 AND line_number >= ?`,
				delta, repoRoot, filePath, startLine,
			); err != nil {
				return 0, err
			}
		}
	}

	if len(snaps) == 0 {
		return 0, tx.Commit()
	}

	// 3. Insert / park completion lines in the same transaction, preserving Agent priority.
	shiftedAgentStmt, err := tx.Prepare(`SELECT 1 FROM ai_snapshots WHERE repo_root=? AND file_path=? AND fingerprint=? AND source='agent' AND consumed_at=0 AND created_at>=? LIMIT 1`)
	if err != nil {
		return 0, err
	}
	defer shiftedAgentStmt.Close()

	parkStmt, err := tx.Prepare(`UPDATE ai_snapshots SET consumed_at=? WHERE repo_root=? AND file_path=? AND line_number=? AND consumed_at=0`)
	if err != nil {
		return 0, err
	}
	defer parkStmt.Close()

	insStmt, err := tx.Prepare(`
		INSERT INTO ai_snapshots(repo_root, file_path, line_number, content, normalized, fingerprint, source, tool_name, model_name, session_id, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return 0, err
	}
	defer insStmt.Close()

	inserted := 0
	for _, l := range snaps {
		if l.LineNumber > 0 {
			var existingFP, existingSrc string
			var existingTS int64
			if err := checkStmt.QueryRow(l.RepoRoot, l.FilePath, l.LineNumber).Scan(&existingFP, &existingSrc, &existingTS); err == nil {
				// Document-change guesses cannot displace an observed Agent
				// write. The commit matcher can still recognize manual edits.
				if existingFP == l.Fingerprint || (existingSrc == string(model.SourceAgent) && l.ToolName == "inferred_completion") {
					continue
				}
				if existingSrc == string(model.SourceAgent) && existingTS >= now-5 {
					var shifted int
					if shiftedAgentStmt.QueryRow(l.RepoRoot, l.FilePath, l.Fingerprint, now-5).Scan(&shifted) == nil {
						continue
					}
				}
				if _, err := parkStmt.Exec(-now, l.RepoRoot, l.FilePath, l.LineNumber); err != nil {
					return 0, err
				}
			} else if err != sql.ErrNoRows {
				return 0, err
			}
		}
		ts := now
		if !l.CreatedAt.IsZero() {
			ts = l.CreatedAt.Unix()
		}
		if _, err := insStmt.Exec(
			l.RepoRoot, l.FilePath, l.LineNumber, l.Content, l.Normalized, l.Fingerprint,
			string(l.Source), l.ToolName, l.ModelName, l.SessionID, ts,
		); err != nil {
			return 0, err
		}
		inserted++
	}
	return inserted, tx.Commit()
}

// ApplySnapshotEdit repositions surviving snapshots and replaces only overwritten lines
// in one transaction. Zero means the original line was removed by the edit.
func (s *Store) ApplySnapshotEdit(moves map[int64]int, lines []model.AISnapshotLine) error {
	return s.RecordAgentEdit(moves, lines, nil)
}

func (s *Store) RecordAgentEdit(moves map[int64]int, lines []model.AISnapshotLine, batch *model.GenerationBatch) error {
	if len(lines) == 0 && len(moves) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for id, pos := range moves {
		if pos == 0 {
			_, err = tx.Exec(`DELETE FROM ai_snapshots WHERE id=? AND consumed_at=0`, id)
		} else {
			_, err = tx.Exec(`UPDATE ai_snapshots SET line_number=? WHERE id=? AND consumed_at=0`, pos, id)
		}
		if err != nil {
			return err
		}
	}
	if len(lines) == 0 {
		return tx.Commit()
	}
	checkStmt, err := tx.Prepare(`SELECT fingerprint, source, created_at FROM ai_snapshots WHERE repo_root=? AND file_path=? AND line_number=? AND consumed_at=0 LIMIT 1`)
	if err != nil {
		return err
	}
	defer checkStmt.Close()

	shiftedAgentStmt, err := tx.Prepare(`SELECT 1 FROM ai_snapshots WHERE repo_root=? AND file_path=? AND fingerprint=? AND source='agent' AND consumed_at=0 AND created_at>=? LIMIT 1`)
	if err != nil {
		return err
	}
	defer shiftedAgentStmt.Close()

	delStmt, err := tx.Prepare(`DELETE FROM ai_snapshots WHERE repo_root=? AND file_path=? AND line_number=? AND consumed_at=0`)
	if err != nil {
		return err
	}
	defer delStmt.Close()

	parkStmt, err := tx.Prepare(`UPDATE ai_snapshots SET consumed_at=? WHERE repo_root=? AND file_path=? AND line_number=? AND consumed_at=0`)
	if err != nil {
		return err
	}
	defer parkStmt.Close()

	insStmt, err := tx.Prepare(`
		INSERT INTO ai_snapshots(repo_root, file_path, line_number, content, normalized, fingerprint, source, tool_name, model_name, session_id, created_at, generation_id,joined_generation_id,base_head,base_branch,staged_blob,file_identity)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer insStmt.Close()

	now := time.Now().Unix()
	for _, l := range lines {
		if l.LineNumber > 0 {
			var existingFP, existingSrc string
			var existingTS int64
			if err := checkStmt.QueryRow(l.RepoRoot, l.FilePath, l.LineNumber).Scan(&existingFP, &existingSrc, &existingTS); err == nil {
				if l.Source == model.SourceCompletion {
					if existingFP == l.Fingerprint {
						// Preserve higher-fidelity Agent tool attribution over editor change event
						continue
					}
					if existingSrc == string(model.SourceAgent) && existingTS >= now-5 {
						var shifted int
						if shiftedAgentStmt.QueryRow(l.RepoRoot, l.FilePath, l.Fingerprint, now-5).Scan(&shifted) == nil {
							// Stale debounced .vsix echo from an earlier Agent edit that a newer Agent edit already shifted
							continue
						}
					}
				}
				if l.Source == model.SourceCompletion {
					// Replacing a completion may be undone. Only the new line
					// is active; the old row can return by exact editor revision.
					_, err = parkStmt.Exec(-now, l.RepoRoot, l.FilePath, l.LineNumber)
				} else {
					_, err = delStmt.Exec(l.RepoRoot, l.FilePath, l.LineNumber)
				}
				if err != nil {
					return err
				}
			} else if err != sql.ErrNoRows {
				return err
			}
		}
		ts := now
		if !l.CreatedAt.IsZero() {
			ts = l.CreatedAt.Unix()
		}
		if _, err := insStmt.Exec(
			l.RepoRoot, l.FilePath, l.LineNumber, l.Content, l.Normalized, l.Fingerprint,
			string(l.Source), l.ToolName, l.ModelName, l.SessionID, ts, l.GenerationID, l.JoinedGenerationID, l.BaseHead, l.BaseBranch, l.StagedBlob, l.FileIdentity,
		); err != nil {
			return err
		}
	}
	if batch != nil {
		if err := enqueueGenerations(tx, *batch); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// GetAISnapshots returns all unconsumed AI snapshot lines for a given repo and file.
func (s *Store) GetAISnapshots(repoRoot, filePath string) ([]model.AISnapshotLine, error) {
	return s.queryAISnapshots(`
		SELECT id, repo_root, file_path, line_number, content, normalized, fingerprint, source, tool_name, model_name, session_id, created_at, generation_id,joined_generation_id,base_head,base_branch,staged_blob,file_identity
		FROM ai_snapshots
		WHERE repo_root=? AND file_path=? AND consumed_at=0
		ORDER BY id DESC
	`, repoRoot, filePath)
}

func (s *Store) queryAISnapshots(query string, args ...any) ([]model.AISnapshotLine, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.AISnapshotLine
	for rows.Next() {
		var l model.AISnapshotLine
		var src string
		var ts int64
		if err := rows.Scan(&l.ID, &l.RepoRoot, &l.FilePath, &l.LineNumber, &l.Content, &l.Normalized, &l.Fingerprint, &src, &l.ToolName, &l.ModelName, &l.SessionID, &ts, &l.GenerationID, &l.JoinedGenerationID, &l.BaseHead, &l.BaseBranch, &l.StagedBlob, &l.FileIdentity); err != nil {
			return nil, err
		}
		l.Source = model.SourceType(src)
		l.CreatedAt = time.Unix(ts, 0)
		out = append(out, l)
	}
	return out, rows.Err()
}

// ConsumeAISnapshotIDs soft-marks ONLY the specific snapshot IDs matched by a commit as consumed
// (preserving unstaged AI lines in partially committed files) and prunes consumed rows older than 24h.
func (s *Store) ConsumeAISnapshotIDs(ids []int64) error {
	return s.consumeSnapshots(ids, "", "")
}

// RetireRestoredSnapshots also invalidates editor history for the restored file.
func (s *Store) RetireRestoredSnapshots(root, path string, ids []int64) error {
	return s.consumeSnapshots(ids, root, path)
}

func (s *Store) consumeSnapshots(ids []int64, root, path string) error {

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := consume(tx, ids, root, path); err != nil {
		return err
	}
	return tx.Commit()
}
func consume(tx *sql.Tx, ids []int64, root, path string) error {
	now := time.Now().Unix()
	if len(ids) > 0 {
		stmt, err := tx.Prepare(`UPDATE ai_snapshots SET consumed_at=? WHERE id=? AND consumed_at<=0`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, id := range ids {
			if _, err := stmt.Exec(now, id); err != nil {
				return err
			}
		}
	}
	if path != "" {
		if _, err := tx.Exec(`UPDATE ai_snapshots SET consumed_at=? WHERE repo_root=? AND file_path=? AND consumed_at<0`, now, root, path); err != nil {
			return err
		}
	}
	_, _ = tx.Exec(`DELETE FROM ai_snapshots WHERE consumed_at > 0 AND consumed_at < ?`, now-86400)
	return nil
}

// FilesWithPendingSnapshots filters filePaths down to only those that still have unconsumed
// or undo-parked (`consumed_at <= 0`) snapshots in SQLite, avoiding any `git status` call
// during post-commit when all snapshots were already consumed.
func (s *Store) FilesWithPendingSnapshots(repoRoot string, filePaths []string) []string {
	if len(filePaths) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(filePaths))
	var out []string
	for _, fp := range filePaths {
		if fp == "" || seen[fp] {
			continue
		}
		seen[fp] = true
		var ok int
		if err := s.db.QueryRow(
			`SELECT 1 FROM ai_snapshots WHERE repo_root=? AND file_path=? AND consumed_at<=0 LIMIT 1`,
			repoRoot, fp,
		).Scan(&ok); err == nil {
			out = append(out, fp)
		}
	}
	return out
}

// ConsumeAllUnconsumedForFiles retires active and editor-undoable evidence for files
// no longer carrying their uncommitted text (e.g. committed clean, deleted, or restored).
func (s *Store) ConsumeAllUnconsumedForFiles(repoRoot string, cleanFilePaths []string) error {
	if len(cleanFilePaths) == 0 {
		return nil
	}
	now := time.Now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`UPDATE ai_snapshots SET consumed_at=? WHERE repo_root=? AND file_path=? AND consumed_at<=0`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, fp := range cleanFilePaths {
		if _, err := stmt.Exec(now, repoRoot, fp); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CountAIHookEvents returns the number of AI capture hook events recorded locally (for health telemetry).
func (s *Store) CountAIHookEvents() int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM hook_events WHERE event_type IN ('post-tool', 'stop', 'completion')`).Scan(&n)
	return n
}

// PendingGitOp stores transient Git operation state captured in prepare-commit-msg (before Git deletes CHERRY_PICK_HEAD).
type PendingGitOp struct {
	OpType     string // cherry-pick | merge | revert
	SourceSHA  string
	RecordedAt time.Time
}

func (s *Store) ClearPendingGitOp(root string) error {
	_, err := s.db.Exec("DELETE FROM pending_git_ops WHERE repo_root=?", root)
	return err
}

// SavePendingGitOp records an in-progress git operation for a repo.
func (s *Store) SavePendingGitOp(repoRoot, opType, sourceSHA string) error {
	_, err := s.db.Exec(`
		INSERT INTO pending_git_ops(repo_root, op_type, source_sha, recorded_at)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(repo_root) DO UPDATE SET op_type=excluded.op_type, source_sha=excluded.source_sha, recorded_at=excluded.recorded_at
	`, repoRoot, opType, sourceSHA, time.Now().Unix())
	return err
}

// PopPendingGitOp retrieves and clears a recent pending git op (within 10 minutes).
func (s *Store) PopPendingGitOp(repoRoot string) (*PendingGitOp, error) {
	var op PendingGitOp
	var ts int64
	err := s.db.QueryRow(`DELETE FROM pending_git_ops WHERE repo_root=? RETURNING op_type, source_sha, recorded_at`, repoRoot).
		Scan(&op.OpType, &op.SourceSHA, &ts)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	op.RecordedAt = time.Unix(ts, 0)
	if time.Since(op.RecordedAt) > 10*time.Minute {
		return nil, nil
	}
	return &op, nil
}

func saveRecord(db executor, repoRoot string, report model.CommitReport) error {
	raw, err := json.Marshal(report)
	if err != nil {
		return err
	}
	_, err = db.Exec(`
		INSERT INTO commit_records(repo_root, repo_name, commit_sha, patch_id, payload_json, status, created_at)
		VALUES(?, ?, ?, ?, ?, 'active', ?)
		ON CONFLICT(repo_root, commit_sha) DO UPDATE SET
			repo_name=CASE WHEN excluded.repo_name != '' THEN excluded.repo_name ELSE commit_records.repo_name END,
			patch_id=excluded.patch_id,
			payload_json=excluded.payload_json,
			status='active',
			created_at=excluded.created_at
	`, repoRoot, report.RepoName, report.CommitSHA, report.PatchID, string(raw), time.Now().Unix())
	return err
}

// ListRecentActiveRepoRoots returns distinct repository roots that have active local commits since sinceUnix.
func (s *Store) ListRecentActiveRepoRoots(sinceUnix int64, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.Query(`
		SELECT repo_root FROM commit_records
		WHERE status='active' AND created_at >= ?
		GROUP BY repo_root
		ORDER BY MAX(created_at) DESC
		LIMIT ?
	`, sinceUnix, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var roots []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		if r != "" {
			roots = append(roots, r)
		}
	}
	return roots, rows.Err()
}

// ActiveCommitRef pairs a locally recorded commit SHA with the repository identity it belonged to when recorded.
type ActiveCommitRef struct {
	CommitSHA string
	RepoName  string
}

// ListRecentActiveCommits returns recent locally-active commit SHAs (with their recorded repo_name) for a repository root.
func (s *Store) ListRecentActiveCommits(repoRoot string, sinceUnix int64, limit int) ([]ActiveCommitRef, error) {
	if limit <= 0 {
		limit = 30
	}
	rows, err := s.db.Query(`
		SELECT commit_sha, repo_name FROM commit_records
		WHERE repo_root=? AND status='active' AND created_at >= ?
		ORDER BY created_at DESC
		LIMIT ?
	`, repoRoot, sinceUnix, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ActiveCommitRef
	for rows.Next() {
		var item ActiveCommitRef
		if err := rows.Scan(&item.CommitSHA, &item.RepoName); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// SavePendingRewrites persists unfinished post-rewrite mappings (e.g. when a new commit failed transient inspection)
// so background flush retries them and orphan GC never prematurely abandons their old SHAs (#8).
func (s *Store) SavePendingRewrites(repoRoot, reason string, mappings []model.RewriteMapping) error {
	if len(mappings) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	_, _ = tx.Exec(`DELETE FROM pending_rewrites WHERE created_at < ?`, now-7*86400)
	stmt, err := tx.Prepare(`
		INSERT INTO pending_rewrites(repo_root, reason, old_sha, new_sha, created_at)
		VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(repo_root, old_sha, new_sha) DO UPDATE SET reason=excluded.reason, created_at=excluded.created_at
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, m := range mappings {
		if m.OldSHA == "" || m.NewSHA == "" {
			continue
		}
		if _, err := stmt.Exec(repoRoot, reason, m.OldSHA, m.NewSHA, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PendingRewriteBatch groups pending rewrite mappings for a single repository and reason.
type PendingRewriteBatch struct {
	RepoRoot string
	Reason   string
	Mappings []model.RewriteMapping
}

// ListPendingRewrites returns all unresolved post-rewrite batches within the last 7 days.
func (s *Store) ListPendingRewrites() ([]PendingRewriteBatch, error) {
	rows, err := s.db.Query(`
		SELECT repo_root, reason, old_sha, new_sha
		FROM pending_rewrites
		WHERE created_at >= ?
		ORDER BY created_at ASC
	`, time.Now().Unix()-7*86400)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type key struct{ root, reason string }
	index := make(map[key]int)
	var out []PendingRewriteBatch
	for rows.Next() {
		var root, reason, oldSHA, newSHA string
		if err := rows.Scan(&root, &reason, &oldSHA, &newSHA); err != nil {
			return nil, err
		}
		k := key{root, reason}
		idx, ok := index[k]
		if !ok {
			idx = len(out)
			index[k] = idx
			out = append(out, PendingRewriteBatch{RepoRoot: root, Reason: reason})
		}
		out[idx].Mappings = append(out[idx].Mappings, model.RewriteMapping{OldSHA: oldSHA, NewSHA: newSHA})
	}
	return out, rows.Err()
}

// PendingRewriteOldSHAs returns the set of old SHAs currently awaiting rewrite retry in repoRoot.
func (s *Store) PendingRewriteOldSHAs(repoRoot string) (map[string]bool, error) {
	rows, err := s.db.Query(`
		SELECT old_sha FROM pending_rewrites
		WHERE repo_root=? AND created_at >= ?
	`, repoRoot, time.Now().Unix()-7*86400)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		out[sha] = true
	}
	return out, rows.Err()
}

// GetCommitRecord retrieves a previously attributed commit by SHA (preferring most recent).
func (s *Store) GetCommitRecord(commitSHA string) (*model.CommitReport, error) {
	return s.GetCommitRecordInRepo("", commitSHA)
}

// GetCommitRecordInRepo retrieves a previously attributed commit in repoRoot (or across any local root if repoRoot=="").
func (s *Store) GetCommitRecordInRepo(repoRoot, commitSHA string) (*model.CommitReport, error) {
	var raw string
	var err error
	if repoRoot != "" {
		err = s.db.QueryRow(`SELECT payload_json FROM commit_records WHERE repo_root=? AND commit_sha=?`, repoRoot, commitSHA).Scan(&raw)
	} else {
		err = s.db.QueryRow(`SELECT payload_json FROM commit_records WHERE commit_sha=? ORDER BY created_at DESC LIMIT 1`, commitSHA).Scan(&raw)
	}
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var report model.CommitReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		return nil, err
	}
	return &report, nil
}

// QueueItem represents a pending HTTP upload.
type QueueItem struct {
	ID          int64
	Endpoint    string
	PayloadJSON string
	Attempts    int
	leaseUntil  int64
}

// EnqueueUpload adds an HTTP payload to the persistent offline queue.
func (s *Store) EnqueueUpload(endpoint string, payload any) error {
	return enqueue(s.db, endpoint, payload)
}

type executor interface {
	Exec(string, ...any) (sql.Result, error)
}

func enqueue(db executor, endpoint string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = db.Exec(`
		INSERT INTO upload_queue(endpoint, payload_json, attempts, next_retry_at, created_at)
		VALUES(?, ?, 0, 0, ?)
	`, endpoint, string(raw), time.Now().Unix())
	return err
}

// PendingUploads atomically claims and returns queued items ready to be sent.
// A 30-second lease keeps other workers from claiming the same batch
// while a normal request is in flight.
func (s *Store) PendingUploads(limit int) ([]QueueItem, error) {
	if limit <= 0 {
		limit = 50
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().Unix()
	rows, err := tx.Query(`
		SELECT id, endpoint, payload_json, attempts
		FROM upload_queue
		WHERE status='pending' AND next_retry_at <= ?
        ORDER BY endpoint='/api/v1/generations', id ASC
		LIMIT ?
	`, now, limit)
	if err != nil {
		return nil, err
	}
	var out []QueueItem
	for rows.Next() {
		var item QueueItem
		if err := rows.Scan(&item.ID, &item.Endpoint, &item.PayloadJSON, &item.Attempts); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		leaseUntil := now + 30
		stmt, err := tx.Prepare(`UPDATE upload_queue SET next_retry_at=? WHERE id=?`)
		if err != nil {
			return nil, err
		}
		defer stmt.Close()
		for i := range out {
			out[i].leaseUntil = leaseUntil
			if _, err := stmt.Exec(leaseUntil, out[i].ID); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// ReleaseUnsent makes only the untouched tail of our batch eligible for
// another flush. Never undo another worker's newer lease or retry backoff.
func (s *Store) ReleaseUnsent(items []QueueItem) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, item := range items {
		if _, err := tx.Exec("UPDATE upload_queue SET next_retry_at=0 WHERE id=? AND status='pending' AND attempts=? AND next_retry_at=?", item.ID, item.Attempts, item.leaseUntil); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MarkUploadDone deletes a successfully uploaded item from the queue.
func (s *Store) MarkUploadDone(id int64) error {
	_, err := s.db.Exec(`DELETE FROM upload_queue WHERE id=?`, id)
	return err
}

// MarkUploadFailed schedules exponential backoff for a failed upload.
func (s *Store) MarkUploadFailed(id int64, attempts int, errMsg string) error {
	backoff := int64(15)
	for i := 0; i < attempts && backoff < 3600; i++ {
		backoff *= 2
	}
	nextRetry := time.Now().Unix() + backoff
	_, err := s.db.Exec(`
		UPDATE upload_queue SET attempts = attempts + 1, next_retry_at = ?, last_error = ?
		WHERE id = ?
	`, nextRetry, errMsg, id)
	return err
}

// MarkUploadPermanentFailure moves a non-retryable (e.g. HTTP 400/413/422) item to status='failed'
// rather than deleting it, preserving the payload for inspection and manual recovery (#7).
func (s *Store) MarkUploadPermanentFailure(id int64, errMsg string) error {
	_, err := s.db.Exec(`
		UPDATE upload_queue SET status = 'failed', attempts = attempts + 1, last_error = ?
		WHERE id = ?
	`, errMsg, id)
	return err
}

// RetryFailedUploads moves parked status='failed' uploads back to status='pending' for manual recovery.
func (s *Store) RetryFailedUploads() (int64, error) {
	res, err := s.db.Exec(`UPDATE upload_queue SET status='pending', next_retry_at=0 WHERE status='failed'`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// FailedQueueCount returns the number of permanently parked items in the local upload queue.
func (s *Store) FailedQueueCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM upload_queue WHERE status='failed'`).Scan(&n)
	return n, err
}

// QueueCount returns the number of pending unsent items in the local queue.
func (s *Store) QueueCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM upload_queue WHERE status='pending'`).Scan(&n)
	return n, err
}

// SnapshotCount returns the number of uncommitted AI snapshot lines currently buffered.
func (s *Store) SnapshotCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM ai_snapshots WHERE consumed_at=0`).Scan(&n)
	return n, err
}
