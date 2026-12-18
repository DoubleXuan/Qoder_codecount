package tests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"qoder-codecount/pkg/model"
)

func TestClientFixShellCommitUsesStagedAndWorkingBaselines(t *testing.T) {
	f := newFixture(t)
	const cmd = "python generate.py && git add generated.c && git commit -m generated"
	f.write("a.c", "int staged_by_employee;\n")
	f.write("mixed.c", "int old_staged;\n")
	runGit(t, f.dir, "add", "a.c", "mixed.c")
	f.write("a.c", "int newer_worktree;\n")
	f.write("mixed.c", "int newer_worktree;\n")
	f.event("pre", cmd)
	f.write("generated.c", "int generated_by_agent;\n")
	f.write("mixed.c", "int old_staged;\nint newer_worktree;\nint generated_in_mixed_file;\n")
	runGit(t, f.dir, "add", "generated.c", "mixed.c")
	runGit(t, f.dir, "commit", "-m", "generated")
	f.check(model.CategoryHumanPure, model.CategoryAIPure, model.CategoryHumanPure, model.CategoryHumanPure, model.CategoryAIPure)
	f.event("post", cmd)
	f.commit(model.CategoryHumanPure)
}

func TestClientFixPostToolNeedsTrustedBaseline(t *testing.T) {
	const human, ai = model.CategoryHumanPure, model.CategoryAIPure
	for _, tc := range []struct {
		name string
		tool string
		kind string
		want model.AttributionCategory
	}{
		{"orphan edit", "edit", "", human},
		{"orphan shell with reported outputs", "shell", "", human},
		{"orphan shell with literal redirect", "redirect", "", human},
		{"paired edit", "edit", "pre", ai},
		{"paired shell", "shell", "pre", ai},
		{"prompt edit", "edit", "start", ai},
		{"prompt shell", "shell", "start", ai},
		{"prompt clean shell output", "clean", "start", ai},
		{"prompt missing session", "no-session", "start", human},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			event := func(kind string) {
				t.Helper()
				switch tc.tool {
				case "edit", "no-session":
					p := map[string]any{"tool_name": "Edit", "cwd": f.dir, "tool_input": map[string]string{"file_path": "a.c"}}
					if tc.tool != "no-session" {
						p["session_id"] = "sess-1"
					}
					b, _ := json.Marshal(p)
					if err := f.rawHook(kind, string(b)); err != nil {
						t.Fatal(err)
					}
				case "redirect":
					f.event(kind, "printf '%s' 'text' > a.c")
				default:
					f.event(kind, "python generate.py", "a.c")
				}
			}
			const before = "int employee_line;\n"
			const added = "int additional_line;\n"
			if tc.tool != "clean" {
				f.write("a.c", before)
			}
			switch tc.kind {
			case "start":
				f.event("start", "")
			case "pre":
				event("pre")
			}
			if tc.tool == "clean" {
				f.write("a.c", added)
			} else {
				f.write("a.c", before+added)
			}
			event("post")
			if tc.tool == "clean" {
				f.commit(ai)
			} else {
				f.commit(human, tc.want)
			}
		})
	}
}

func TestClientFixShellClearsDeletedAndRestoredEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, cmd       string
		tracked, strict bool
	}{
		{"untracked deletion leaves empty status", "rm a.c", false, false},
		{"tracked deletion stays in status", "rm a.c", true, false},
		{"restore to HEAD leaves empty status", "git restore a.c", true, false},
		{"strict mode can retire deleted evidence", "rm a.c", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.StrictShellOutputs = tc.strict
			if tc.tracked {
				f.write("a.c", "/* checked in */\n")
				f.commit(model.CategoryHumanPure)
			}
			const generated = "int generated_then_removed;"
			f.agent(generated + "\n")
			f.editor(1, generated, "undo") // Leave an active, exact Agent snapshot.
			f.event("pre", tc.cmd)
			if tc.cmd == "git restore a.c" {
				runGit(t, f.dir, "restore", "--", "a.c")
			} else if err := os.Remove(filepath.Join(f.dir, "a.c")); err != nil {
				t.Fatal(err)
			}
			if status := runGit(t, f.dir, "status", "--porcelain"); (!tc.tracked || tc.cmd == "git restore a.c") && status != "" {
				t.Fatalf("expected empty post-command status, got %q", status)
			}
			f.event("post", tc.cmd)
			f.expectEditorSources()
			f.write("a.c", generated+"\n")
			f.editor(1, generated, "redo") // Must not reactivate retired evidence.
			f.commit(model.CategoryHumanPure)
		})
	}
}

func TestClientFixRestoreFromIndexDoesNotCreateEvidence(t *testing.T) {
	f := newFixture(t)
	const cmd = "git restore a.c"
	f.write("a.c", "int human_already_staged;\n")
	runGit(t, f.dir, "add", "a.c")
	f.agent("int discarded_agent_edit;\n")
	f.event("pre", cmd)
	runGit(t, f.dir, "restore", "--", "a.c")
	if status := runGit(t, f.dir, "status", "--porcelain"); status != "A  a.c" {
		t.Fatalf("expected a staged addition after restore, got %q", status)
	}
	f.event("post", cmd)
	f.expectEditorSources()
	f.commit(model.CategoryHumanPure)
	f.write("a.c", "int discarded_agent_edit;\n")
	f.commit(model.CategoryHumanPure)
}

func TestClientFixCompletionRevisionsUseOriginalEvidence(t *testing.T) {
	f := newFixture(t)
	const a, b = "call_old();", "call_new();"
	f.write("a.c", a+"\n")
	f.editor(1, a, "completion")
	first := f.expectEditorSources(model.SourceCompletion)[0]
	f.write("a.c", b+"\n")
	f.editor(1, b, "completion")
	second := f.expectEditorSources(model.SourceCompletion)[0]
	f.write("a.c", a+"\n")
	f.editor(1, a, "undo")
	if snap := f.expectEditorSources(model.SourceCompletion)[0]; snap.ID != first.ID {
		t.Fatalf("undo restored snapshot %d, want original %d", snap.ID, first.ID)
	}
	f.write("a.c", b+"\n")
	f.editor(1, b, "redo")
	if snap := f.expectEditorSources(model.SourceCompletion)[0]; snap.ID != second.ID {
		t.Fatalf("redo restored snapshot %d, want original %d", snap.ID, second.ID)
	}
	f.commit(model.CategoryAIPure)
	f.editor(1, a, "undo")
	f.editor(1, b, "redo")
	f.expectEditorSources()
}

func TestClientFixCrossCommitBlameFollowsOriginalFilename(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		name := "enabled"
		if !enabled {
			name = "disabled"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.EnableCrossCommitBlame = enabled
			original := "source with \"quotes\".c"
			payload, _ := json.Marshal(map[string]any{"tool_name": "Edit", "cwd": f.dir, "session_id": "sess-1", "tool_input": map[string]string{"file_path": original}})
			if err := f.rawHook("pre", string(payload)); err != nil {
				t.Fatal(err)
			}
			f.write(original, "int compute_value() {\nreturn compute_result(42);\n}\n")
			if err := f.rawHook("post", string(payload)); err != nil {
				t.Fatal(err)
			}
			const ai = model.CategoryAIPure
			f.commit(ai, ai, ai)
			runGit(t, f.dir, "mv", "--", original, "intermediate.c")
			f.commit()
			runGit(t, f.dir, "mv", "--", "intermediate.c", "renamed.c")
			f.commit()
			f.write("renamed.c", "int compute_value() {\nreturn compute_result(43);\n}\n")
			want := model.CategoryHumanPure
			if enabled {
				want = model.CategoryAIModified
			}
			f.commit(want)
		})
	}
}
