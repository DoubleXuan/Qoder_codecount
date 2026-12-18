package tests

import (
	"path/filepath"
	"strings"
	"testing"

	"qoder-codecount/internal/client/hook"
	"qoder-codecount/internal/server/api"
	"qoder-codecount/internal/server/reconcile"
	server "qoder-codecount/internal/server/store"
	"qoder-codecount/pkg/model"
)

func TestGenerationCohort(t *testing.T) {
	f := newFixture(t)
	f.cfg.EnableGenerationTracking = true
	f.cfg.EmployeeID = "E007"
	db, e := server.Open(filepath.Join(t.TempDir(), "server.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	handler := api.New(db, api.ServerConfig{APIToken: "secret"})
	flush := func() {
		t.Helper()
		items, e := f.st.PendingUploads(100)
		if e != nil {
			t.Fatal(e)
		}
		for _, item := range items {
			path := strings.TrimPrefix(item.Endpoint, "/api/v1/")
			if path == "generations" && strings.Contains(item.PayloadJSON, "value") {
				t.Fatal("uncommitted source uploaded")
			}
			for i := 0; i < 2; i++ {
				requestAPI(t, handler, "POST", path, "secret", item.PayloadJSON, 200)
			}
			if e := f.st.MarkUploadDone(item.ID); e != nil {
				t.Fatal(e)
			}
		}
	}
	assertStats := func(merged bool, generated, adopted int) {
		t.Helper()
		o, e := db.QueryOverview(server.StatsFilter{IncludeGenerations: true, MergedOnly: merged, Author: "E007"})
		if e != nil || o.Generated != generated || o.Adopted != adopted || (generated == 0) != (o.AdoptionPct == nil) || generated == 2 && *o.AdoptionPct != float64(adopted*50) {
			t.Fatalf("want %d/%d, got %+v (%v)", adopted, generated, o, e)
		}
	}
	assertStats(false, 0, 0)
	f.agent("int value = 101;\nint other = 300;\n")
	flush()
	assertStats(false, 2, 0)
	f.write("a.c", "int value = 101;\n")
	f.commit(model.CategoryAIPure)
	flush()
	assertStats(false, 2, 1)
	assertStats(true, 2, 0)
	old := runGit(t, f.dir, "rev-parse", "HEAD")
	runGit(t, f.dir, "branch", "retained")
	runGit(t, f.dir, "commit", "--amend", "-m", "changed message")
	f.check(model.CategoryAIPure)
	flush()
	assertStats(false, 2, 1)
	c, e := db.GetCommit(old)
	if e != nil || c == nil {
		t.Fatalf("missing source %v", e)
	}
	if e := db.MarkMergedToMain(c.RepoName, []string{old}); e != nil {
		t.Fatal(e)
	}
	assertStats(true, 2, 1)
	if e := reconcile.ReconcileGitLabMRMerge(db, c.RepoName, "main", "sq", "", "", "", []string{old}, nil); e != nil {
		t.Fatal(e)
	}
	assertStats(true, 2, 0) // Estimated squashes lack final line evidence.
}

func TestAbortedPickDoesNotClaimNextCommit(t *testing.T) {
	f := newFixture(t)
	runGit(t, f.dir, "switch", "-c", "origin-branch")
	f.agent("int sourceValue = 20;\n")
	f.commit(model.CategoryAIPure)
	sha := runGit(t, f.dir, "rev-parse", "HEAD")
	runGit(t, f.dir, "switch", "main")
	f.write(".git/CHERRY_PICK_HEAD", sha+"\n")
	if err := hook.HandlePrepareCommitMsg(f.st, f.dir); err != nil {
		t.Fatal(err)
	}
	runGit(t, f.dir, "cherry-pick", "--abort")
	f.write("a.c", "int sourceValue = 25;\n")
	if err := hook.HandlePrepareCommitMsg(f.st, f.dir); err != nil {
		t.Fatal(err)
	}
	f.commit(model.CategoryHumanPure)
	c, err := f.st.GetCommitRecord(runGit(t, f.dir, "rev-parse", "HEAD"))
	if err != nil || c.CherryPickFrom != "" {
		t.Fatalf("unexpected inheritance %+v %v", c, err)
	}
}

func TestStashAndReturn(t *testing.T) {
	f := newFixture(t)
	f.write("a.c", "int base;\n")
	f.commit(model.CategoryHumanPure)
	f.agent("int base;\nint pendingValue = 111;\n")
	runGit(t, f.dir, "stash", "push")
	runGit(t, f.dir, "switch", "-c", "other")
	f.write("a.c", "int base;\nint pendingValue = 112;\n")
	f.commit(model.CategoryHumanPure)
	runGit(t, f.dir, "switch", "main")
	runGit(t, f.dir, "stash", "pop")
	f.commit(model.CategoryAIPure)
}

func TestGenerationFormattingJoin(t *testing.T) {
	f := newFixture(t)
	f.cfg.EnableGenerationTracking = true
	f.agent("void compute_total(void)\n{\n")
	f.write("a.c", "void compute_total(void) {\n")
	f.commit(model.CategoryAIPure)
	st, err := server.Open(filepath.Join(t.TempDir(), "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	handler := api.New(st, api.ServerConfig{APIToken: "x"})
	items, err := f.st.PendingUploads(100)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		requestAPI(t, handler, "POST", strings.TrimPrefix(it.Endpoint, "/api/v1/"), "x", it.PayloadJSON, 200)
	}
	o, err := st.QueryOverview(server.StatsFilter{IncludeGenerations: true})
	if err != nil || o.TotalAdded != 1 || o.Generated != 2 || o.Adopted != 2 {
		t.Fatalf("want two IDs on one committed line: %+v, %v", o, err)
	}
}

func TestDelayedPickSource(t *testing.T) {
	st, err := server.Open(filepath.Join(t.TempDir(), "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	src := reportFor("src")
	id := strings.Repeat("b", 32)
	src.Lines = []model.LineAttribution{{FilePath: "a.c", LineNumber: 1, Normalized: "int answer = 42;", Category: model.CategoryAIPure, Source: model.SourceAgent, GenerationID: id}}
	upload := func(r model.CommitReport) {
		t.Helper()
		if _, e := reconcile.IngestCommit(st, r); e != nil {
			t.Fatal(e)
		}
	}
	target := model.CommitReport{RepoName: src.RepoName, CommitSHA: "pick", CherryPickFrom: "src", TotalAdded: 1, HumanPureLines: 1,
		Lines: []model.LineAttribution{{FilePath: "a.c", LineNumber: 1, Normalized: "int answer = 42;", Category: model.CategoryHumanPure, Source: model.SourceHuman}}}
	next := target
	next.CommitSHA = "later"
	next.CherryPickFrom = ""
	next.RewrittenFrom = []string{"pick"}
	upload(next)
	upload(target)
	foreign := src
	foreign.RepoName = "unrelated"
	upload(foreign)
	c, e := st.GetCommitInRepo(src.RepoName, "pick")
	if e != nil || c == nil || c.HumanPureLines != 1 {
		t.Fatalf("foreign source: %+v %v", c, e)
	}
	upload(src)
	upload(src)
	upload(target)
	for _, sha := range []string{"pick", "later"} {
		c, e := st.GetCommitInRepo(src.RepoName, sha)
		if e != nil || c == nil || c.AgentPureLines != 1 || len(c.Lines) != 1 || c.Lines[0].GenerationID != id {
			t.Fatalf("missing late evidence for %s: %+v %v", sha, c, e)
		}
	}
}

func TestTurnBaselineAcrossBranchChange(t *testing.T) {
	for _, mode := range []string{"shell", "stop"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			f.event("start", "")
			if mode == "shell" {
				f.event("pre", "python generate.py")
			}
			runGit(t, f.dir, "switch", "-c", "other")
			f.write("a.c", "int human_after_switch;\n")
			if mode == "shell" {
				f.event("post", "python generate.py", "a.c")
			}
			f.event("stop", "", "a.c")
			f.commit(model.CategoryHumanPure)
		})
	}
}
