package tests

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	clientcfg "qoder-codecount/internal/client/config"
	"qoder-codecount/internal/client/hook"
	clientstore "qoder-codecount/internal/client/store"
	"qoder-codecount/internal/client/uploader"
	"qoder-codecount/internal/server/api"
	serverstore "qoder-codecount/internal/server/store"
	"qoder-codecount/pkg/model"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Alice",
		"GIT_AUTHOR_EMAIL=alice@company.internal",
		"GIT_COMMITTER_NAME=Alice",
		"GIT_COMMITTER_EMAIL=alice@company.internal",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func setupServer(t *testing.T) (*serverstore.Store, *httptest.Server) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "server.db")
	st, err := serverstore.Open(dbPath)
	if err != nil {
		t.Fatalf("open server store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := httptest.NewServer(api.New(st, api.ServerConfig{}))
	t.Cleanup(srv.Close)
	return st, srv
}

func setupClientStore(t *testing.T, serverURL string) (*clientstore.Store, clientcfg.Config) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "client.db")
	st, err := clientstore.Open(dbPath)
	if err != nil {
		t.Fatalf("open client store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := clientcfg.DefaultConfig()
	cfg.ServerURL = serverURL
	return st, cfg
}

func simulateQoderEdit(t *testing.T, st *clientstore.Store, cfg clientcfg.Config, repoDir, relFile, newContent string) {
	t.Helper()
	absFile := filepath.Join(repoDir, relFile)
	payload, _ := json.Marshal(map[string]any{
		"tool_name":  "Edit",
		"cwd":        repoDir,
		"session_id": "sess-1",
		"model":      "qoder-coder-v1",
		"tool_input": map[string]any{"file_path": absFile},
	})
	if err := hook.HandlePreTool(st, cfg, bytes.NewReader(payload)); err != nil {
		t.Fatalf("pre-tool: %v", err)
	}
	if err := os.WriteFile(absFile, []byte(newContent), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := hook.HandlePostTool(st, cfg, bytes.NewReader(payload)); err != nil {
		t.Fatalf("post-tool: %v", err)
	}
}

func TestE2E_NormalCommit_Amend_Rebase_CrossMachineCherryPick_GitLabSquash(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	aliceStore, aliceCfg := setupClientStore(t, httpSrv.URL)

	// Initialize a real Git repo
	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", "git@gitlab.internal:platform/demo.git")

	// Base commit (pure human)
	baseFile := filepath.Join(repoDir, "app.go")
	_ = os.WriteFile(baseFile, []byte("package main\n\nfunc base() {}\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init base")

	// ============================================================
	// 1. Normal commit: Agent (3 lines) -> Human edits 1 of them + adds 2 manual lines + Tab Completion (1 line)
	// ============================================================
	agentContent := `package main

func base() {}

func aiHelper(x int) int {
	val := x * 2
	return val + 1
}
`
	simulateQoderEdit(t, aliceStore, aliceCfg, repoDir, "app.go", agentContent)

	// Simulate IDE Tab completion (clear agent active window by using a different file `comp.go`)
	compFile := filepath.Join(repoDir, "comp.go")
	_ = os.WriteFile(compFile, []byte("package main\nfunc tabComplete() string { return \"ok\" }\n"), 0o644)
	compJSON, _ := json.Marshal(model.CompletionEvent{
		FilePath:  compFile,
		StartLine: 2,
		EndLine:   2,
		Text:      `func tabComplete() string { return "ok" }`,
	})
	if err := hook.HandleRecordCompletion(aliceStore, aliceCfg, bytes.NewReader(compJSON)); err != nil {
		t.Fatalf("record completion: %v", err)
	}

	// Human modifies 1 AI line (`val := x * 2` -> `val := x * 2 + 10`) and adds 1 pure human line
	editedContent := `package main

func base() {}

func aiHelper(x int) int {
	val := x * 2 + 10
	return val + 1
}
// human comment line
`
	_ = os.WriteFile(baseFile, []byte(editedContent), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: add aiHelper and tabComplete")
	sha1 := runGit(t, repoDir, "rev-parse", "HEAD")

	if err := hook.HandlePostCommit(aliceStore, aliceCfg, repoDir); err != nil {
		t.Fatalf("post-commit sha1: %v", err)
	}
	if _, failed, err := uploader.Flush(aliceStore, aliceCfg); err != nil || failed != 0 {
		t.Fatalf("flush sha1 failed=%d err=%v", failed, err)
	}

	// Verify commit 1 on server:
	// app.go added 5 non-blank lines: `func aiHelper...` (ai_pure), `val := x * 2 + 10` (ai_modified), `return val + 1` (ai_pure), `}` (ai_pure), `// human comment line` (human_pure)
	// comp.go added 2 non-blank lines: `package main` (human_pure), `func tabComplete...` (ai_pure completion)
	// Total = 7: ai_pure = 4 (agent=3, comp=1), ai_modified = 1 (agent=1), human_pure = 2
	c1, err := srvStore.GetCommit(sha1)
	if err != nil || c1 == nil {
		t.Fatalf("expected sha1 on server, got %v, %v", c1, err)
	}
	if c1.TotalAdded != 7 || c1.AIPureLines != 4 || c1.AIModifiedLines != 1 || c1.HumanPureLines != 2 {
		t.Fatalf("unexpected sha1 stats: total=%d ai_pure=%d ai_mod=%d human=%d",
			c1.TotalAdded, c1.AIPureLines, c1.AIModifiedLines, c1.HumanPureLines)
	}
	if c1.AgentPureLines != 3 || c1.CompletionPureLines != 1 {
		t.Fatalf("unexpected source split: agent_pure=%d comp_pure=%d", c1.AgentPureLines, c1.CompletionPureLines)
	}

	// Verify GET /api/v1/stats/commits/{sha} returns file-level and line-level details
	detailResp, err := http.Get(httpSrv.URL + "/api/v1/stats/commits/" + sha1)
	if err != nil || detailResp.StatusCode != 200 {
		t.Fatalf("GET commit detail failed: err=%v resp=%v", err, detailResp)
	}
	var detail model.CommitReport
	if err := json.NewDecoder(detailResp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode commit detail: %v", err)
	}
	_ = detailResp.Body.Close()
	if len(detail.Files) != 2 || len(detail.Lines) != 7 {
		t.Fatalf("expected 2 files and 7 lines in detail API, got files=%d lines=%d", len(detail.Files), len(detail.Lines))
	}

	// ============================================================
	// 2. git commit --amend: add 1 more human line, ensure old SHA is superseded & NOT double-counted!
	// ============================================================
	_ = os.WriteFile(baseFile, []byte(editedContent+"// amended human line\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "--amend", "--no-edit")
	sha1Amended := runGit(t, repoDir, "rev-parse", "HEAD")

	// Git invokes post-rewrite with `<old-sha> <new-sha>` on stdin
	if err := hook.HandlePostRewrite(aliceStore, aliceCfg, repoDir, "amend", strings.NewReader(sha1+" "+sha1Amended+"\n")); err != nil {
		t.Fatalf("post-rewrite amend: %v", err)
	}
	if _, failed, err := uploader.Flush(aliceStore, aliceCfg); err != nil || failed != 0 {
		t.Fatalf("flush amend failed=%d err=%v", failed, err)
	}

	// Old SHA must be superseded; overview must reflect ONLY sha1Amended (8 total: 4 ai_pure, 1 ai_mod, 3 human)
	oldRec, _ := srvStore.GetCommit(sha1)
	if oldRec.Status != model.StatusSuperseded {
		t.Fatalf("expected old sha1 to be superseded, got %s", oldRec.Status)
	}
	ov, err := srvStore.QueryOverview(serverstore.StatsFilter{})
	if err != nil {
		t.Fatalf("overview after amend: %v", err)
	}
	if ov.CommitCount != 1 || ov.TotalAdded != 8 || ov.AIPureLines != 4 || ov.AIModifiedLines != 1 || ov.HumanPureLines != 3 {
		t.Fatalf("unexpected overview after amend: %+v", ov)
	}

	// ============================================================
	// 3. Cross-machine git cherry-pick: Bob (empty local DB!) cherry-picks Alice's commit onto `release`
	// ============================================================
	runGit(t, repoDir, "checkout", "-b", "release", "HEAD~1")
	bobStore, bobCfg := setupClientStore(t, httpSrv.URL) // Brand-new empty DB, no AI snapshots!

	// Simulate cherry-pick with prepare-commit-msg capturing CHERRY_PICK_HEAD before commit finishes
	runGit(t, repoDir, "cherry-pick", "--no-commit", sha1Amended)
	// Write CHERRY_PICK_HEAD as real `git cherry-pick` does during prepare-commit-msg
	gitDir := runGit(t, repoDir, "rev-parse", "--absolute-git-dir")
	_ = os.WriteFile(filepath.Join(gitDir, "CHERRY_PICK_HEAD"), []byte(sha1Amended+"\n"), 0o644)
	if err := hook.HandlePrepareCommitMsg(bobStore, repoDir); err != nil {
		t.Fatalf("prepare-commit-msg: %v", err)
	}
	_ = os.Remove(filepath.Join(gitDir, "CHERRY_PICK_HEAD"))
	runGit(t, repoDir, "commit", "-m", "cherry-pick: add aiHelper")
	cpSHA := runGit(t, repoDir, "rev-parse", "HEAD")

	if err := hook.HandlePostCommit(bobStore, bobCfg, repoDir); err != nil {
		t.Fatalf("post-commit cherry-pick: %v", err)
	}
	if _, failed, err := uploader.Flush(bobStore, bobCfg); err != nil || failed != 0 {
		t.Fatalf("flush cherry-pick failed=%d err=%v", failed, err)
	}

	// Server MUST have inherited Alice's AI attribution for Bob's cherry-picked commit!
	cpRec, _ := srvStore.GetCommit(cpSHA)
	if cpRec == nil {
		t.Fatalf("cherry-picked commit missing on server")
	}
	if cpRec.AIPureLines != 4 || cpRec.AIModifiedLines != 1 || cpRec.HumanPureLines != 3 {
		t.Fatalf("cross-machine cherry-pick failed to inherit AI stats: %+v", cpRec)
	}
	if !strings.HasPrefix(cpRec.ReconcileNote, "inherited_cherry_pick:") {
		t.Fatalf("expected inherited_cherry_pick reconcile note, got %q", cpRec.ReconcileNote)
	}

	// ============================================================
	// 4. GitLab Web Squash & Merge Webhook
	// ============================================================
	squashSHA := "deadbeef1234567890abcdef1234567890abcdef"
	mrPayload := map[string]any{
		"object_kind": "merge_request",
		"project": map[string]any{
			"id":                  42,
			"path_with_namespace": "platform/demo",
			"default_branch":      "main",
		},
		"user": map[string]any{
			"name":  "Alice",
			"email": "alice@company.internal",
		},
		"object_attributes": map[string]any{
			"iid":              7,
			"title":            "Merge feat/aiHelper",
			"state":            "merged",
			"action":           "merge",
			"target_branch":    "main",
			"squash":           true,
			"merge_commit_sha": squashSHA,
		},
		"source_commit_shas": []string{sha1Amended, cpSHA},
	}
	body, _ := json.Marshal(mrPayload)
	resp, err := http.Post(httpSrv.URL+"/api/v1/webhooks/gitlab", "application/json", bytes.NewReader(body))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("gitlab webhook failed: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	// Both source commits should be superseded and replaced by squashSHA with merged_to_main=true!
	sqRec, _ := srvStore.GetCommit(squashSHA)
	if sqRec == nil || !sqRec.MergedToMain {
		t.Fatalf("expected squashed commit with merged_to_main=true, got %+v", sqRec)
	}
	if sqRec.AIPureLines != 8 || sqRec.AIModifiedLines != 2 || sqRec.HumanPureLines != 6 {
		t.Fatalf("unexpected squashed totals: ai_pure=%d ai_mod=%d human=%d",
			sqRec.AIPureLines, sqRec.AIModifiedLines, sqRec.HumanPureLines)
	}
	ovMerged, _ := srvStore.QueryOverview(serverstore.StatsFilter{MergedOnly: true})
	if ovMerged.CommitCount != 1 || ovMerged.TotalAdded != 16 {
		t.Fatalf("unexpected merged_only overview: %+v", ovMerged)
	}
}

func TestE2E_GitRebase(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	aliceStore, aliceCfg := setupClientStore(t, httpSrv.URL)

	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", "git@gitlab.internal:platform/rebase-demo.git")

	_ = os.WriteFile(filepath.Join(repoDir, "base.go"), []byte("package main\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init")

	// Feature branch with 2 AI commits
	runGit(t, repoDir, "checkout", "-b", "feat/ai")
	simulateQoderEdit(t, aliceStore, aliceCfg, repoDir, "f1.go", "package main\nfunc f1() int { return 1 }\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: f1")
	oldSHA1 := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)

	simulateQoderEdit(t, aliceStore, aliceCfg, repoDir, "f2.go", "package main\nfunc f2() int { return 2 }\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: f2")
	oldSHA2 := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)
	_, _, _ = uploader.Flush(aliceStore, aliceCfg)

	// Advance main so rebase creates brand-new SHAs
	runGit(t, repoDir, "checkout", "main")
	_ = os.WriteFile(filepath.Join(repoDir, "main_update.go"), []byte("package main\n// main update\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "chore: main update")

	// Rebase feat/ai onto main
	runGit(t, repoDir, "checkout", "feat/ai")
	runGit(t, repoDir, "rebase", "main")
	newSHA2 := runGit(t, repoDir, "rev-parse", "HEAD")
	newSHA1 := runGit(t, repoDir, "rev-parse", "HEAD~1")

	// Simulate Git's post-rewrite hook stdin for rebase
	stdin := oldSHA1 + " " + newSHA1 + "\n" + oldSHA2 + " " + newSHA2 + "\n"
	if err := hook.HandlePostRewrite(aliceStore, aliceCfg, repoDir, "rebase", strings.NewReader(stdin)); err != nil {
		t.Fatalf("post-rewrite rebase: %v", err)
	}
	if _, failed, err := uploader.Flush(aliceStore, aliceCfg); err != nil || failed != 0 {
		t.Fatalf("flush rebase failed=%d err=%v", failed, err)
	}

	// Verify old SHAs are superseded and active totals equal ONLY the 2 rebased commits (4 AI pure lines total)
	ov, err := srvStore.QueryOverview(serverstore.StatsFilter{})
	if err != nil {
		t.Fatalf("overview after rebase: %v", err)
	}
	if ov.CommitCount != 2 || ov.TotalAdded != 4 || ov.AIPureLines != 4 || ov.HumanPureLines != 0 {
		t.Fatalf("unexpected overview after rebase: %+v", ov)
	}
}

func TestE2E_GitResetSoftSquash(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	aliceStore, aliceCfg := setupClientStore(t, httpSrv.URL)

	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", "git@gitlab.internal:platform/reset-demo.git")

	_ = os.WriteFile(filepath.Join(repoDir, "base.go"), []byte("package main\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init")

	// Commit 1: Agent writes 2 lines
	simulateQoderEdit(t, aliceStore, aliceCfg, repoDir, "a.go", "package main\nfunc a() int { return 1 }\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: part 1")
	sha1 := runGit(t, repoDir, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(aliceStore, aliceCfg, repoDir); err != nil {
		t.Fatalf("post-commit sha1: %v", err)
	}

	// Commit 2: Agent writes 2 lines + Human adds 1 line
	simulateQoderEdit(t, aliceStore, aliceCfg, repoDir, "b.go", "package main\nfunc b() int { return 2 }\n")
	_ = os.WriteFile(filepath.Join(repoDir, "b.go"), []byte("package main\nfunc b() int { return 2 }\n// human line in commit 2\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: part 2")
	sha2 := runGit(t, repoDir, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(aliceStore, aliceCfg, repoDir); err != nil {
		t.Fatalf("post-commit sha2: %v", err)
	}
	if _, failed, err := uploader.Flush(aliceStore, aliceCfg); err != nil || failed != 0 {
		t.Fatalf("flush before reset failed=%d err=%v", failed, err)
	}

	// Now developer runs `git reset --soft HEAD~2`, adds 1 more human line, and commits as 1 squashed commit
	runGit(t, repoDir, "reset", "--soft", "HEAD~2")
	_ = os.WriteFile(filepath.Join(repoDir, "b.go"), []byte("package main\nfunc b() int { return 2 }\n// human line in commit 2\n// extra human line after reset\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: squashed a and b")
	shaSquashed := runGit(t, repoDir, "rev-parse", "HEAD")

	if err := hook.HandlePostCommit(aliceStore, aliceCfg, repoDir); err != nil {
		t.Fatalf("post-commit after reset --soft: %v", err)
	}
	if _, failed, err := uploader.Flush(aliceStore, aliceCfg); err != nil || failed != 0 {
		t.Fatalf("flush after reset --soft failed=%d err=%v", failed, err)
	}

	// Both old commits must be superseded
	r1, _ := srvStore.GetCommit(sha1)
	r2, _ := srvStore.GetCommit(sha2)
	if r1.Status != model.StatusSuperseded || r2.Status != model.StatusSuperseded {
		t.Fatalf("expected sha1 and sha2 superseded, got r1=%s r2=%s", r1.Status, r2.Status)
	}

	// New squashed commit must inherit all 4 AI pure lines + count 2 human lines = 6 total
	rSq, _ := srvStore.GetCommit(shaSquashed)
	if rSq == nil || rSq.Status != model.StatusActive {
		t.Fatalf("expected active squashed commit, got %+v", rSq)
	}
	if rSq.TotalAdded != 6 || rSq.AIPureLines != 4 || rSq.HumanPureLines != 2 {
		t.Fatalf("unexpected squashed commit stats: total=%d ai_pure=%d human=%d",
			rSq.TotalAdded, rSq.AIPureLines, rSq.HumanPureLines)
	}

	// Server overview must NOT double count old commits
	ov, err := srvStore.QueryOverview(serverstore.StatsFilter{})
	if err != nil {
		t.Fatalf("overview after reset --soft: %v", err)
	}
	if ov.CommitCount != 1 || ov.TotalAdded != 6 || ov.AIPureLines != 4 || ov.HumanPureLines != 2 {
		t.Fatalf("unexpected overview after reset --soft: %+v", ov)
	}
}

func TestE2E_OrphanedCommitAutoRollback_And_ManualSupersede(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	aliceStore, aliceCfg := setupClientStore(t, httpSrv.URL)

	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", "git@gitlab.internal:platform/orphan-demo.git")

	_ = os.WriteFile(filepath.Join(repoDir, "base.go"), []byte("package main\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init")
	baseSHA := runGit(t, repoDir, "rev-parse", "HEAD")

	// Feature branch A has an AI commit
	runGit(t, repoDir, "checkout", "-b", "feat/src")
	simulateQoderEdit(t, aliceStore, aliceCfg, repoDir, "feat.go", "package main\nfunc feat() int { return 42 }\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: ai code")
	srcSHA := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)
	_, _, _ = uploader.Flush(aliceStore, aliceCfg)

	// Switch to main: cherry-pick feat/src, accidentally add a huge wrong file, and commit -> badSHA
	runGit(t, repoDir, "checkout", "main")
	runGit(t, repoDir, "cherry-pick", "--no-commit", srcSHA)
	gitDir := runGit(t, repoDir, "rev-parse", "--absolute-git-dir")
	_ = os.WriteFile(filepath.Join(gitDir, "CHERRY_PICK_HEAD"), []byte(srcSHA+"\n"), 0o644)
	_ = hook.HandlePrepareCommitMsg(aliceStore, repoDir)
	_ = os.Remove(filepath.Join(gitDir, "CHERRY_PICK_HEAD"))
	_ = os.WriteFile(filepath.Join(repoDir, "accidental_huge.go"), []byte("package main\n// line1\n// line2\n// line3\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "oops: cherry-pick with huge file")
	badSHA := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)
	_, _, _ = uploader.Flush(aliceStore, aliceCfg)

	// Developer wipes the bad commit back to baseSHA, then re-cherry-picks cleanly -> goodSHA
	runGit(t, repoDir, "reset", "--hard", baseSHA)
	runGit(t, repoDir, "cherry-pick", "--no-commit", srcSHA)
	_ = os.WriteFile(filepath.Join(gitDir, "CHERRY_PICK_HEAD"), []byte(srcSHA+"\n"), 0o644)
	_ = hook.HandlePrepareCommitMsg(aliceStore, repoDir)
	_ = os.Remove(filepath.Join(gitDir, "CHERRY_PICK_HEAD"))
	runGit(t, repoDir, "commit", "-m", "clean cherry-pick")
	goodSHA := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)
	if _, failed, err := uploader.Flush(aliceStore, aliceCfg); err != nil || failed != 0 {
		t.Fatalf("flush after clean cherry-pick failed=%d err=%v", failed, err)
	}

	// badSHA MUST have been automatically marked superseded as abandoned_local!
	badRec, _ := srvStore.GetCommit(badSHA)
	if badRec == nil || badRec.Status != model.StatusSuperseded {
		t.Fatalf("expected badSHA to be auto-superseded, got %+v", badRec)
	}
	goodRec, _ := srvStore.GetCommit(goodSHA)
	if goodRec == nil || goodRec.Status != model.StatusActive || goodRec.AIPureLines != 2 || goodRec.HumanPureLines != 0 {
		t.Fatalf("unexpected goodSHA stats: %+v", goodRec)
	}

	// Test manual supersede endpoint on goodSHA
	resp, err := http.Post(httpSrv.URL+"/api/v1/stats/commits/"+goodSHA+"/supersede", "application/json", strings.NewReader(`{"reason":"test_manual"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("manual supersede failed: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	goodAfter, _ := srvStore.GetCommit(goodSHA)
	if goodAfter.Status != model.StatusSuperseded || goodAfter.ReconcileNote != "manual:test_manual" {
		t.Fatalf("expected goodSHA manually superseded, got status=%s note=%s", goodAfter.Status, goodAfter.ReconcileNote)
	}
}

func TestE2E_AgentBashVsHumanBash(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	aliceStore, aliceCfg := setupClientStore(t, httpSrv.URL)

	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", "git@gitlab.internal:platform/bash-demo.git")

	appFile := filepath.Join(repoDir, "app.go")
	_ = os.WriteFile(appFile, []byte("package main\nfunc base() {}\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init")

	// 1. Human manually edits app.go (e.g. via own terminal / vim, NO Qoder hook)
	_ = os.WriteFile(appFile, []byte("package main\nfunc base() {}\n// human terminal edit\n"), 0o644)

	// 2. Agent invokes Bash tool (`python3 gen.py`) which appends 1 line to app.go and creates gen.go (2 lines)
	bashPayload, _ := json.Marshal(map[string]any{
		"tool_name":  "Bash",
		"cwd":        repoDir,
		"session_id": "sess-bash",
		"tool_input": map[string]any{"command": "python3 gen.py > gen.go"},
	})
	if err := hook.HandlePreTool(aliceStore, aliceCfg, bytes.NewReader(bashPayload)); err != nil {
		t.Fatalf("pre-tool bash: %v", err)
	}
	_ = os.WriteFile(appFile, []byte("package main\nfunc base() {}\n// human terminal edit\nfunc fromAgentBash() {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "gen.go"), []byte("package main\nfunc generatedByAgent() int { return 9 }\n"), 0o644)
	if err := hook.HandlePostTool(aliceStore, aliceCfg, bytes.NewReader(bashPayload)); err != nil {
		t.Fatalf("post-tool bash: %v", err)
	}

	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: mixed human + agent bash")
	sha := runGit(t, repoDir, "rev-parse", "HEAD")

	if err := hook.HandlePostCommit(aliceStore, aliceCfg, repoDir); err != nil {
		t.Fatalf("post-commit: %v", err)
	}
	if _, failed, err := uploader.Flush(aliceStore, aliceCfg); err != nil || failed != 0 {
		t.Fatalf("flush failed=%d err=%v", failed, err)
	}

	rec, err := srvStore.GetCommit(sha)
	if err != nil || rec == nil {
		t.Fatalf("missing commit on server: %v", err)
	}
	// Total 4 added lines: 1 human (`// human terminal edit`) + 3 AI pure (`fromAgentBash`, `package main`, `generatedByAgent`)
	if rec.TotalAdded != 4 || rec.AIPureLines != 3 || rec.HumanPureLines != 1 {
		t.Fatalf("unexpected stats: total=%d ai_pure=%d human=%d", rec.TotalAdded, rec.AIPureLines, rec.HumanPureLines)
	}
	bashTagged := 0
	for _, l := range rec.Lines {
		if l.Category == model.CategoryAIPure && l.ToolName == "Bash:python3" {
			bashTagged++
		}
	}
	if bashTagged != 3 {
		t.Fatalf("expected 3 lines tagged with tool_name=Bash:python3, got %d (lines=%+v)", bashTagged, rec.Lines)
	}
}

func TestE2E_AmendWithNewAILines(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	aliceStore, aliceCfg := setupClientStore(t, httpSrv.URL)

	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", "git@gitlab.internal:platform/amend-ai.git")

	_ = os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package main\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init")

	// Commit 1: Agent adds 2 lines
	simulateQoderEdit(t, aliceStore, aliceCfg, repoDir, "app.go", "package main\nfunc a() int { return 1 }\nfunc b() int { return 2 }\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: a and b")
	sha1 := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)
	_, _, _ = uploader.Flush(aliceStore, aliceCfg)

	// Agent adds 2 MORE lines, then developer runs `git commit --amend`
	// Real Git fires `post-commit` FIRST, then `post-rewrite amend` SECOND!
	simulateQoderEdit(t, aliceStore, aliceCfg, repoDir, "app.go",
		"package main\nfunc a() int { return 1 }\nfunc b() int { return 2 }\nfunc c() int { return 3 }\nfunc d() int { return 4 }\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "--amend", "--no-edit")
	shaAmended := runGit(t, repoDir, "rev-parse", "HEAD")

	// Simulate exact Git hook sequence: post-commit first, then post-rewrite
	if err := hook.HandlePostCommit(aliceStore, aliceCfg, repoDir); err != nil {
		t.Fatalf("post-commit on amend: %v", err)
	}
	if err := hook.HandlePostRewrite(aliceStore, aliceCfg, repoDir, "amend", strings.NewReader(sha1+" "+shaAmended+"\n")); err != nil {
		t.Fatalf("post-rewrite on amend: %v", err)
	}
	if _, failed, err := uploader.Flush(aliceStore, aliceCfg); err != nil || failed != 0 {
		t.Fatalf("flush amend failed=%d err=%v", failed, err)
	}

	// Amended commit MUST have all 4 AI pure lines (2 from original + 2 newly added during amend)!
	rec, _ := srvStore.GetCommit(shaAmended)
	if rec == nil || rec.TotalAdded != 4 || rec.AIPureLines != 4 || rec.HumanPureLines != 0 {
		t.Fatalf("amend lost AI lines! expected 4 ai_pure / 0 human, got %+v", rec)
	}
}

func TestE2E_QoderIDENativeSearchReplace_And_PromptStopFallback(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	aliceStore, aliceCfg := setupClientStore(t, httpSrv.URL)

	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", "git@gitlab.internal:platform/qoder-ide.git")

	f1 := filepath.Join(repoDir, "ide1.go")
	_ = os.WriteFile(f1, []byte("package main\nfunc init1() {}\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init")

	// Human writes 1 dirty uncommitted line BEFORE submitting prompt to Qoder IDE
	_ = os.WriteFile(f1, []byte("package main\nfunc init1() {}\n// pre-existing human line\n"), 0o644)

	// 1. User submits prompt in Qoder IDE -> UserPromptSubmit fires
	promptPayload, _ := json.Marshal(map[string]any{"cwd": repoDir, "session_id": "s-ide"})
	if err := hook.HandlePromptSubmit(aliceStore, aliceCfg, bytes.NewReader(promptPayload)); err != nil {
		t.Fatalf("prompt-submit: %v", err)
	}

	// 2. Qoder IDE uses native `search_replace` tool on ide1.go (Session s-ide)
	srPayload, _ := json.Marshal(map[string]any{
		"tool_name":  "search_replace",
		"cwd":        repoDir,
		"session_id": "s-ide",
		"tool_input": map[string]any{"file_path": f1},
	})
	_ = hook.HandlePreTool(aliceStore, aliceCfg, bytes.NewReader(srPayload))
	_ = os.WriteFile(f1, []byte("package main\nfunc init1() {}\n// pre-existing human line\nfunc viaSearchReplace() int { return 7 }\n"), 0o644)
	_ = hook.HandlePostTool(aliceStore, aliceCfg, bytes.NewReader(srPayload))
	_ = hook.HandleStop(aliceStore, aliceCfg, bytes.NewReader(promptPayload))

	// 3. An IDE mode without tool hooks explicitly reports its output file at Stop.
	hooklessPrompt, _ := json.Marshal(map[string]any{"cwd": repoDir, "session_id": "s-ide-hookless"})
	if err := hook.HandlePromptSubmit(aliceStore, aliceCfg, bytes.NewReader(hooklessPrompt)); err != nil {
		t.Fatalf("prompt-submit hookless: %v", err)
	}
	f2 := filepath.Join(repoDir, "ide2.go")
	_ = os.WriteFile(f2, []byte("package main\nfunc viaInternalApply() int { return 99 }\n"), 0o644)
	stopPayload, _ := json.Marshal(map[string]any{"cwd": repoDir, "session_id": "s-ide-hookless", "edited_files": []string{f2}})
	if err := hook.HandleStop(aliceStore, aliceCfg, bytes.NewReader(stopPayload)); err != nil {
		t.Fatalf("stop hookless: %v", err)
	}

	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: qoder ide edits")
	sha := runGit(t, repoDir, "rev-parse", "HEAD")
	if err := hook.HandlePostCommit(aliceStore, aliceCfg, repoDir); err != nil {
		t.Fatalf("post-commit: %v", err)
	}
	if _, failed, err := uploader.Flush(aliceStore, aliceCfg); err != nil || failed != 0 {
		t.Fatalf("flush: failed=%d err=%v", failed, err)
	}

	// Expect: 1 human line (`// pre-existing human line`) + 3 AI pure lines (`viaSearchReplace`, `package main`, `viaInternalApply`) = 4 total
	rec, _ := srvStore.GetCommit(sha)
	if rec == nil || rec.TotalAdded != 4 || rec.AIPureLines != 3 || rec.HumanPureLines != 1 {
		t.Fatalf("unexpected stats: total=%d ai_pure=%d human=%d (rec=%+v)",
			rec.TotalAdded, rec.AIPureLines, rec.HumanPureLines, rec)
	}
}

func TestE2E_AuditFixes_Stop_MultiRound_PartialCommit_Chinese_Rename_SquashDiff(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	aliceStore, aliceCfg := setupClientStore(t, httpSrv.URL)

	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", "git@gitlab.internal:platform/audit-fixes.git")

	// Initial commit with a 3-line file that we will later rename (`git mv`)
	legacyFile := filepath.Join(repoDir, "legacy.go")
	_ = os.WriteFile(legacyFile, []byte("package main\nfunc oldOne() int { return 1 }\nfunc oldTwo() int { return 2 }\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init")

	// =========================================================================
	// Fix #11: Pure `git mv` rename must NOT count existing lines as new human code;
	//          Agent edit + `git mv` before commit must preserve AI attribution!
	// =========================================================================
	runGit(t, repoDir, "mv", "legacy.go", "renamed_pure.go")
	runGit(t, repoDir, "commit", "-m", "chore: pure rename")
	shaPureRename := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)

	simulateQoderEdit(t, aliceStore, aliceCfg, repoDir, "renamed_pure.go",
		"package main\nfunc oldOne() int { return 1 }\nfunc oldTwo() int { return 2 }\nfunc aiAfterEditBeforeMv() int { return 3 }\n")
	runGit(t, repoDir, "mv", "renamed_pure.go", "renamed_with_ai.go")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: ai edit + rename")
	shaEditRename := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)
	_, _, _ = uploader.Flush(aliceStore, aliceCfg)

	recPureRename, _ := srvStore.GetCommit(shaPureRename)
	if recPureRename == nil || recPureRename.TotalAdded != 0 {
		t.Fatalf("#11 pure rename should add 0 lines, got %+v", recPureRename)
	}
	recEditRename, _ := srvStore.GetCommit(shaEditRename)
	if recEditRename == nil || recEditRename.TotalAdded != 1 || recEditRename.AIPureLines != 1 {
		t.Fatalf("#11 ai edit + rename should preserve 1 ai_pure line, got %+v", recEditRename)
	}

	// =========================================================================
	// Fix #1 & #2 & #4:
	// - Round 1 AI writes `alphaVal := computeAlpha(x)`, Round 2 AI deletes it and writes `betaVal := computeBeta(x)`.
	// - Human edits `betaVal` -> `betaVal := computeBeta(x + 1)` (ai_modified) AND creates `human_during_turn.go`
	//   containing `alphaVal := computeAlpha(y)` BEFORE `Stop` fires!
	// - Because Tool Hooks fired in this session, `Stop` MUST NOT sweep workspace, AND pruned Round-1 `alphaVal`
	//   snapshot MUST NOT pollute `human_during_turn.go`!
	// =========================================================================
	promptJSON, _ := json.Marshal(map[string]any{"cwd": repoDir, "session_id": "sess-audit"})
	_ = hook.HandlePromptSubmit(aliceStore, aliceCfg, bytes.NewReader(promptJSON))

	calcFile := filepath.Join(repoDir, "calc.go")
	round1Payload, _ := json.Marshal(map[string]any{
		"tool_name": "Write", "cwd": repoDir, "session_id": "sess-audit",
		"tool_input": map[string]any{"file_path": calcFile},
	})
	_ = hook.HandlePreTool(aliceStore, aliceCfg, bytes.NewReader(round1Payload))
	_ = os.WriteFile(calcFile, []byte("package main\nfunc calc(x int) int {\n\talphaVal := computeAlpha(x)\n\treturn alphaVal\n}\n"), 0o644)
	_ = hook.HandlePostTool(aliceStore, aliceCfg, bytes.NewReader(round1Payload))

	// Round 2: AI overwrites alphaVal with betaVal
	_ = hook.HandlePreTool(aliceStore, aliceCfg, bytes.NewReader(round1Payload))
	_ = os.WriteFile(calcFile, []byte("package main\nfunc calc(x int) int {\n\tbetaVal := computeBeta(x)\n\treturn betaVal\n}\n"), 0o644)
	_ = hook.HandlePostTool(aliceStore, aliceCfg, bytes.NewReader(round1Payload))

	// Before Stop: Human modifies betaVal in calc.go AND writes human_during_turn.go with similar alphaVal
	_ = os.WriteFile(calcFile, []byte("package main\nfunc calc(x int) int {\n\tbetaVal := computeBeta(x + 1)\n\treturn betaVal\n}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "human_during_turn.go"), []byte("package main\nfunc h(y int) int { alphaVal := computeAlpha(y); return alphaVal }\n"), 0o644)

	// Stop fires for sess-audit -> must skip workspace scan because tools already fired!
	_ = hook.HandleStop(aliceStore, aliceCfg, bytes.NewReader(promptJSON))

	runGit(t, repoDir, "add", "calc.go", "human_during_turn.go")
	runGit(t, repoDir, "commit", "-m", "feat: multi-round + concurrent human")
	shaMulti := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)
	_, _, _ = uploader.Flush(aliceStore, aliceCfg)

	recMulti, _ := srvStore.GetCommit(shaMulti)
	// calc.go (5 lines): `package main` (ai_pure), `func calc...` (ai_pure), `betaVal := computeBeta(x + 1)` (ai_modified!), `return betaVal` (ai_pure), `}` (ai_pure)
	// human_during_turn.go (2 lines): both MUST be human_pure!
	if recMulti == nil || recMulti.AIPureLines != 4 || recMulti.AIModifiedLines != 1 || recMulti.HumanPureLines != 2 {
		t.Fatalf("#1/#2/#4 failed: expected ai_pure=4 ai_mod=1 human=2, got %+v (lines=%+v)", recMulti, recMulti.Lines)
	}

	// =========================================================================
	// Fix #5 & #10: Partial commit on Chinese filename via Agent Bash
	// =========================================================================
	cnDir := filepath.Join(repoDir, "核心模块")
	_ = os.MkdirAll(cnDir, 0o755)
	cnFile := filepath.Join(cnDir, "中文服务.go")
	bashJSON, _ := json.Marshal(map[string]any{
		"tool_name": "Bash", "cwd": repoDir, "session_id": "sess-cn",
		"tool_input": map[string]any{"command": "python3 gen_cn.py"},
	})
	_ = hook.HandlePreTool(aliceStore, aliceCfg, bytes.NewReader(bashJSON))
	_ = os.WriteFile(cnFile, []byte("package main\nfunc cnPartOne() int { return 10 }\nfunc cnPartTwo() int { return 20 }\n"), 0o644)
	_ = hook.HandlePostTool(aliceStore, aliceCfg, bytes.NewReader(bashJSON))

	// Stage & commit ONLY the first 2 lines of 中文服务.go, leaving cnPartTwo unstaged in working tree!
	_ = os.WriteFile(cnFile, []byte("package main\nfunc cnPartOne() int { return 10 }\n"), 0o644)
	runGit(t, repoDir, "add", "核心模块/中文服务.go")
	// Restore working tree with cnPartTwo before commit runs!
	_ = os.WriteFile(cnFile, []byte("package main\nfunc cnPartOne() int { return 10 }\nfunc cnPartTwo() int { return 20 }\n"), 0o644)
	runGit(t, repoDir, "commit", "-m", "feat: partial commit 1 on chinese file")
	shaPart1 := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)

	// Second commit stages the remaining cnPartTwo line -> MUST still be recognized as ai_pure!
	runGit(t, repoDir, "add", "核心模块/中文服务.go")
	runGit(t, repoDir, "commit", "-m", "feat: partial commit 2 on chinese file")
	shaPart2 := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)
	_, _, _ = uploader.Flush(aliceStore, aliceCfg)

	recP1, _ := srvStore.GetCommit(shaPart1)
	recP2, _ := srvStore.GetCommit(shaPart2)
	if recP1 == nil || recP1.AIPureLines != 2 || recP2 == nil || recP2.AIPureLines != 1 || recP2.HumanPureLines != 0 {
		t.Fatalf("#5/#10 partial commit on Chinese file failed: p1=%+v p2=%+v", recP1, recP2)
	}

	// =========================================================================
	// Fix #14: GitLab MR Squash with actual final diff (excluding lines deleted mid-MR)
	// =========================================================================
	// Suppose MR squashes shaPart1 (2 lines) + shaPart2 (1 line), but in the final squashed diff cnPartTwo was removed -> only 2 lines survive!
	finalSquashDiff := `diff --git a/核心模块/中文服务.go b/核心模块/中文服务.go
--- /dev/null
+++ b/核心模块/中文服务.go
@@ -0,0 +1,2 @@
+package main
+func cnPartOne() int { return 10 }
`
	squashSHA2 := "cafebabe1234567890abcdef1234567890abcdef"
	mrBody, _ := json.Marshal(map[string]any{
		"object_kind": "merge_request",
		"project":     map[string]any{"id": 99, "path_with_namespace": "platform/audit-fixes", "default_branch": "main"},
		"user":        map[string]any{"name": "Alice", "email": "alice@company.internal"},
		"object_attributes": map[string]any{
			"iid": 12, "title": "Squash Chinese feature", "state": "merged", "action": "merge",
			"target_branch": "main", "merge_commit_sha": squashSHA2,
		},
		"source_commit_shas": []string{shaPart1, shaPart2},
		"merge_unified_diff": finalSquashDiff,
	})
	resp, err := http.Post(httpSrv.URL+"/api/v1/webhooks/gitlab", "application/json", bytes.NewReader(mrBody))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("gitlab squash diff webhook failed: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	recSq2, _ := srvStore.GetCommit(squashSHA2)
	if recSq2 == nil || recSq2.TotalAdded != 2 || recSq2.AIPureLines != 2 {
		t.Fatalf("#14 gitlab squash diff failed to exclude deleted MR line: %+v", recSq2)
	}
}

func TestE2E_AmendMessageOnly_And_OutOfOrderZeroClobberGuard(t *testing.T) {
	srvStore, httpSrv := setupServer(t)
	aliceStore, aliceCfg := setupClientStore(t, httpSrv.URL)

	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", "git@gitlab.internal:platform/amend-race.git")

	_ = os.WriteFile(filepath.Join(repoDir, "app.go"), []byte("package main\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init")

	// Commit 1: Agent writes 3 lines
	simulateQoderEdit(t, aliceStore, aliceCfg, repoDir, "app.go",
		"package main\nfunc one() int { return 1 }\nfunc two() int { return 2 }\nfunc three() int { return 3 }\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "feat: three funcs")
	sha1 := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)
	_, _, _ = uploader.Flush(aliceStore, aliceCfg)

	// Developer runs `git commit --amend -m "feat: rename message"` (0 new AI snapshots)
	runGit(t, repoDir, "commit", "--amend", "-m", "feat: rename message")
	sha2 := runGit(t, repoDir, "rev-parse", "HEAD")

	// Real Git runs post-commit FIRST, then post-rewrite SECOND
	if err := hook.HandlePostCommit(aliceStore, aliceCfg, repoDir); err != nil {
		t.Fatalf("post-commit on amend: %v", err)
	}
	// Verify post-commit ALONE already resolved all 3 AI lines via HEAD reflog (`commit (amend):`)!
	localRec, _ := aliceStore.GetCommitRecord(sha2)
	if localRec == nil || localRec.AIPureLines != 3 {
		t.Fatalf("expected post-commit alone to preserve 3 AI lines on amend, got %+v", localRec)
	}

	if err := hook.HandlePostRewrite(aliceStore, aliceCfg, repoDir, "amend", strings.NewReader(sha1+" "+sha2+"\n")); err != nil {
		t.Fatalf("post-rewrite on amend: %v", err)
	}
	// Queue should have exactly 1 item (no duplicate racing upload!)
	if qCount, _ := aliceStore.QueueCount(); qCount != 1 {
		t.Fatalf("expected 1 deduplicated upload in queue, got %d", qCount)
	}
	if _, failed, err := uploader.Flush(aliceStore, aliceCfg); err != nil || failed != 0 {
		t.Fatalf("flush failed=%d err=%v", failed, err)
	}

	// Simulate an out-of-order stale 0-AI duplicate packet arriving late at the server for sha2
	staleReport := model.CommitReport{
		CommitSHA:      sha2,
		RepoName:       "platform/amend-race",
		TotalAdded:     3,
		AIPureLines:    0,
		HumanPureLines: 3,
	}
	b, _ := json.Marshal(staleReport)
	resp, err := http.Post(httpSrv.URL+"/api/v1/commits", "application/json", bytes.NewReader(b))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("stale post failed: %v", err)
	}
	_ = resp.Body.Close()

	// Server MUST still have 3 AI lines (old sha1 superseded, active total = 3 AI lines, NOT 0)!
	ov, _ := srvStore.QueryOverview(serverstore.StatsFilter{})
	if ov.CommitCount != 1 || ov.AIPureLines != 3 || ov.HumanPureLines != 0 {
		t.Fatalf("amend AI stats clobbered! overview=%+v", ov)
	}
}

func TestE2E_StreamingSnapshots_And_CleanCommitSweep_NeverLeakIntoHumanPaste(t *testing.T) {
	// Reproduces Images 1, 2, and 3 from production testing:
	// - Image 1: Qoder streams `print3` in multiple chunks onto the same lines -> Commit 1 must be 100% AI,
	//            and ALL intermediate streaming snapshots must be cleaned up!
	// - Image 2: Human copy-pastes `print4` in Commit 2 -> must be 100% human_pure (0% AI / 0% AI_MOD)!
	// - Image 3: Qoder streams `print5` AND human copy-pastes `print6` in Commit 3 -> must be exact AI + exact human_pure!
	srvStore, httpSrv := setupServer(t)
	aliceStore, aliceCfg := setupClientStore(t, httpSrv.URL)

	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", "git@gitlab.internal:team/core-lib.git")

	cFile := filepath.Join(repoDir, "fpath_common.c")
	_ = os.WriteFile(cFile, []byte("/* header */\n"), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init")

	sendComp := func(startLine int, text string) {
		ev, _ := json.Marshal(model.CompletionEvent{
			FilePath:  cFile,
			StartLine: startLine,
			EndLine:   startLine + len(strings.Split(text, "\n")) - 1,
			Text:      text,
		})
		if err := hook.HandleRecordCompletion(aliceStore, aliceCfg, bytes.NewReader(ev)); err != nil {
			t.Fatalf("record completion: %v", err)
		}
	}

	// --- Commit 1 (Image 1): Qoder streams `print3` in partial token chunks onto lines 2..6 ---
	sendComp(2, "VOID fpath_test_log_print")                                               // intermediate streaming chunk!
	sendComp(4, `    NIO_FLOG_MD_ERROR("fpath test log print3, hello fpath!\n")`)          // intermediate chunk missing `;`!
	finalPrint3 := "VOID fpath_test_log_print3()\n{\n    NIO_FLOG_MD_ERROR(\"fpath test log print3, hello fpath!\\n\");\n    return;\n}"
	sendComp(2, finalPrint3) // final streamed block

	doc1 := "/* header */\n" + finalPrint3 + "\n"
	_ = os.WriteFile(cFile, []byte(doc1), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "test ai3 commit 1")
	sha1 := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)

	// --- Commit 2 (Image 2): Pure human copy-paste of `print4` (0 completion events) ---
	humanPrint4 := "VOID fpath_test_log_print4()\n{\n    NIO_FLOG_MD_ERROR(\"fpath test log print3, hello fpath!\\n\");\n    return;\n}"
	doc2 := doc1 + "\n" + humanPrint4 + "\n"
	_ = os.WriteFile(cFile, []byte(doc2), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "test ai3 commit 2 human paste")
	sha2 := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)

	// --- Commit 3 (Image 3): Qoder streams `print5` (L14..L18) + Human pastes `print6` (L20..L24) in SAME commit ---
	sendComp(14, "VOID fpath_test_log_print")                                              // intermediate streaming chunk on L14!
	sendComp(16, `    NIO_FLOG_MD_ERROR("fpath test log print5, hello fpath!\n")`)         // intermediate streaming chunk on L16!
	aiPrint5 := "VOID fpath_test_log_print5()\n{\n    NIO_FLOG_MD_ERROR(\"fpath test log print5, hello fpath!\\n\");\n    return;\n}"
	sendComp(14, aiPrint5)
	humanPrint6 := "VOID fpath_test_log_print6()\n{\n    NIO_FLOG_MD_ERROR(\"fpath test log print5, hello fpath!\\n\");\n    return;\n}"
	doc3 := doc2 + "\n" + aiPrint5 + "\n\n" + humanPrint6 + "\n"
	_ = os.WriteFile(cFile, []byte(doc3), 0o644)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "test ai3 commit 3 mixed ai + human paste")
	sha3 := runGit(t, repoDir, "rev-parse", "HEAD")
	_ = hook.HandlePostCommit(aliceStore, aliceCfg, repoDir)
	_, _, _ = uploader.Flush(aliceStore, aliceCfg)

	r1, _ := srvStore.GetCommit(sha1)
	if r1 == nil || r1.AIPureLines != 5 || r1.HumanPureLines != 0 {
		t.Fatalf("Image 1 commit failed: expected 5 ai_pure, got %+v", r1)
	}
	r2, _ := srvStore.GetCommit(sha2)
	if r2 == nil || r2.HumanPureLines != 5 || r2.AIPureLines != 0 || r2.AIModifiedLines != 0 {
		t.Fatalf("Image 2 pure human paste commit failed: expected 5 human_pure / 0 AI, got %+v (lines=%+v)", r2, r2.Lines)
	}
	r3, _ := srvStore.GetCommit(sha3)
	if r3 == nil || r3.AIPureLines != 5 || r3.HumanPureLines != 5 || r3.AIModifiedLines != 0 {
		t.Fatalf("Image 3 mixed AI + human paste commit failed: expected 5 ai_pure + 5 human_pure, got %+v (lines=%+v)", r3, r3.Lines)
	}
}
