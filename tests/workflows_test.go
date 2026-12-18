package tests

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"qoder-codecount/internal/client/hook"
	"qoder-codecount/internal/server/reconcile"
	server "qoder-codecount/internal/server/store"
	"qoder-codecount/pkg/model"
)

func TestEverydayAgentEdit(t *testing.T) {
	for _, tc := range []struct {
		name, before, old, repl, after string
		human                          bool
	}{
		{"crlf", "int a;\r\nint b;\r\n", "int a;\nint b;", "int a;\nint b;\nint generated;", "int a;\r\nint b;\r\nint generated;\r\nint byHand;\r\n", true},
		{"indent", "\treturn -1;\n", "    return -1;", "    return compute(42);", "\treturn compute(42);\nint byHand;\n", true},
		{"duplicate", "return -1;\nreturn -1;\n", "return -1;", "return compute(42);", "return -1;\nreturn compute(42);\nint byHand;\n", true},
		{"overwrite", "int x;\n", "", "int generated;", "int generated;\n", false},
		{"duplicate substring", "int a = 32;\nint b = 32;\n", "32", "64", "int a = 32;\nint b = 64;\nint byHand;\n", true},
		{"substring", "int a = 32;\n", "32", "64", "int a = 64;\nint byHand;\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.name == "crlf" {
				runGit(t, f.dir, "config", "core.autocrlf", "true")
			}
			f.write("a.c", tc.before)
			runGit(t, f.dir, "add", ".")
			runGit(t, f.dir, "commit", "-m", "before")
			ev, _ := json.Marshal(map[string]any{"cwd": f.dir, "tool_name": "Edit", "session_id": "test", "tool_input": map[string]string{"file_path": "a.c", "old_string": tc.old, "new_string": tc.repl}})
			if err := f.rawHook("pre", string(ev)); err != nil {
				t.Fatal(err)
			}
			f.write("a.c", tc.after)
			if err := f.rawHook("post", string(ev)); err != nil {
				t.Fatal(err)
			}
			want := []model.AttributionCategory{model.CategoryAIPure}
			if tc.human {
				want = append(want, model.CategoryHumanPure)
			}
			f.commit(want...)
		})
	}
}
func TestModifiedAfterSaveOrUnrelatedCommit(t *testing.T) {
	for _, mode := range []string{"atomic", "advance", "both"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			f.write("a.c", "int base;\n")
			f.commit(model.CategoryHumanPure)
			f.agent("int base;\nint getLimit(void) { return 32; }\n")
			if mode != "atomic" {
				f.write("b.c", "int another;\n")
				runGit(t, f.dir, "add", "b.c")
				runGit(t, f.dir, "commit", "-m", "unrelated")
				f.check(model.CategoryHumanPure)
			}
			const changed = "int base;\nint getLimit(void) { return 64; }\n"
			if mode != "advance" {
				f.write("a.tmp", changed)
				if err := os.Rename(filepath.Join(f.dir, "a.tmp"), filepath.Join(f.dir, "a.c")); err != nil {
					t.Fatal(err)
				}
			} else {
				f.write("a.c", changed)
			}
			f.commit(model.CategoryAIModified)
		})
	}
}

func TestMergeResolutionOnly(t *testing.T) {
	for _, mode := range []string{"markers", "added", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			for _, step := range []string{"base", "topic", "main"} {
				if step == "topic" {
					runGit(t, f.dir, "switch", "-c", "topic")
				}
				if step == "main" {
					runGit(t, f.dir, "switch", "main")
				}
				f.write("a.c", "int "+step+";\n")
				runGit(t, f.dir, "add", ".")
				runGit(t, f.dir, "commit", "-m", step)
			}
			runGit(t, f.dir, "config", "user.email", "test@example.org")
			runGit(t, f.dir, "config", "user.name", "test")
			c := exec.Command("git", "merge", "topic")
			c.Dir = f.dir
			if out, err := c.CombinedOutput(); err == nil || !strings.Contains(string(out), "CONFLICT") {
				t.Fatalf("wanted a conflict: %v %s", err, out)
			}
			f.write("a.c", "int main;\nint topic;\n")
			if mode == "added" {
				f.agent("int main;\nint topic;\nint addedByAgent;\n")
			}
			runGit(t, f.dir, "add", ".")
			runGit(t, f.dir, "commit", "-m", "resolve")
			sha := runGit(t, f.dir, "rev-parse", "HEAD")
			if mode == "legacy" {
				if runtime.GOOS == "windows" {
					t.Skip("POSIX git wrapper")
				}
				dir := t.TempDir()
				real, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				shim := "#!/bin/sh\nfor arg do if [ \"$arg\" = --remerge-diff ]; then echo 'fatal: unrecognized argument: --remerge-diff' >&2; exit 128; fi; done\nexec \"$TEST_REAL_GIT\" \"$@\"\n"
				if err := os.WriteFile(filepath.Join(dir, "git"), []byte(shim), 0755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("TEST_REAL_GIT", real)
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			if err := hook.HandlePostCommit(f.st, f.cfg, f.dir); err != nil {
				t.Fatal(err)
			}
			r, e := f.st.GetCommitRecord(sha)
			if e != nil {
				t.Fatal(e)
			}
			if mode == "added" {
				if r == nil || r.AgentPureLines != 1 || r.TotalAdded != 1 || r.TotalDeleted != 0 {
					t.Fatalf("wrong additional merge lines %+v", r)
				}
			} else if r != nil {
				t.Fatalf("ghost merge %+v", r)
			}
		})
	}
}

func TestSquashSummaryByLanguage(t *testing.T) {
	st, err := server.Open(filepath.Join(t.TempDir(), "stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for i, sha := range []string{"a", "b"} {
		src := reportFor(sha)
		src.EmployeeID = []string{"", "E002"}[i]
		src.Files = []model.FileStat{{FilePath: "a.go", Language: "Go", TotalAdded: 1, AIPureLines: 1, AgentPureLines: 1}}
		if err := st.UpsertCommit(src); err != nil {
			t.Fatal(err)
		}
	}
	if err := reconcile.ReconcileGitLabMRMerge(st, "team/demo", "main", "sq", "", "", "", []string{"a", "b"}, nil); err != nil {
		t.Fatal(err)
	}
	langs, e := st.QueryByLanguage(server.StatsFilter{Author: "E002"})
	if e != nil || len(langs) != 1 || langs[0].Key != "Go" || langs[0].AgentPureLines != 1 {
		t.Errorf("filtered language: %+v %v", langs, e)
	}
	rows, e := st.QueryCommits(server.StatsFilter{Author: "example.invalid"}, 10, 0)
	if e != nil || len(rows) != 1 || rows[0].EmployeeID != "E002" {
		t.Errorf("IDs: %+v %v", rows, e)
	}
}

func TestExplicitPickTrailerWithoutPendingHook(t *testing.T) {
	f := newFixture(t)
	runGit(t, f.dir, "switch", "-c", "side")
	f.agent("int generated(void) { return 42; }\n")
	f.commit(model.CategoryAIPure)
	source := runGit(t, f.dir, "rev-parse", "HEAD")
	runGit(t, f.dir, "switch", "main")
	runGit(t, f.dir, "cherry-pick", "-x", source)
	f.check(model.CategoryAIPure)
	runGit(t, f.dir, "switch", "-c", "independent", "HEAD^")
	f.write("a.c", "int generated(void) { return 41; }\n")
	runGit(t, f.dir, "add", ".")
	runGit(t, f.dir, "commit", "-m", "manual", "-m", "(cherry picked from commit "+source+")")
	f.check(model.CategoryHumanPure)
}

func TestDefaultAgentShare(t *testing.T) {
	f := newFixture(t)
	f.agent("int generated;\nint calc(void) { return 32; }\n")
	if n, err := f.st.QueueCount(); err != nil || n != 0 {
		t.Fatalf("unexpected pre-commit events %d %v", n, err)
	}
	f.write("a.c", "int generated;\nint calc(void) { return 64; }\nint manual;\nint completion;\n")
	f.editor(4, "int completion;", "completion")
	f.commit(model.CategoryAIPure, model.CategoryAIModified, model.CategoryHumanPure, model.CategoryAIPure)
	items, e := f.st.PendingUploads(100)
	if e != nil || len(items) != 1 || items[0].Endpoint != "/api/v1/commits" || strings.Contains(items[0].PayloadJSON, "generation_id") {
		t.Fatalf("default uploads %v %v", items, e)
	}
	var c model.CommitReport
	if err := json.Unmarshal([]byte(items[0].PayloadJSON), &c); err != nil {
		t.Fatal(err)
	}
	st, e := server.Open(filepath.Join(t.TempDir(), "db"))
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	if _, err := reconcile.IngestCommit(st, c); err != nil {
		t.Fatal(err)
	}
	o, e := st.QueryOverview(server.StatsFilter{})
	if e != nil || o.TotalAdded != 4 || o.AgentPureLines != 1 || o.AgentModifiedLines != 1 || o.CompletionPureLines != 1 || o.HumanPureLines != 1 {
		t.Fatalf("bad source totals %+v %v", o, e)
	}
	trend, e := st.QueryTrend(server.StatsFilter{})
	if e != nil || len(trend) != 1 || trend[0].AgentLines != 2 || trend[0].HumanPureLines != 1 || trend[0].CompletionLines != 1 {
		t.Fatalf("bad trend %+v %v", trend, e)
	}
}

func TestSameBranchStashDoesNotClaimHumanEdit(t *testing.T) {
	f := newFixture(t)
	f.write("a.c", "int base;\n")
	f.commit(model.CategoryHumanPure)
	f.agent("int base;\nint timeout = 32;\n")
	runGit(t, f.dir, "stash", "push")
	f.write("a.c", "int base;\nint timeout = 64;\n")
	f.commit(model.CategoryHumanPure)
}

func TestGuessedCompletionCannotReplaceAgent(t *testing.T) {
	f := newFixture(t)
	f.agent("int calculate_limit(void) { return 32; }\n")
	const edited = "int calculate_limit(void) { return 64; }"
	f.write("a.c", edited+"\n")
	ev, _ := json.Marshal([]model.CompletionEvent{{FilePath: filepath.Join(f.dir, "a.c"), StartLine: 1, EndLine: 1, Text: edited, Source: "completion", Inferred: true}})
	if err := hook.HandleRecordCompletion(f.st, f.cfg, strings.NewReader(string(ev))); err != nil {
		t.Fatal(err)
	}
	f.commit(model.CategoryAIModified)
	c, e := f.st.GetCommitRecord(runGit(t, f.dir, "rev-parse", "HEAD"))
	if e != nil || c == nil || c.AgentModifiedLines != 1 {
		t.Fatalf("lost agent evidence %+v %v", c, e)
	}
}
