package tests

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	_ "modernc.org/sqlite"

	"qoder-codecount/internal/client/hook"
	"qoder-codecount/internal/client/installer"
	"qoder-codecount/internal/client/uploader"
	"qoder-codecount/internal/server/api"
	"qoder-codecount/internal/server/reconcile"
	serverstore "qoder-codecount/internal/server/store"
	"qoder-codecount/pkg/attribution"
	"qoder-codecount/pkg/model"
)

// Audit #1: Delayed IDE completion echo (with line_delta > 0) arriving after Agent PostToolUse
// must NOT shift the Agent snapshot to line 2 or create a second snapshot, so an employee's
// manual copy of the AI line stays pure human (50% AI Agent, 50% human).
func TestV036_AgentAndDelayedIDECompletionEchoNoDoubleCount(t *testing.T) {
	for _, pasteBeforeEcho := range []bool{false, true} {
		name := "echo_then_employee_copy"
		if pasteBeforeEcho {
			name = "employee_copy_before_delayed_echo"
		}
		t.Run(name, func(t *testing.T) {
			srvStore, httpSrv := setupServer(t)
			clientSt, clientCfg := setupClientStore(t, httpSrv.URL)

			repo := t.TempDir()
			runGit(t, repo, "init", "-b", "main")
			runGit(t, repo, "remote", "add", "origin", "git@gitlab.internal:team/echo-dedup.git")
			_ = os.WriteFile(filepath.Join(repo, "quota.c"), []byte(""), 0o644)
			runGit(t, repo, "add", ".")
			runGit(t, repo, "commit", "-m", "empty base")

			const aiLine = "calculateQuota();"
			absFile := filepath.Join(repo, "quota.c")

			// 1. Agent inserts `calculateQuota();` at line 1.
			simulateQoderEdit(t, clientSt, clientCfg, repo, "quota.c", aiLine+"\n")

			if pasteBeforeEcho {
				// Employee manually duplicates the line before IDE's debounced flush arrives.
				_ = os.WriteFile(absFile, []byte(aiLine+"\n"+aiLine+"\n"), 0o644)
			}

			// 2. IDE extension's delayed completion echo arrives for line 1 with line_delta=1.
			echoPayload, _ := json.Marshal([]model.CompletionEvent{{
				FilePath:      absFile,
				StartLine:     1,
				EndLine:       1,
				ShiftFromLine: 1,
				LineDelta:     1,
				Text:          aiLine,
				Source:        "completion",
			}})
			if err := hook.HandleRecordCompletion(clientSt, clientCfg, bytes.NewReader(echoPayload)); err != nil {
				t.Fatal(err)
			}

			if !pasteBeforeEcho {
				// Employee manually duplicates the line after IDE echo arrived.
				_ = os.WriteFile(absFile, []byte(aiLine+"\n"+aiLine+"\n"), 0o644)
			}

			runGit(t, repo, "add", ".")
			runGit(t, repo, "commit", "-m", "1 AI line + 1 manual copy")
			sha := runGit(t, repo, "rev-parse", "HEAD")
			if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
				t.Fatal(err)
			}
			if _, failed, err := uploader.Flush(clientSt, clientCfg); err != nil || failed != 0 {
				t.Fatalf("flush: failed=%d err=%v", failed, err)
			}

			rec, err := srvStore.GetCommit(sha)
			if err != nil || rec == nil {
				t.Fatalf("get commit: %v", err)
			}
			if rec.TotalAdded != 2 || rec.AIPureLines != 1 || rec.AgentPureLines != 1 || rec.CompletionPureLines != 0 || rec.HumanPureLines != 1 {
				t.Fatalf("expected 1 Agent AI + 1 Human (50%%), got %+v", rec)
			}
		})
	}
}

// Audit #2: `git reset --hard` discarding an AI edit followed by a manual edit to the SAME file
// must NOT be linked as `reset-squash` or classified as `ai_modified`.
func TestV036_ResetHardThenHumanRewriteSameFileIsPureHuman(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	clientSt, clientCfg := setupClientStore(t, httpSrv.URL)

	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "git@gitlab.internal:team/reset-hard.git")
	_ = os.WriteFile(filepath.Join(repo, "cfg.c"), []byte("int limit = 1;\n"), 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "base")

	// AI modifies `int limit = 1;` -> `int limit = 32;` and commits.
	simulateQoderEdit(t, clientSt, clientCfg, repo, "cfg.c", "int limit = 32;\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "ai limit 32")
	shaAI := runGit(t, repo, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
		t.Fatal(err)
	}

	// Employee hard-resets back to `int limit = 1;` and manually writes `int limit = 10;`.
	runGit(t, repo, "reset", "--hard", "HEAD~1")
	_ = os.WriteFile(filepath.Join(repo, "cfg.c"), []byte("int limit = 10;\n"), 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "human limit 10")
	shaHuman := runGit(t, repo, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		if _, failed, err := uploader.Flush(clientSt, clientCfg); err != nil || failed != 0 {
			t.Fatalf("flush %d: failed=%d err=%v", i, failed, err)
		}
	}

	recHuman, err := srvStore.GetCommit(shaHuman)
	if err != nil || recHuman == nil {
		t.Fatalf("get human commit: %v", err)
	}
	if recHuman.HumanPureLines != 1 || recHuman.AIPureLines != 0 || recHuman.AIModifiedLines != 0 || len(recHuman.RewrittenFrom) != 0 {
		t.Fatalf("expected 100%% human_pure without reset-squash inheritance, got %+v", recHuman)
	}
	recAI, err := srvStore.GetCommit(shaAI)
	if err != nil || recAI == nil || recAI.Status != model.StatusSuperseded {
		t.Fatalf("expected discarded AI commit to be superseded via abandoned_local, got %+v err=%v", recAI, err)
	}
	ov, err := srvStore.QueryOverview(serverstore.StatsFilter{})
	if err != nil || ov.CommitCount != 1 || ov.HumanPureLines != 1 || ov.AIPureLines != 0 || ov.AIModifiedLines != 0 {
		t.Fatalf("unexpected overview: %+v err=%v", ov, err)
	}
}

// Audit #3: Same commit SHA uploaded for `upstream` (merged to main) and `fork` (not merged to main)
// must coexist independently without overwriting, and pre-v0.3.6 single-PK SQLite DBs must migrate non-destructively.
func TestV036_MultiRepoSameCommitSHANoOverwriteAndLegacyDBMigration(t *testing.T) {
	// 1. Build a pre-v0.3.6 server DB with single-column `commit_sha TEXT PRIMARY KEY` and verify automatic migration.
	dbPath := filepath.Join(t.TempDir(), "legacy-server.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`
		CREATE TABLE commits (
			commit_sha TEXT PRIMARY KEY,
			parent_shas_json TEXT NOT NULL DEFAULT '[]',
			patch_id TEXT NOT NULL DEFAULT '',
			repo_url TEXT NOT NULL DEFAULT '',
			repo_name TEXT NOT NULL DEFAULT '',
			branch TEXT NOT NULL DEFAULT '',
			author_name TEXT NOT NULL DEFAULT '',
			author_email TEXT NOT NULL DEFAULT '',
			employee_id TEXT NOT NULL DEFAULT '',
			commit_message TEXT NOT NULL DEFAULT '',
			committed_at TEXT NOT NULL,
			client_version TEXT NOT NULL DEFAULT '',
			client_os TEXT NOT NULL DEFAULT '',
			cherry_pick_from TEXT NOT NULL DEFAULT '',
			rewritten_from_json TEXT NOT NULL DEFAULT '[]',
			status TEXT NOT NULL DEFAULT 'active',
			merged_to_main INTEGER NOT NULL DEFAULT 0,
			reconcile_note TEXT NOT NULL DEFAULT '',
			total_added INTEGER NOT NULL DEFAULT 0,
			total_deleted INTEGER NOT NULL DEFAULT 0,
			ai_pure_lines INTEGER NOT NULL DEFAULT 0,
			ai_modified_lines INTEGER NOT NULL DEFAULT 0,
			human_pure_lines INTEGER NOT NULL DEFAULT 0,
			agent_pure_lines INTEGER NOT NULL DEFAULT 0,
			agent_modified_lines INTEGER NOT NULL DEFAULT 0,
			completion_pure_lines INTEGER NOT NULL DEFAULT 0,
			completion_mod_lines INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);
		INSERT INTO commits(commit_sha, repo_name, author_email, committed_at, status, merged_to_main, total_added, ai_pure_lines, agent_pure_lines, created_at, updated_at)
		VALUES ('legacy-sha-1', 'team/legacy', 'old@company.internal', '2026-12-01T00:00:00Z', 'active', 1, 5, 5, 5, '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z');
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	st, err := serverstore.Open(dbPath)
	if err != nil {
		t.Fatalf("migrate legacy DB: %v", err)
	}
	defer st.Close()
	if legacyRec, err := st.GetCommitInRepo("team/legacy", "legacy-sha-1"); err != nil || legacyRec == nil || legacyRec.AIPureLines != 5 {
		t.Fatalf("legacy commit lost during migration: %+v err=%v", legacyRec, err)
	}

	// 2. Upload identical SHA to `upstream` (merged to main) and `fork` (not merged to main).
	h := api.New(st, api.ServerConfig{})
	const sharedSHA = "shared-commit-sha-999"
	up := reportFor(sharedSHA)
	up.RepoName = "org/upstream"
	fork := reportFor(sharedSHA)
	fork.RepoName = "user/fork"

	upBytes, _ := json.Marshal(up)
	requestAPI(t, h, "POST", "commits", "", string(upBytes), 200)
	if err := reconcile.ReconcileGitLabPush(st, "org/upstream", "refs/heads/main", "main", []string{sharedSHA}); err != nil {
		t.Fatal(err)
	}
	forkBytes, _ := json.Marshal(fork)
	requestAPI(t, h, "POST", "commits", "", string(forkBytes), 200)

	upSaved, err := st.GetCommitInRepo("org/upstream", sharedSHA)
	if err != nil || upSaved == nil || !upSaved.MergedToMain {
		t.Fatalf("upstream commit overwritten or lost merged_to_main: %+v err=%v", upSaved, err)
	}
	forkSaved, err := st.GetCommitInRepo("user/fork", sharedSHA)
	if err != nil || forkSaved == nil || forkSaved.MergedToMain {
		t.Fatalf("fork commit falsely inherited merged_to_main: %+v err=%v", forkSaved, err)
	}
	upOverview, _ := st.QueryOverview(serverstore.StatsFilter{Repo: "org/upstream", MergedOnly: true})
	forkOverview, _ := st.QueryOverview(serverstore.StatsFilter{Repo: "user/fork", MergedOnly: true})
	if upOverview.CommitCount != 1 || forkOverview.CommitCount != 0 {
		t.Fatalf("per-repo merged counts wrong: upstream=%+v fork=%+v", upOverview, forkOverview)
	}
}

// Audit #4: Moving an existing repo directory away and cloning/initializing another repo at the same path
// (even without remotes!) must NEVER mark the original repo's commit as `abandoned_local`.
func TestV036_DirectoryReusedByDifferentRepoNeverSupersedesOriginalCommit(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	clientSt, clientCfg := setupClientStore(t, httpSrv.URL)

	parentDir := t.TempDir()
	workDir := filepath.Join(parentDir, "project")
	movedDir := filepath.Join(parentDir, "project-archived")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Repo 1 (intentionally NO remote URL so folder basename `project` is identical!)
	runGit(t, workDir, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(workDir, "main.c"), []byte("int base = 1;\n"), 0o644)
	runGit(t, workDir, "add", ".")
	runGit(t, workDir, "commit", "-m", "base")

	simulateQoderEdit(t, clientSt, clientCfg, workDir, "main.c", "int base = 1;\nint ai_val = 7;\n")
	runGit(t, workDir, "add", ".")
	runGit(t, workDir, "commit", "-m", "ai commit in original repo")
	origSHA := runGit(t, workDir, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, workDir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := uploader.Flush(clientSt, clientCfg); err != nil {
		t.Fatal(err)
	}

	// Employee moves original directory away and initializes/clones a completely different repo at `workDir`.
	if err := os.Rename(workDir, movedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, workDir, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(workDir, "other.c"), []byte("int other = 2;\n"), 0o644)
	runGit(t, workDir, "add", ".")
	runGit(t, workDir, "commit", "-m", "unrelated repo at reused path")

	for i := 0; i < 2; i++ {
		if _, failed, err := uploader.Flush(clientSt, clientCfg); err != nil || failed != 0 {
			t.Fatalf("flush %d: failed=%d err=%v", i, failed, err)
		}
	}

	rec, err := srvStore.GetCommit(origSHA)
	if err != nil || rec == nil || rec.Status != model.StatusActive {
		t.Fatalf("original commit was falsely marked superseded after directory reuse: %+v err=%v", rec, err)
	}
}

// Audit #5 & #6:
// - Multi-author GitLab Squash attributes each surviving line to its original author regardless of upload order (#5)
// - Real empty diff overrides prior estimate, source AI correction updates Squash, and deleted-only file counts survive late source uploads (#6)
func TestV036_MultiAuthorSquashOrderIndependence_And_EvidenceHierarchy(t *testing.T) {
	// #5: Test both upload orders (Alice -> Bob and Bob -> Alice) when GitLab Squash webhook arrived first.
	for _, reverseOrder := range []bool{false, true} {
		name := "Alice_then_Bob"
		if reverseOrder {
			name = "Bob_then_Alice"
		}
		t.Run(name, func(t *testing.T) {
			st, _ := setupServer(t)
			h := api.New(st, api.ServerConfig{})

			const lineA = "int alice_ai_calc = 101;"
			const lineB = "int bob_ai_calc = 202;"
			mrBody, _ := json.Marshal(map[string]any{
				"object_kind": "merge_request",
				"project":     map[string]any{"path_with_namespace": "team/multi", "default_branch": "main"},
				"object_attributes": map[string]any{
					"iid": 10, "state": "merged", "target_branch": "main", "squash_commit_sha": "sq-ab",
				},
				"source_commit_shas": []string{"sha-alice", "sha-bob"},
				"merge_unified_diff": "diff --git a/calc.c b/calc.c\n--- /dev/null\n+++ b/calc.c\n@@ -0,0 +1,2 @@\n+" + lineA + "\n+" + lineB + "\n",
			})
			requestAPI(t, h, "POST", "webhooks/gitlab", "", string(mrBody), 200)

			repA := model.CommitReport{
				RepoName: "team/multi", CommitSHA: "sha-alice",
				AuthorName: "Alice", AuthorEmail: "alice@company.internal", EmployeeID: "E001",
				TotalAdded: 1, AIPureLines: 1, AgentPureLines: 1,
				Lines: []model.LineAttribution{{
					FilePath: "calc.c", LineNumber: 1,
					Fingerprint: attribution.Fingerprint(attribution.NormalizeLine(lineA)),
					Normalized:  attribution.NormalizeLine(lineA),
					Category:    model.CategoryAIPure, Source: model.SourceAgent,
				}},
			}
			repB := model.CommitReport{
				RepoName: "team/multi", CommitSHA: "sha-bob",
				AuthorName: "Bob", AuthorEmail: "bob@company.internal", EmployeeID: "E002",
				TotalAdded: 1, AIPureLines: 1, AgentPureLines: 1,
				Lines: []model.LineAttribution{{
					FilePath: "calc.c", LineNumber: 1,
					Fingerprint: attribution.Fingerprint(attribution.NormalizeLine(lineB)),
					Normalized:  attribution.NormalizeLine(lineB),
					Category:    model.CategoryAIPure, Source: model.SourceAgent,
				}},
			}
			uploads := []model.CommitReport{repA, repB}
			if reverseOrder {
				uploads = []model.CommitReport{repB, repA}
			}
			for _, u := range uploads {
				b, _ := json.Marshal(u)
				requestAPI(t, h, "POST", "commits", "", string(b), 200)
			}

			authors, err := st.QueryByAuthor(serverstore.StatsFilter{})
			if err != nil || len(authors) != 2 {
				t.Fatalf("expected 2 authors, got %+v err=%v", authors, err)
			}
			byEmail := map[string]serverstore.GroupStat{}
			for _, g := range authors {
				byEmail[g.Key] = g
			}
			if byEmail["alice@company.internal"].AIPureLines != 1 || byEmail["bob@company.internal"].AIPureLines != 1 {
				t.Fatalf("order-dependent author stats: %+v", byEmail)
			}
		})
	}

	// #6A: Diff-less estimate (1 line) followed by authoritative empty diff (0 lines) -> TotalAdded == 0.
	t.Run("real_empty_diff_overrides_estimate", func(t *testing.T) {
		st, _ := setupServer(t)
		h := api.New(st, api.ServerConfig{})
		src := reportFor("src-est")
		src.RepoName = "team/ demo-ev"
		b, _ := json.Marshal(src)
		requestAPI(t, h, "POST", "commits", "", string(b), 200)

		noDiffMR, _ := json.Marshal(map[string]any{
			"object_kind":        "merge_request",
			"project":            map[string]any{"path_with_namespace": src.RepoName, "default_branch": "main"},
			"object_attributes":  map[string]any{"state": "merged", "target_branch": "main", "squash_commit_sha": "sq-empty"},
			"source_commit_shas": []string{"src-est"},
		})
		requestAPI(t, h, "POST", "webhooks/gitlab", "", string(noDiffMR), 200)
		if c, _ := st.GetCommitInRepo(src.RepoName, "sq-empty"); c == nil || c.TotalAdded != 1 {
			t.Fatalf("expected initial 1-line estimate, got %+v", c)
		}

		emptyDiff := ""
		realEmptyMR, _ := json.Marshal(map[string]any{
			"object_kind":        "merge_request",
			"project":            map[string]any{"path_with_namespace": src.RepoName, "default_branch": "main"},
			"object_attributes":  map[string]any{"state": "merged", "target_branch": "main", "squash_commit_sha": "sq-empty"},
			"source_commit_shas": []string{"src-est"},
			"merge_unified_diff": &emptyDiff,
		})
		requestAPI(t, h, "POST", "webhooks/gitlab", "", string(realEmptyMR), 200)
		if c, _ := st.GetCommitInRepo(src.RepoName, "sq-empty"); c == nil || c.TotalAdded != 0 || c.AIPureLines != 0 {
			t.Fatalf("real empty diff failed to overwrite prior 1-line estimate: %+v", c)
		}
	})

	// #6B & #6C: Source commit upgraded from human -> AI updates Squash, AND deleted-only file TotalDeleted=2 survives late source upload.
	t.Run("source_ai_correction_and_deleted_file_preservation", func(t *testing.T) {
		st, _ := setupServer(t)
		h := api.New(st, api.ServerConfig{})
		const codeLine = "int upgraded_to_ai = 77;"

		// Initially upload src-1 as pure human.
		humanSrc := model.CommitReport{
			RepoName: "team/del", CommitSHA: "src-1", AuthorEmail: "a@company.internal",
			TotalAdded: 1, HumanPureLines: 1,
			Lines: []model.LineAttribution{{
				FilePath: "keep.c", LineNumber: 1,
				Fingerprint: attribution.Fingerprint(codeLine), Normalized: codeLine,
				Category: model.CategoryHumanPure, Source: model.SourceHuman,
			}},
		}
		hb, _ := json.Marshal(humanSrc)
		requestAPI(t, h, "POST", "commits", "", string(hb), 200)

		// Squash diff deletes 2 lines in `removed.c` and adds `codeLine` in `keep.c`, referencing ["src-1", "src-2"].
		diff := "diff --git a/removed.c b/removed.c\n--- a/removed.c\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-int dead1;\n-int dead2;\n" +
			"diff --git a/keep.c b/keep.c\n--- /dev/null\n+++ b/keep.c\n@@ -0,0 +1 @@\n+" + codeLine + "\n"
		mr, _ := json.Marshal(map[string]any{
			"object_kind":        "merge_request",
			"project":            map[string]any{"path_with_namespace": "team/del", "default_branch": "main"},
			"object_attributes":  map[string]any{"state": "merged", "target_branch": "main", "squash_commit_sha": "sq-del"},
			"source_commit_shas": []string{"src-1", "src-2"},
			"merge_unified_diff": diff,
		})
		requestAPI(t, h, "POST", "webhooks/gitlab", "", string(mr), 200)

		// Now src-1 is corrected to AI, and src-2 arrives late!
		aiSrc := humanSrc
		aiSrc.HumanPureLines = 0
		aiSrc.AIPureLines = 1
		aiSrc.AgentPureLines = 1
		aiSrc.Lines[0].Category = model.CategoryAIPure
		aiSrc.Lines[0].Source = model.SourceAgent
		ab, _ := json.Marshal(aiSrc)
		requestAPI(t, h, "POST", "commits", "", string(ab), 200)

		src2 := reportFor("src-2")
		src2.RepoName = "team/del"
		s2b, _ := json.Marshal(src2)
		requestAPI(t, h, "POST", "commits", "", string(s2b), 200)

		sq, err := st.GetCommitInRepo("team/del", "sq-del")
		if err != nil || sq == nil {
			t.Fatalf("get sq-del: %v", err)
		}
		if sq.AIPureLines != 1 || sq.HumanPureLines != 0 || sq.TotalDeleted != 2 {
			t.Fatalf("expected 1 AI, 0 human, TotalDeleted=2; got %+v", sq)
		}
	})
}

// Audit #7: >9MB commit uploaded via gzip preserves 100% of line-level Squash evidence,
// and HTTP 413 parks items in `status='failed'` (recoverable via RetryFailedUploads) rather than deleting them.
func TestV036_LargeCommitGzipPreservesSquashEvidence_And_FailedQueueRecovery(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	clientSt, clientCfg := setupClientStore(t, httpSrv.URL)

	// Construct 8,002 AI lines (>9.5 MB uncompressed JSON).
	const n = 8002
	lines := make([]model.LineAttribution, n)
	var survivingLine string
	for i := 0; i < n; i++ {
		code := fmt.Sprintf("void generated_ai_handler_%04d(void) { /* %s */ }", i, strings.Repeat("padding_text_", 85))
		if i == 5000 {
			survivingLine = code
		}
		norm := attribution.NormalizeLine(code)
		lines[i] = model.LineAttribution{
			FilePath:    "big.c",
			LineNumber:  i + 1,
			Fingerprint: attribution.Fingerprint(norm),
			Normalized:  norm,
			Category:    model.CategoryAIPure,
			Source:      model.SourceAgent,
			ToolName:    "Write",
		}
	}
	bigReport := model.CommitReport{
		RepoName:       "team/big",
		CommitSHA:      "big-8002-sha",
		AuthorName:     "Alice",
		AuthorEmail:    "alice@company.internal",
		TotalAdded:     n,
		AIPureLines:    n,
		AgentPureLines: n,
		Files:          []model.FileStat{{FilePath: "big.c", Language: "C", TotalAdded: n, AIPureLines: n, AgentPureLines: n}},
		Lines:          lines,
	}
	if err := clientSt.EnqueueUpload("/api/v1/commits", bigReport); err != nil {
		t.Fatal(err)
	}
	if sent, failed, err := uploader.Flush(clientSt, clientCfg); err != nil || sent != 1 || failed != 0 {
		t.Fatalf("gzip flush failed: sent=%d failed=%d err=%v", sent, failed, err)
	}

	// Squash down to ONLY 1 unmodified AI line from the 8,002-line commit -> must retain AI attribution!
	mr, _ := json.Marshal(map[string]any{
		"object_kind":        "merge_request",
		"project":            map[string]any{"path_with_namespace": "team/big", "default_branch": "main"},
		"object_attributes":  map[string]any{"state": "merged", "target_branch": "main", "squash_commit_sha": "sq-from-big"},
		"source_commit_shas": []string{"big-8002-sha"},
		"merge_unified_diff": "diff --git a/big.c b/big.c\n--- /dev/null\n+++ b/big.c\n@@ -0,0 +1 @@\n+" + survivingLine + "\n",
	})
	requestAPI(t, httpSrv.Config.Handler, "POST", "webhooks/gitlab", "", string(mr), 200)
	sq, err := srvStore.GetCommitInRepo("team/big", "sq-from-big")
	if err != nil || sq == nil || sq.AIPureLines != 1 || sq.HumanPureLines != 0 {
		t.Fatalf("squash of >9MB commit lost AI line attribution: %+v err=%v", sq, err)
	}

	// Simulate HTTP 413 rejection -> items must be parked in failed queue (NOT deleted) and recoverable.
	var reject atomic.Bool
	reject.Store(true)
	flakySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reject.Load() {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":"proxy limit"}`))
			return
		}
		httpSrv.Config.Handler.ServeHTTP(w, r)
	}))
	defer flakySrv.Close()

	st2, cfg2 := setupClientStore(t, flakySrv.URL)
	_ = st2.EnqueueUpload("/api/v1/commits", reportFor("parked-1"))
	_ = st2.EnqueueUpload("/api/v1/commits", reportFor("parked-2"))
	sent, failed, err := uploader.Flush(st2, cfg2)
	if err != nil || sent != 0 || failed != 2 {
		t.Fatalf("expected 0 sent, 2 failed; got %d/%d err=%v", sent, failed, err)
	}
	fCount, _ := st2.FailedQueueCount()
	if fCount != 2 {
		t.Fatalf("expected 2 parked failed items (not deleted!), got %d", fCount)
	}

	reject.Store(false)
	if n, err := st2.RetryFailedUploads(); err != nil || n != 2 {
		t.Fatalf("RetryFailedUploads: n=%d err=%v", n, err)
	}
	if sent, failed, err := uploader.Flush(st2, cfg2); err != nil || sent != 2 || failed != 0 {
		t.Fatalf("recovery flush: sent=%d failed=%d err=%v", sent, failed, err)
	}
}

// Audit #8: After a REAL Git rebase (so oldSHA is truly unreachable from HEAD and all branches),
// if post-rewrite fails to inspect newSHA, background Flush must NOT orphan-supersede oldSHA!
func TestV036_RealRebaseFailureProtectsUnreachableOldCommitFromOrphanGC(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	clientSt, clientCfg := setupClientStore(t, httpSrv.URL)

	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "git@gitlab.internal:team/rebase-gc.git")
	_ = os.WriteFile(filepath.Join(repo, "f.c"), []byte("int base = 0;\n"), 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "base")

	// Feature branch with AI commit `oldSHA`.
	runGit(t, repo, "checkout", "-b", "feat")
	simulateQoderEdit(t, clientSt, clientCfg, repo, "feat.c", "int ai_rebased(void) { return 55; }\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "feat ai")
	oldSHA := runGit(t, repo, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
		t.Fatal(err)
	}
	if _, _, err := uploader.Flush(clientSt, clientCfg); err != nil {
		t.Fatal(err)
	}

	// Advance `main` and perform a real `git rebase main` on `feat` so `oldSHA` is NO LONGER REACHABLE from any ref!
	runGit(t, repo, "checkout", "main")
	_ = os.WriteFile(filepath.Join(repo, "main_only.c"), []byte("int m = 1;\n"), 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "advance main")
	runGit(t, repo, "checkout", "feat")
	runGit(t, repo, "rebase", "main")
	realNewSHA := runGit(t, repo, "rev-parse", "HEAD")
	if realNewSHA == oldSHA {
		t.Fatal("expected rebase to rewrite commit SHA")
	}

	// Simulate post-rewrite failing to inspect the replacement commit.
	if err := hook.HandlePostRewrite(clientSt, clientCfg, repo, "rebase", strings.NewReader(oldSHA+" deadbeefdeadbeefdeadbeefdeadbeefdeadbeef\n")); err != nil {
		t.Fatal(err)
	}
	// Run background Flush twice: `oldSHA` is unreachable from refs, yet MUST stay `active` because its rewrite is pending!
	for i := 0; i < 2; i++ {
		if _, _, err := uploader.Flush(clientSt, clientCfg); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := srvStore.GetCommit(oldSHA)
	if err != nil || rec == nil || rec.Status != model.StatusActive {
		t.Fatalf("unreachable oldSHA was prematurely orphan-collected while rewrite was pending: %+v err=%v", rec, err)
	}
}

// Audit #9 & #10:
// - Single multi-hunk Undo deleting two AI completions leaves ZERO residual snapshots (#9)
// - Agent running a Shell test command does NOT suppress an employee's genuine Tab completion (#10)
func TestV036_MultiHunkUndoNoResidual_And_ShellTestDoesNotSuppressTab(t *testing.T) {
	t.Run("multi_hunk_undo_leaves_no_residual_snapshot", func(t *testing.T) {
		f := newFixture(t)
		const l1, l3 = "firstLog();", "secondLog();"
		absPath := filepath.Join(f.dir, "a.c")

		f.write("a.c", l1+"\nbefore\n"+l3+"\nafter\n")
		comps, _ := json.Marshal([]model.CompletionEvent{
			{FilePath: absPath, StartLine: 1, EndLine: 1, Text: l1, Source: "completion"},
			{FilePath: absPath, StartLine: 3, EndLine: 3, Text: l3, Source: "completion"},
		})
		if err := hook.HandleRecordCompletion(f.st, f.cfg, bytes.NewReader(comps)); err != nil {
			t.Fatal(err)
		}

		// Single multi-hunk Undo removes line 1 and line 3 simultaneously.
		f.write("a.c", "before\nafter\n")
		undos, _ := json.Marshal([]model.CompletionEvent{
			{FilePath: absPath, StartLine: 1, EndLine: 1, ShiftFromLine: 2, LineDelta: -1, RevisionGroup: 42, Source: "undo"},
			{FilePath: absPath, StartLine: 3, EndLine: 3, ShiftFromLine: 4, LineDelta: -1, RevisionGroup: 42, Source: "undo"},
		})
		if err := hook.HandleRecordCompletion(f.st, f.cfg, bytes.NewReader(undos)); err != nil {
			t.Fatal(err)
		}
		f.expectEditorSources()

		// Employee manually types `secondLog();` -> must be 100% human!
		f.write("a.c", "before\n"+l3+"\nafter\n")
		f.commit(model.CategoryHumanPure, model.CategoryHumanPure, model.CategoryHumanPure)
	})

	t.Run("shell_test_command_does_not_suppress_tab_completion", func(t *testing.T) {
		f := newFixture(t)
		absPath := filepath.Join(f.dir, "a.c")
		f.write("a.c", "int human_wip = 1;\n")

		// Agent starts a read-only/test Shell command (`PreToolUse` captures worktree baseline of dirty `a.c`).
		preShell, _ := json.Marshal(map[string]any{
			"tool_name":  "Bash",
			"cwd":        f.dir,
			"session_id": "sess-test",
			"call_id":    "call-test-1",
			"tool_input": map[string]any{"command": "echo running unit tests"},
		})
		if err := hook.HandlePreTool(f.st, f.cfg, bytes.NewReader(preShell)); err != nil {
			t.Fatal(err)
		}

		// While the test command is running, employee accepts a Tab completion on `a.c`.
		const tabLine = "runFastCheck(human_wip);"
		f.write("a.c", "int human_wip = 1;\n"+tabLine+"\n")
		tabEv, _ := json.Marshal([]model.CompletionEvent{{
			FilePath: absPath, StartLine: 2, EndLine: 2, Text: tabLine, Source: "completion",
		}})
		if err := hook.HandleRecordCompletion(f.st, f.cfg, bytes.NewReader(tabEv)); err != nil {
			t.Fatal(err)
		}

		// Shell test command finishes and explicitly reports 0 modified files.
		postShell, _ := json.Marshal(map[string]any{
			"tool_name":      "Bash",
			"cwd":            f.dir,
			"session_id":     "sess-test",
			"call_id":        "call-test-1",
			"tool_input":     map[string]any{"command": "echo running unit tests"},
			"modified_files": []string{},
		})
		if err := hook.HandlePostTool(f.st, f.cfg, bytes.NewReader(postShell)); err != nil {
			t.Fatal(err)
		}

		f.commit(model.CategoryHumanPure, model.CategoryAIPure)
	})
}

// Audit #11, #12, #13, #15, #16:
// - `git commit --amend` does not supersede old commit if preserved on another branch (#12)
// - GitLab Push Compare API failure returns 502 so GitLab retries (#11)
// - GitLab Diff API renamed file passes `old_path` so Squash inherits AI attribution (#15)
// - GitLab HTTP client refuses cross-origin redirects to protect PRIVATE-TOKEN (#16)
// - Installer does not delete user hook commands that merely mention `qoder-codecount` as an argument (#13)
func TestV036_AmendBranchKeep_GitLabCompare502_RenameSquash_NoTokenLeak_InstallerArgSafe(t *testing.T) {
	// #12: `git commit --amend` when backup branch retains original commit
	srvStore, httpSrv := setupServer(t)
	clientSt, clientCfg := setupClientStore(t, httpSrv.URL)

	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "git@gitlab.internal:team/amend-keep.git")
	_ = os.WriteFile(filepath.Join(repo, "init.c"), []byte("int x = 0;\n"), 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "init")

	simulateQoderEdit(t, clientSt, clientCfg, repo, "a.c", "int ai_orig(void) { return 1; }\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "orig A")
	shaOrig := runGit(t, repo, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "branch", "preserve-orig", shaOrig)

	// Amend on `main` while `preserve-orig` still points to `shaOrig`.
	runGit(t, repo, "commit", "--amend", "-m", "amended A")
	shaAmended := runGit(t, repo, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
		t.Fatal(err)
	}
	if err := hook.HandlePostRewrite(clientSt, clientCfg, repo, "amend", strings.NewReader(shaOrig+" "+shaAmended+"\n")); err != nil {
		t.Fatal(err)
	}
	if _, failed, err := uploader.Flush(clientSt, clientCfg); err != nil || failed != 0 {
		t.Fatalf("flush: failed=%d err=%v", failed, err)
	}
	for label, sha := range map[string]string{"preserved original": shaOrig, "amended": shaAmended} {
		c, err := srvStore.GetCommit(sha)
		if err != nil || c == nil || c.Status != model.StatusActive || c.AIPureLines != 1 {
			t.Fatalf("%s commit (%s) should stay active with 1 AI line, got %+v err=%v", label, sha, c, err)
		}
	}

	// #16 & #15 & #11: Cross-host redirect blocked, renamed diff inherits AI, and Compare API failure returns 502.
	var leakedToken atomic.Bool
	externalEvil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "" {
			leakedToken.Store(true)
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer externalEvil.Close()

	var compareFail atomic.Bool
	compareFail.Store(true)
	var redirectCrossHost atomic.Bool
	gitlabMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if redirectCrossHost.Load() {
			http.Redirect(w, r, externalEvil.URL+r.URL.Path, http.StatusFound)
			return
		}
		if strings.Contains(r.URL.Path, "/repository/compare") {
			if compareFail.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		if strings.Contains(r.URL.Path, "/merge_requests/77/commits") {
			_ = json.NewEncoder(w).Encode([]map[string]string{{"id": "ren-src-1"}})
			return
		}
		if strings.Contains(r.URL.Path, "/repository/commits/sq-ren/diff") {
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"old_path":     "old_dir/foo.c",
				"new_path":     "new_dir/foo.c",
				"renamed_file": true,
				"diff":         "@@ -0,0 +1 @@\n+int renamed_ai_fn(void) { return 9; }\n",
			}})
			return
		}
		w.WriteHeader(404)
	}))
	defer gitlabMock.Close()

	glHandler := api.New(srvStore, api.ServerConfig{
		GitLabSecret: "gl-sec",
		GitLabURL:    gitlabMock.URL,
		GitLabToken:  "glpat-super-secret",
	})
	sendGL := func(body any, wantStatus int) {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", "/api/v1/webhooks/gitlab", bytes.NewReader(b))
		req.Header.Set("X-Gitlab-Token", "gl-sec")
		rec := httptest.NewRecorder()
		glHandler.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("gitlab webhook got %d want %d: %s", rec.Code, wantStatus, rec.Body.String())
		}
	}

	// #11: 25 commits pushed (`total_commits_count: 25`, only 1 inline) + Compare API 500 -> must return 502!
	sendGL(map[string]any{
		"object_kind":         "push",
		"ref":                 "refs/heads/main",
		"before":              "1111111111111111111111111111111111111111",
		"after":               "2222222222222222222222222222222222222222",
		"total_commits_count": 25,
		"project":             map[string]any{"id": 9, "path_with_namespace": "team/ren", "default_branch": "main"},
		"commits":             []map[string]string{{"id": "2222222222222222222222222222222222222222"}},
	}, http.StatusBadGateway)

	// #15: Upload `ren-src-1` under `old_dir/foo.c`, then Squash MR renames it to `new_dir/foo.c` via GitLab Diff API.
	const renCode = "int renamed_ai_fn(void) { return 9; }"
	_, err := reconcile.IngestCommit(srvStore, model.CommitReport{
		RepoName: "team/ren", CommitSHA: "ren-src-1", AuthorEmail: "alice@company.internal",
		TotalAdded: 1, AIPureLines: 1, AgentPureLines: 1,
		Lines: []model.LineAttribution{{
			FilePath: "old_dir/foo.c", LineNumber: 1,
			Fingerprint: attribution.Fingerprint(attribution.NormalizeLine(renCode)),
			Normalized:  attribution.NormalizeLine(renCode),
			Category:    model.CategoryAIPure, Source: model.SourceAgent,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sendGL(map[string]any{
		"object_kind":       "merge_request",
		"project":           map[string]any{"id": 9, "path_with_namespace": "team/ren", "default_branch": "main"},
		"object_attributes": map[string]any{"iid": 77, "state": "merged", "target_branch": "main", "squash_commit_sha": "sq-ren"},
	}, http.StatusOK)
	sqRen, err := srvStore.GetCommitInRepo("team/ren", "sq-ren")
	if err != nil || sqRen == nil || sqRen.AIPureLines != 1 {
		t.Fatalf("renamed file in GitLab Squash Diff API lost AI attribution: %+v err=%v", sqRen, err)
	}

	// #16: Cross-origin redirect must fail with 502 and NEVER leak PRIVATE-TOKEN to externalEvil.
	redirectCrossHost.Store(true)
	sendGL(map[string]any{
		"object_kind":       "merge_request",
		"project":           map[string]any{"id": 9, "path_with_namespace": "team/ren", "default_branch": "main"},
		"object_attributes": map[string]any{"iid": 77, "state": "merged", "target_branch": "main", "squash_commit_sha": "sq-redir"},
	}, http.StatusBadGateway)
	if leakedToken.Load() {
		t.Fatal("PRIVATE-TOKEN was leaked across a cross-origin HTTP redirect!")
	}

	// #13: Custom hook command passing `qoder-codecount` as an argument must NOT be deleted by Install or Uninstall.
	tmpHome := t.TempDir()
	qoderDir := filepath.Join(tmpHome, ".qoder-cn")
	_ = os.MkdirAll(qoderDir, 0o755)
	settingsPath := filepath.Join(qoderDir, "settings.json")
	customCmd := `/usr/local/bin/company-hook --skip-binary qoder-codecount --mode strict`
	initJSON := fmt.Sprintf(`{"hooks":{"PreToolUse":[{"matcher":"","hooks":[{"type":"command","command":%q}]}]}}`, customCmd)
	if err := os.WriteFile(settingsPath, []byte(initJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)
	t.Setenv("QODER_CONFIG_DIR", qoderDir)
	t.Setenv("QODERCN_CONFIG_DIR", filepath.Join(tmpHome, ".qoder-cn-cli"))
	t.Setenv("QODER_CODECOUNT_HOME", filepath.Join(tmpHome, ".qoder-codecount"))

	if err := installer.Install(installer.InstallOptions{SkipGit: true}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(settingsPath); !strings.Contains(string(b), customCmd) {
		t.Fatalf("Install deleted user hook command mentioning qoder-codecount as argument:\n%s", b)
	}
	if err := installer.Uninstall(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(settingsPath); !strings.Contains(string(b), customCmd) {
		t.Fatalf("Uninstall deleted user hook command mentioning qoder-codecount as argument:\n%s", b)
	}
}
