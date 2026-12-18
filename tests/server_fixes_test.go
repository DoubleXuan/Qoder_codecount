package tests

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qoder-codecount/internal/client/gitutil"
	"qoder-codecount/internal/client/uploader"
	"qoder-codecount/internal/server/api"
	"qoder-codecount/internal/server/reconcile"
	serverstore "qoder-codecount/internal/server/store"
	"qoder-codecount/pkg/model"
)

func reportFor(sha string) model.CommitReport {
	return model.CommitReport{RepoName: "team/demo", CommitSHA: sha, AuthorEmail: sha + "@example.invalid", EmployeeID: sha, TotalAdded: 1, AIPureLines: 1, AgentPureLines: 1}
}

func requestAPI(t *testing.T, h http.Handler, method, path, token, data string, status int) string {
	t.Helper()
	req := httptest.NewRequest(method, "/api/v1/"+path, strings.NewReader(data))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("%s: got %d want %d: %s", path, w.Code, status, w.Body)
	}
	return w.Body.String()
}

func TestDelayedUploadAfterRewriteAndManualRollback(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%t", late), func(t *testing.T) {
			st, _ := setupServer(t)
			old, next := reportFor("a"), reportFor("b")
			if !late {
				if err := st.UpsertCommit(old); err != nil {
					t.Fatal(err)
				}
			}
			rw := model.RewriteReport{RepoName: old.RepoName, Reason: "amend", Mappings: []model.RewriteMapping{{OldSHA: "a", NewSHA: "b"}}, NewCommits: []model.CommitReport{next}}
			if err := reconcile.IngestRewrite(st, rw); err != nil {
				t.Fatal(err)
			}
			if _, err := reconcile.IngestCommit(st, old); err != nil {
				t.Fatal(err)
			}
			if o, err := st.QueryOverview(serverstore.StatsFilter{}); err != nil || o.TotalAdded != 1 {
				t.Fatalf("duplicate totals: %+v, %v", o, err)
			}
			if err := st.MarkSuperseded("b", "manual:rollback"); err != nil {
				t.Fatal(err)
			}
			if err := reconcile.IngestRewrite(st, rw); err != nil {
				t.Fatal(err)
			}
			if err := reconcile.ReconcileGitLabPush(st, old.RepoName, "refs/heads/main", "main", []string{"a", "b"}); err != nil {
				t.Fatal(err)
			}
			if o, err := st.QueryOverview(serverstore.StatsFilter{}); err != nil || o.CommitCount != 0 {
				t.Fatalf("superseded rows reactivated: %+v %v", o, err)
			}
			if c, err := st.GetCommit("b"); err != nil || c.ReconcileNote != "manual:rollback" {
				t.Fatalf("lost reason: %+v %v", c, err)
			}
		})
	}
}

func TestPushBeforeUploadSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.db")
	st, err := serverstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for branch, sha := range map[string]string{"main": "not-trunk", "master": "also-not-trunk", "trunk": "early"} {
		if err := reconcile.ReconcileGitLabPush(st, "team/demo", "refs/heads/"+branch, "trunk", []string{sha}); err != nil {
			t.Fatal(err)
		}
	}
	if err := reconcile.ReconcileGitLabPush(st, "elsewhere", "refs/heads/trunk", "trunk", []string{"foreign"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = serverstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, sha := range []string{"not-trunk", "also-not-trunk", "early", "foreign"} {
		if err := st.UpsertCommit(reportFor(sha)); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := st.QueryCommits(serverstore.StatsFilter{MergedOnly: true}, 10, 0)
	if err != nil || len(rows) != 1 || rows[0].CommitSHA != "early" {
		t.Fatalf("unexpected main branch: %+v %v", rows, err)
	}
}

func TestNormalMergePreservesContributors(t *testing.T) {
	st, _ := setupServer(t)
	h := api.New(st, api.ServerConfig{})
	if err := st.UpsertCommit(reportFor("a")); err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"develop", "trunk"} {
		data := fmt.Sprintf(`{"object_kind":"merge_request","project":{"path_with_namespace":"team/demo","default_branch":"trunk"},"user":{"email":"reviewer@example.invalid"},"object_attributes":{"state":"merged","target_branch":%q,"merge_commit_sha":"merge"},"source_commit_shas":["a","b"]}`, branch)
		requestAPI(t, h, "POST", "webhooks/gitlab", "", data, 200)
		if branch == "trunk" {
			if err := st.UpsertCommit(reportFor("b")); err != nil {
				t.Fatal(err)
			}
		}
		o, err := st.QueryOverview(serverstore.StatsFilter{MergedOnly: true})
		if err != nil || (branch == "develop" && o.TotalAdded != 0) || (branch == "trunk" && o.TotalAdded != 2) {
			t.Fatalf("%s: %+v %v", branch, o, err)
		}
	}
	groups, err := st.QueryByAuthor(serverstore.StatsFilter{})
	if err != nil || len(groups) != 2 {
		t.Fatalf("lost authors: %+v %v", groups, err)
	}
	for _, g := range groups {
		if g.EmployeeID == "" || g.Key != g.EmployeeID+"@example.invalid" {
			t.Fatalf("wrong attribution %+v", g)
		}
	}
}

func TestExplicitSquashSurvivesDuplicateReports(t *testing.T) {
	st, _ := setupServer(t)
	h := api.New(st, api.ServerConfig{})
	data := `{"object_kind":"merge_request","project":{"path_with_namespace":"team/demo","default_branch":"trunk"},"object_attributes":{"state":"merged","target_branch":"trunk","merge_commit_sha":"merge","squash_commit_sha":"squash"},"source_commit_shas":["a","a"]}`
	for i := 0; i < 2; i++ {
		if _, err := reconcile.IngestCommit(st, reportFor("a")); err != nil {
			t.Fatal(err)
		}
		requestAPI(t, h, "POST", "webhooks/gitlab", "", data, 200)
		rows, err := st.QueryCommits(serverstore.StatsFilter{}, 10, 0)
		if err != nil || len(rows) != 1 || rows[0].CommitSHA != "squash" || rows[0].TotalAdded != 1 || !rows[0].MergedToMain {
			t.Fatalf("squash: %+v %v", rows, err)
		}
	}
}

func TestPartialSquashEstimateDoesNotLoseLateReports(t *testing.T) {
	st, _ := setupServer(t)
	h := api.New(st, api.ServerConfig{})
	data := `{"object_kind":"merge_request","project":{"path_with_namespace":"team/demo","default_branch":"main"},"object_attributes":{"state":"merged","target_branch":"main","squash_commit_sha":"combined"},"source_commit_shas":["a","b"]}`
	if err := st.UpsertCommit(reportFor("a")); err != nil {
		t.Fatal(err)
	}
	requestAPI(t, h, "POST", "webhooks/gitlab", "", data, 200)
	if err := st.UpsertCommit(reportFor("b")); err != nil {
		t.Fatal(err)
	}
	for _, count := range []int{2, 1} {
		o, err := st.QueryOverview(serverstore.StatsFilter{MergedOnly: true})
		if err != nil || o.CommitCount != count || o.TotalAdded != 2 {
			t.Fatalf("partial squash: %+v %v", o, err)
		}
		if count == 2 {
			requestAPI(t, h, "POST", "webhooks/gitlab", "", data, 200)
		}
	}
}

func TestStatsReadAuthorizationAndCSV(t *testing.T) {
	st, _ := setupServer(t)
	h := api.New(st, api.ServerConfig{APIToken: "write", ReadToken: "read"})
	for _, path := range []string{"overview", "repos", "authors", "languages", "trend", "commits", "commits/a", "export.csv"} {
		for _, tok := range []string{"", "write"} {
			requestAPI(t, h, "GET", "stats/"+path, tok, "", 401)
		}
	}
	requestAPI(t, h, "POST", "webhooks/gitlab", "", `{}`, 404)
	requestAPI(t, h, "POST", "commits", "read", `{"commit_sha":"a"}`, 401)
	requestAPI(t, h, "POST", "stats/commits/a/supersede", "read", "{}", 401)
	requestAPI(t, h, "POST", "commits", "write", `{"commit_sha":"a","repo_url":"https://user:secret@example.invalid/team.git","lines":[{"normalized":"test-only"}]}`, 200)
	detail := requestAPI(t, h, "GET", "stats/commits/a", "read", "", 200)
	if strings.Contains(detail, "secret") || strings.Contains(detail, "repo_url") || !strings.Contains(detail, "test-only") {
		t.Fatalf("incorrect detail: %s", detail)
	}
	public := api.New(st, api.ServerConfig{APIToken: "write"})
	for _, path := range []string{"overview", "repos", "authors", "languages", "trend", "commits", "commits/a", "export.csv"} {
		requestAPI(t, public, "GET", "stats/"+path, "", "", 200)
	}
	for _, path := range []string{"commits", "rewrites", "stats/commits/a/supersede"} {
		requestAPI(t, public, "POST", path, "", `{}`, 401)
	}
	for i := 0; i < 501; i++ {
		r := reportFor(fmt.Sprint(i))
		r.CommittedAt = time.Unix(10000000, 0)
		if err := st.UpsertCommit(r); err != nil {
			t.Fatal(err)
		}
	}
	data := requestAPI(t, h, "GET", "stats/export.csv?repo=team", "read", "", 200)
	rows, err := csv.NewReader(strings.NewReader(data)).ReadAll()
	if err != nil || len(rows) != 502 || rows[0][0] != string([]byte{0xEF, 0xBB, 0xBF})+"CommitSHA" {
		t.Fatalf("CSV rows incl header: %d, %v", len(rows), err)
	}
	seen := map[string]bool{}
	for _, row := range rows[1:] {
		seen[row[0]] = true
	}
	if len(seen) != 501 || seen["a"] {
		t.Fatal("CSV dropped or duplicated commits, or ignored filter")
	}
}

func TestRemoteCredentialsRemovedFromOldAndNewUploads(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := t.TempDir()
	runGit(t, dir, "init")
	const raw = "https://user:secret@example.invalid/team/demo.git?token=hidden#private"
	runGit(t, dir, "remote", "add", "origin", raw)
	if got := gitutil.RemoteURL(dir); got != "https://example.invalid/team/demo.git" {
		t.Fatalf("unsanitized remote: %q", got)
	}
	var received []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		received = append(received, string(b))
		w.WriteHeader(200)
	}))
	st, cfg := setupClientStore(t, srv.URL)
	if err := st.EnqueueUpload("/api/v1/commits", model.CommitReport{CommitSHA: "new", RepoURL: raw}); err != nil {
		t.Fatal(err)
	}
	legacy := json.RawMessage(fmt.Sprintf(`{"repo_url":%q,"new_commits":[{"commit_sha":"legacy","repo_url":%q}]}`, raw, raw))
	if err := st.EnqueueUpload("/api/v1/rewrites", legacy); err != nil {
		t.Fatal(err)
	}
	sent, failed, err := uploader.Flush(st, cfg)
	srv.Close()
	if sent != 2 || failed != 0 || err != nil || len(received) != 2 {
		t.Fatalf("uploads: %d/%d %v", sent, failed, err)
	}
	if strings.Contains(strings.Join(received, ""), "repo_url") || !strings.Contains(received[1], "legacy") {
		t.Fatalf("wrong wire data: %v", received)
	}
}

func TestForcePushRetiresOnlyMainMembership(t *testing.T) {
	db, _ := setupServer(t)
	for _, sha := range []string{"common", "lost", "after"} {
		if err := db.UpsertCommit(reportFor(sha)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.MarkMergedToMain("team/demo", []string{"common", "lost"}); err != nil {
		t.Fatal(err)
	}
	tip := "different"
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/repository/compare") && r.URL.Query().Get("from") == "after" && r.URL.Query().Get("to") == "lost":
			fmt.Fprint(w, `{"commits":[{"id":"lost"}]}`)
		case strings.HasSuffix(r.URL.Path, "/branches/main"):
			fmt.Fprintf(w, `{"commit":{"id":%q}}`, tip)
		default:
			w.WriteHeader(404)
		}
	}))
	defer gl.Close()
	handler := api.New(db, api.ServerConfig{GitLabURL: gl.URL, GitLabToken: "x"})
	send := func() {
		requestAPI(t, handler, "POST", "webhooks/gitlab", "", `{"object_kind":"push","project":{"id":7,"path_with_namespace":"team/demo"},"ref":"refs/heads/main","before":"lost","after":"after","forced":true}`, 200)
	}
	send()
	if has, e := db.WasOnMain("team/demo", "lost"); e != nil || !has {
		t.Fatalf("stale event changed membership %v", e)
	}
	tip = "after"
	send()
	send()
	for _, sha := range []string{"common", "lost", "after"} {
		c, e := db.GetCommitInRepo("team/demo", sha)
		if e != nil || c == nil || c.Status != model.StatusActive || c.MergedToMain != (sha != "lost") {
			t.Fatalf("bad membership %s %+v %v", sha, c, e)
		}
	}
}

func TestLegacyGenerationQueueDoesNotBlockReports(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		if r.URL.Path == "/api/v1/generations" {
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	st, cfg := setupClientStore(t, srv.URL)
	for i := 0; i < 60; i++ {
		if err := st.EnqueueUpload("/api/v1/generations", model.GenerationBatch{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, endpoint := range []string{"/api/v1/commits", "/api/v1/rewrites"} {
		if err := st.EnqueueUpload(endpoint, map[string]string{}); err != nil {
			t.Fatal(err)
		}
	}
	sent, _, err := uploader.Flush(st, cfg)
	if err != nil || sent != 2 || strings.Join(calls, ",") != "/api/v1/commits,/api/v1/rewrites,/api/v1/generations" {
		t.Fatalf("failed to prioritize reports %d %v %v", sent, calls, err)
	}
}
