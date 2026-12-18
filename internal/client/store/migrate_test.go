package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestConcurrentClientMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`PRAGMA journal_mode=WAL;
		CREATE TABLE commit_records(repo_root TEXT,commit_sha TEXT PRIMARY KEY,patch_id TEXT,payload_json TEXT,created_at INTEGER);
		INSERT INTO commit_records VALUES ('r','abc','','{"repo_name":"org/project","agent_pure_lines":5}',1)`)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	done := make(chan error, 8)
	for range cap(done) {
		go func() {
			<-start
			st, err := Open(path)
			if err == nil {
				err = st.Close()
			}
			done <- err
		}()
	}
	close(start)
	for range cap(done) {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != clientSchemaVersion {
		t.Fatalf("version %d: %v", version, err)
	}
	var repo string
	if err := db.QueryRow("SELECT repo_name FROM commit_records WHERE status='active' AND repo_root='r' AND commit_sha='abc'").Scan(&repo); err != nil || repo != "org/project" {
		t.Fatalf("lost legacy commit: %q %v", repo, err)
	}
	if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("ROLLBACK")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
}

func TestMigrationFailureIsRetryable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE idx_ai_snapshot_consumed(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if st, err := Open(path); err == nil {
		st.Close()
		t.Fatal("expected migration error")
	}
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 0 {
		t.Fatalf("version %d: %v", version, err)
	}
	if _, err := db.Exec("DROP TABLE idx_ai_snapshot_consumed"); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
}
