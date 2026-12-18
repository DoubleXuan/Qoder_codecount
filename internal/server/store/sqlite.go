package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"qoder-codecount/pkg/model"
)

// Store manages the server-side SQLite database.
type Store struct {
	db *sql.DB
}

// Open initializes and migrates the server SQLite database.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir db dir: %w", err)
	}
	dsn := dbPath + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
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

func (s *Store) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *Store) migrate() error {
	schema := `
	CREATE TABLE IF NOT EXISTS commits (
		repo_name             TEXT NOT NULL DEFAULT '',
		commit_sha            TEXT NOT NULL,
		parent_shas_json      TEXT NOT NULL DEFAULT '[]',
		patch_id              TEXT NOT NULL DEFAULT '',
		repo_url              TEXT NOT NULL DEFAULT '',
		branch                TEXT NOT NULL DEFAULT '',
		author_name           TEXT NOT NULL DEFAULT '',
		author_email          TEXT NOT NULL DEFAULT '',
		employee_id           TEXT NOT NULL DEFAULT '',
		commit_message        TEXT NOT NULL DEFAULT '',
		committed_at          TEXT NOT NULL,
		client_version        TEXT NOT NULL DEFAULT '',
		client_os             TEXT NOT NULL DEFAULT '',
		hook_events_seen      INTEGER NOT NULL DEFAULT -1,
		cherry_pick_from      TEXT NOT NULL DEFAULT '',
		rewritten_from_json   TEXT NOT NULL DEFAULT '[]',
		status                TEXT NOT NULL DEFAULT 'active',
		merged_to_main        INTEGER NOT NULL DEFAULT 0,
		reconcile_note        TEXT NOT NULL DEFAULT '',
		total_added           INTEGER NOT NULL DEFAULT 0,
		total_deleted         INTEGER NOT NULL DEFAULT 0,
		ai_pure_lines         INTEGER NOT NULL DEFAULT 0,
		ai_modified_lines     INTEGER NOT NULL DEFAULT 0,
		human_pure_lines      INTEGER NOT NULL DEFAULT 0,
		agent_pure_lines      INTEGER NOT NULL DEFAULT 0,
		agent_modified_lines  INTEGER NOT NULL DEFAULT 0,
		completion_pure_lines INTEGER NOT NULL DEFAULT 0,
		completion_mod_lines  INTEGER NOT NULL DEFAULT 0,
		created_at            TEXT NOT NULL,
		updated_at            TEXT NOT NULL,
		PRIMARY KEY (repo_name, commit_sha)
	);
	CREATE INDEX IF NOT EXISTS idx_commits_sha ON commits(commit_sha);
	CREATE INDEX IF NOT EXISTS idx_commits_repo_status ON commits(repo_name, status);
	CREATE INDEX IF NOT EXISTS idx_commits_author ON commits(author_email, status);
	CREATE INDEX IF NOT EXISTS idx_commits_patch_id ON commits(patch_id);
	CREATE INDEX IF NOT EXISTS idx_commits_committed_at ON commits(committed_at);

	CREATE TABLE IF NOT EXISTS commit_files (
		id                    INTEGER PRIMARY KEY AUTOINCREMENT,
		repo_name             TEXT NOT NULL DEFAULT '',
		commit_sha            TEXT NOT NULL,
		file_path             TEXT NOT NULL,
		language              TEXT NOT NULL DEFAULT '',
		total_added           INTEGER NOT NULL DEFAULT 0,
		total_deleted         INTEGER NOT NULL DEFAULT 0,
		ai_pure_lines         INTEGER NOT NULL DEFAULT 0,
		ai_modified_lines     INTEGER NOT NULL DEFAULT 0,
		human_pure_lines      INTEGER NOT NULL DEFAULT 0,
		agent_pure_lines      INTEGER NOT NULL DEFAULT 0,
		agent_modified_lines  INTEGER NOT NULL DEFAULT 0,
		completion_pure_lines INTEGER NOT NULL DEFAULT 0,
		completion_mod_lines  INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_commit_files_sha ON commit_files(commit_sha);

	CREATE TABLE IF NOT EXISTS commit_lines (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		repo_name    TEXT NOT NULL DEFAULT '',
		commit_sha   TEXT NOT NULL,
		file_path    TEXT NOT NULL,
		line_number  INTEGER NOT NULL,
		fingerprint  TEXT NOT NULL,
		normalized   TEXT NOT NULL DEFAULT '',
		category     TEXT NOT NULL,
		source       TEXT NOT NULL,
		tool_name    TEXT NOT NULL DEFAULT '',
		similarity   REAL NOT NULL DEFAULT 0,
		model_name   TEXT NOT NULL DEFAULT '',
		session_id   TEXT NOT NULL DEFAULT '',
		author_name  TEXT NOT NULL DEFAULT '',
		author_email TEXT NOT NULL DEFAULT '',
		employee_id  TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_commit_lines_sha ON commit_lines(commit_sha);
	CREATE INDEX IF NOT EXISTS idx_commit_lines_fp ON commit_lines(fingerprint);

	CREATE TABLE IF NOT EXISTS rewrites (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		old_sha     TEXT NOT NULL,
		new_sha     TEXT NOT NULL,
		reason      TEXT NOT NULL DEFAULT '',
		repo_name   TEXT NOT NULL DEFAULT '',
		created_at  TEXT NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_rewrites_old ON rewrites(old_sha);
	CREATE INDEX IF NOT EXISTS idx_rewrites_new ON rewrites(new_sha);

	-- Push events may arrive before an offline client's commit report.
	CREATE TABLE IF NOT EXISTS main_branch_commits (
		repo_name TEXT NOT NULL,
		commit_sha TEXT NOT NULL,
		PRIMARY KEY(repo_name, commit_sha)
	);

	CREATE TABLE IF NOT EXISTS commit_sources (
        repo_name TEXT NOT NULL, source_sha TEXT NOT NULL, target_sha TEXT NOT NULL,
        PRIMARY KEY(repo_name,source_sha,target_sha)
    );

    CREATE TABLE IF NOT EXISTS gitlab_events (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		event_type  TEXT NOT NULL,
		repo_name   TEXT NOT NULL,
		ref_or_mr   TEXT NOT NULL DEFAULT '',
		summary     TEXT NOT NULL DEFAULT '',
		created_at  TEXT NOT NULL
	);
	`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	for _, col := range []struct{ table, name string }{{"commit_files", "old_file_path"}, {"commit_lines", "generation_id"}, {"commit_lines", "joined_generation_id"}} {
		if _, err := s.db.Exec("ALTER TABLE " + col.table + " ADD COLUMN " + col.name + " TEXT NOT NULL DEFAULT ''"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	// Migrate existing server DB created before composite PK / per-line author / tool_name columns existed (#3, #5).
	_, _ = s.db.Exec(`ALTER TABLE commit_lines ADD COLUMN tool_name TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE commit_lines ADD COLUMN repo_name TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE commit_lines ADD COLUMN author_name TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE commit_lines ADD COLUMN author_email TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE commit_lines ADD COLUMN employee_id TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE commit_files ADD COLUMN repo_name TEXT NOT NULL DEFAULT ''`)
	_, _ = s.db.Exec(`ALTER TABLE commits ADD COLUMN hook_events_seen INTEGER NOT NULL DEFAULT -1`)
	if err := s.migrateServerCompositePK(); err != nil {
		return err
	}
	if _, err := s.db.Exec(generationSchema); err != nil {
		return err
	}
	_, _ = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_commit_files_repo_sha ON commit_files(repo_name, commit_sha)`)
	_, _ = s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_commit_lines_repo_sha ON commit_lines(repo_name, commit_sha)`)
	return nil
}

func (s *Store) migrateServerCompositePK() error {
	rows, err := s.db.Query(`PRAGMA table_info(commits)`)
	if err != nil {
		return err
	}
	pkCount := 0
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if pk > 0 {
			pkCount++
		}
	}
	_ = rows.Close()
	if pkCount >= 2 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmts := []string{
		`CREATE TABLE commits_v2 (
			repo_name             TEXT NOT NULL DEFAULT '',
			commit_sha            TEXT NOT NULL,
			parent_shas_json      TEXT NOT NULL DEFAULT '[]',
			patch_id              TEXT NOT NULL DEFAULT '',
			repo_url              TEXT NOT NULL DEFAULT '',
			branch                TEXT NOT NULL DEFAULT '',
			author_name           TEXT NOT NULL DEFAULT '',
			author_email          TEXT NOT NULL DEFAULT '',
			employee_id           TEXT NOT NULL DEFAULT '',
			commit_message        TEXT NOT NULL DEFAULT '',
			committed_at          TEXT NOT NULL,
			client_version        TEXT NOT NULL DEFAULT '',
			client_os             TEXT NOT NULL DEFAULT '',
			hook_events_seen      INTEGER NOT NULL DEFAULT -1,
			cherry_pick_from      TEXT NOT NULL DEFAULT '',
			rewritten_from_json   TEXT NOT NULL DEFAULT '[]',
			status                TEXT NOT NULL DEFAULT 'active',
			merged_to_main        INTEGER NOT NULL DEFAULT 0,
			reconcile_note        TEXT NOT NULL DEFAULT '',
			total_added           INTEGER NOT NULL DEFAULT 0,
			total_deleted         INTEGER NOT NULL DEFAULT 0,
			ai_pure_lines         INTEGER NOT NULL DEFAULT 0,
			ai_modified_lines     INTEGER NOT NULL DEFAULT 0,
			human_pure_lines      INTEGER NOT NULL DEFAULT 0,
			agent_pure_lines      INTEGER NOT NULL DEFAULT 0,
			agent_modified_lines  INTEGER NOT NULL DEFAULT 0,
			completion_pure_lines INTEGER NOT NULL DEFAULT 0,
			completion_mod_lines  INTEGER NOT NULL DEFAULT 0,
			created_at            TEXT NOT NULL,
			updated_at            TEXT NOT NULL,
			PRIMARY KEY (repo_name, commit_sha)
		)`,
		`INSERT OR REPLACE INTO commits_v2(
			repo_name, commit_sha, parent_shas_json, patch_id, repo_url, branch,
			author_name, author_email, employee_id, commit_message, committed_at,
			client_version, client_os, hook_events_seen, cherry_pick_from, rewritten_from_json,
			status, merged_to_main, reconcile_note,
			total_added, total_deleted, ai_pure_lines, ai_modified_lines, human_pure_lines,
			agent_pure_lines, agent_modified_lines, completion_pure_lines, completion_mod_lines,
			created_at, updated_at
		) SELECT
			repo_name, commit_sha, parent_shas_json, patch_id, repo_url, branch,
			author_name, author_email, employee_id, commit_message, committed_at,
			client_version, client_os, hook_events_seen, cherry_pick_from, rewritten_from_json,
			status, merged_to_main, reconcile_note,
			total_added, total_deleted, ai_pure_lines, ai_modified_lines, human_pure_lines,
			agent_pure_lines, agent_modified_lines, completion_pure_lines, completion_mod_lines,
			created_at, updated_at
		FROM commits`,
		`DROP TABLE commits`,
		`ALTER TABLE commits_v2 RENAME TO commits`,
		`CREATE INDEX IF NOT EXISTS idx_commits_sha ON commits(commit_sha)`,
		`CREATE INDEX IF NOT EXISTS idx_commits_repo_status ON commits(repo_name, status)`,
		`CREATE INDEX IF NOT EXISTS idx_commits_author ON commits(author_email, status)`,
		`CREATE INDEX IF NOT EXISTS idx_commits_patch_id ON commits(patch_id)`,
		`CREATE INDEX IF NOT EXISTS idx_commits_committed_at ON commits(committed_at)`,
		`UPDATE commit_files SET repo_name = COALESCE((SELECT c.repo_name FROM commits c WHERE c.commit_sha = commit_files.commit_sha LIMIT 1), '') WHERE repo_name = ''`,
		`UPDATE commit_lines SET repo_name = COALESCE((SELECT c.repo_name FROM commits c WHERE c.commit_sha = commit_lines.commit_sha LIMIT 1), '') WHERE repo_name = ''`,
	}
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpsertCommit saves or updates a commit report along with its file stats and line attributions.
func (s *Store) UpsertCommit(r model.CommitReport) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := upsertCommit(tx, r); err != nil {
		return err
	}
	return tx.Commit()
}

func upsertCommit(tx *sql.Tx, r model.CommitReport) error {
	// Replay durable events even when the first report arrived after the webhook
	// or rewrite. Never expose an intermediate active row to readers.
	var merged bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM main_branch_commits WHERE repo_name=? AND commit_sha=?)`, r.RepoName, r.CommitSHA).Scan(&merged); err != nil {
		return err
	}
	r.MergedToMain = r.MergedToMain || merged
	var reason, replacement string
	err := tx.QueryRow(`SELECT reason, new_sha FROM rewrites WHERE old_sha=? AND new_sha!=old_sha
		AND (repo_name=? OR repo_name='') AND (reason!='abandoned_local' OR NOT ?)
		ORDER BY reason='abandoned_local', id DESC LIMIT 1`, r.CommitSHA, r.RepoName, r.MergedToMain).Scan(&reason, &replacement)
	if err == nil {
		r.Status = model.StatusSuperseded
		r.ReconcileNote = rewriteNote(reason, replacement)
	} else if err != sql.ErrNoRows {
		return err
	}
	if r.Status == "" {
		r.Status = model.StatusActive
	}
	if r.CommittedAt.IsZero() {
		r.CommittedAt = time.Now().UTC()
	}
	now := time.Now().UTC().Format(time.RFC3339)
	parentsJSON, _ := json.Marshal(r.ParentSHAs)
	rewrittenJSON, _ := json.Marshal(r.RewrittenFrom)
	// These links provide attribution only. A pick or a retained source
	// branch must not retire the original as a rewrite would.
	sources := r.RewrittenFrom
	if r.CherryPickFrom != "" {
		sources = []string{r.CherryPickFrom}
	}
	for _, sha := range sources {
		if sha == "" || sha == r.CommitSHA {
			continue
		}
		if _, err := tx.Exec("INSERT OR IGNORE INTO commit_sources VALUES(?,?,?)", r.RepoName, sha, r.CommitSHA); err != nil {
			return err
		}
	}
	mergedInt := 0
	if r.MergedToMain {
		mergedInt = 1
	}
	hookSeenInt := -1
	if r.HookEventsSeen != nil {
		hookSeenInt = *r.HookEventsSeen
	}

	// If an earlier repo-less placeholder row (`repo_name=''`) existed for this SHA and we now know
	// the concrete repo_name, inherit its merged_to_main/superseded state and retire the placeholder.
	if r.RepoName != "" {
		var emptyMerged int
		var emptyStatus, emptyNote string
		if err := tx.QueryRow(`SELECT merged_to_main, status, reconcile_note FROM commits WHERE repo_name='' AND commit_sha=?`, r.CommitSHA).
			Scan(&emptyMerged, &emptyStatus, &emptyNote); err == nil {
			if emptyMerged == 1 {
				r.MergedToMain = true
				mergedInt = 1
			}
			if emptyStatus == string(model.StatusSuperseded) && r.Status != model.StatusSuperseded {
				r.Status = model.StatusSuperseded
				if r.ReconcileNote == "" {
					r.ReconcileNote = emptyNote
				}
			}
			_, _ = tx.Exec(`DELETE FROM commits WHERE repo_name='' AND commit_sha=?`, r.CommitSHA)
			_, _ = tx.Exec(`UPDATE commit_files SET repo_name=? WHERE repo_name='' AND commit_sha=?`, r.RepoName, r.CommitSHA)
			_, _ = tx.Exec(`UPDATE commit_lines SET repo_name=? WHERE repo_name='' AND commit_sha=?`, r.RepoName, r.CommitSHA)
		}
	}

	_, err = tx.Exec(`
		INSERT INTO commits (
			repo_name, commit_sha, parent_shas_json, patch_id, repo_url, branch,
			author_name, author_email, employee_id, commit_message, committed_at,
			client_version, client_os, hook_events_seen, cherry_pick_from, rewritten_from_json,
			status, merged_to_main, reconcile_note,
			total_added, total_deleted, ai_pure_lines, ai_modified_lines, human_pure_lines,
			agent_pure_lines, agent_modified_lines, completion_pure_lines, completion_mod_lines,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo_name, commit_sha) DO UPDATE SET
			patch_id=CASE WHEN excluded.patch_id != '' THEN excluded.patch_id ELSE commits.patch_id END,
			repo_url='',
			branch=CASE WHEN excluded.branch != '' THEN excluded.branch ELSE commits.branch END,
			author_name=CASE WHEN excluded.author_name != '' THEN excluded.author_name ELSE commits.author_name END,
			author_email=CASE WHEN excluded.author_email != '' THEN excluded.author_email ELSE commits.author_email END,
			employee_id=CASE WHEN excluded.employee_id != '' THEN excluded.employee_id ELSE commits.employee_id END,
			commit_message=CASE WHEN excluded.commit_message != '' THEN excluded.commit_message ELSE commits.commit_message END,
			cherry_pick_from=CASE WHEN excluded.cherry_pick_from!='' THEN excluded.cherry_pick_from ELSE commits.cherry_pick_from END,
            rewritten_from_json=CASE WHEN excluded.rewritten_from_json != 'null' AND excluded.rewritten_from_json != '[]' AND excluded.rewritten_from_json != '' THEN excluded.rewritten_from_json ELSE commits.rewritten_from_json END,
			hook_events_seen=CASE WHEN excluded.hook_events_seen >= 0 THEN excluded.hook_events_seen ELSE commits.hook_events_seen END,
			status=CASE WHEN commits.status='superseded' THEN commits.status ELSE excluded.status END,
			merged_to_main=MAX(commits.merged_to_main, excluded.merged_to_main),
			reconcile_note=CASE WHEN commits.status='superseded' OR excluded.reconcile_note='' THEN commits.reconcile_note ELSE excluded.reconcile_note END,
			total_added=excluded.total_added,
			total_deleted=excluded.total_deleted,
			ai_pure_lines=excluded.ai_pure_lines,
			ai_modified_lines=excluded.ai_modified_lines,
			human_pure_lines=excluded.human_pure_lines,
			agent_pure_lines=excluded.agent_pure_lines,
			agent_modified_lines=excluded.agent_modified_lines,
			completion_pure_lines=excluded.completion_pure_lines,
			completion_mod_lines=excluded.completion_mod_lines,
			updated_at=excluded.updated_at
	`,
		r.RepoName, r.CommitSHA, string(parentsJSON), r.PatchID, "", r.Branch,
		r.AuthorName, r.AuthorEmail, r.EmployeeID, r.CommitMessage, r.CommittedAt.UTC().Format(time.RFC3339),
		r.ClientVersion, r.ClientOS, hookSeenInt, r.CherryPickFrom, string(rewrittenJSON),
		string(r.Status), mergedInt, r.ReconcileNote,
		r.TotalAdded, r.TotalDeleted, r.AIPureLines, r.AIModifiedLines, r.HumanPureLines,
		r.AgentPureLines, r.AgentModifiedLines, r.CompletionPureLines, r.CompletionModLines,
		now, now,
	)
	if err != nil {
		return err
	}

	isAuthoritativeSquashDiff := strings.HasPrefix(r.ReconcileNote, "gitlab_mr_squash_diff:")
	if len(r.Files) > 0 || isAuthoritativeSquashDiff {
		if _, err := tx.Exec(`DELETE FROM commit_files WHERE repo_name=? AND commit_sha=?`, r.RepoName, r.CommitSHA); err != nil {
			return err
		}
		if len(r.Files) > 0 {
			stmt, err := tx.Prepare(`
				INSERT INTO commit_files (
					repo_name, commit_sha, file_path, old_file_path, language, total_added, total_deleted,
					ai_pure_lines, ai_modified_lines, human_pure_lines,
					agent_pure_lines, agent_modified_lines, completion_pure_lines, completion_mod_lines
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, f := range r.Files {
				if _, err := stmt.Exec(
					r.RepoName, r.CommitSHA, f.FilePath, f.OldFilePath, f.Language, f.TotalAdded, f.TotalDeleted,
					f.AIPureLines, f.AIModifiedLines, f.HumanPureLines,
					f.AgentPureLines, f.AgentModifiedLines, f.CompletionPureLines, f.CompletionModLines,
				); err != nil {
					return err
				}
			}
		}
	}

	if len(r.Lines) > 0 || isAuthoritativeSquashDiff {
		if _, err := tx.Exec(`DELETE FROM commit_lines WHERE repo_name=? AND commit_sha=?`, r.RepoName, r.CommitSHA); err != nil {
			return err
		}
		if len(r.Lines) > 0 {
			stmt, err := tx.Prepare(`
				INSERT INTO commit_lines (
					repo_name, commit_sha, file_path, line_number, fingerprint, normalized,generation_id,joined_generation_id,
					category, source, tool_name, similarity, model_name, session_id,
					author_name, author_email, employee_id
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, l := range r.Lines {
				aName, aEmail, empID := l.AuthorName, l.AuthorEmail, l.EmployeeID
				if aEmail == "" {
					aName, aEmail, empID = r.AuthorName, r.AuthorEmail, r.EmployeeID
				}
				if _, err := stmt.Exec(
					r.RepoName, r.CommitSHA, l.FilePath, l.LineNumber, l.Fingerprint, l.Normalized, l.GenerationID, l.JoinedGenerationID,
					string(l.Category), string(l.Source), l.ToolName, l.Similarity, l.ModelName, l.SessionID,
					aName, aEmail, empID,
				); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

// GetCommit retrieves a commit (including its line attributions) by SHA.
func (s *Store) GetCommit(sha string) (*model.CommitReport, error) {
	return s.GetCommitInRepo("", sha)
}

// GetCommitInRepo retrieves a commit by (repoName, sha); if repoName is empty, picks the most recently updated match.
func (s *Store) GetCommitInRepo(repoName, sha string) (*model.CommitReport, error) {
	var r model.CommitReport
	var committedAtStr, statusStr, rewrittenJSON string
	var mergedInt int
	var err error
	if repoName != "" {
		err = s.db.QueryRow(`
			SELECT commit_sha, patch_id, repo_url, repo_name, branch,
				author_name, author_email, employee_id, commit_message, committed_at,
				cherry_pick_from, rewritten_from_json, status, merged_to_main, reconcile_note,
				total_added, total_deleted, ai_pure_lines, ai_modified_lines, human_pure_lines,
				agent_pure_lines, agent_modified_lines, completion_pure_lines, completion_mod_lines
			FROM commits WHERE repo_name=? AND commit_sha=?
		`, repoName, sha).Scan(
			&r.CommitSHA, &r.PatchID, &r.RepoURL, &r.RepoName, &r.Branch,
			&r.AuthorName, &r.AuthorEmail, &r.EmployeeID, &r.CommitMessage, &committedAtStr,
			&r.CherryPickFrom, &rewrittenJSON, &statusStr, &mergedInt, &r.ReconcileNote,
			&r.TotalAdded, &r.TotalDeleted, &r.AIPureLines, &r.AIModifiedLines, &r.HumanPureLines,
			&r.AgentPureLines, &r.AgentModifiedLines, &r.CompletionPureLines, &r.CompletionModLines,
		)
	} else {
		err = s.db.QueryRow(`
			SELECT commit_sha, patch_id, repo_url, repo_name, branch,
				author_name, author_email, employee_id, commit_message, committed_at,
				cherry_pick_from, rewritten_from_json, status, merged_to_main, reconcile_note,
				total_added, total_deleted, ai_pure_lines, ai_modified_lines, human_pure_lines,
				agent_pure_lines, agent_modified_lines, completion_pure_lines, completion_mod_lines
			FROM commits WHERE commit_sha=?
			ORDER BY updated_at DESC LIMIT 1
		`, sha).Scan(
			&r.CommitSHA, &r.PatchID, &r.RepoURL, &r.RepoName, &r.Branch,
			&r.AuthorName, &r.AuthorEmail, &r.EmployeeID, &r.CommitMessage, &committedAtStr,
			&r.CherryPickFrom, &rewrittenJSON, &statusStr, &mergedInt, &r.ReconcileNote,
			&r.TotalAdded, &r.TotalDeleted, &r.AIPureLines, &r.AIModifiedLines, &r.HumanPureLines,
			&r.AgentPureLines, &r.AgentModifiedLines, &r.CompletionPureLines, &r.CompletionModLines,
		)
	}
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.CommittedAt, _ = time.Parse(time.RFC3339, committedAtStr)
	r.Status = model.CommitStatus(statusStr)
	r.MergedToMain = mergedInt == 1
	if rewrittenJSON != "" {
		_ = json.Unmarshal([]byte(rewrittenJSON), &r.RewrittenFrom)
	}

	r.Lines, err = s.GetCommitLinesInRepo(r.RepoName, sha)
	if err != nil {
		return nil, err
	}
	r.Files, err = s.GetCommitFilesInRepo(r.RepoName, sha)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// GetCommitLines fetches stored line attributions for a commit ordered by file and line number.
func (s *Store) GetCommitLines(sha string) ([]model.LineAttribution, error) {
	return s.GetCommitLinesInRepo("", sha)
}

// GetCommitLinesInRepo fetches stored line attributions for (repoName, sha).
func (s *Store) GetCommitLinesInRepo(repoName, sha string) ([]model.LineAttribution, error) {
	var rows *sql.Rows
	var err error
	if repoName != "" {
		rows, err = s.db.Query(`
			SELECT file_path, line_number, fingerprint, normalized,generation_id,joined_generation_id, category, source, tool_name, similarity, model_name, session_id, author_name, author_email, employee_id
			FROM commit_lines WHERE repo_name=? AND commit_sha=?
			ORDER BY file_path ASC, line_number ASC
		`, repoName, sha)
	} else {
		rows, err = s.db.Query(`
			SELECT file_path, line_number, fingerprint, normalized,generation_id,joined_generation_id, category, source, tool_name, similarity, model_name, session_id, author_name, author_email, employee_id
			FROM commit_lines WHERE commit_sha=?
			ORDER BY file_path ASC, line_number ASC
		`, sha)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.LineAttribution
	for rows.Next() {
		var l model.LineAttribution
		var cat, src string
		if err := rows.Scan(&l.FilePath, &l.LineNumber, &l.Fingerprint, &l.Normalized, &l.GenerationID, &l.JoinedGenerationID, &cat, &src, &l.ToolName, &l.Similarity, &l.ModelName, &l.SessionID, &l.AuthorName, &l.AuthorEmail, &l.EmployeeID); err != nil {
			return nil, err
		}
		l.Category = model.AttributionCategory(cat)
		l.Source = model.SourceType(src)
		out = append(out, l)
	}
	return out, rows.Err()
}

// GetCommitFiles fetches stored file stats for a commit.
func (s *Store) GetCommitFiles(sha string) ([]model.FileStat, error) {
	return s.GetCommitFilesInRepo("", sha)
}

// GetCommitFilesInRepo fetches stored file stats for (repoName, sha).
func (s *Store) GetCommitFilesInRepo(repoName, sha string) ([]model.FileStat, error) {
	var rows *sql.Rows
	var err error
	if repoName != "" {
		rows, err = s.db.Query(`
			SELECT file_path,old_file_path, language, total_added, total_deleted,
				ai_pure_lines, ai_modified_lines, human_pure_lines,
				agent_pure_lines, agent_modified_lines, completion_pure_lines, completion_mod_lines
			FROM commit_files WHERE repo_name=? AND commit_sha=?
		`, repoName, sha)
	} else {
		rows, err = s.db.Query(`
			SELECT file_path,old_file_path, language, total_added, total_deleted,
				ai_pure_lines, ai_modified_lines, human_pure_lines,
				agent_pure_lines, agent_modified_lines, completion_pure_lines, completion_mod_lines
			FROM commit_files WHERE commit_sha=?
		`, sha)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.FileStat
	for rows.Next() {
		var f model.FileStat
		if err := rows.Scan(
			&f.FilePath, &f.OldFilePath, &f.Language, &f.TotalAdded, &f.TotalDeleted,
			&f.AIPureLines, &f.AIModifiedLines, &f.HumanPureLines,
			&f.AgentPureLines, &f.AgentModifiedLines, &f.CompletionPureLines, &f.CompletionModLines,
		); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// MarkSuperseded marks a commit SHA as superseded so it is excluded from active aggregate stats.
func (s *Store) MarkSuperseded(sha, note string) error {
	return s.MarkSupersededInRepo("", sha, note)
}

// MarkSupersededInRepo marks (repoName, sha) as superseded (or all repos matching sha when repoName=="").
func (s *Store) MarkSupersededInRepo(repoName, sha, note string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	if repoName != "" {
		_, err := s.db.Exec(`UPDATE commits SET status='superseded', reconcile_note=?, updated_at=? WHERE repo_name=? AND commit_sha=?`, note, now, repoName, sha)
		return err
	}
	_, err := s.db.Exec(`UPDATE commits SET status='superseded', reconcile_note=?, updated_at=? WHERE commit_sha=?`, note, now, sha)
	return err
}

// MarkMergedToMain retains merge evidence independently of upload order. Only a
// provisional local abandonment may be reversed, never a rewrite or manual rollback.
func (s *Store) MarkMergedToMain(repo string, shas []string) error {
	return s.UpdateMainBranch(repo, shas, nil)
}

func (s *Store) WasOnMain(repo, sha string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM main_branch_commits WHERE repo_name=? AND commit_sha=?)`, repo, sha).Scan(&ok)
	return ok, err
}

// UpdateMainBranch changes only membership, preserving other branches and history.
func (s *Store) UpdateMainBranch(repo string, shas, removed []string) error {
	if len(shas)+len(removed) == 0 {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, sha := range removed {
		if _, err := tx.Exec("DELETE FROM main_branch_commits WHERE repo_name=? AND commit_sha=?", repo, sha); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE commits SET merged_to_main=0,updated_at=? WHERE repo_name=? AND commit_sha=?", now, repo, sha); err != nil {
			return err
		}
	}
	for _, sha := range shas {
		if sha == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO main_branch_commits VALUES (?,?)`, repo, sha); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE commits SET merged_to_main=1, updated_at=?,
			status=CASE WHEN reconcile_note='abandoned_local' THEN 'active' ELSE status END,
			reconcile_note=CASE WHEN reconcile_note='abandoned_local' THEN '' ELSE reconcile_note END
			WHERE commit_sha=? AND (repo_name=? OR repo_name='')`, now, sha, repo); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func rewriteNote(reason, replacement string) string {
	if reason == "abandoned_local" {
		return reason
	}
	if reason == "gitlab_mr_squash" {
		reason = "gitlab_mr"
	}
	return fmt.Sprintf("superseded_by_%s:%.8s", reason, replacement)
}

func (s *Store) AttributionTargets(repo, sha string) ([]string, error) {
	rows, err := s.db.Query("SELECT target_sha FROM commit_sources WHERE repo_name=? AND source_sha=?", repo, sha)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var target string
		if err := rows.Scan(&target); err != nil {
			return nil, err
		}
		result = append(result, target)
	}
	return result, rows.Err()
}

// FindSquashTargetsForSource returns squash commit SHAs recorded in `rewrites` for a given source commit SHA.
func (s *Store) FindSquashTargetsForSource(repoName, oldSHA string) ([]string, error) {
	if oldSHA == "" {
		return nil, nil
	}
	rows, err := s.db.Query(`
		SELECT DISTINCT new_sha FROM rewrites
		WHERE old_sha=? AND reason='gitlab_mr_squash' AND (repo_name=? OR repo_name='' OR ?='')
	`, oldSHA, repoName, repoName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		if sha != "" {
			out = append(out, sha)
		}
	}
	return out, rows.Err()
}

// ListSquashSources returns all source commit SHAs mapped to a squash commit SHA in insertion order.
func (s *Store) ListSquashSources(repoName, squashSHA string) ([]string, error) {
	rows, err := s.db.Query(`
		SELECT old_sha FROM rewrites
		WHERE new_sha=? AND reason='gitlab_mr_squash' AND (repo_name=? OR repo_name='' OR ?='')
		ORDER BY id ASC
	`, squashSHA, repoName, repoName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	var out []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		if sha != "" && !seen[sha] {
			seen[sha] = true
			out = append(out, sha)
		}
	}
	return out, rows.Err()
}

// ApplyRewrite stores replacements and tombstones together. A retry can never
// observe only the first half of a rewrite or re-enable an earlier generation.
func (s *Store) ApplyRewrite(rw model.RewriteReport) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC().Format(time.RFC3339)
	abandon := rw.Reason == "abandoned_local"
	for _, m := range rw.Mappings {
		if abandon {
			m.NewSHA = "abandoned"
		}
		if m.OldSHA == "" || m.NewSHA == "" || m.OldSHA == m.NewSHA {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO rewrites(old_sha,new_sha,reason,repo_name,created_at)
			SELECT ?,?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM rewrites WHERE old_sha=? AND new_sha=? AND reason=? AND repo_name=?)`,
			m.OldSHA, m.NewSHA, rw.Reason, rw.RepoName, now, m.OldSHA, m.NewSHA, rw.Reason, rw.RepoName); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE commits SET status='superseded', reconcile_note=?, updated_at=?
			WHERE commit_sha=? AND (repo_name=? OR repo_name='' OR ?='') AND (NOT ? OR (merged_to_main=0 AND status='active'))
			AND (status='active' OR reconcile_note='abandoned_local')`, rewriteNote(rw.Reason, m.NewSHA), now,
			m.OldSHA, rw.RepoName, rw.RepoName, abandon); err != nil {
			return err
		}
	}
	for _, nc := range rw.NewCommits {
		if err := upsertCommit(tx, nc); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecordGitLabEvent logs an incoming GitLab webhook event.
func (s *Store) RecordGitLabEvent(eventType, repoName, refOrMR, summary string) error {
	_, err := s.db.Exec(`
		INSERT INTO gitlab_events(event_type, repo_name, ref_or_mr, summary, created_at)
		VALUES(?, ?, ?, ?, ?)
	`, eventType, repoName, refOrMR, summary, time.Now().UTC().Format(time.RFC3339))
	return err
}

// StatsFilter filters dashboard and API analytics queries.
type StatsFilter struct {
	IncludeGenerations bool // Optional diagnostics for 0.3.7 generation events.
	Repo               string
	Branch             string
	Author             string
	Since              string // YYYY-MM-DD
	Until              string // YYYY-MM-DD
	MergedOnly         bool
	IncludeAll         bool // if true, includes superseded commits
}

func buildWhere(f StatsFilter) (string, []any) {
	var conds []string
	var args []any
	if !f.IncludeAll {
		conds = append(conds, "status = 'active'")
	}
	if f.MergedOnly {
		conds = append(conds, "merged_to_main = 1")
	}
	if f.Repo != "" {
		conds = append(conds, "LOWER(repo_name) LIKE LOWER(?)")
		args = append(args, "%"+f.Repo+"%")
	}
	if f.Branch != "" {
		conds = append(conds, "LOWER(branch) LIKE LOWER(?)")
		args = append(args, "%"+f.Branch+"%")
	}
	if f.Author != "" {
		like := "%" + f.Author + "%"
		conds = append(conds, "(LOWER(author_email) LIKE LOWER(?) OR LOWER(author_name) LIKE LOWER(?) OR LOWER(employee_id) LIKE LOWER(?))")
		args = append(args, like, like, like)
	}
	if f.Since != "" {
		conds = append(conds, "substr(committed_at, 1, 10) >= ?")
		args = append(args, f.Since)
	}
	if f.Until != "" {
		conds = append(conds, "substr(committed_at, 1, 10) <= ?")
		args = append(args, f.Until)
	}
	if len(conds) == 0 {
		return "1=1", args
	}
	return strings.Join(conds, " AND "), args
}

// OverviewStats represents high-level KPI metrics.
type OverviewStats struct {
	Generated           int      `json:"agent_generated_lines,omitempty"`
	Adopted             int      `json:"agent_adopted_lines"`
	AdoptionPct         *float64 `json:"agent_adoption_pct,omitempty"`
	CommitCount         int      `json:"commit_count"`
	AuthorCount         int      `json:"author_count"`
	RepoCount           int      `json:"repo_count"`
	TotalAdded          int      `json:"total_added"`
	TotalDeleted        int      `json:"total_deleted"`
	AIPureLines         int      `json:"ai_pure_lines"`
	AIModifiedLines     int      `json:"ai_modified_lines"`
	HumanPureLines      int      `json:"human_pure_lines"`
	AgentPureLines      int      `json:"agent_pure_lines"`
	AgentModifiedLines  int      `json:"agent_modified_lines"`
	CompletionPureLines int      `json:"completion_pure_lines"`
	CompletionModLines  int      `json:"completion_modified_lines"`
	AIPurePct           float64  `json:"ai_pure_pct"`
	AIModifiedPct       float64  `json:"ai_modified_pct"`
	AITotalPct          float64  `json:"ai_total_pct"`
	HumanPurePct        float64  `json:"human_pure_pct"`
}

func computePcts(total, aiPure, aiMod, human int) (float64, float64, float64, float64) {
	if total <= 0 {
		return 0, 0, 0, 0
	}
	t := float64(total)
	p1 := float64(aiPure) * 100.0 / t
	p2 := float64(aiMod) * 100.0 / t
	pAll := float64(aiPure+aiMod) * 100.0 / t
	pH := float64(human) * 100.0 / t
	return round1(p1), round1(p2), round1(pAll), round1(pH)
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10.0
}

func (s *Store) QueryOverview(f StatsFilter) (OverviewStats, error) {
	where, args := buildWhere(f)
	var o OverviewStats
	err := s.db.QueryRow(authorUnits+`
		SELECT
			COUNT(DISTINCT repo_name||':'||commit_sha),
			COUNT(DISTINCT author_email),
			COUNT(DISTINCT repo_name),
			COALESCE(SUM(total_added), 0),
			COALESCE(SUM(total_deleted), 0),
			COALESCE(SUM(ai_pure_lines), 0),
			COALESCE(SUM(ai_modified_lines), 0),
			COALESCE(SUM(human_pure_lines), 0),
			COALESCE(SUM(agent_pure_lines), 0),
			COALESCE(SUM(agent_modified_lines), 0),
			COALESCE(SUM(completion_pure_lines), 0),
			COALESCE(SUM(completion_mod_lines), 0)
		FROM attributed WHERE `+where, args...).Scan(
		&o.CommitCount, &o.AuthorCount, &o.RepoCount,
		&o.TotalAdded, &o.TotalDeleted,
		&o.AIPureLines, &o.AIModifiedLines, &o.HumanPureLines,
		&o.AgentPureLines, &o.AgentModifiedLines, &o.CompletionPureLines, &o.CompletionModLines,
	)
	if err != nil {
		return o, err
	}
	o.AIPurePct, o.AIModifiedPct, o.AITotalPct, o.HumanPurePct = computePcts(
		o.TotalAdded, o.AIPureLines, o.AIModifiedLines, o.HumanPureLines,
	)
	if f.IncludeGenerations {
		if err := s.generationStats(f, &o); err != nil {
			return o, err
		}
	}
	return o, nil
}

// GroupStat represents metrics grouped by repo, author, or language.
type GroupStat struct {
	Key                 string  `json:"key"`
	Label               string  `json:"label"`
	EmployeeID          string  `json:"employee_id,omitempty"`
	CommitCount         int     `json:"commit_count"`
	TotalAdded          int     `json:"total_added"`
	AIPureLines         int     `json:"ai_pure_lines"`
	AIModifiedLines     int     `json:"ai_modified_lines"`
	HumanPureLines      int     `json:"human_pure_lines"`
	AgentPureLines      int     `json:"agent_pure_lines"`
	AgentModifiedLines  int     `json:"agent_modified_lines"`
	CompletionPureLines int     `json:"completion_pure_lines"`
	CompletionModLines  int     `json:"completion_modified_lines"`
	AIPurePct           float64 `json:"ai_pure_pct"`
	AIModifiedPct       float64 `json:"ai_modified_pct"`
	AITotalPct          float64 `json:"ai_total_pct"`
	HumanPurePct        float64 `json:"human_pure_pct"`
}

func (s *Store) QueryByRepo(f StatsFilter) ([]GroupStat, error) {
	where, args := buildWhere(f)
	prefix, source := statsSource(f)
	rows, err := s.db.Query(prefix+`
		SELECT repo_name, COUNT(DISTINCT commit_sha),
			COALESCE(SUM(total_added),0), COALESCE(SUM(ai_pure_lines),0),
			COALESCE(SUM(ai_modified_lines),0), COALESCE(SUM(human_pure_lines),0),
			COALESCE(SUM(agent_pure_lines),0), COALESCE(SUM(agent_modified_lines),0),
			COALESCE(SUM(completion_pure_lines),0), COALESCE(SUM(completion_mod_lines),0)
		FROM `+source+` WHERE `+where+`
		GROUP BY repo_name
		ORDER BY SUM(total_added) DESC
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GroupStat
	for rows.Next() {
		var g GroupStat
		if err := rows.Scan(
			&g.Key, &g.CommitCount, &g.TotalAdded, &g.AIPureLines, &g.AIModifiedLines, &g.HumanPureLines,
			&g.AgentPureLines, &g.AgentModifiedLines, &g.CompletionPureLines, &g.CompletionModLines,
		); err != nil {
			return nil, err
		}
		g.Label = g.Key
		g.AIPurePct, g.AIModifiedPct, g.AITotalPct, g.HumanPurePct = computePcts(g.TotalAdded, g.AIPureLines, g.AIModifiedLines, g.HumanPureLines)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) QueryByAuthor(f StatsFilter) ([]GroupStat, error) {
	where, args := buildWhere(f)
	query := authorUnits + `SELECT author_email,MAX(author_name),MAX(employee_id),COUNT(DISTINCT repo_name || ':' || commit_sha),
 SUM(total_added),SUM(ai_pure_lines),SUM(ai_modified_lines),SUM(human_pure_lines),
 SUM(agent_pure_lines),SUM(agent_modified_lines),SUM(completion_pure_lines),SUM(completion_mod_lines)
 FROM attributed WHERE ` + where + ` GROUP BY author_email ORDER BY SUM(total_added) DESC,author_email`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GroupStat
	for rows.Next() {
		var g GroupStat
		if err := rows.Scan(
			&g.Key, &g.Label, &g.EmployeeID, &g.CommitCount,
			&g.TotalAdded, &g.AIPureLines, &g.AIModifiedLines, &g.HumanPureLines,
			&g.AgentPureLines, &g.AgentModifiedLines, &g.CompletionPureLines, &g.CompletionModLines,
		); err != nil {
			return nil, err
		}
		if g.Label == "" {
			g.Label = g.Key
		}
		g.AIPurePct, g.AIModifiedPct, g.AITotalPct, g.HumanPurePct = computePcts(g.TotalAdded, g.AIPureLines, g.AIModifiedLines, g.HumanPureLines)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) QueryByLanguage(f StatsFilter) ([]GroupStat, error) {
	where, args := buildWhere(f)
	prefix, source := languageUnits, "attributed"
	if f.Author == "" {
		prefix = ""
		source = `(SELECT cf.*, c.status,c.branch,c.merged_to_main,c.committed_at FROM commit_files cf JOIN commits c USING(repo_name,commit_sha))`
	}
	rows, err := s.db.Query(prefix+`SELECT language,COUNT(DISTINCT repo_name||':'||commit_sha),
 SUM(total_added),SUM(ai_pure_lines),SUM(ai_modified_lines),SUM(human_pure_lines),
 SUM(agent_pure_lines),SUM(agent_modified_lines),SUM(completion_pure_lines),SUM(completion_mod_lines)
 FROM `+source+` WHERE `+where+` GROUP BY language ORDER BY SUM(total_added) DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GroupStat
	for rows.Next() {
		var g GroupStat
		if err := rows.Scan(
			&g.Key, &g.CommitCount, &g.TotalAdded, &g.AIPureLines, &g.AIModifiedLines, &g.HumanPureLines,
			&g.AgentPureLines, &g.AgentModifiedLines, &g.CompletionPureLines, &g.CompletionModLines,
		); err != nil {
			return nil, err
		}
		g.Label = g.Key
		g.AIPurePct, g.AIModifiedPct, g.AITotalPct, g.HumanPurePct = computePcts(g.TotalAdded, g.AIPureLines, g.AIModifiedLines, g.HumanPureLines)
		out = append(out, g)
	}
	return out, rows.Err()
}

// TrendPoint represents daily aggregated metrics.
type TrendPoint struct {
	AgentLines      int    `json:"agent_lines"`
	CompletionLines int    `json:"completion_lines"`
	Date            string `json:"date"`
	CommitCount     int    `json:"commit_count"`
	TotalAdded      int    `json:"total_added"`
	AIPureLines     int    `json:"ai_pure_lines"`
	AIModifiedLines int    `json:"ai_modified_lines"`
	HumanPureLines  int    `json:"human_pure_lines"`
}

func (s *Store) QueryTrend(f StatsFilter) ([]TrendPoint, error) {
	where, args := buildWhere(f)
	prefix, source := statsSource(f)
	rows, err := s.db.Query(prefix+`
		SELECT substr(committed_at, 1, 10) AS day, COUNT(DISTINCT repo_name||':'||commit_sha),
			COALESCE(SUM(total_added),0), COALESCE(SUM(ai_pure_lines),0),
			COALESCE(SUM(ai_modified_lines),0), COALESCE(SUM(human_pure_lines),0),
            COALESCE(SUM(agent_pure_lines+agent_modified_lines),0),
            COALESCE(SUM(completion_pure_lines+completion_mod_lines),0)
        FROM `+source+` WHERE `+where+`
        GROUP BY day
		ORDER BY day ASC
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrendPoint
	for rows.Next() {
		var p TrendPoint
		if err := rows.Scan(&p.Date, &p.CommitCount, &p.TotalAdded, &p.AIPureLines, &p.AIModifiedLines, &p.HumanPureLines, &p.AgentLines, &p.CompletionLines); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// QueryCommits returns paginated commit records.
func (s *Store) QueryCommits(f StatsFilter, limit, offset int) ([]model.CommitReport, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	var out []model.CommitReport
	err := s.visitCommits(f, limit, offset, func(r model.CommitReport) error {
		out = append(out, r)
		return nil
	})
	return out, err
}

// ExportCommits uses a single ordered SQLite snapshot, not a capped page or
// offset pagination that could skip rows when a client uploads during export.
func (s *Store) ExportCommits(f StatsFilter, visit func(model.CommitReport) error) error {
	return s.visitCommits(f, -1, 0, visit)
}

func (s *Store) visitCommits(f StatsFilter, limit, offset int, visit func(model.CommitReport) error) error {
	where, args := buildWhere(f)
	args = append(args, limit, offset)
	prefix, source := statsSource(f)
	rows, err := s.db.Query(prefix+`
		SELECT commit_sha, patch_id, repo_name, branch, COALESCE(group_concat(NULLIF(author_name,'')),''), COALESCE(group_concat(NULLIF(author_email,'')),''), COALESCE(group_concat(NULLIF(employee_id,'')),''),
			commit_message, committed_at, client_version, hook_events_seen, cherry_pick_from, status, merged_to_main, reconcile_note,
			SUM(total_added),SUM(total_deleted),SUM(ai_pure_lines),SUM(ai_modified_lines),SUM(human_pure_lines),
 SUM(agent_pure_lines),SUM(agent_modified_lines),SUM(completion_pure_lines),SUM(completion_mod_lines)
		FROM `+source+` WHERE `+where+`
		GROUP BY repo_name,commit_sha ORDER BY committed_at DESC, commit_sha,repo_name
		LIMIT ? OFFSET ?
	`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r model.CommitReport
		var committedAtStr, statusStr string
		var mergedInt, hookSeenInt int
		if err := rows.Scan(
			&r.CommitSHA, &r.PatchID, &r.RepoName, &r.Branch, &r.AuthorName, &r.AuthorEmail, &r.EmployeeID,
			&r.CommitMessage, &committedAtStr, &r.ClientVersion, &hookSeenInt, &r.CherryPickFrom, &statusStr, &mergedInt, &r.ReconcileNote,
			&r.TotalAdded, &r.TotalDeleted, &r.AIPureLines, &r.AIModifiedLines, &r.HumanPureLines,
			&r.AgentPureLines, &r.AgentModifiedLines, &r.CompletionPureLines, &r.CompletionModLines,
		); err != nil {
			return err
		}
		if hookSeenInt >= 0 {
			hs := hookSeenInt
			r.HookEventsSeen = &hs
		}
		r.CommittedAt, _ = time.Parse(time.RFC3339, committedAtStr)
		r.Status = model.CommitStatus(statusStr)
		r.MergedToMain = mergedInt == 1
		if err := visit(r); err != nil {
			return err
		}
	}
	return rows.Err()
}
