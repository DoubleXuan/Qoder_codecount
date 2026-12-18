package tests

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qoder-codecount/internal/client/hook"
	"qoder-codecount/internal/client/installer"
	"qoder-codecount/internal/client/uploader"
	"qoder-codecount/internal/server/api"
	"qoder-codecount/internal/server/reconcile"
	serverstore "qoder-codecount/internal/server/store"
	"qoder-codecount/pkg/attribution"
	"qoder-codecount/pkg/model"
)

// Audit #1: Background multi-repo orphan check must isolate GIT_DIR/GIT_WORK_TREE
// so committing from Repo A (or a worktree of Repo A) never marks Repo B's active commits superseded.
func TestV035_MultiRepoWorktreeGitEnvIsolation(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	clientSt, clientCfg := setupClientStore(t, httpSrv.URL)

	repoA := t.TempDir()
	runGit(t, repoA, "init", "-b", "main")
	runGit(t, repoA, "remote", "add", "origin", "git@gitlab.internal:team/repo-a.git")
	_ = os.WriteFile(filepath.Join(repoA, "a.go"), []byte("package a\n"), 0o644)
	runGit(t, repoA, "add", ".")
	runGit(t, repoA, "commit", "-m", "init a")
	simulateQoderEdit(t, clientSt, clientCfg, repoA, "a.go", "package a\nfunc A() int { return 1 }\n")
	runGit(t, repoA, "add", ".")
	runGit(t, repoA, "commit", "-m", "ai in a")
	shaA := runGit(t, repoA, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repoA); err != nil {
		t.Fatalf("post-commit A: %v", err)
	}

	repoB := t.TempDir()
	runGit(t, repoB, "init", "-b", "main")
	runGit(t, repoB, "remote", "add", "origin", "git@gitlab.internal:team/repo-b.git")
	_ = os.WriteFile(filepath.Join(repoB, "b.go"), []byte("package b\n"), 0o644)
	runGit(t, repoB, "add", ".")
	runGit(t, repoB, "commit", "-m", "init b")
	simulateQoderEdit(t, clientSt, clientCfg, repoB, "b.go", "package b\nfunc B() int { return 2 }\n")
	runGit(t, repoB, "add", ".")
	runGit(t, repoB, "commit", "-m", "ai in b")
	shaB := runGit(t, repoB, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repoB); err != nil {
		t.Fatalf("post-commit B: %v", err)
	}

	// Create a worktree of Repo A and simulate git hook environment variables leaking into Flush.
	wtA := filepath.Join(t.TempDir(), "wt-a")
	runGit(t, repoA, "worktree", "add", "-b", "wt-branch", wtA)
	wtGitDir := runGit(t, wtA, "rev-parse", "--git-dir")
	if !filepath.IsAbs(wtGitDir) {
		wtGitDir = filepath.Join(wtA, wtGitDir)
	}
	t.Setenv("GIT_DIR", wtGitDir)
	t.Setenv("GIT_WORK_TREE", wtA)

	// Flush twice: first uploads commits, second runs ReconcileOrphanedCommits across active repos.
	for i := 0; i < 2; i++ {
		if _, failed, err := uploader.Flush(clientSt, clientCfg); err != nil || failed != 0 {
			t.Fatalf("flush %d: failed=%d err=%v", i, failed, err)
		}
	}

	recA, err := srvStore.GetCommit(shaA)
	if err != nil || recA == nil || recA.Status != "active" {
		t.Fatalf("repo A commit should stay active, got %+v err=%v", recA, err)
	}
	recB, err := srvStore.GetCommit(shaB)
	if err != nil || recB == nil || recB.Status != "active" {
		t.Fatalf("repo B commit was falsely superseded under foreign GIT_DIR: %+v err=%v", recB, err)
	}
}

// Audit #2 + Section V: 1,000-iteration determinism check on competing candidate shifts,
// plus 2,000-line repeated-statement performance check.
func TestV035_AttributionDeterminism1000RunsAnd2000LinesPerf(t *testing.T) {
	snaps := []model.AISnapshotLine{
		{ID: 1, LineNumber: 1, Content: "func handleAlpha() {", Normalized: attribution.NormalizeLine("func handleAlpha() {"), Source: model.SourceAgent, ToolName: "Edit"},
		{ID: 2, LineNumber: 2, Content: "    logCall(\"alpha\");", Normalized: attribution.NormalizeLine("    logCall(\"alpha\");"), Source: model.SourceAgent, ToolName: "Edit"},
		{ID: 3, LineNumber: 3, Content: "    executeStep(1);", Normalized: attribution.NormalizeLine("    executeStep(1);"), Source: model.SourceAgent, ToolName: "Edit"},
		{ID: 4, LineNumber: 4, Content: "}", Normalized: attribution.NormalizeLine("}"), Source: model.SourceAgent, ToolName: "Edit"},
	}
	// Construct multiple competing similar blocks at equidistant / shifted positions.
	added := []attribution.AddedLine{
		{LineNumber: 1, Content: "func manualCopyOne() {"},
		{LineNumber: 2, Content: "    logCall(\"manual1\");"},
		{LineNumber: 3, Content: "    executeStep(1);"},
		{LineNumber: 4, Content: "}"},
		{LineNumber: 5, Content: "func handleAlpha() {"},
		{LineNumber: 6, Content: "    logCall(\"alpha\");"},
		{LineNumber: 7, Content: "    executeStep(1);"},
		{LineNumber: 8, Content: "}"},
		{LineNumber: 9, Content: "func handleAlphaClone() {"},
		{LineNumber: 10, Content: "    logCall(\"alpha\");"},
		{LineNumber: 11, Content: "    executeStep(1);"},
		{LineNumber: 12, Content: "}"},
	}

	opts := attribution.DefaultOptions()
	diff := attribution.FileDiff{FilePath: "service.go", AddedLines: added}
	var baseline string
	for iter := 0; iter < 1000; iter++ {
		stat, attrs := attribution.ClassifyFile(diff, snaps, opts)
		b, err := json.Marshal(struct {
			Stat  model.FileStat
			Attrs []model.LineAttribution
		}{stat, attrs})
		if err != nil {
			t.Fatal(err)
		}
		got := string(b)
		if iter == 0 {
			baseline = got
		} else if got != baseline {
			t.Fatalf("non-deterministic attribution on iteration %d:\nwant: %s\ngot:  %s", iter, baseline, got)
		}
	}

	// Section V: 2,000 repeated lines must classify quickly without O(N^2) blowup.
	const n = 2000
	repSnaps := make([]model.AISnapshotLine, n)
	repAdded := make([]attribution.AddedLine, n)
	const stmt = "    registerMetricHandler(defaultRegistry, \"requests_total\");"
	norm := attribution.NormalizeLine(stmt)
	for i := 0; i < n; i++ {
		if i%5 == 0 {
			// Introduce slight mismatch at shift=0 so blockPreferredShift is exercised!
			s := fmt.Sprintf("    registerMetricHandler(defaultRegistry, \"slot_%d\");", i%7)
			repSnaps[i] = model.AISnapshotLine{ID: int64(i + 1), LineNumber: i + 1, Content: s, Normalized: attribution.NormalizeLine(s), Source: model.SourceAgent}
			a := fmt.Sprintf("    registerMetricHandler(defaultRegistry, \"slot_%d\");", (i+1)%7)
			repAdded[i] = attribution.AddedLine{LineNumber: i + 1, Content: a}
		} else {
			repSnaps[i] = model.AISnapshotLine{ID: int64(i + 1), LineNumber: i + 1, Content: stmt, Normalized: norm, Source: model.SourceAgent}
			repAdded[i] = attribution.AddedLine{LineNumber: i + 1, Content: stmt}
		}
	}
	start := time.Now()
	_, attrs := attribution.ClassifyFile(attribution.FileDiff{FilePath: "generated.go", AddedLines: repAdded}, repSnaps, opts)
	elapsed := time.Since(start)
	if len(attrs) != n {
		t.Fatalf("expected %d lines, got %d", n, len(attrs))
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("2,000 repeated lines took %v (expected < 200ms)", elapsed)
	}
}

// Audit #3: Commits preserved on another branch after reset, or commits with old CommitDate
// (>30 days ago) still present on a branch, must NEVER be superseded.
func TestV035_BranchRetainedAndOldDatedCommitsNeverSuperseded(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	clientSt, clientCfg := setupClientStore(t, httpSrv.URL)

	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "git@gitlab.internal:team/branch-keep.git")
	_ = os.WriteFile(filepath.Join(repo, "init.c"), []byte("int base = 0;\n"), 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "base")

	// 1. Commit A with AI, preserve it on branch `backup-a`, reset `main` back 1 commit, and commit unrelated `other.c`.
	simulateQoderEdit(t, clientSt, clientCfg, repo, "feature_a.c", "int ai_feature_a(void) { return 42; }\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "commit A")
	shaA := runGit(t, repo, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "branch", "backup-a", shaA)
	runGit(t, repo, "reset", "--hard", "HEAD~1")

	_ = os.WriteFile(filepath.Join(repo, "unrelated_b.c"), []byte("int human_b(void) { return 7; }\n"), 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "commit B")
	shaB := runGit(t, repo, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
		t.Fatal(err)
	}

	// 2. Also create a branch commit whose git CommitDate is from 2020 (>14/30 days old) but recorded in client DB today.
	runGit(t, repo, "checkout", "-b", "old-dated-branch")
	simulateQoderEdit(t, clientSt, clientCfg, repo, "legacy.c", "int old_dated_ai(void) { return 99; }\n")
	runGit(t, repo, "add", ".")
	cmd := exec.Command("git", "commit", "-m", "old dated commit")
	cmd.Dir = repo
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Alice",
		"GIT_AUTHOR_EMAIL=alice@company.internal",
		"GIT_COMMITTER_NAME=Alice",
		"GIT_COMMITTER_EMAIL=alice@company.internal",
		"GIT_AUTHOR_DATE=2020-01-01T00:00:00Z",
		"GIT_COMMITTER_DATE=2020-01-01T00:00:00Z",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commit old-dated: %v\n%s", err, out)
	}
	shaOld := runGit(t, repo, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "checkout", "main")

	for i := 0; i < 2; i++ {
		if _, failed, err := uploader.Flush(clientSt, clientCfg); err != nil || failed != 0 {
			t.Fatalf("flush %d: failed=%d err=%v", i, failed, err)
		}
	}

	for name, sha := range map[string]string{"A (kept on backup-a)": shaA, "B (new on main)": shaB, "OldDated (2020 commit date)": shaOld} {
		rec, err := srvStore.GetCommit(sha)
		if err != nil || rec == nil || rec.Status != "active" {
			t.Fatalf("expected %s (%s) to stay active, got %+v err=%v", name, sha, rec, err)
		}
	}
	recB, _ := srvStore.GetCommit(shaB)
	if len(recB.RewrittenFrom) != 0 {
		t.Fatalf("unrelated commit B should not claim RewrittenFrom=%v", recB.RewrittenFrom)
	}
}

// Audit #4: GitLab Squash webhook arriving BEFORE client uploads the source commit
// must automatically re-reconcile and recover AI attribution + author when the client uploads later.
func TestV035_GitLabSquashArrivesBeforeClientUpload(t *testing.T) {
	srvStore, _ := setupServer(t)
	h := api.New(srvStore, api.ServerConfig{})

	const aiLine = "int squash_late_ai_value = 2026;"
	mrPayload, _ := json.Marshal(map[string]any{
		"object_kind": "merge_request",
		"project": map[string]any{
			"path_with_namespace": "team/demo",
			"default_branch":      "main",
		},
		"user": map[string]any{"email": "merger-bot@company.internal"},
		"object_attributes": map[string]any{
			"iid":               42,
			"state":             "merged",
			"target_branch":     "main",
			"squash_commit_sha": "squash-sha-001",
		},
		"source_commit_shas": []string{"source-sha-001"},
		"merge_unified_diff": "diff --git a/main.c b/main.c\n--- /dev/null\n+++ b/main.c\n@@ -0,0 +1 @@\n+" + aiLine + "\n",
	})

	// 1. GitLab MR Squash webhook arrives FIRST (before client uploads source-sha-001).
	requestAPI(t, h, "POST", "webhooks/gitlab", "", string(mrPayload), 200)
	early, err := srvStore.GetCommit("squash-sha-001")
	if err != nil || early == nil || early.AIPureLines != 0 || early.HumanPureLines != 1 {
		t.Fatalf("expected initial unresolved squash commit (0 AI, 1 human), got %+v err=%v", early, err)
	}

	// 2. Client uploads source-sha-001 LATER (no second GitLab webhook sent!).
	srcReport := model.CommitReport{
		RepoName:       "team/demo",
		CommitSHA:      "source-sha-001",
		AuthorName:     "Dev User",
		AuthorEmail:    "dev.user@company.internal",
		EmployeeID:     "dev.user",
		TotalAdded:     1,
		AIPureLines:    1,
		AgentPureLines: 1,
		Lines: []model.LineAttribution{{
			FilePath:    "main.c",
			LineNumber:  1,
			Fingerprint: attribution.Fingerprint(attribution.NormalizeLine(aiLine)),
			Normalized:  attribution.NormalizeLine(aiLine),
			Category:    model.CategoryAIPure,
			Source:      model.SourceAgent,
			ToolName:    "Edit",
		}},
	}
	b, _ := json.Marshal(srcReport)
	requestAPI(t, h, "POST", "commits", "", string(b), 200)

	// 3. Squash commit must now carry 1 AI line, 0 human lines, and Dev User's authorship!
	// Even if GitLab retries the same webhook later, attribution and authorship stay intact.
	for attempt := 0; attempt < 2; attempt++ {
		if attempt == 1 {
			requestAPI(t, h, "POST", "webhooks/gitlab", "", string(mrPayload), 200)
		}
		after, err := srvStore.GetCommit("squash-sha-001")
		if err != nil || after == nil {
			t.Fatalf("get squash after late upload (attempt %d): %v", attempt, err)
		}
		if after.AIPureLines != 1 || after.HumanPureLines != 0 || after.AuthorEmail != "dev.user@company.internal" || after.EmployeeID != "dev.user" {
			t.Fatalf("late squash reconciliation failed (attempt %d): %+v", attempt, after)
		}
	}
	ov, err := srvStore.QueryOverview(serverstore.StatsFilter{})
	if err != nil || ov.CommitCount != 1 || ov.AIPureLines != 1 || ov.HumanPureLines != 0 {
		t.Fatalf("unexpected overview after late squash reconciliation: %+v err=%v", ov, err)
	}
}

// Audit #5: Consecutive IDE completions where the second completion inserts lines ABOVE the first
// must shift the first completion's snapshot line numbers instead of overwriting it.
func TestV035_ConsecutiveUpwardIDECompletionsKeepAllAILines(t *testing.T) {
	for _, withExplicitDelta := range []bool{true, false} {
		name := "explicit_line_delta"
		if !withExplicitDelta {
			name = "disk_fallback_without_delta"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			const line1 = "calculateOriginalResult();"
			const above1 = "int new_line_above = 1;"
			const above2 = "int another_insert = 2;"
			absPath := filepath.Join(f.dir, "a.c")

			// First AI completion at line 1.
			f.write("a.c", line1+"\n")
			ev1, _ := json.Marshal([]model.CompletionEvent{{
				FilePath:  absPath,
				StartLine: 1,
				EndLine:   1,
				Text:      line1,
				Source:    "completion",
			}})
			if err := hook.HandleRecordCompletion(f.st, f.cfg, bytes.NewReader(ev1)); err != nil {
				t.Fatal(err)
			}

			// Second AI completion inserts 2 lines ABOVE line 1 (lines 1..2), pushing line1 to line 3.
			f.write("a.c", above1+"\n"+above2+"\n"+line1+"\n")
			ev := model.CompletionEvent{
				FilePath:  absPath,
				StartLine: 1,
				EndLine:   2,
				Text:      above1 + "\n" + above2,
				Source:    "completion",
			}
			if withExplicitDelta {
				ev.ShiftFromLine = 1
				ev.LineDelta = 2
			}
			ev2, _ := json.Marshal([]model.CompletionEvent{ev})
			if err := hook.HandleRecordCompletion(f.st, f.cfg, bytes.NewReader(ev2)); err != nil {
				t.Fatal(err)
			}

			f.commit(model.CategoryAIPure, model.CategoryAIPure, model.CategoryAIPure)
		})
	}
}

// Audit #7: Partial commit after `git rm --cached <ai_file>` (leaving the AI file untracked on disk)
// must NOT prematurely purge the untracked AI file's snapshots.
func TestV035_PartialCommitPreservesUntrackedAISnapshot(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	clientSt, clientCfg := setupClientStore(t, httpSrv.URL)

	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "git@gitlab.internal:team/partial.git")
	_ = os.WriteFile(filepath.Join(repo, "obsolete.c"), []byte("int old_code = 1;\n"), 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "init")

	// AI creates `ai_new.c`. Employee stages it, then unstages it (`git rm --cached`) to commit `obsolete.c` removal first.
	simulateQoderEdit(t, clientSt, clientCfg, repo, "ai_new.c", "int kept_untracked_ai(void) {\n    return 88;\n}\n")
	runGit(t, repo, "add", "ai_new.c")
	runGit(t, repo, "rm", "--cached", "ai_new.c")
	runGit(t, repo, "rm", "obsolete.c")
	runGit(t, repo, "commit", "-m", "remove obsolete file first")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
		t.Fatal(err)
	}

	// Now commit `ai_new.c` — its AI snapshots must still be alive!
	runGit(t, repo, "add", "ai_new.c")
	runGit(t, repo, "commit", "-m", "add ai_new.c")
	shaAI := runGit(t, repo, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
		t.Fatal(err)
	}
	if _, failed, err := uploader.Flush(clientSt, clientCfg); err != nil || failed != 0 {
		t.Fatalf("flush: failed=%d err=%v", failed, err)
	}

	rec, err := srvStore.GetCommit(shaAI)
	if err != nil || rec == nil || rec.AIPureLines != 3 || rec.HumanPureLines != 0 {
		t.Fatalf("expected all 3 lines of ai_new.c to stay AI_PURE, got %+v err=%v", rec, err)
	}
}

// Audit #8: If post-rewrite fails to inspect a new commit SHA, it must NOT mark the old commit superseded.
func TestV035_PostRewriteFailurePreservesOldCommit(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	clientSt, clientCfg := setupClientStore(t, httpSrv.URL)

	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "remote", "add", "origin", "git@gitlab.internal:team/rewrite-safe.git")
	_ = os.WriteFile(filepath.Join(repo, "base.c"), []byte("int x = 0;\n"), 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "base")

	simulateQoderEdit(t, clientSt, clientCfg, repo, "base.c", "int x = 0;\nint ai_line = 1;\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "ai commit")
	oldSHA := runGit(t, repo, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(clientSt, clientCfg, repo); err != nil {
		t.Fatal(err)
	}
	if _, _, err := uploader.Flush(clientSt, clientCfg); err != nil {
		t.Fatal(err)
	}

	// Simulate post-rewrite receiving an unreadable/missing newSHA.
	mapping := oldSHA + " deadbeefdeadbeefdeadbeefdeadbeefdeadbeef\n"
	if err := hook.HandlePostRewrite(clientSt, clientCfg, repo, "rebase", strings.NewReader(mapping)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := uploader.Flush(clientSt, clientCfg); err != nil {
		t.Fatal(err)
	}

	rec, err := srvStore.GetCommit(oldSHA)
	if err != nil || rec == nil || rec.Status != "active" || rec.AIPureLines != 1 {
		t.Fatalf("old commit should remain active when new commit fails inspection, got %+v err=%v", rec, err)
	}
}

// Audit #9, #10, #11, #12, #14:
// - Separate AdminToken vs client APIToken (#9)
// - >8MB CommitReport auto-slimming so offline queue never blocks (#10)
// - GitLab Push >20 commits fetched via /repository/compare (#11)
// - Qoder settings.json sibling hooks inside same matcher group preserved on Install/Uninstall (#12)
// - CSV formula cell sanitization (#14)
func TestV035_AdminToken_LargePayload_GitLabCompare_SiblingHooks_CSVSanitize(t *testing.T) {
	// #11 Mock GitLab API server for >20 push commits
	var compareCalls int
	gitlabMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/repository/compare") {
			compareCalls++
			commits := make([]map[string]string, 25)
			for i := 0; i < 25; i++ {
				commits[i] = map[string]string{"id": fmt.Sprintf("push-sha-%02d", i)}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"commits": commits})
			return
		}
		w.WriteHeader(404)
	}))
	defer gitlabMock.Close()

	srvStore, _ := setupServer(t)
	srvCfg := api.ServerConfig{
		APIToken:     "test-upload-token",
		AdminToken:   "super-admin-only",
		GitLabSecret: "wh-secret",
		GitLabURL:    gitlabMock.URL,
		GitLabToken:  "glpat-mock",
	}
	handler := api.New(srvStore, srvCfg)
	httpSrv := httptest.NewServer(handler)
	defer httpSrv.Close()

	// #9: Client APIToken can upload commits (200) and dashboard reads are passwordless (200),
	// but client APIToken CANNOT supersede commits (401); AdminToken CAN supersede (200).
	r1 := model.CommitReport{
		RepoName:      "team/sec",
		CommitSHA:     "sec-sha-1",
		CommitMessage: "=CMD|' /C calc'!A0",
		AuthorName:    "@SUM(A1:A2)",
		AuthorEmail:   "alice@company.internal",
		EmployeeID:    "+alice",
		TotalAdded:    2,
		AIPureLines:   2,
	}
	b1, _ := json.Marshal(r1)
	requestAPI(t, handler, "POST", "commits", "test-upload-token", string(b1), 200)
	requestAPI(t, handler, "GET", "stats/overview", "", "", 200)
	requestAPI(t, handler, "POST", "stats/commits/sec-sha-1/supersede", "test-upload-token", `{"reason":"try"}`, 401)
	requestAPI(t, handler, "POST", "stats/commits/sec-sha-1/supersede", "super-admin-only", `{"reason":"approved"}`, 200)

	// Re-insert active commit with formula-like text to test #14 CSV formula sanitization.
	r2 := r1
	r2.CommitSHA = "sec-sha-2"
	b2, _ := json.Marshal(r2)
	requestAPI(t, handler, "POST", "commits", "test-upload-token", string(b2), 200)
	csvText := requestAPI(t, handler, "GET", "stats/export.csv", "", "", 200)
	rows, err := csv.NewReader(strings.NewReader(csvText)).ReadAll()
	if err != nil || len(rows) != 2 {
		t.Fatalf("csv parse failed: rows=%d err=%v", len(rows), err)
	}
	// Columns: 3=AuthorName ("@SUM(A1:A2)"), 5=EmployeeID ("+alice"), 18=CommitMessage ("=CMD|' /C calc'!A0")
	if rows[1][3] != "'@SUM(A1:A2)" || rows[1][5] != "'+alice" || rows[1][len(rows[1])-1] != "'=CMD|' /C calc'!A0" {
		t.Fatalf("CSV formula cells were not sanitized: %+v", rows[1])
	}

	// #10: >8MB CommitReport auto-slims line details and uploads cleanly without clogging queue.
	clientSt, clientCfg := setupClientStore(t, httpSrv.URL)
	clientCfg.APIToken = "test-upload-token"
	bigLine := strings.Repeat("x", 1024)
	hugeLines := make([]model.LineAttribution, 9500) // > 9.5 MB JSON
	for i := range hugeLines {
		hugeLines[i] = model.LineAttribution{
			FilePath:    "huge_generated.c",
			LineNumber:  i + 1,
			Fingerprint: "fp",
			Normalized:  bigLine,
			Category:    model.CategoryAIPure,
			Source:      model.SourceAgent,
		}
	}
	hugeReport := model.CommitReport{
		RepoName:       "team/sec",
		CommitSHA:      "huge-sha-9mb",
		AuthorEmail:    "alice@company.internal",
		EmployeeID:     "alice",
		TotalAdded:     len(hugeLines),
		AIPureLines:    len(hugeLines),
		AgentPureLines: len(hugeLines),
		Files:          []model.FileStat{{FilePath: "huge_generated.c", TotalAdded: len(hugeLines), AIPureLines: len(hugeLines)}},
		Lines:          hugeLines,
	}
	if err := clientSt.EnqueueUpload("/api/v1/commits", hugeReport); err != nil {
		t.Fatal(err)
	}
	sent, failed, err := uploader.Flush(clientSt, clientCfg)
	if err != nil || sent != 1 || failed != 0 {
		t.Fatalf("huge upload failed: sent=%d failed=%d err=%v", sent, failed, err)
	}
	hugeSaved, err := srvStore.GetCommit("huge-sha-9mb")
	if err != nil || hugeSaved == nil || hugeSaved.AIPureLines != len(hugeLines) {
		t.Fatalf("huge commit totals lost: %+v err=%v", hugeSaved, err)
	}

	// #11: GitLab Push with total_commits_count=25 (>20 inline commits) fetches all 25 via Compare API.
	for i := 0; i < 25; i++ {
		if _, err := reconcile.IngestCommit(srvStore, reportFor(fmt.Sprintf("push-sha-%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	inline20 := make([]map[string]string, 20)
	for i := 0; i < 20; i++ {
		inline20[i] = map[string]string{"id": fmt.Sprintf("push-sha-%02d", i)}
	}
	pushBody, _ := json.Marshal(map[string]any{
		"object_kind":         "push",
		"ref":                 "refs/heads/main",
		"before":              "0000000000000000000000000000000000000001",
		"after":               "0000000000000000000000000000000000000025",
		"total_commits_count": 25,
		"project": map[string]any{
			"id":                  101,
			"path_with_namespace": "team/demo",
			"default_branch":      "main",
		},
		"commits": inline20,
	})
	whReq := httptest.NewRequest("POST", "/api/v1/webhooks/gitlab", bytes.NewReader(pushBody))
	whReq.Header.Set("X-Gitlab-Token", "wh-secret")
	whRec := httptest.NewRecorder()
	handler.ServeHTTP(whRec, whReq)
	if whRec.Code != 200 {
		t.Fatalf("webhooks/gitlab: got %d want 200: %s", whRec.Code, whRec.Body.String())
	}
	if compareCalls != 1 {
		t.Fatalf("expected 1 GitLab compare call, got %d", compareCalls)
	}
	for _, idx := range []int{0, 19, 20, 24} {
		sha := fmt.Sprintf("push-sha-%02d", idx)
		rec, err := srvStore.GetCommit(sha)
		if err != nil || rec == nil || !rec.MergedToMain {
			t.Fatalf("commit %s should be marked MergedToMain via compare API: %+v err=%v", sha, rec, err)
		}
	}

	// #12: Qoder settings.json sibling hooks inside the same matcher group must survive Install & Uninstall.
	tmpHome := t.TempDir()
	qoderDir := filepath.Join(tmpHome, ".qoder-cn")
	_ = os.MkdirAll(qoderDir, 0o755)
	settingsPath := filepath.Join(qoderDir, "settings.json")
	initialSettings := `{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "",
        "hooks": [
          {"type": "command", "command": "/usr/local/bin/company-security-audit pre"},
          {"type": "command", "command": "/old/path/qoder-codecount hook pre-tool"}
        ]
      }
    ]
  }
}`
	if err := os.WriteFile(settingsPath, []byte(initialSettings), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)
	t.Setenv("QODER_CONFIG_DIR", qoderDir)
	t.Setenv("QODERCN_CONFIG_DIR", filepath.Join(tmpHome, ".qoder-cn-cli"))
	t.Setenv("QODER_CODECOUNT_HOME", filepath.Join(tmpHome, ".qoder-codecount"))

	if err := installer.Install(installer.InstallOptions{SkipGit: true}); err != nil {
		t.Fatalf("Install(SkipGit): %v", err)
	}
	afterInstall, _ := os.ReadFile(settingsPath)
	if !strings.Contains(string(afterInstall), "/usr/local/bin/company-security-audit pre") ||
		strings.Contains(string(afterInstall), "/old/path/qoder-codecount") {
		t.Fatalf("Install failed to preserve sibling hook or remove stale codecount hook:\n%s", afterInstall)
	}

	if err := installer.Uninstall(); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	afterUninstall, _ := os.ReadFile(settingsPath)
	if !strings.Contains(string(afterUninstall), "/usr/local/bin/company-security-audit pre") ||
		strings.Contains(string(afterUninstall), "qoder-codecount") {
		t.Fatalf("Uninstall removed sibling hook or left codecount hook behind:\n%s", afterUninstall)
	}
}
