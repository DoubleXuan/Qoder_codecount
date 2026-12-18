package tests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qoder-codecount/internal/client/hook"
	"qoder-codecount/internal/server/reconcile"
	server "qoder-codecount/internal/server/store"
	"qoder-codecount/pkg/attribution"
	"qoder-codecount/pkg/model"
)

func TestReviewAttribution(t *testing.T) {
	for _, scenario := range []string{"partial", "stash", "restore", "concurrent-edit", "failed-edit", "identical-patch", "merge-only-edit", "reset-backup", "local-squash", "late-rename", "author-filter"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			st, cfg := setupClientStore(t, "")
			r := t.TempDir()
			g := func(args ...string) string { t.Helper(); return runGit(t, r, args...) }
			check := func(e error) {
				t.Helper()
				if e != nil {
					t.Fatal(e)
				}
			}
			write := func(s string) { t.Helper(); check(os.WriteFile(filepath.Join(r, "a.go"), []byte(s), 0644)) }
			report := func() *model.CommitReport {
				t.Helper()
				check(hook.HandlePostCommit(st, cfg, r))
				c, e := st.GetCommitRecord(g("rev-parse", "HEAD"))
				check(e)
				if c == nil {
					t.Fatal("missing commit report")
				}
				return c
			}
			commit := func(m string) *model.CommitReport { t.Helper(); g("add", "."); g("commit", "-m", m); return report() }
			expect := func(c *model.CommitReport, agent, human int) {
				t.Helper()
				if c == nil {
					t.Fatal("missing report")
				}
				if c.AgentPureLines != agent || c.HumanPureLines != human || c.TotalAdded != agent+human || c.AIModifiedLines != 0 {
					t.Errorf("%s: got agent=%d modified=%d human=%d, want agent=%d modified=0 human=%d", c.CommitMessage, c.AgentPureLines, c.AIModifiedLines, c.HumanPureLines, agent, human)
				}
			}
			openDB := func() *server.Store {
				db, e := server.Open(filepath.Join(t.TempDir(), "server.db"))
				check(e)
				t.Cleanup(func() { db.Close() })
				return db
			}
			const base = "package cache\n"
			const ai = "const defaultCacheTimeout = 6000\n"
			const human = "const defaultCacheTimeout = 9000\n"
			const extra = "var manualOnly = true\n"
			agent := func() { simulateQoderEdit(t, st, cfg, r, "a.go", base+ai) }
			g("init", "-b", "main")
			write(base)
			g("add", ".")
			g("commit", "-m", "base")
			switch scenario {
			case "partial":
				write(base + human)
				g("add", ".")
				agent()
				g("commit", "-m", "human")
				expect(report(), 0, 1)
				expect(commit("agent"), 1, 0)
			case "stash", "restore":
				agent()
				if scenario == "stash" {
					g("stash", "push")
					g("switch", "-c", "manual")
				} else {
					g("restore", "a.go")
					// Mirror the installed post-checkout hook for a path restore.
					check(hook.HandleFileCheckout(st, r))
				}
				write(base + human)
				expect(commit("manual"), 0, 1)
			case "concurrent-edit", "failed-edit":
				ev := map[string]any{"tool_name": "Edit", "session_id": "review", "tool_use_id": "one", "cwd": r,
					"tool_input": map[string]string{"file_path": filepath.Join(r, "a.go"), "old_string": base, "new_string": base + ai}}
				input := func() *strings.Reader { raw, e := json.Marshal(ev); check(e); return strings.NewReader(string(raw)) }
				check(hook.HandlePreTool(st, cfg, input()))
				write(base + extra)
				n := 0
				if scenario == "failed-edit" {
					ev["tool_response"] = map[string]any{"written_files": []string{}, "success": false}
				} else {
					write(base + ai + extra)
					n = 1
				}
				check(hook.HandlePostTool(st, cfg, input()))
				expect(commit("concurrent"), n, 1)
			case "identical-patch":
				g("switch", "-c", "old")
				agent()
				old := commit("original")
				g("switch", "main")
				write(base + ai)
				h := commit("independent")
				expect(h, 0, 1)
				ss := openDB()
				_, e := reconcile.IngestCommit(ss, *old)
				check(e)
				newC, e := reconcile.IngestCommit(ss, *h)
				check(e)
				expect(&newC, 0, 1)
			case "merge-only-edit":
				g("switch", "-c", "feature")
				write(base + extra)
				commit("side")
				g("switch", "main")
				g("merge", "--no-ff", "--no-commit", "feature")
				simulateQoderEdit(t, st, cfg, r, "a.go", base+extra+ai)
				expect(commit("merge"), 1, 0)
			case "reset-backup":
				agent()
				commit("ai")
				g("branch", "backup")
				g("reset", "--soft", "HEAD^")
				write(base + ai + extra)
				expect(commit("combined"), 1, 1)
			case "local-squash":
				g("switch", "-c", "feature")
				agent()
				commit("ai")
				write(base + ai + extra)
				commit("human")
				g("switch", "main")
				g("merge", "--squash", "feature")
				// Git removes SQUASH_MSG when the commit completes.
				check(hook.HandlePrepareCommitMsg(st, r))
				expect(commit("combined"), 1, 1)
			case "late-rename":
				agent()
				old := commit("ai")
				ss := openDB()
				diffs := []attribution.FileDiff{{FilePath: "b.go", OldFilePath: "a.go", AddedLines: []attribution.AddedLine{{LineNumber: 2, Content: strings.TrimSpace(ai)}}}}
				merge := func() {
					check(reconcile.ReconcileGitLabMRMerge(ss, old.RepoName, "main", "sq", "", "", "squash", []string{old.CommitSHA}, diffs))
				}
				merge()
				_, e := reconcile.IngestCommit(ss, *old)
				check(e)
				target, e := ss.GetCommit("sq")
				check(e)
				expect(target, 1, 0)
				merge()
				target, e = ss.GetCommit("sq")
				check(e)
				expect(target, 1, 0)
			case "author-filter":
				ss := openDB()
				lines := []attribution.AddedLine{{LineNumber: 1, Content: "var aliceEntry = 100"}, {LineNumber: 2, Content: "var bobEntry = 200"}}
				names := []string{"alice", "bob"}
				for i, name := range names {
					norm := attribution.NormalizeLine(lines[i].Content)
					_, e := reconcile.IngestCommit(ss, model.CommitReport{RepoName: "example", CommitSHA: name, AuthorEmail: name + "@example.test", TotalAdded: 1, AIPureLines: 1, AgentPureLines: 1, Lines: []model.LineAttribution{{FilePath: "a.go", LineNumber: i + 1, Normalized: norm, Fingerprint: attribution.Fingerprint(norm), Category: model.CategoryAIPure, Source: model.SourceAgent}}})
					check(e)
				}
				check(reconcile.ReconcileGitLabMRMerge(ss, "example", "main", "sq", "", "", "squash", names, []attribution.FileDiff{{FilePath: "a.go", AddedLines: lines}}))
				for _, name := range names {
					f := server.StatsFilter{Author: name}
					ov, e := ss.QueryOverview(f)
					check(e)
					groups, e := ss.QueryByAuthor(f)
					check(e)
					if len(groups) != 1 {
						t.Fatalf("%s: groups %v", name, groups)
					}
					repos, e := ss.QueryByRepo(f)
					check(e)
					trend, e := ss.QueryTrend(f)
					check(e)
					langs, e := ss.QueryByLanguage(f)
					check(e)
					rows, e := ss.QueryCommits(f, 10, 0)
					check(e)
					if len(repos) != 1 || len(trend) != 1 || len(langs) != 1 || len(rows) != 1 || repos[0].TotalAdded != 1 || trend[0].TotalAdded != 1 || langs[0].TotalAdded != 1 || rows[0].TotalAdded != 1 || rows[0].AuthorEmail != name+"@example.test" {
						t.Errorf("inconsistent stats for %s: %v %v %v %v", name, repos, trend, langs, rows)
					}
					if ov.TotalAdded != 1 || groups[0].TotalAdded != 1 {
						t.Errorf("%s: overview=%d group=%d, want 1 each", name, ov.TotalAdded, groups[0].TotalAdded)
					}
				}
			}
		})
	}
}
