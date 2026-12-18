package tests

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qoder-codecount/internal/client/config"
	"qoder-codecount/internal/client/hook"
	"qoder-codecount/internal/client/store"
	"qoder-codecount/internal/server/api"
	"qoder-codecount/internal/server/reconcile"
	"qoder-codecount/pkg/attribution"
	"qoder-codecount/pkg/model"
)

type fixture struct {
	t   *testing.T
	dir string
	st  *store.Store
	cfg config.Config
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	st, cfg := setupClientStore(t, "")
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "commit", "--allow-empty", "-m", "base")
	return &fixture{t, dir, st, cfg}
}
func (f *fixture) write(name, text string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(text), 0644); err != nil {
		f.t.Fatal(err)
	}
}
func (f *fixture) agent(text string) {
	f.t.Helper()
	simulateQoderEdit(f.t, f.st, f.cfg, f.dir, "a.c", text)
}
func (f *fixture) commit(want ...model.AttributionCategory) {
	f.t.Helper()
	runGit(f.t, f.dir, "add", ".")
	runGit(f.t, f.dir, "commit", "-m", "fixture")
	f.check(want...)
}
func (f *fixture) check(want ...model.AttributionCategory) {
	f.t.Helper()
	if err := hook.HandlePostCommit(f.st, f.cfg, f.dir); err != nil {
		f.t.Fatal(err)
	}
	rec, err := f.st.GetCommitRecord(runGit(f.t, f.dir, "rev-parse", "HEAD"))
	if err != nil || rec == nil {
		f.t.Fatalf("missing report: %v", err)
	}
	if len(rec.Lines) != len(want) || rec.TotalAdded != len(want) || rec.AIPureLines+rec.AIModifiedLines+rec.HumanPureLines != len(want) {
		f.t.Fatalf("want %v, got %+v", want, rec)
	}
	for i, c := range want {
		if rec.Lines[i].Category != c {
			f.t.Fatalf("want %v, got %+v", want, rec.Lines)
		}
	}
}
func (f *fixture) event(kind, cmd string, outputs ...string) {
	f.t.Helper()
	payload := map[string]any{"cwd": f.dir, "session_id": "sess-1"}
	if cmd != "" {
		payload["tool_name"] = "Bash"
		payload["tool_input"] = map[string]any{"command": cmd}
	}
	if outputs != nil {
		payload["changed_files"] = outputs
	}
	b, _ := json.Marshal(payload)
	r := bytes.NewReader(b)
	var err error
	switch kind {
	case "start":
		err = hook.HandlePromptSubmit(f.st, f.cfg, r)
	case "pre":
		err = hook.HandlePreTool(f.st, f.cfg, r)
	case "post":
		err = hook.HandlePostTool(f.st, f.cfg, r)
	case "stop":
		err = hook.HandleStop(f.st, f.cfg, r)
	default:
		f.t.Fatal(kind)
	}
	if err != nil {
		f.t.Fatal(err)
	}
}
func (f *fixture) editor(line int, text, source string) {
	f.editorRange(line, line, text, source)
}
func (f *fixture) editorRange(startLine, endLine int, text, source string) {
	f.t.Helper()
	data, _ := json.Marshal(model.CompletionEvent{FilePath: filepath.Join(f.dir, "a.c"), StartLine: startLine, EndLine: endLine, Text: text, Source: source})
	if err := hook.HandleRecordCompletion(f.st, f.cfg, bytes.NewReader(data)); err != nil {
		f.t.Fatal(err)
	}
}
func (f *fixture) rawHook(kind, rawJSON string) error {
	switch kind {
	case "pre":
		return hook.HandlePreTool(f.st, f.cfg, strings.NewReader(rawJSON))
	case "post":
		return hook.HandlePostTool(f.st, f.cfg, strings.NewReader(rawJSON))
	}
	return nil
}

func TestAgentAndHumanLineage(t *testing.T) {
	const ai, mod, human = model.CategoryAIPure, model.CategoryAIModified, model.CategoryHumanPure
	t.Run("move then edit", func(t *testing.T) {
		f := newFixture(t)
		f.agent("int first = 1;\nint limit = 3;\n")
		f.agent("#include <stdio.h>\nint first = 1;\nint limit = 3;\n")
		f.write("a.c", "#include <stdio.h>\nint first = 1;\nint limit = 5;\n")
		f.agent("#include <stdio.h>\nint first = 1;\nint limit = 5;\nvoid done() {}\n")
		f.commit(ai, ai, mod, ai)
	})
	t.Run("return changes and intervening commit (default incremental vs opt-in blame)", func(t *testing.T) {
		// Default (EnableCrossCommitBlame=false): subsequent commit where human manually edits old lines is human_pure
		fDefault := newFixture(t)
		fDefault.agent("int ok() {\nreturn 1;\n}\n")
		fDefault.write("a.c", "int ok() {\nreturn 0;\n}\n")
		fDefault.commit(ai, mod, ai)
		fDefault.write("b.c", "int other;\n")
		fDefault.commit(human)
		fDefault.write("a.c", "int ok() {\nreturn 1;\n}\nint other() { return 1; }\n")
		fDefault.commit(human, human)

		// Opt-in (EnableCrossCommitBlame=true): inherits ai_modified via bounded git blame
		fOptIn := newFixture(t)
		fOptIn.cfg.EnableCrossCommitBlame = true
		fOptIn.agent("int ok() {\nreturn 1;\n}\n")
		fOptIn.write("a.c", "int ok() {\nreturn 0;\n}\n")
		fOptIn.commit(ai, mod, ai)
		fOptIn.write("b.c", "int other;\n")
		fOptIn.commit(human)
		fOptIn.write("a.c", "int ok() {\nreturn 1;\n}\nint other() { return 1; }\n")
		fOptIn.commit(mod, human)
	})
	t.Run("amend does not recycle original snapshot", func(t *testing.T) {
		f := newFixture(t)
		f.agent("log(10);\n")
		f.commit(ai)
		f.write("a.c", "log(10);\nlog(11);\n")
		runGit(t, f.dir, "add", ".")
		runGit(t, f.dir, "commit", "--amend", "-m", "append manual")
		f.check(ai, human)
	})
	t.Run("identical adjacent completions and undo redo", func(t *testing.T) {
		f := newFixture(t)
		f.agent("int x = 1;\n")
		f.editor(2, "log(10);", "completion")
		f.editor(3, "log(10);", "completion")
		f.editor(3, "", "undo")
		f.editor(3, "log(10);", "redo")
		f.editor(4, "log(11);", "completion")
		f.editor(4, "", "undo")
		f.write("a.c", "int x = 1;\nlog(10);\nlog(10);\nlog(11);\n")
		f.commit(ai, ai, ai, human)
	})
	t.Run("no evidence no attribution", func(t *testing.T) {
		f := newFixture(t)
		f.event("start", "")
		f.event("pre", "git status")
		f.write("a.c", "int manual;\n")
		f.event("post", "git status")
		f.event("stop", "")
		f.event("stop", "", "a.c")
		f.commit(human)
	})
	t.Run("mixed turn only declared untouched file", func(t *testing.T) {
		f := newFixture(t)
		f.event("start", "")
		f.agent("int limit = 3;\n")
		f.write("a.c", "int limit = 5;\n")
		f.write("b.c", "int ai;\n")
		f.write("c.c", "int manual;\n")
		f.event("stop", "", "a.c", "b.c")
		f.commit(mod, ai, human)
	})
	t.Run("strict mode never sweeps unknown scripts", func(t *testing.T) {
		f := newFixture(t)
		f.cfg.StrictShellOutputs = true
		f.event("pre", "python generate.py")
		f.write("a.c", "int concurrent;\n")
		f.event("post", "python generate.py")
		f.commit(human)
	})
	t.Run("scope shell to reported outputs", func(t *testing.T) {
		f := newFixture(t)
		f.event("pre", "python generate.py")
		f.write("a.c", "int ai;\n")
		f.write("b.c", "int manual;\n")
		f.event("post", "python generate.py", "a.c")
		f.commit(ai, human)
	})
	t.Run("shell commits before post tool", func(t *testing.T) {
		f := newFixture(t)
		const cmd = "python generate.py && git add . && git commit -m generated"
		f.write("a.c", "int manual;\n")
		f.event("pre", cmd)
		f.write("a.c", "int manual;\nint generated;\n")
		f.write("b.c", "int more;\n")
		f.commit(human, ai, ai)
		f.event("post", cmd)
		f.write("c.c", "int unrelated;\n")
		f.commit(human)
	})
}

func TestGitLabEmptyVersusUnavailable(t *testing.T) {
	for _, tc := range []struct {
		body   string
		status int
	}{{"[]", 200}, {"null", 502}, {`[{"new_path":"a.c","too_large":true}]`, 502}} {
		t.Run(tc.body, func(t *testing.T) {
			st, _ := setupServer(t)
			if err := st.UpsertCommit(model.CommitReport{CommitSHA: "old", RepoName: "demo", TotalAdded: 1, AIPureLines: 1}); err != nil {
				t.Fatal(err)
			}
			gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(tc.body)) }))
			defer gl.Close()
			srv := api.New(st, api.ServerConfig{GitLabURL: gl.URL, GitLabToken: "test"})
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/webhooks/gitlab", strings.NewReader(`{"object_kind":"merge_request","project":{"id":1,"path_with_namespace":"demo"},"object_attributes":{"state":"merged","squash":true,"merge_commit_sha":"new"},"source_commit_shas":["old"]}`)))
			if w.Code != tc.status {
				t.Fatalf("got %d: %s", w.Code, w.Body)
			}
			old, _ := st.GetCommit("old")
			final, _ := st.GetCommit("new")
			if tc.status == 200 {
				if final == nil || final.TotalAdded != 0 || old.Status != model.StatusSuperseded {
					t.Fatal("empty diff resurrected removed lines")
				}
			} else if old.Status != model.StatusActive || final != nil {
				t.Fatal("failed diff must not replace originals")
			}
		})
	}
}

func TestGitLabExplicitEmptyDiff(t *testing.T) {
	st, _ := setupServer(t)
	if err := st.UpsertCommit(model.CommitReport{CommitSHA: "before", TotalAdded: 1, AIPureLines: 1}); err != nil {
		t.Fatal(err)
	}
	if err := reconcile.ReconcileGitLabMRMerge(st, "demo", "main", "after", "", "", "", []string{"before"}, []attribution.FileDiff{}); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.GetCommit("after")
	if rec == nil || rec.TotalAdded != 0 {
		t.Fatal("expected zero surviving lines")
	}
}
