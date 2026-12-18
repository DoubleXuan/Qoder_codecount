package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestReadRecentStatsNoInitialization(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "local.db")
	rows, err := ReadRecentStats(path, 1)
	if err != nil || len(rows) != 0 {
		t.Fatalf("missing database: %v, %v", rows, err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("stats created the data directory: %v", err)
	}
}

func TestReadRecentStatsWhileWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "员工 #50% + test", "local.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, err = st.db.Exec(`INSERT INTO commit_records(repo_root,commit_sha,payload_json,status,created_at) VALUES
		('a','first','{"commit_sha":"first"}','active',1),
		('a','second','{"commit_sha":"second","repo_name":"test","total_added":10,
		 "agent_pure_lines":2,"agent_modified_lines":1,"completion_pure_lines":1,
		 "completion_modified_lines":2,"human_pure_lines":4,"lines":[{"source":"agent"}]}','active',1),
		('b','old','{"commit_sha":"old"}','superseded',2)`)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := st.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("UPDATE commit_records SET status='superseded'"); err != nil {
		t.Fatal(err)
	}
	rows, err := ReadRecentStats(path, 1)
	want := CommitStats{CommitSHA: "second", RepoName: "test", TotalAdded: 10,
		AgentPureLines: 2, AgentModifiedLines: 1, CompletionPureLines: 1, CompletionModLines: 2, HumanPureLines: 4}
	if err != nil || len(rows) != 1 || rows[0] != want {
		t.Fatalf("got %+v, %v, want %+v", rows, err, want)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if rows, err = ReadRecentStats(path, 15); err != nil || len(rows) != 0 {
		t.Fatalf("expected no active records: %+v, %v", rows, err)
	}
}

func TestReadRecentStatsLegacyWithoutMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE commit_records(payload_json TEXT, created_at INTEGER);
		INSERT INTO commit_records VALUES ('{"commit_sha":"legacy"}',1)`); err != nil {
		t.Fatal(err)
	}
	rows, err := ReadRecentStats(path, 15)
	if err != nil || len(rows) != 1 || rows[0].CommitSHA != "legacy" {
		t.Fatalf("legacy: %+v, %v", rows, err)
	}
	var columns int
	if err := db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('commit_records')").Scan(&columns); err != nil || columns != 2 {
		t.Fatalf("unexpected schema change: %v %v", columns, err)
	}
}
