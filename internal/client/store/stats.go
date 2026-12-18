package store

import (
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
)

// CommitStats omits file and line evidence, which can dwarf the counters.
type CommitStats struct {
	CommitSHA           string `json:"commit_sha"`
	RepoName            string `json:"repo_name"`
	TotalAdded          int    `json:"total_added"`
	AgentPureLines      int    `json:"agent_pure_lines"`
	AgentModifiedLines  int    `json:"agent_modified_lines"`
	CompletionPureLines int    `json:"completion_pure_lines"`
	CompletionModLines  int    `json:"completion_modified_lines"`
	HumanPureLines      int    `json:"human_pure_lines"`
}

// ReadRecentStats reads the latest committed SQLite snapshot, including the WAL.
// Never run migrations, open a repository or wait for the upload worker here.
func ReadRecentStats(path string, limit int) ([]CommitStats, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	// SQLite only honors mode=ro on file: URIs. Keep Windows drive letters
	// in the path and escape characters such as # in user profile names.
	u := url.URL{Path: filepath.ToSlash(path)}
	db, err := sql.Open("sqlite", "file:"+u.EscapedPath()+"?mode=ro&_busy_timeout=500")
	if err != nil {
		return nil, err
	}
	defer db.Close()

	// Before the first hook runs there may be no table, or a legacy table
	// where all rows predate the status column.
	var columns, hasStatus int
	err = db.QueryRow(`SELECT COUNT(*),COUNT(*) FILTER (WHERE name='status')
		FROM pragma_table_info('commit_records')`).Scan(&columns, &hasStatus)
	if err != nil || columns == 0 {
		return nil, err
	}
	if limit <= 0 {
		limit = 20
	}
	filter := ""
	if hasStatus != 0 {
		filter = "WHERE status='active'"
	}
	// Limit row IDs before fetching large JSON payloads, even on older DBs
	// without the recent-commits index.
	rows, err := db.Query(`SELECT payload_json FROM commit_records WHERE rowid IN (
		SELECT rowid FROM commit_records `+filter+` ORDER BY created_at DESC, rowid DESC LIMIT ?
	) ORDER BY created_at DESC, rowid DESC`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CommitStats
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var r CommitStats
		if err := json.Unmarshal(raw, &r); err == nil {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}
